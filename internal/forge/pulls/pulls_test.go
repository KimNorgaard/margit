package pulls_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha512"
	"database/sql"
	"errors"
	"io"
	"math"
	"net"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/internal/forge/pulls"
)

const (
	repo      = "01JR0000000000000000000000"
	otherRepo = "01JR0000000000000000000001"
	alice     = "01JF0000000000000000000000"
	bob       = "01JF0000000000000000000001"
	issuer    = "oidc-0123456789abcdef0123456789abcdef:"
)

// newDatabase creates a database with the collaboration schema on the server
// that MARGIT_TEST_POSTGRES_DSN names, and drops it after the test. It returns
// the database and the configuration to open it again.
func newDatabase(t *testing.T) (*sql.DB, *pgx.ConnConfig) {
	t.Helper()
	dsn := os.Getenv("MARGIT_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("MARGIT_TEST_POSTGRES_DSN names no PostgreSQL server")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid MARGIT_TEST_POSTGRES_DSN")
	}
	admin := connect(t, cfg)
	name := "margit_test_" + strings.ToLower(rand.Text())
	exec(t, admin, "CREATE DATABASE "+name)
	t.Cleanup(func() {
		if _, err := admin.ExecContext(context.WithoutCancel(t.Context()), "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
			t.Errorf("drop %s: %v", name, err)
		}
	})

	own := cfg.Copy()
	own.Database = name

	// Open must not depend on the server's default isolation level.
	own.RuntimeParams["default_transaction_isolation"] = "repeatable read"
	db := connect(t, own)
	if err := collabdb.Bootstrap(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	return db, own
}

func connect(t *testing.T, cfg *pgx.ConnConfig) *sql.DB {
	t.Helper()
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func exec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func request() pulls.OpenRequest {
	return pulls.OpenRequest{
		RepositoryID:   repo,
		Opener:         pulls.Actor{AccountID: alice, Subject: issuer + "alice\x00\\000"},
		IdempotencyKey: "key-1",
		Title:          "Add caf\u00e9",
		SourceRef:      "refs/heads/caf\xe9",
		TargetRef:      "refs/heads/main",
		SourceOID:      strings.Repeat("1", 40),
		TargetOID:      strings.Repeat("2", 40),
		MergeBaseOID:   strings.Repeat("3", 40),
	}
}

// moved returns the retry of r after both branches moved.
func moved(r pulls.OpenRequest) pulls.OpenRequest {
	r.SourceOID, r.TargetOID, r.MergeBaseOID = strings.Repeat("4", 40), strings.Repeat("5", 40), strings.Repeat("6", 40)
	return r
}

func mustOpen(t *testing.T, db *sql.DB, r pulls.OpenRequest) pulls.PullRequest {
	t.Helper()
	pr, err := pulls.Open(t.Context(), db, r)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return pr
}

func mustGet(t *testing.T, db *sql.DB, id string) pulls.PullRequest {
	t.Helper()
	pr, err := pulls.Get(t.Context(), db, repo, id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	return pr
}

// wantRows checks the number of pull requests and of versions.
func wantRows(t *testing.T, db *sql.DB, want int) {
	t.Helper()
	var requests, versions int
	if err := db.QueryRowContext(t.Context(), `
SELECT (SELECT count(*) FROM margit_collaboration.pull_requests),
	(SELECT count(*) FROM margit_collaboration.pull_request_versions)`).Scan(&requests, &versions); err != nil {
		t.Fatal(err)
	}
	if requests != want || versions != want {
		t.Errorf("%d pull requests and %d versions, want %d of each", requests, versions, want)
	}
}

func TestOpenAndGet(t *testing.T) {
	db, _ := newDatabase(t)
	r := request()
	got := mustOpen(t, db, r)

	// The table refuses an ID that isn't a ULID.
	if got.ID == got.Version.ID {
		t.Errorf("the pull request and its version share the ID %q", got.ID)
	}
	if got.CreatedAt.IsZero() || !got.CreatedAt.Equal(got.Version.CreatedAt) {
		t.Errorf("created at %v and %v, want one time", got.CreatedAt, got.Version.CreatedAt)
	}
	want := pulls.PullRequest{
		RepositoryID: r.RepositoryID, ID: got.ID, Opener: r.Opener, Title: r.Title, State: "open", CreatedAt: got.CreatedAt, DescriptionRevision: 1,
		Version: pulls.Version{
			ID: got.Version.ID, Author: r.Opener, SourceRef: r.SourceRef, TargetRef: r.TargetRef,
			SourceOID: r.SourceOID, TargetOID: r.TargetOID, MergeBaseOID: r.MergeBaseOID, CreatedAt: got.Version.CreatedAt,
		},
	}
	if got != want {
		t.Errorf("Open: got %+v, want %+v", got, want)
	}
	if got := mustGet(t, db, want.ID); got != want {
		t.Errorf("Get: got %+v, want %+v", got, want)
	}

	for name, id := range map[string][2]string{
		"other repository": {otherRepo, want.ID},
		"unknown ID":       {repo, want.Version.ID},
		"malformed ID":     {repo, "1"},
	} {
		if got, err := pulls.Get(t.Context(), db, id[0], id[1]); !errors.Is(err, pulls.ErrNotFound) {
			t.Errorf("%s: got %+v, %v, want ErrNotFound", name, got, err)
		}
	}
}

// git branch refuses to create these names, but a push can, so storage can hold
// them.
func TestOpenUnusualBranches(t *testing.T) {
	db, _ := newDatabase(t)
	r := request()
	r.SourceRef, r.TargetRef = "refs/heads/-x", "refs/heads/HEAD"

	got := mustOpen(t, db, r)
	if got.Version.SourceRef != r.SourceRef || got.Version.TargetRef != r.TargetRef {
		t.Errorf("got refs %q and %q, want %q and %q", got.Version.SourceRef, got.Version.TargetRef, r.SourceRef, r.TargetRef)
	}
	if again := mustOpen(t, db, r); again != got {
		t.Errorf("replay: got %+v, want %+v", again, got)
	}
}

func TestOpenReplay(t *testing.T) {
	db, _ := newDatabase(t)
	r := request()
	first := mustOpen(t, db, r)

	otherLogin := moved(r)
	otherLogin.Opener.Subject = issuer + "alice-cli"
	for name, retry := range map[string]pulls.OpenRequest{"same": r, "branches moved": moved(r), "other login": otherLogin} {
		if got := mustOpen(t, db, retry); got != first {
			t.Errorf("%s: got %+v, want %+v", name, got, first)
		}
	}
	wantRows(t, db, 1)

	// Once a branch is deleted, an authorized retry has no OIDs to send.
	deleted := r
	deleted.SourceOID, deleted.TargetOID, deleted.MergeBaseOID = "", "", ""
	if got, err := pulls.Replay(t.Context(), db, deleted); err != nil || got != first {
		t.Errorf("Replay after deletion: got %+v, %v, want %+v", got, err, first)
	}
	deleted.Title = "Other"
	if got, err := pulls.Replay(t.Context(), db, deleted); !errors.Is(err, pulls.ErrConflict) {
		t.Errorf("Replay of another request: got %+v, %v, want ErrConflict", got, err)
	}

	for name, change := range map[string]func(*pulls.OpenRequest){
		"title":    func(r *pulls.OpenRequest) { r.Title = "Other" },
		"source":   func(r *pulls.OpenRequest) { r.SourceRef = "refs/heads/other" },
		"target":   func(r *pulls.OpenRequest) { r.TargetRef = "refs/heads/other" },
		"reversed": func(r *pulls.OpenRequest) { r.SourceRef, r.TargetRef = r.TargetRef, r.SourceRef },
	} {
		other := r
		change(&other)
		if got, err := pulls.Open(t.Context(), db, other); !errors.Is(err, pulls.ErrConflict) {
			t.Errorf("other %s: got %+v, %v, want ErrConflict", name, got, err)
		}
	}
	wantRows(t, db, 1)
}

// A replay returns the first version, whatever happened to the pull request
// since.
func TestOpenReplayAfterRefreshAndClose(t *testing.T) {
	db, _ := newDatabase(t)
	first := mustOpen(t, db, request())

	const next = "01JV0000000000000000000000"
	exec(t, db, `
INSERT INTO margit_collaboration.pull_request_versions
	(repository_id, pull_request_id, id, author_account_id, author_subject,
	 source_ref, target_ref, source_oid, target_oid, merge_base_oid)
SELECT repository_id, pull_request_id, $1, author_account_id, author_subject,
	source_ref, target_ref, repeat('4', 40), target_oid, merge_base_oid
FROM margit_collaboration.pull_request_versions`, next)
	exec(t, db, `UPDATE margit_collaboration.pull_requests SET current_version_id = $1, state = 'closed'`, next)

	if got := mustOpen(t, db, moved(request())); got != first {
		t.Errorf("Open: got %+v, want %+v", got, first)
	}
	if got := mustGet(t, db, first.ID); got.Version.ID != next || got.State != "closed" {
		t.Errorf("Get: got version %s, %s, want %s, closed", got.Version.ID, got.State, next)
	}

	// The first version stays readable, and the list has only the current one.
	if got, err := pulls.GetVersion(t.Context(), db, repo, first.ID, first.Version.ID); err != nil || got.Version != first.Version {
		t.Errorf("GetVersion: got %+v, %v, want %+v", got.Version, err, first.Version)
	}
	if got, more, err := pulls.List(t.Context(), db, repo, "", 1); err != nil || more || len(got) != 1 || got[0].Version.ID != next {
		t.Errorf("List: got %+v, %v, %v, want only version %s", got, more, err, next)
	}
}

// An open from before descriptions has the digest of that build, and its retry
// after the upgrade finds the pull request with the description it has now.
func TestOpenReplayAfterUpgrade(t *testing.T) {
	db, _ := newDatabase(t)
	r := request()
	first := mustOpen(t, db, r)

	// Turn the database into one of version 9, with the digest in its literal form.
	exec(t, db, `
ALTER TABLE margit_collaboration.pull_request_comments
	DROP CONSTRAINT pull_request_comments_position_check,
	DROP COLUMN position_path,
	DROP COLUMN position_side,
	DROP COLUMN position_line`)
	exec(t, db, `
ALTER TABLE margit_collaboration.pull_request_versions
	DROP CONSTRAINT pull_request_versions_automatic_request_fkey,
	DROP CONSTRAINT pull_request_versions_author_check,
	DROP COLUMN automatic_source_seq,
	ALTER COLUMN author_account_id SET NOT NULL,
	ALTER COLUMN author_subject SET NOT NULL`)
	exec(t, db, `DROP TABLE margit_collaboration.automatic_version_requests`)
	exec(t, db, `
ALTER TABLE margit_collaboration.pull_requests
	DROP CONSTRAINT pull_requests_repository_name_check,
	DROP COLUMN org,
	DROP COLUMN repo,
	DROP CONSTRAINT pull_requests_description_check,
	DROP COLUMN description,
	DROP COLUMN description_revision,
	DROP COLUMN description_edited_at`)
	exec(t, db, `
ALTER TABLE margit_collaboration.idempotency_keys
	DROP COLUMN approval_operation_id,
	DROP COLUMN approval_subject,
	DROP COLUMN approval_marker,
	DROP COLUMN approval_withdrawal_seq,
	DROP CONSTRAINT idempotency_keys_result_check,
	DROP CONSTRAINT idempotency_keys_merge_operation_fkey,
	DROP CONSTRAINT idempotency_keys_merge_operation_key,
	DROP COLUMN merge_operation_id,
	DROP CONSTRAINT idempotency_keys_registration_fkey,
	DROP CONSTRAINT idempotency_keys_registration_key,
	DROP COLUMN registration_pull_request_id,
	DROP COLUMN registration_version_id,
	ADD CONSTRAINT idempotency_keys_result_check CHECK (
		CASE
			WHEN assignment_operation IS NOT NULL
				THEN num_nulls(pull_request_id, assignment_account_id, assignment_subject) = 0
					AND num_nonnulls(version_id, comment_id, listing_operation, listing_expires_at, listing_subject) = 0
			WHEN num_nonnulls(assignment_account_id, assignment_subject) > 0
				THEN false
			WHEN listing_operation IS NOT NULL
				THEN num_nonnulls(pull_request_id, version_id, comment_id) = 0
					AND listing_subject IS NOT NULL
					AND (listing_operation = 'list') = (listing_expires_at IS NOT NULL)
			ELSE num_nulls(pull_request_id, version_id) = 0
				AND num_nonnulls(listing_expires_at, listing_subject) = 0
		END)`)
	exec(t, db, `DROP TABLE margit_collaboration.merge_operations, margit_collaboration.pull_request_registrations`)
	exec(t, db, `DELETE FROM margit_collaboration.schema_migrations WHERE version > 9`)
	digest := sha512.Sum384([]byte("open\x00refs/heads/caf\xe9\x00refs/heads/main\x00Add caf\u00e9"))
	exec(t, db, `UPDATE margit_collaboration.idempotency_keys SET request_digest = $1`, digest[:])
	if err := collabdb.Check(t.Context(), db); !errors.Is(err, collabdb.ErrOutdated) {
		t.Fatalf("Check before the upgrade: got %v, want ErrOutdated", err)
	}

	if err := collabdb.Migrate(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	if got := mustOpen(t, db, r); got != first {
		t.Errorf("retry after the upgrade: got %+v, want %+v", got, first)
	}
	want := mustEdit(t, db, editing(first, "Why"))
	if want.ID != first.ID || want.Version != first.Version || want.Description != "Why" || want.DescriptionRevision != 2 {
		t.Fatalf("edit after the upgrade: got %+v", want)
	}
	if got := mustOpen(t, db, moved(r)); got != want {
		t.Errorf("Open after the edit: got %+v, want %+v", got, want)
	}
	if got, err := pulls.Replay(t.Context(), db, r); err != nil || got != want {
		t.Errorf("Replay after the edit: got %+v, %v, want %+v", got, err, want)
	}
	wantRows(t, db, 1)
}

func TestListLargestLimit(t *testing.T) {
	db, _ := newDatabase(t)
	r := request()
	r.Description = "Why"
	edited := mustEdit(t, db, editing(mustOpen(t, db, r), "Because"))

	// A list has the revision and the time of the edit, but not the text.
	edited.Description = ""
	want := []pulls.PullRequest{edited}
	for _, limit := range []int{math.MaxInt - 1, math.MaxInt} {
		if got, more, err := pulls.List(t.Context(), db, repo, "", limit); err != nil || more || !slices.Equal(got, want) {
			t.Errorf("limit %d: got %+v, %v, %v, want %+v", limit, got, more, err, want)
		}
	}
}

func TestKeyScope(t *testing.T) {
	db, _ := newDatabase(t)
	otherCaller, elsewhere, otherKey := request(), request(), request()
	otherCaller.Opener = pulls.Actor{AccountID: bob, Subject: issuer + "bob"}
	elsewhere.RepositoryID = otherRepo
	elsewhere.Title = "Other"
	otherKey.IdempotencyKey = "key-2"

	seen := map[string]bool{}
	for _, r := range []pulls.OpenRequest{request(), otherCaller, elsewhere, otherKey} {
		pr := mustOpen(t, db, r)
		if seen[pr.ID] || pr.RepositoryID != r.RepositoryID || pr.Opener != r.Opener || pr.Title != r.Title {
			t.Errorf("%+v got the pull request of another key: %+v", r, pr)
		}
		seen[pr.ID] = true
		if again := mustOpen(t, db, r); again != pr {
			t.Errorf("replay: got %+v, want %+v", again, pr)
		}
	}
	wantRows(t, db, len(seen))
}

// Open refuses these before it uses the database.
func TestOpenInvalid(t *testing.T) {
	for name, change := range map[string]func(*pulls.OpenRequest){
		"empty title":     func(r *pulls.OpenRequest) { r.Title = "" },
		"NUL in title":    func(r *pulls.OpenRequest) { r.Title = "a\x00b" },
		"title not UTF-8": func(r *pulls.OpenRequest) { r.Title = "caf\xe9" },
		"empty key":       func(r *pulls.OpenRequest) { r.IdempotencyKey = "" },
		"long key":        func(r *pulls.OpenRequest) { r.IdempotencyKey = strings.Repeat("k", 256) },
		"key with space":  func(r *pulls.OpenRequest) { r.IdempotencyKey = "a b" },
		"key not ASCII":   func(r *pulls.OpenRequest) { r.IdempotencyKey = "caf\u00e9" },
		"key not UTF-8":   func(r *pulls.OpenRequest) { r.IdempotencyKey = "\xff" },
		"empty source":    func(r *pulls.OpenRequest) { r.SourceRef = "" },
		"short source":    func(r *pulls.OpenRequest) { r.SourceRef = "topic" },
		"unnamed source":  func(r *pulls.OpenRequest) { r.SourceRef = "refs/heads/" },
		"NUL in source":   func(r *pulls.OpenRequest) { r.SourceRef = "refs/heads/a\x00b" },
		"target is a tag": func(r *pulls.OpenRequest) { r.TargetRef = "refs/tags/v1" },
		"unnamed target":  func(r *pulls.OpenRequest) { r.TargetRef = "refs/heads/" },
		"NUL in target":   func(r *pulls.OpenRequest) { r.TargetRef = "refs/heads/a\x00b" },
		"same branch":     func(r *pulls.OpenRequest) { r.SourceRef = r.TargetRef },
	} {
		r := request()
		change(&r)
		if got, err := pulls.Open(t.Context(), nil, r); !errors.Is(err, pulls.ErrInvalid) {
			t.Errorf("%s: got %+v, %v, want ErrInvalid", name, got, err)
		}
	}
}

func TestOpenRefusesBadStorageValues(t *testing.T) {
	db, _ := newDatabase(t)
	for name, change := range map[string]func(*pulls.OpenRequest){
		"repository": func(r *pulls.OpenRequest) { r.RepositoryID = "acme/widgets" },
		"no account": func(r *pulls.OpenRequest) { r.Opener.AccountID = "" },
		"service":    func(r *pulls.OpenRequest) { r.Opener.Subject = "serviceaccount:ci" },
		"merge base": func(r *pulls.OpenRequest) { r.MergeBaseOID = "" },
	} {
		r := request()
		change(&r)
		if got, err := pulls.Open(t.Context(), db, r); err == nil || errors.Is(err, pulls.ErrInvalid) {
			t.Errorf("%s: got %+v, %v, want an error other than ErrInvalid", name, got, err)
		}
	}
	wantRows(t, db, 0)
}

func TestRefusesOtherSchema(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpen(t, db, request())
	exec(t, db, `UPDATE margit_collaboration.schema_migrations SET checksum = 'x'`)

	if _, err := pulls.Open(t.Context(), db, request()); !errors.Is(err, collabdb.ErrIncompatible) {
		t.Errorf("Open: got %v, want ErrIncompatible", err)
	}
	if _, err := pulls.Get(t.Context(), db, repo, pr.ID); !errors.Is(err, collabdb.ErrIncompatible) {
		t.Errorf("Get: got %v, want ErrIncompatible", err)
	}
	if _, err := pulls.GetVersion(t.Context(), db, repo, pr.ID, pr.Version.ID); !errors.Is(err, collabdb.ErrIncompatible) {
		t.Errorf("GetVersion: got %v, want ErrIncompatible", err)
	}
	if _, _, err := pulls.List(t.Context(), db, repo, "", 1); !errors.Is(err, collabdb.ErrIncompatible) {
		t.Errorf("List: got %v, want ErrIncompatible", err)
	}
	if _, _, _, err := pulls.ListVersions(t.Context(), db, repo, pr.ID, "", 1); !errors.Is(err, collabdb.ErrIncompatible) {
		t.Errorf("ListVersions: got %v, want ErrIncompatible", err)
	}
	if _, err := pulls.AddComment(t.Context(), db, comment(pr)); !errors.Is(err, collabdb.ErrIncompatible) {
		t.Errorf("AddComment: got %v, want ErrIncompatible", err)
	}
	if _, err := pulls.Close(t.Context(), db, closing(pr)); !errors.Is(err, collabdb.ErrIncompatible) {
		t.Errorf("Close: got %v, want ErrIncompatible", err)
	}
	if _, _, err := pulls.StartRefresh(t.Context(), db, refreshing(pr)); !errors.Is(err, collabdb.ErrIncompatible) {
		t.Errorf("StartRefresh: got %v, want ErrIncompatible", err)
	}
	if _, err := pulls.Refresh(t.Context(), db, refreshing(pr)); !errors.Is(err, collabdb.ErrIncompatible) {
		t.Errorf("Refresh: got %v, want ErrIncompatible", err)
	}
	if _, _, err := pulls.ListComments(t.Context(), db, comment(pr).Version, "", 1); !errors.Is(err, collabdb.ErrIncompatible) {
		t.Errorf("ListComments: got %v, want ErrIncompatible", err)
	}
}

// An outage must not look like a missing pull request.
func TestUnavailableIsNotMissing(t *testing.T) {
	cfg, err := pgx.ParseConfig("host=127.0.0.1 user=margit dbname=margit sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	db := stdlib.OpenDB(*cfg)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := pulls.Get(t.Context(), db, repo, alice); err == nil || errors.Is(err, pulls.ErrNotFound) {
		t.Errorf("got %v, want an error other than ErrNotFound", err)
	}
}

func TestConcurrentOpen(t *testing.T) {
	db, _ := newDatabase(t)
	type result struct {
		pr  pulls.PullRequest
		err error
	}
	const n = 8
	start, results := make(chan struct{}), make(chan result, n)
	for i := range n {
		r := request()
		if i%2 == 1 {
			r = moved(r)
		}
		go func() {
			<-start
			pr, err := pulls.Open(t.Context(), db, r)
			results <- result{pr, err}
		}()
	}
	close(start)

	first := <-results
	if first.err != nil {
		t.Errorf("Open: %v", first.err)
	}
	for range n - 1 {
		if r := <-results; r.err != nil || r.pr != first.pr {
			t.Errorf("got %+v, %v, want %+v", r.pr, r.err, first.pr)
		}
	}
	wantRows(t, db, 1)
}

// lostCommit drops the connection when the reply to a commit arrives, so the
// commit is durable and the client can't know. It reads the wire protocol, so
// it works only without TLS.
type lostCommit struct {
	net.Conn
	sent atomic.Bool
	lost *atomic.Bool
}

func (c *lostCommit) Write(b []byte) (int, error) {
	if bytes.Contains(b, []byte("commit\x00")) {
		c.sent.Store(true)
	}
	return c.Conn.Write(b)
}

func (c *lostCommit) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 && c.sent.Load() {
		c.lost.Store(true)
		_ = c.Close()
		return 0, io.ErrUnexpectedEOF
	}
	return n, err
}

// losingCommits opens the database of cfg with connections that lose the reply
// to a commit. lost reports whether one did.
func losingCommits(t *testing.T, cfg *pgx.ConnConfig) (db *sql.DB, lost *atomic.Bool) {
	t.Helper()
	if cfg.TLSConfig != nil {
		t.Skip("the fault needs a DSN with sslmode=disable")
	}
	lost = new(atomic.Bool)
	faulty := cfg.Copy()
	dial := faulty.DialFunc
	faulty.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &lostCommit{Conn: conn, lost: lost}, nil
	}
	return connect(t, faulty), lost
}

func TestOpenLostReply(t *testing.T) {
	db, cfg := newDatabase(t)
	faulty, lost := losingCommits(t, cfg)

	r := request()
	if got, err := pulls.Open(t.Context(), faulty, r); err == nil {
		t.Errorf("got %+v without a reply to the commit", got)
	}
	if !lost.Load() {
		t.Fatal("no reply to a commit was dropped")
	}
	wantRows(t, db, 1)

	// The retry returns the committed pull request with its original OIDs.
	got := mustOpen(t, db, moved(r))
	if got.Version.SourceOID != r.SourceOID || got.Version.TargetOID != r.TargetOID || got.Version.MergeBaseOID != r.MergeBaseOID {
		t.Errorf("retry recorded other commits: %+v", got.Version)
	}
	if stored := mustGet(t, db, got.ID); stored != got {
		t.Errorf("Get: got %+v, want %+v", stored, got)
	}
	wantRows(t, db, 1)
}
