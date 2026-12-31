package pulls_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
)

// closing returns bob's request to close pr at its version.
func closing(pr pulls.PullRequest) pulls.CloseRequest {
	return pulls.CloseRequest{
		Version:        pulls.VersionRef{RepositoryID: pr.RepositoryID, PullRequestID: pr.ID, VersionID: pr.Version.ID},
		Closer:         pulls.Actor{AccountID: bob, Subject: issuer + "bob\x00\\000"},
		IdempotencyKey: "close-1",
	}
}

func mustClose(t *testing.T, db *sql.DB, r pulls.CloseRequest) pulls.PullRequest {
	t.Helper()
	pr, err := pulls.Close(t.Context(), db, r)
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	return pr
}

// wantKeys checks the number of idempotency keys.
func wantKeys(t *testing.T, db *sql.DB, want int) {
	t.Helper()
	var got int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM margit_collaboration.idempotency_keys`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("%d idempotency keys, want %d", got, want)
	}
}

// wantCloser checks who is recorded as the closer of a pull request.
func wantCloser(t *testing.T, db *sql.DB, id string, want pulls.Actor) {
	t.Helper()
	var got pulls.Actor
	if err := db.QueryRowContext(t.Context(), `
SELECT closer_account_id, closer_subject FROM margit_collaboration.pull_requests WHERE id = $1`, id).
		Scan(&got.AccountID, &got.Subject); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("closer %+v, want %+v", got, want)
	}
}

func TestClose(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpen(t, db, request())
	open := request()
	open.IdempotencyKey = "key-2"
	other := mustOpen(t, db, open)
	r := closing(pr)

	for name, change := range map[string]func(*pulls.VersionRef){
		"other repository":                func(v *pulls.VersionRef) { v.RepositoryID = otherRepo },
		"unknown pull request":            func(v *pulls.VersionRef) { v.PullRequestID = alice },
		"unknown version":                 func(v *pulls.VersionRef) { v.VersionID = alice },
		"version of another pull request": func(v *pulls.VersionRef) { v.VersionID = other.Version.ID },
	} {
		foreign := r
		change(&foreign.Version)
		if got, err := pulls.Close(t.Context(), db, foreign); !errors.Is(err, pulls.ErrNotFound) {
			t.Errorf("%s: got %+v, %v, want ErrNotFound", name, got, err)
		}
	}

	// The refused requests left the key free.
	want := pr
	want.State = "closed"
	if got := mustClose(t, db, r); got != want {
		t.Errorf("Close: got %+v, want %+v", got, want)
	}
	if got := mustGet(t, db, pr.ID); got != want {
		t.Errorf("Get: got %+v, want %+v", got, want)
	}
	if got := mustGet(t, db, other.ID); got != other {
		t.Errorf("other pull request: got %+v, want %+v", got, other)
	}
	wantCloser(t, db, pr.ID, r.Closer)
	otherLogin := r
	otherLogin.Closer.Subject = issuer + "bob-cli"
	for name, retry := range map[string]pulls.CloseRequest{"same": r, "other login": otherLogin} {
		if got := mustClose(t, db, retry); got != want {
			t.Errorf("retry, %s: got %+v, want %+v", name, got, want)
		}
	}

	again, byAlice := r, r
	again.IdempotencyKey = "close-2"
	byAlice.Closer = pr.Opener
	for name, late := range map[string]pulls.CloseRequest{"other key": again, "other account": byAlice} {
		if got, err := pulls.Close(t.Context(), db, late); !errors.Is(err, pulls.ErrClosed) {
			t.Errorf("%s: got %+v, %v, want ErrClosed", name, got, err)
		}
	}
	wantCloser(t, db, pr.ID, r.Closer)
	wantKeys(t, db, 3)
}

// addVersion gives a pull request with one version a second one, which becomes
// the current version, and returns its ID.
func addVersion(t *testing.T, db *sql.DB, pull string) string {
	t.Helper()
	const next = "01JV0000000000000000000000"
	exec(t, db, `
INSERT INTO margit_collaboration.pull_request_versions
	(repository_id, pull_request_id, id, author_account_id, author_subject,
	 source_ref, target_ref, source_oid, target_oid, merge_base_oid)
SELECT repository_id, pull_request_id, $1, author_account_id, author_subject,
	source_ref, target_ref, repeat('4', 40), target_oid, merge_base_oid
FROM margit_collaboration.pull_request_versions WHERE pull_request_id = $2`, next, pull)
	exec(t, db, `UPDATE margit_collaboration.pull_requests SET current_version_id = $1 WHERE id = $2`, next, pull)
	return next
}

func TestCloseStale(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpen(t, db, request())
	next := addVersion(t, db, pr.ID)

	r := closing(pr)
	if got, err := pulls.Close(t.Context(), db, r); !errors.Is(err, pulls.ErrStale) {
		t.Errorf("old version: got %+v, %v, want ErrStale", got, err)
	}
	a := newAPI(t, db)
	a.want(a.close("mgt_alice", "key-2", pr.ID, pr.Version.ID), http.StatusConflict)
	if got := mustGet(t, db, pr.ID); got.State != "open" {
		t.Errorf("state %s after a stale close, want open", got.State)
	}
	r.Version.VersionID = next
	if got := mustClose(t, db, r); got.State != "closed" || got.Version.ID != next {
		t.Errorf("current version: got %+v, want version %s, closed", got, next)
	}
}

// A key used for something else closes nothing, and a close's key does nothing
// else.
func TestCloseKeyConflict(t *testing.T) {
	db, _ := newDatabase(t)
	open := request()
	pr := mustOpen(t, db, open)
	open2 := request()
	open2.IdempotencyKey = "key-2"
	other := mustOpen(t, db, open2)
	c := comment(pr)
	mustComment(t, db, c)

	ofOpen, ofComment := closing(pr), closing(pr)
	ofOpen.Closer, ofOpen.IdempotencyKey = open.Opener, open.IdempotencyKey
	ofComment.IdempotencyKey = c.IdempotencyKey
	for name, r := range map[string]pulls.CloseRequest{"open": ofOpen, "comment": ofComment} {
		if got, err := pulls.Close(t.Context(), db, r); !errors.Is(err, pulls.ErrConflict) {
			t.Errorf("key of %s: got %+v, %v, want ErrConflict", name, got, err)
		}
	}
	if got := mustGet(t, db, pr.ID); got != pr {
		t.Errorf("after the conflicts: got %+v, want %+v", got, pr)
	}

	r := closing(pr)
	mustClose(t, db, r)
	unknown := r
	unknown.Version.VersionID = alice
	for name, reuse := range map[string]pulls.CloseRequest{"other pull request": closing(other), "unknown version": unknown} {
		if got, err := pulls.Close(t.Context(), db, reuse); !errors.Is(err, pulls.ErrConflict) {
			t.Errorf("%s: got %+v, %v, want ErrConflict", name, got, err)
		}
	}
	if got := mustGet(t, db, other.ID); got != other {
		t.Errorf("other pull request: got %+v, want %+v", got, other)
	}
	c.IdempotencyKey = r.IdempotencyKey
	if got, err := pulls.AddComment(t.Context(), db, c); !errors.Is(err, pulls.ErrConflict) {
		t.Errorf("AddComment with the key of a close: got %+v, %v, want ErrConflict", got, err)
	}
	reuse := open
	reuse.Opener.AccountID, reuse.IdempotencyKey = r.Closer.AccountID, r.IdempotencyKey
	if got, err := pulls.Open(t.Context(), db, reuse); !errors.Is(err, pulls.ErrConflict) {
		t.Errorf("Open with the key of a close: got %+v, %v, want ErrConflict", got, err)
	}
	if got := mustOpen(t, db, open); got != pr {
		t.Errorf("retry of Open: got %+v, want %+v", got, pr)
	}
}

// Attempts with two keys race, each key from its own login. One key wins with
// all of its attempts, and its login is the recorded closer.
func TestConcurrentClose(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpen(t, db, request())
	type result struct {
		key string
		err error
	}
	const n = 8
	start, results := make(chan struct{}), make(chan result, n)
	for i := range n {
		r := closing(pr)
		r.IdempotencyKey = fmt.Sprintf("close-%d", i%2)
		r.Closer.Subject = issuer + r.IdempotencyKey
		go func() {
			<-start
			_, err := pulls.Close(t.Context(), db, r)
			results <- result{r.IdempotencyKey, err}
		}()
	}
	close(start)

	won := map[string]int{}
	for range n {
		res := <-results
		switch {
		case res.err == nil:
			won[res.key]++
		case !errors.Is(res.err, pulls.ErrClosed):
			t.Errorf("%s: got %v, want success or ErrClosed", res.key, res.err)
		}
	}
	if len(won) != 1 || won["close-0"]+won["close-1"] != n/2 {
		t.Errorf("successes by key %v, want %d for one key", won, n/2)
	}
	for key := range won {
		wantCloser(t, db, pr.ID, pulls.Actor{AccountID: bob, Subject: issuer + key})
	}
	wantKeys(t, db, 2)
}

// A close and a comment race for one key. The loser leaves nothing behind.
func TestConcurrentCloseAndComment(t *testing.T) {
	db, _ := newDatabase(t)
	for i := range 8 {
		open := request()
		open.IdempotencyKey = fmt.Sprintf("open-%d", i)
		pr := mustOpen(t, db, open)
		r, c := closing(pr), comment(pr)
		r.IdempotencyKey = fmt.Sprintf("shared-%d", i)
		c.IdempotencyKey = r.IdempotencyKey

		start, commented := make(chan struct{}), make(chan error, 1)
		go func() {
			<-start
			_, err := pulls.AddComment(t.Context(), db, c)
			commented <- err
		}()
		close(start)
		_, closeErr := pulls.Close(t.Context(), db, r)
		commentErr := <-commented

		state, comments, loserErr := "closed", 0, commentErr
		if closeErr != nil {
			state, comments, loserErr = "open", 1, closeErr
		}
		if (closeErr == nil) == (commentErr == nil) || !errors.Is(loserErr, pulls.ErrConflict) {
			t.Fatalf("Close got %v and AddComment %v, want one success and one ErrConflict", closeErr, commentErr)
		}
		if got := mustGet(t, db, pr.ID); got.State != state {
			t.Errorf("state %s, want %s", got.State, state)
		}
		if got, _, err := pulls.ListComments(t.Context(), db, c.Version, "", 100); err != nil || len(got) != comments {
			t.Errorf("got %+v, %v, want %d comments", got, err, comments)
		}
	}
}

func TestCloseLostReply(t *testing.T) {
	db, cfg := newDatabase(t)
	pr := mustOpen(t, db, request())
	faulty, lost := losingCommits(t, cfg)

	r := closing(pr)
	if got, err := pulls.Close(t.Context(), faulty, r); err == nil {
		t.Errorf("got %+v without a reply to the commit", got)
	}
	if !lost.Load() {
		t.Fatal("no reply to a commit was dropped")
	}
	want := pr
	want.State = "closed"
	if got := mustClose(t, db, r); got != want {
		t.Errorf("retry: got %+v, want %+v", got, want)
	}
	wantCloser(t, db, pr.ID, r.Closer)
	wantKeys(t, db, 2)
}

// Close refuses these before it uses the database.
func TestCloseInvalid(t *testing.T) {
	for name, key := range map[string]string{"empty": "", "long": strings.Repeat("k", 256), "space": "a b"} {
		r := closing(pulls.PullRequest{})
		r.IdempotencyKey = key
		if got, err := pulls.Close(t.Context(), nil, r); !errors.Is(err, pulls.ErrInvalid) {
			t.Errorf("%s key: got %+v, %v, want ErrInvalid", name, got, err)
		}
	}
}

// documentedRole connects to the database of cfg as a role with the grants of an
// earlier version and then those of docs/how-to/deploy-forge.md. db is its owner.
func documentedRole(t *testing.T, db *sql.DB, cfg *pgx.ConnConfig) *sql.DB {
	t.Helper()
	var super bool
	if err := db.QueryRowContext(t.Context(), `SELECT rolsuper FROM pg_roles WHERE rolname = current_user`).Scan(&super); err != nil {
		t.Fatal(err)
	}
	if !super {
		t.Skip("creating a role and switching to it needs a superuser")
	}
	doc, err := os.ReadFile("../../../docs/how-to/deploy-forge.md")
	if err != nil {
		t.Fatal(err)
	}
	_, block, _ := strings.Cut(string(doc), "  ```sql\n  BEGIN;\n  REVOKE SELECT, INSERT ON margit_collaboration.pull_requests ")
	block, _, ok := strings.Cut(block, "  ```\n")
	if !ok {
		t.Fatal("docs/how-to/deploy-forge.md has no block with the grants")
	}
	block = "BEGIN; REVOKE SELECT, INSERT ON margit_collaboration.pull_requests " + block
	role := "margit_test_" + strings.ToLower(rand.Text())
	exec(t, db, "CREATE ROLE "+role)
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		for _, query := range []string{"DROP OWNED BY " + role, "DROP ROLE " + role} {
			if _, err := db.ExecContext(ctx, query); err != nil {
				t.Errorf("%s: %v", query, err)
			}
		}
	})
	exec(t, db, "GRANT USAGE ON SCHEMA margit_collaboration TO "+role)
	exec(t, db, "GRANT SELECT ON margit_collaboration.schema_migrations TO "+role)
	exec(t, db, "GRANT SELECT, INSERT ON margit_collaboration.pull_requests TO "+role)
	exec(t, db, "GRANT SELECT, INSERT ON margit_collaboration.pull_request_versions TO "+role)
	exec(t, db, strings.ReplaceAll(block, "forge_serve", role))
	limited := cfg.Copy()
	limited.RuntimeParams["role"] = role
	return connect(t, limited)
}

// The SQL block in docs/deployment.md is enough for every read and write of a forge
// without the credential to register, also for a role with the grants of an earlier
// version. The role can tell which versions are registered and retry the requests
// that registered them, but can't register one or change a key. It can't read a
// closer or insert a pull request that has one. Its UPDATE grant still lets it
// replace the closer of a closed pull request. It can't add an automatic version,
// even for a pending request that matches.
func TestDocumentedGrants(t *testing.T) {
	db, cfg := newDatabase(t)
	serve := documentedRole(t, db, cfg)

	// The API can't send the branch name of request in JSON, so no list could show it.
	open := request()
	open.SourceRef = topic
	pr := mustOpen(t, serve, open)
	mustComment(t, serve, comment(pr))
	mustClose(t, serve, closing(mustRefresh(t, serve, refreshing(pr))))
	mustEdit(t, serve, editing(pr, "Why"))

	// The owner of the tables registers two versions, because the role can't.
	owner, _ := newRegistering(t, db)
	id, first := owner.openAlice("registered-1")
	_, second := idsOf(t, owner.want(owner.refresh(aliceToken, "registered-2", id, first), http.StatusCreated))

	a := newAPI(t, serve)
	a.wantShown("unregistered", pr.ID, false)
	a.wantShown("registered", id, true)
	if got, err := pulls.GetVersion(t.Context(), serve, repo, id, first); err != nil || !got.Registered {
		t.Errorf("first version: got %+v, %v, want a registered one", got, err)
	}
	reopen := a.request("mgt_alice", pullsPath, openBody)
	reopen.Header.Set("Idempotency-Key", "registered-1")
	for version, retry := range map[string]*http.Request{first: reopen, second: a.refresh("mgt_alice", "registered-2", id, first)} {
		got := a.want(retry, http.StatusCreated)
		if gotID, gotVersion := idsOf(t, got); gotID != id || gotVersion != version {
			t.Errorf("retry: got the version %s of %s, want %s of %s", gotVersion, gotID, version, id)
		}
		a.wantEligible("retry of "+version, got, true)
	}
	a.wantEligible("edit", a.want(a.edit("mgt_alice", "edit", id, "Why", 1), http.StatusOK), true)
	refreshed := a.want(a.refresh("mgt_alice", "unregistered", id, second), http.StatusCreated)
	a.wantEligible("refresh", refreshed, false)
	_, third := idsOf(t, refreshed)
	a.wantEligible("close", a.want(a.close("mgt_alice", "close", id, third), http.StatusOK), false)

	const automatic = "01JV0000000000000000000000"
	exec(t, db, `
INSERT INTO margit_collaboration.automatic_version_requests
	(repository_id, pull_request_id, version_id, previous_version_id, source_seq, org, repo, marker, forge_client_id)
VALUES ($1, $2, $3, $4, 2, 'acme', 'app', 'initial-01JM0000000000000000000000', 'forge')`, repo, pr.ID, automatic, pr.Version.ID)
	addAutomatic := `
INSERT INTO margit_collaboration.pull_request_versions
	(repository_id, pull_request_id, id, source_ref, target_ref, source_oid, target_oid, merge_base_oid, automatic_source_seq)
SELECT repository_id, pull_request_id, '` + automatic + `', source_ref, target_ref, source_oid, target_oid, merge_base_oid, 2
FROM margit_collaboration.pull_request_versions WHERE id = '` + pr.Version.ID + `'`

	for name, query := range map[string]string{
		"add an automatic version":      addAutomatic,
		"read the closer":               `SELECT closer_subject FROM margit_collaboration.pull_requests`,
		"insert a state":                `INSERT INTO margit_collaboration.pull_requests (state) VALUES ('closed')`,
		"insert an account of a closer": `INSERT INTO margit_collaboration.pull_requests (closer_account_id) VALUES ('x')`,
		"insert a subject of a closer":  `INSERT INTO margit_collaboration.pull_requests (closer_subject) VALUES ('x')`,
		"change a version":              `UPDATE margit_collaboration.pull_request_versions SET source_oid = target_oid`,
		"change a title":                `UPDATE margit_collaboration.pull_requests SET title = 'x'`,
		"insert a creation time":        `INSERT INTO margit_collaboration.pull_requests (created_at) VALUES (now())`,
		"read a registration's author":  `SELECT author_subject FROM margit_collaboration.pull_request_registrations`,
		"read a marker":                 `SELECT marker FROM margit_collaboration.pull_request_registrations`,
		"insert a registration":         `INSERT INTO margit_collaboration.pull_request_registrations (version_id) VALUES ('x')`,
		"publish a registration":        `UPDATE margit_collaboration.pull_request_registrations SET state = 'published'`,
		"count a send":                  `UPDATE margit_collaboration.pull_request_registrations SET unresolved_sends = 0`,
		"insert a registration's state": `INSERT INTO margit_collaboration.pull_request_registrations (state) VALUES ('published')`,
		"insert a registration's sends": `INSERT INTO margit_collaboration.pull_request_registrations (unresolved_sends) VALUES (1)`,
		"insert a registration's time":  `INSERT INTO margit_collaboration.pull_request_registrations (created_at) VALUES (now())`,
		"change a registered commit":    `UPDATE margit_collaboration.pull_request_registrations SET source_oid = '` + strings.Repeat("4", 40) + `'`,
		"change a registered author":    `UPDATE margit_collaboration.pull_request_registrations SET author_subject = 'x'`,
		"change a marker":               `UPDATE margit_collaboration.pull_request_registrations SET marker = 'x'`,
		"delete a registration":         `DELETE FROM margit_collaboration.pull_request_registrations`,
		"read a merge operation":        `SELECT operation_id FROM margit_collaboration.merge_operations`,
		"insert a merge operation":      `INSERT INTO margit_collaboration.merge_operations (operation_id) VALUES ('x')`,
		"settle a merge operation":      `UPDATE margit_collaboration.merge_operations SET state = 'committed'`,
		"read a repository name":        `SELECT org FROM margit_collaboration.pull_requests`,
		"insert a repository name":      `INSERT INTO margit_collaboration.pull_requests (org, repo) VALUES ('acme', 'app')`,
		"change a repository name":      `UPDATE margit_collaboration.pull_requests SET org = 'acme', repo = 'app'`,
		"read an automatic request":     `SELECT version_id FROM margit_collaboration.automatic_version_requests`,
		"insert an automatic request":   `INSERT INTO margit_collaboration.automatic_version_requests (version_id) VALUES ('x')`,
		"end an automatic request":      `UPDATE margit_collaboration.automatic_version_requests SET state = 'ended'`,
		"delete an automatic request":   `DELETE FROM margit_collaboration.automatic_version_requests`,
		"read a key's merge":            `SELECT merge_operation_id FROM margit_collaboration.idempotency_keys`,
		"read a key's operation":        `SELECT listing_operation FROM margit_collaboration.idempotency_keys`,
		"read a key's assigner":         `SELECT assignment_subject FROM margit_collaboration.idempotency_keys`,
		"change a key's pull request":   `UPDATE margit_collaboration.idempotency_keys SET pull_request_id = 'x'`,
		"change a key's version":        `UPDATE margit_collaboration.idempotency_keys SET version_id = 'x'`,
		"change a key's registration":   `UPDATE margit_collaboration.idempotency_keys SET registration_version_id = 'x'`,
		"change a registration's pull":  `UPDATE margit_collaboration.idempotency_keys SET registration_pull_request_id = 'x'`,
		"delete a key":                  `DELETE FROM margit_collaboration.idempotency_keys`,
		"change a key's digest":         `UPDATE margit_collaboration.idempotency_keys SET request_digest = 'x'`,
	} {
		_, err := serve.ExecContext(t.Context(), query)
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != "42501" {
			t.Errorf("%s: got %v, want insufficient_privilege", name, err)
		}
	}

	// Only the privilege stopped it.
	exec(t, db, addAutomatic)
}

func (a *api) close(tok, key, pull, version string) *http.Request {
	r := a.request(tok, pullsPath+"/"+pull+"/close", fmt.Sprintf(`{"version_id":%q}`, version))
	r.Header.Set("Idempotency-Key", key)
	return r
}

func TestHandlerClose(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	opened, id, diff := a.open(pullsPath, "open-1")
	_, otherID, otherDiff := a.open(pullsPath, "open-2")
	_, version := commentsOf(diff)
	_, otherVersion := commentsOf(otherDiff)
	branches := maps.Clone(a.branches)

	// The refused requests leave their key free.
	a.writers["mgt_bob"] = true
	elsewhere := a.close("mgt_bob", "key-1", id, version)
	elsewhere.URL.Path = strings.Replace(elsewhere.URL.Path, "/app/", "/other/", 1)
	a.setIntent(elsewhere, "mgt_bob")
	for _, r := range []*http.Request{
		elsewhere,
		a.close("mgt_bob", "key-1", otherID, version),
		a.close("mgt_bob", "key-1", id, otherVersion),
		a.close("mgt_bob", "key-1", id, repo),
		a.close("mgt_bob", "key-1", "not-a-ulid", version),
	} {
		a.want(r, http.StatusNotFound)
	}

	// Any writer can close, not only the opener.
	want := maps.Clone(opened)
	want["state"] = "closed"
	clear(a.calls)
	if got := a.want(a.close("mgt_bob", "key-1", id, version), http.StatusOK); !reflect.DeepEqual(got, want) {
		t.Errorf("close: got %v, want %v", got, want)
	}
	if calls := map[string]int{"caller": 1, "repo": 2, "active": 1}; !maps.Equal(a.calls, calls) {
		t.Errorf("close: storage calls %v, want %v", a.calls, calls)
	}
	if got := a.want(a.close("mgt_bob", "key-1", id, version), http.StatusOK); !reflect.DeepEqual(got, want) {
		t.Errorf("retry: got %v, want %v", got, want)
	}
	if got := mustGet(t, db, id); got.State != "closed" {
		t.Errorf("stored state %s, want closed", got.State)
	}
	wantCloser(t, db, id, pulls.Actor{AccountID: bob, Subject: issuer + "bob"})

	a.want(a.close("mgt_bob", "key-2", id, version), http.StatusConflict)
	a.want(a.close("mgt_bob", "key-1", otherID, otherVersion), http.StatusConflict)
	a.want(a.close("mgt_alice", "open-1", otherID, otherVersion), http.StatusConflict)

	// Neither the key nor an open pull request helps a caller who lost access.
	a.writers["mgt_bob"] = false
	a.want(a.close("mgt_bob", "key-1", id, version), http.StatusForbidden)
	a.want(a.close("mgt_bob", "key-3", otherID, otherVersion), http.StatusForbidden)
	delete(a.callers, "mgt_bob")
	a.want(a.close("mgt_bob", "key-1", id, version), http.StatusUnauthorized)
	if got := mustGet(t, db, otherID); got.State != "open" {
		t.Errorf("other pull request: state %s, want open", got.State)
	}

	if a.calls["compare"] != 0 || !maps.Equal(a.branches, branches) {
		t.Errorf("%d comparisons and branches %v, want none and %v", a.calls["compare"], a.branches, branches)
	}
}

// A refresh takes the same body.
func TestHandlerRefusesClose(t *testing.T) {
	a := newAPI(t, nil)
	key := func(values ...string) http.Header { return http.Header{"Idempotency-Key": values} }
	for name, tt := range map[string]struct {
		body   string
		header http.Header
		status int
	}{
		"no key":            {closeJSON, key(), http.StatusBadRequest},
		"two keys":          {closeJSON, key("a", "b"), http.StatusBadRequest},
		"key with space":    {closeJSON, key("a b"), http.StatusUnprocessableEntity},
		"text":              {closeJSON, http.Header{"Content-Type": {"text/plain"}}, http.StatusUnsupportedMediaType},
		"null":              {"null", nil, http.StatusBadRequest},
		"account":           {strings.Replace(closeJSON, "{", `{"account_id":"x",`, 1), nil, http.StatusBadRequest},
		"large body":        {closeJSON + strings.Repeat(" ", 16<<10), nil, http.StatusRequestEntityTooLarge},
		"no version":        {"{}", nil, http.StatusUnprocessableEntity},
		"malformed version": {strings.Replace(closeJSON, repo, "x", 1), nil, http.StatusUnprocessableEntity},
		"number as version": {`{"version_id":123}`, nil, http.StatusBadRequest},
		"null as version":   {`{"version_id":null}`, nil, http.StatusUnprocessableEntity},
	} {
		t.Run(name, func(t *testing.T) {
			for _, path := range []string{closePath, refreshPath} {
				r := a.request("mgt_alice", path, tt.body)
				maps.Copy(r.Header, tt.header)
				a.want(r, tt.status)
			}
		})
	}
	if len(a.calls) != 0 {
		t.Errorf("storage was called: %v", a.calls)
	}
}
