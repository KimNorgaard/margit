package reviewers_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/forge/reviewers"
)

const (
	repo      = "01JR0000000000000000000000"
	otherRepo = "01JR0000000000000000000001"
	alice     = "01JF0000000000000000000000"
	bob       = "01JF0000000000000000000001"
	issuer    = "oidc-0123456789abcdef0123456789abcdef:"
	consent   = 30 * 24 * time.Hour
)

// csrfKey and newKey are the forge's CSRF keys before and after a rotation.
var (
	csrfKey = [32]byte{1}
	newKey  = [32]byte{2}
)

// newDatabase creates a database with the collaboration schema and a profile
// for bob on the server that MARGIT_TEST_POSTGRES_DSN names, and drops it after
// the test. It returns the database and the configuration to open it again.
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

	// The writes must depend on neither default. In this time zone, the clocks
	// change in 10 days, so 30 calendar days aren't 720 hours.
	own.RuntimeParams["default_transaction_isolation"] = "repeatable read"
	own.RuntimeParams["timezone"] = clockChange(time.Now())
	db := connect(t, own)
	if err := collabdb.Bootstrap(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	exec(t, db, `INSERT INTO margit_collaboration.profiles (account_id, handle) VALUES ($1, 'bob')`, bob)
	return db, own
}

// clockChange returns a POSIX time zone whose clocks go forward 10 days after
// now, and back about half a year later.
func clockChange(now time.Time) string {
	day := func(days int) int { return min(now.AddDate(0, 0, days).YearDay(), 365) }
	return fmt.Sprintf("AAA0BBB,J%d,J%d", day(10), day(190))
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

// request returns a request of bob. The subject would change if it were sent as
// text.
func request(key string) reviewers.Request {
	return consented(csrfKey, reviewers.Request{RepositoryID: repo, AccountID: bob, Subject: issuer + "bob\x00\\000", IdempotencyKey: key})
}

// consented returns r with the consent value for its account and repository.
func consented(key [32]byte, r reviewers.Request) reviewers.Request {
	r.Consent = reviewers.ConsentValue(key, r.AccountID, r.RepositoryID)
	return r
}

func mustAdd(t *testing.T, db *sql.DB, r reviewers.Request) time.Time {
	t.Helper()
	expires, err := reviewers.AddListing(t.Context(), db, csrfKey, r)
	if err != nil {
		t.Fatalf("AddListing: %v", err)
	}
	return expires
}

func mustWithdraw(t *testing.T, db *sql.DB, r reviewers.Request) {
	t.Helper()
	if err := reviewers.WithdrawListing(t.Context(), db, csrfKey, r); err != nil {
		t.Fatalf("WithdrawListing: %v", err)
	}
}

func count(t *testing.T, db *sql.DB, table string) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM margit_collaboration.`+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func wantCounts(t *testing.T, db *sql.DB, what string, listings, keys int) {
	t.Helper()
	if l, k := count(t, db, "reviewer_listings"), count(t, db, "idempotency_keys"); l != listings || k != keys {
		t.Errorf("%s: %d listings and %d keys, want %d and %d", what, l, k, listings, keys)
	}
}

// wantListing checks bob's listing in the repository.
func wantListing(t *testing.T, db *sql.DB, repositoryID, subject string, expires time.Time) {
	t.Helper()
	var (
		gotSubject []byte
		gotExpires time.Time
	)
	err := db.QueryRowContext(t.Context(), `
SELECT acting_subject, expires_at FROM margit_collaboration.reviewer_listings
WHERE repository_id = $1 AND account_id = $2`, repositoryID, bob).Scan(&gotSubject, &gotExpires)
	if err != nil {
		t.Fatalf("read listing: %v", err)
	}
	if string(gotSubject) != subject || !gotExpires.Equal(expires) {
		t.Errorf("listing of %q until %s, want %q until %s", gotSubject, gotExpires, subject, expires)
	}
}

// wantKeySubject checks who acted in the operation that claimed bob's key.
func wantKeySubject(t *testing.T, db *sql.DB, r reviewers.Request, subject string) {
	t.Helper()
	var got []byte
	err := db.QueryRowContext(t.Context(), `
SELECT listing_subject FROM margit_collaboration.idempotency_keys
WHERE repository_id = $1 AND account_id = $2 AND idempotency_key = $3`, r.RepositoryID, bob, r.IdempotencyKey).Scan(&got)
	if err != nil {
		t.Fatalf("read key %s: %v", r.IdempotencyKey, err)
	}
	if string(got) != subject {
		t.Errorf("key %s records %q, want %q", r.IdempotencyKey, got, subject)
	}
}

// age moves everything recorded so far 40 days into the past.
func age(t *testing.T, db *sql.DB) {
	t.Helper()
	exec(t, db, `UPDATE margit_collaboration.reviewer_listings SET expires_at = expires_at - interval '960 hours'`)
	exec(t, db, `UPDATE margit_collaboration.idempotency_keys SET listing_expires_at = listing_expires_at - interval '960 hours'`)
}

func TestAddRenewWithdraw(t *testing.T) {
	db, _ := newDatabase(t)
	var before, after time.Time
	now := func(to *time.Time) {
		if err := db.QueryRowContext(t.Context(), `SELECT clock_timestamp()`).Scan(to); err != nil {
			t.Fatal(err)
		}
	}
	now(&before)
	r := request("list-1")
	first := mustAdd(t, db, r)
	now(&after)
	if first.Before(before.Add(consent)) || first.After(after.Add(consent)) {
		t.Errorf("listed until %s, want 720 hours after %s to %s", first, before, after)
	}
	wantListing(t, db, repo, r.Subject, first)

	elsewhere := r
	elsewhere.RepositoryID = otherRepo
	elsewhere = consented(csrfKey, elsewhere)
	other := mustAdd(t, db, elsewhere)

	// The listing expired, and another login of the account renews it.
	age(t, db)
	other = other.Add(-960 * time.Hour)
	renew := request("list-2")
	renew.Subject = issuer + "bob-cli"
	second := mustAdd(t, db, renew)
	if second.Before(first) {
		t.Errorf("renewed until %s, before %s", second, first)
	}
	wantListing(t, db, repo, renew.Subject, second)
	wantListing(t, db, otherRepo, r.Subject, other)
	wantCounts(t, db, "renewed", 2, 3)

	mustWithdraw(t, db, request("withdraw-1"))
	wantListing(t, db, otherRepo, r.Subject, other)
	wantCounts(t, db, "withdrawn", 1, 4)
	mustWithdraw(t, db, request("withdraw-2"))
	wantCounts(t, db, "withdrawn again", 1, 5)

	// An expired listing can be withdrawn too.
	elsewhere.IdempotencyKey = "withdraw-1"
	mustWithdraw(t, db, elsewhere)
	wantCounts(t, db, "withdrawn elsewhere", 0, 6)
}

// A late retry must neither undo a withdrawal nor remove a newer consent.
func TestReplay(t *testing.T) {
	db, _ := newDatabase(t)
	add, withdraw := request("list-1"), request("withdraw-1")
	retry := add
	retry.Subject = issuer + "bob-cli"

	first := mustAdd(t, db, add)
	if got := mustAdd(t, db, retry); !got.Equal(first) {
		t.Errorf("retry listed until %s, want %s", got, first)
	}
	wantListing(t, db, repo, add.Subject, first)

	mustWithdraw(t, db, withdraw)
	if got := mustAdd(t, db, retry); !got.Equal(first) {
		t.Errorf("retry after the withdrawal: until %s, want %s", got, first)
	}
	wantCounts(t, db, "retry after the withdrawal", 0, 2)

	second := mustAdd(t, db, request("list-2"))
	mustWithdraw(t, db, withdraw)
	mustAdd(t, db, add)
	wantListing(t, db, repo, add.Subject, second)
	wantCounts(t, db, "retries after listing again", 1, 3)
}

// Each operation records the login that made it, and a retry through another
// login doesn't replace it. The listing itself is gone after a withdrawal.
func TestActingSubject(t *testing.T) {
	db, _ := newDatabase(t)
	add, renew, withdraw := request("list-1"), request("list-2"), request("withdraw-1")
	renew.Subject, withdraw.Subject = issuer+"bob-cli", issuer+"bob-web\x00\\000"
	mustAdd(t, db, add)
	mustAdd(t, db, renew)
	mustWithdraw(t, db, withdraw)

	for _, r := range []reviewers.Request{add, renew, withdraw} {
		wantKeySubject(t, db, r, r.Subject)
		retry := r
		retry.Subject = issuer + "bob-retry"
		if r == withdraw {
			mustWithdraw(t, db, retry)
		} else {
			mustAdd(t, db, retry)
		}
		wantKeySubject(t, db, r, r.Subject)
	}
	wantCounts(t, db, "retried", 0, 3)
}

// An operator deletes every listing after a restore, and the keys stay.
func TestReplayAfterRestore(t *testing.T) {
	db, _ := newDatabase(t)
	r := request("list-1")
	first := mustAdd(t, db, r)
	exec(t, db, `DELETE FROM margit_collaboration.reviewer_listings`)

	if got := mustAdd(t, db, r); !got.Equal(first) {
		t.Errorf("retry listed until %s, want %s", got, first)
	}
	wantCounts(t, db, "retry", 0, 1)
	r.IdempotencyKey = "list-2"
	wantListing(t, db, repo, r.Subject, mustAdd(t, db, r))
}

// The value is compared with those of other pods and releases, so its encoding
// must not change. The wanted one was made with Python's hmac module.
func TestConsentValue(t *testing.T) {
	const want = "_l-Rv7zMDF0pP-mkg9v0WpcbAKMhAP4EUopY_HKVRY-tbV8xWbWklxGU-5mGe3Ls"
	if got := reviewers.ConsentValue(csrfKey, bob, repo); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

// A request with a bad consent value is refused before the database is used, so
// these calls would panic on the nil database if they got that far.
func TestConsentRefused(t *testing.T) {
	r := request("key-1")
	value := reviewers.ConsentValue
	for name, tt := range map[string]struct {
		consent string
		want    error
	}{
		"missing":            {"", reviewers.ErrInvalid},
		"too short":          {r.Consent[1:], reviewers.ErrInvalid},
		"too long":           {r.Consent + "AAAA", reviewers.ErrInvalid},
		"padded":             {r.Consent[:62] + "==", reviewers.ErrInvalid},
		"not base64url":      {"+" + r.Consent[1:], reviewers.ErrInvalid},
		"line breaks":        {r.Consent[:60] + "\r\n\r\n", reviewers.ErrInvalid},
		"added line break":   {r.Consent + "\n", reviewers.ErrInvalid},
		"other key":          {value(newKey, bob, repo), reviewers.ErrStaleConsent},
		"other account":      {value(csrfKey, alice, repo), reviewers.ErrStaleConsent},
		"other repository":   {value(csrfKey, bob, otherRepo), reviewers.ErrStaleConsent},
		"swapped IDs":        {value(csrfKey, repo, bob), reviewers.ErrStaleConsent},
		"arbitrary 48 bytes": {strings.Repeat("A", 64), reviewers.ErrStaleConsent},
	} {
		t.Run(name, func(t *testing.T) {
			r.Consent = tt.consent
			if _, err := reviewers.AddListing(t.Context(), nil, csrfKey, r); !errors.Is(err, tt.want) {
				t.Errorf("AddListing: got %v, want %v", err, tt.want)
			}
			if err := reviewers.WithdrawListing(t.Context(), nil, csrfKey, r); !errors.Is(err, tt.want) {
				t.Errorf("WithdrawListing: got %v, want %v", err, tt.want)
			}
		})
	}
}

// Replacing the CSRF key refuses every earlier request, whether or not its
// idempotency key is recorded. A recorded key can't be used with a new value.
func TestConsentRotation(t *testing.T) {
	db, _ := newDatabase(t)
	add, withdraw := request("list-1"), request("withdraw-1")
	mustAdd(t, db, add)
	mustWithdraw(t, db, withdraw)
	second := mustAdd(t, db, request("list-2"))

	for _, key := range []string{"list-1", "withdraw-1", "unrecorded"} {
		old := request(key)
		if got, err := reviewers.AddListing(t.Context(), db, newKey, old); !errors.Is(err, reviewers.ErrStaleConsent) {
			t.Errorf("AddListing, %s, old value: got %s, %v, want ErrStaleConsent", key, got, err)
		}
		if err := reviewers.WithdrawListing(t.Context(), db, newKey, old); !errors.Is(err, reviewers.ErrStaleConsent) {
			t.Errorf("WithdrawListing, %s, old value: got %v, want ErrStaleConsent", key, err)
		}
	}
	if got, err := reviewers.AddListing(t.Context(), db, newKey, consented(newKey, add)); !errors.Is(err, reviewers.ErrConflict) {
		t.Errorf("AddListing, recorded key, new value: got %s, %v, want ErrConflict", got, err)
	}
	if err := reviewers.WithdrawListing(t.Context(), db, newKey, consented(newKey, withdraw)); !errors.Is(err, reviewers.ErrConflict) {
		t.Errorf("WithdrawListing, recorded key, new value: got %v, want ErrConflict", err)
	}
	wantListing(t, db, repo, add.Subject, second)
	wantCounts(t, db, "refused", 1, 3)

	if err := reviewers.WithdrawListing(t.Context(), db, newKey, consented(newKey, request("withdraw-2"))); err != nil {
		t.Errorf("WithdrawListing, new value and key: %v", err)
	}
	wantCounts(t, db, "confirmed again", 0, 4)
}

func TestNoProfile(t *testing.T) {
	db, _ := newDatabase(t)
	r := request("key-1")
	r.AccountID = alice
	r = consented(csrfKey, r)
	if got, err := reviewers.AddListing(t.Context(), db, csrfKey, r); !errors.Is(err, reviewers.ErrNoProfile) {
		t.Errorf("got %s, %v, want ErrNoProfile", got, err)
	}
	wantCounts(t, db, "refused", 0, 0)

	// The refused request left the key free. There is nothing to withdraw.
	mustWithdraw(t, db, r)
	if got, err := reviewers.AddListing(t.Context(), db, csrfKey, r); !errors.Is(err, reviewers.ErrConflict) {
		t.Errorf("key of a withdrawal: got %s, %v, want ErrConflict", got, err)
	}
}

func openRequest(account, key string) pulls.OpenRequest {
	return pulls.OpenRequest{
		RepositoryID: repo, Opener: pulls.Actor{AccountID: account, Subject: issuer + "x"}, IdempotencyKey: key,
		Title: "Add search", SourceRef: "refs/heads/topic", TargetRef: "refs/heads/main",
		SourceOID: strings.Repeat("1", 40), TargetOID: strings.Repeat("2", 40), MergeBaseOID: strings.Repeat("3", 40),
	}
}

// A key is unique per account and repository, whichever package used it.
func TestKeySharedByOperations(t *testing.T) {
	db, _ := newDatabase(t)
	pr, err := pulls.Open(t.Context(), db, openRequest(bob, "open"))
	if err != nil {
		t.Fatal(err)
	}
	first := mustAdd(t, db, request("list"))
	mustWithdraw(t, db, request("withdraw"))

	for _, key := range []string{"open", "withdraw"} {
		if got, err := reviewers.AddListing(t.Context(), db, csrfKey, request(key)); !errors.Is(err, reviewers.ErrConflict) {
			t.Errorf("AddListing with the key %s: got %s, %v, want ErrConflict", key, got, err)
		}
	}
	wantCounts(t, db, "refused listings", 0, 3)
	second := mustAdd(t, db, request("list-2"))
	for _, key := range []string{"open", "list"} {
		if err := reviewers.WithdrawListing(t.Context(), db, csrfKey, request(key)); !errors.Is(err, reviewers.ErrConflict) {
			t.Errorf("WithdrawListing with the key %s: got %v, want ErrConflict", key, err)
		}
	}
	wantListing(t, db, repo, request("").Subject, second)

	version := pulls.VersionRef{RepositoryID: repo, PullRequestID: pr.ID, VersionID: pr.Version.ID}
	for _, key := range []string{"list", "withdraw"} {
		open := openRequest(bob, key)
		_, openErr := pulls.Open(t.Context(), db, open)
		_, replayErr := pulls.Replay(t.Context(), db, open)
		_, commentErr := pulls.AddComment(t.Context(), db, pulls.CommentRequest{Version: version, Author: open.Opener, IdempotencyKey: key, Body: "Why?"})
		_, closeErr := pulls.Close(t.Context(), db, pulls.CloseRequest{Version: version, Closer: open.Opener, IdempotencyKey: key})
		for op, err := range map[string]error{"Open": openErr, "Replay": replayErr, "AddComment": commentErr, "Close": closeErr} {
			if !errors.Is(err, pulls.ErrConflict) {
				t.Errorf("%s with the key %s: got %v, want ErrConflict", op, key, err)
			}
		}
	}

	// Another account can use the same key, and the first uses can be retried.
	if _, err := pulls.Open(t.Context(), db, openRequest(alice, "list")); err != nil {
		t.Errorf("Open by another account: %v", err)
	}
	if got := mustAdd(t, db, request("list")); !got.Equal(first) {
		t.Errorf("retry listed until %s, want %s", got, first)
	}
	if got, err := pulls.Open(t.Context(), db, openRequest(bob, "open")); err != nil || got != pr {
		t.Errorf("Open: got %+v, %v, want %+v", got, err, pr)
	}
}

func TestInvalid(t *testing.T) {
	db, _ := newDatabase(t)
	for name, key := range map[string]string{"empty": "", "too long": strings.Repeat("k", 256), "space": "a b", "newline": "a\n", "not ASCII": "\u00e9"} {
		if _, err := reviewers.AddListing(t.Context(), db, csrfKey, request(key)); !errors.Is(err, reviewers.ErrInvalid) {
			t.Errorf("AddListing, %s: got %v, want ErrInvalid", name, err)
		}
		if err := reviewers.WithdrawListing(t.Context(), db, csrfKey, request(key)); !errors.Is(err, reviewers.ErrInvalid) {
			t.Errorf("WithdrawListing, %s: got %v, want ErrInvalid", name, err)
		}
	}

	badRepo, badAccount, badSubject := request("key-1"), request("key-1"), request("key-1")
	badRepo.RepositoryID, badAccount.AccountID, badSubject.Subject = "acme/app", "bob", "serviceaccount:ci"
	badRepo, badAccount = consented(csrfKey, badRepo), consented(csrfKey, badAccount)
	_, addRepo := reviewers.AddListing(t.Context(), db, csrfKey, badRepo)
	_, addSubject := reviewers.AddListing(t.Context(), db, csrfKey, badSubject)
	for name, err := range map[string]error{
		"AddListing":      addRepo,
		"WithdrawListing": reviewers.WithdrawListing(t.Context(), db, csrfKey, badRepo),
	} {
		if !errors.Is(err, collabdb.ErrUnavailable) {
			t.Errorf("%s, repository: got %v, want ErrUnavailable", name, err)
		}
	}
	// Admission rejects the ID before SQL sees it. Exercise the constraint directly.
	_, insert := db.ExecContext(t.Context(), `INSERT INTO margit_collaboration.reviewer_listings
		(repository_id,account_id,acting_subject,expires_at) VALUES ($1,$2,$3,now())`, badRepo.RepositoryID, badRepo.AccountID, []byte(badRepo.Subject))
	for name, err := range map[string]error{
		"insert, repository":       insert,
		"AddListing, subject":      addSubject,
		"WithdrawListing, account": reviewers.WithdrawListing(t.Context(), db, csrfKey, badAccount),
		"WithdrawListing, subject": reviewers.WithdrawListing(t.Context(), db, csrfKey, badSubject),
	} {
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != "23514" {
			t.Errorf("%s: got %v, want check_violation", name, err)
		}
	}
	wantCounts(t, db, "refused", 0, 0)
}

func TestRefusesOtherSchema(t *testing.T) {
	db, _ := newDatabase(t)
	exec(t, db, `UPDATE margit_collaboration.schema_migrations SET checksum = 'x'`)
	if _, err := reviewers.AddListing(t.Context(), db, csrfKey, request("key-1")); !errors.Is(err, collabdb.ErrIncompatible) {
		t.Errorf("AddListing: got %v, want ErrIncompatible", err)
	}
	if err := reviewers.WithdrawListing(t.Context(), db, csrfKey, request("key-1")); !errors.Is(err, collabdb.ErrIncompatible) {
		t.Errorf("WithdrawListing: got %v, want ErrIncompatible", err)
	}
}

// Attempts to list and to withdraw race under one key. One operation wins, and
// its attempts all get the same result.
func TestConcurrentKeyUse(t *testing.T) {
	db, _ := newDatabase(t)
	mustAdd(t, db, request("before"))
	type result struct {
		op      string
		expires int64
	}
	type attempt struct {
		result
		err error
	}
	const n = 8
	start, results := make(chan struct{}), make(chan attempt, n)
	for i := range n {
		go func() {
			<-start
			if i%2 == 0 {
				expires, err := reviewers.AddListing(t.Context(), db, csrfKey, request("shared"))
				results <- attempt{result{"list", expires.UnixMicro()}, err}
				return
			}
			results <- attempt{result{op: "withdraw"}, reviewers.WithdrawListing(t.Context(), db, csrfKey, request("shared"))}
		}()
	}
	close(start)

	won := map[result]int{}
	for range n {
		a := <-results
		switch {
		case a.err == nil:
			won[a.result]++
		case !errors.Is(a.err, reviewers.ErrConflict):
			t.Errorf("%s: got %v, want success or ErrConflict", a.op, a.err)
		}
	}
	if len(won) != 1 {
		t.Fatalf("got the results %v, want one", won)
	}
	for res, attempts := range won {
		if attempts != n/2 {
			t.Errorf("%d attempts to %s succeeded, want %d", attempts, res.op, n/2)
		}
		listings := 0
		if res.op == "list" {
			listings = 1
		}
		wantCounts(t, db, res.op+" won", listings, 2)
	}
}

// Requests with different keys all succeed in some order. Whatever the order, a
// withdrawal that starts after they were acknowledged removes the listing.
func TestConcurrentAddAndWithdraw(t *testing.T) {
	db, _ := newDatabase(t)
	const n = 8
	start, results := make(chan struct{}), make(chan error, n)
	for i := range n {
		go func() {
			<-start
			r := request("key-" + string(rune('a'+i)))
			if i%2 == 0 {
				_, err := reviewers.AddListing(t.Context(), db, csrfKey, r)
				results <- err
				return
			}
			results <- reviewers.WithdrawListing(t.Context(), db, csrfKey, r)
		}()
	}
	close(start)
	for range n {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if keys := count(t, db, "idempotency_keys"); keys != n {
		t.Errorf("%d keys, want %d", keys, n)
	}
	mustWithdraw(t, db, request("last"))
	wantCounts(t, db, "withdrawn", 0, n+1)
}

// lostCommit drops the connection when the reply to a commit arrives, so the
// commit is durable and the client can't know. It reads the wire protocol, so
// it works only without TLS.
type lostCommit struct {
	net.Conn
	sent atomic.Bool
	lost *atomic.Int32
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
		c.lost.Add(1)
		_ = c.Close()
		return 0, io.ErrUnexpectedEOF
	}
	return n, err
}

func TestLostReply(t *testing.T) {
	db, cfg := newDatabase(t)
	if cfg.TLSConfig != nil {
		t.Skip("the fault needs a DSN with sslmode=disable")
	}
	var lost atomic.Int32
	faulty := cfg.Copy()
	dial := faulty.DialFunc
	faulty.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &lostCommit{Conn: conn, lost: &lost}, nil
	}
	broken := connect(t, faulty)

	add, withdraw := request("list-1"), request("withdraw-1")
	if got, err := reviewers.AddListing(t.Context(), broken, csrfKey, add); err == nil {
		t.Errorf("AddListing: got %s without a reply to the commit", got)
	}
	wantCounts(t, db, "listed", 1, 1)
	wantListing(t, db, repo, add.Subject, mustAdd(t, db, add))
	wantCounts(t, db, "retried", 1, 1)

	if err := reviewers.WithdrawListing(t.Context(), broken, csrfKey, withdraw); err == nil {
		t.Error("WithdrawListing succeeded without a reply to the commit")
	}
	wantCounts(t, db, "withdrawn", 0, 2)
	mustWithdraw(t, db, withdraw)
	wantCounts(t, db, "withdrawal retried", 0, 2)
	if n := lost.Load(); n != 2 {
		t.Errorf("%d replies to commits were dropped, want 2", n)
	}
}
