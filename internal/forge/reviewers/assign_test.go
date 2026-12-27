package reviewers_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/forge/reviewers"
)

const (
	carol       = "01JF0000000000000000000002"
	missingPull = "01JP0000000000000000000009"
)

// malformedHandles can't belong to a profile.
var malformedHandles = []string{"", "Bob", "bob\x00", strings.Repeat("b", 65)}

// newAssignable opens a pull request of alice and lists bob.
func newAssignable(t *testing.T, db *sql.DB) pulls.PullRequest {
	t.Helper()
	pr, err := pulls.Open(t.Context(), db, openRequest(alice, "open"))
	if err != nil {
		t.Fatal(err)
	}
	mustAdd(t, db, request("list"))
	return pr
}

// assignBob is a request of alice to assign bob.
func assignBob(pullID, key string) reviewers.AssignRequest {
	return reviewers.AssignRequest{
		RepositoryID: repo, PullRequestID: pullID,
		AssignerAccountID: alice, AssignerSubject: issuer + "alice\x00\\000",
		Handle: "bob", IdempotencyKey: key, ReviewerAccountID: bob,
	}
}

// notOpen has the refusal of a change for each state but open.
var notOpen = map[string]error{"closed": reviewers.ErrClosed, "merging": pulls.ErrMerging, "merged": pulls.ErrMerged}

func setState(t *testing.T, db *sql.DB, state string) {
	t.Helper()
	exec(t, db, `UPDATE margit_collaboration.pull_requests SET state = $1`, state)
}

func mustAssign(t *testing.T, db *sql.DB, r reviewers.AssignRequest, created bool) {
	t.Helper()
	want := reviewers.Assignment{ReviewerAccountID: r.ReviewerAccountID, Created: created}
	if got, err := reviewers.Assign(t.Context(), db, r); err != nil || got != want {
		t.Fatalf("Assign with the key %s: got %+v, %v, want %+v", r.IdempotencyKey, got, err, want)
	}
}

// wantRecorded checks that both functions return the recorded result.
func wantRecorded(t *testing.T, db *sql.DB, what string, r reviewers.AssignRequest, created bool) {
	t.Helper()
	want := reviewers.Assignment{ReviewerAccountID: bob, Created: created}
	if got, done, err := reviewers.StartAssignment(t.Context(), db, r); err != nil || !done || got != want {
		t.Errorf("%s: StartAssignment: got %+v, %t, %v, want %+v, true", what, got, done, err, want)
	}
	if got, err := reviewers.Assign(t.Context(), db, r); err != nil || got != want {
		t.Errorf("%s: Assign: got %+v, %v, want %+v", what, got, err, want)
	}
}

// wantRefused checks that both functions refuse the request in the same way.
func wantRefused(t *testing.T, db *sql.DB, what string, r reviewers.AssignRequest, want error) {
	t.Helper()
	if got, done, err := reviewers.StartAssignment(t.Context(), db, r); !errors.Is(err, want) || done || got != (reviewers.Assignment{}) {
		t.Errorf("%s: StartAssignment: got %+v, %t, %v, want %v", what, got, done, err, want)
	}
	if got, err := reviewers.Assign(t.Context(), db, r); !errors.Is(err, want) || got != (reviewers.Assignment{}) {
		t.Errorf("%s: Assign: got %+v, %v, want %v", what, got, err, want)
	}
}

// wantAssignments checks every assignment, as the reviewer, the assigner and the
// assigner's subject.
func wantAssignments(t *testing.T, db *sql.DB, what string, want ...string) {
	t.Helper()
	wantRows(t, db, what+": assignments", `
SELECT account_id, assigner_account_id, assigner_subject FROM margit_collaboration.reviewer_assignments ORDER BY 1`, want)
}

// wantAssignmentKeys checks every key of an assignment, as the key, the
// operation, the assigner and the assigner's subject.
func wantAssignmentKeys(t *testing.T, db *sql.DB, what string, want ...string) {
	t.Helper()
	wantRows(t, db, what+": keys", `
SELECT idempotency_key || ' ' || assignment_operation || ' ' || assignment_account_id, account_id, assignment_subject
FROM margit_collaboration.idempotency_keys WHERE assignment_operation IS NOT NULL ORDER BY 1`, want)
}

func wantRows(t *testing.T, db *sql.DB, what, query string, want []string) {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), query)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var (
			a, b    string
			subject []byte
		)
		if err := rows.Scan(&a, &b, &subject); err != nil {
			t.Fatal(err)
		}
		got = append(got, row(a, b, string(subject)))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("%s: got %q, want %q", what, got, want)
	}
}

func row(a, b, subject string) string { return fmt.Sprintf("%s %s %q", a, b, subject) }

func TestAssignAndKeep(t *testing.T) {
	db, _ := newDatabase(t)
	pr := newAssignable(t, db)
	first := assignBob(pr.ID, "assign-1")

	start := first
	start.ReviewerAccountID = ""
	want := reviewers.Assignment{ReviewerAccountID: bob}
	if got, done, err := reviewers.StartAssignment(t.Context(), db, start); err != nil || done || got != want {
		t.Fatalf("StartAssignment: got %+v, %t, %v, want %+v, false", got, done, err, want)
	}
	wantAssignments(t, db, "started")
	mustAssign(t, db, first, true)

	// Someone else assigns the same person, who here is the assigner too.
	second := assignBob(pr.ID, "assign-1")
	second.AssignerAccountID, second.AssignerSubject = bob, issuer+"bob"
	mustAssign(t, db, second, false)

	wantAssignments(t, db, "kept", row(bob, alice, first.AssignerSubject))
	wantAssignmentKeys(t, db, "kept",
		row("assign-1 assign "+bob, alice, first.AssignerSubject),
		row("assign-1 keep "+bob, bob, second.AssignerSubject))
	wantRecorded(t, db, "retry of the first", first, true)
	wantRecorded(t, db, "retry of the second", second, false)
}

// A retry returns the first result whatever happened since, and changes nothing.
func TestAssignReplay(t *testing.T) {
	db, _ := newDatabase(t)
	pr := newAssignable(t, db)
	r := assignBob(pr.ID, "assign")
	mustAssign(t, db, r, true)
	assigned, key := row(bob, alice, r.AssignerSubject), row("assign assign "+bob, alice, r.AssignerSubject)

	retry := r
	retry.AssignerSubject = issuer + "alice-cli"
	wantRecorded(t, db, "other login", retry, true)

	mustWithdraw(t, db, request("withdraw"))
	wantRecorded(t, db, "withdrawn", retry, true)
	wantAssignments(t, db, "withdrawn", assigned)
	wantRefused(t, db, "new key after the withdrawal", assignBob(pr.ID, "assign-2"), reviewers.ErrNotAssignable)

	// The assignment belongs to the account, not to the handle.
	exec(t, db, `UPDATE margit_collaboration.profiles SET handle = 'robert' WHERE account_id = $1`, bob)
	wantRecorded(t, db, "renamed", retry, true)

	version := pulls.VersionRef{RepositoryID: repo, PullRequestID: pr.ID, VersionID: pr.Version.ID}
	if _, err := pulls.Close(t.Context(), db, pulls.CloseRequest{Version: version, Closer: pr.Opener, IdempotencyKey: "close"}); err != nil {
		t.Fatal(err)
	}
	wantRecorded(t, db, "closed", retry, true)
	wantAssignments(t, db, "closed", assigned)

	exec(t, db, `DELETE FROM margit_collaboration.reviewer_assignments`)
	wantRecorded(t, db, "removed", retry, true)
	wantAssignments(t, db, "removed")
	wantAssignmentKeys(t, db, "removed", key)
}

func TestAssignRefused(t *testing.T) {
	db, _ := newDatabase(t)
	pr := newAssignable(t, db)
	exec(t, db, `INSERT INTO margit_collaboration.profiles (account_id, handle) VALUES ($1, 'alice'), ($2, 'bobby')`, alice, carol)

	// Alice opened the pull request with another login than the one that lists her.
	self := consented(csrfKey, reviewers.Request{RepositoryID: repo, AccountID: alice, Subject: issuer + "alice-cli", IdempotencyKey: "list-self"})
	mustAdd(t, db, self)
	elsewhere := consented(csrfKey, reviewers.Request{RepositoryID: otherRepo, AccountID: carol, Subject: issuer + "carol", IdempotencyKey: "list"})
	mustAdd(t, db, elsewhere)

	for name, tt := range map[string]struct {
		change func(*reviewers.AssignRequest)
		want   error
	}{
		"opener": {func(r *reviewers.AssignRequest) { r.Handle, r.ReviewerAccountID = "alice", alice }, reviewers.ErrNotAssignable},
		"opener assigned by another": {func(r *reviewers.AssignRequest) {
			r.Handle, r.ReviewerAccountID, r.AssignerAccountID = "alice", alice, bob
		}, reviewers.ErrNotAssignable},
		"listed elsewhere":   {func(r *reviewers.AssignRequest) { r.Handle, r.ReviewerAccountID = "bobby", carol }, reviewers.ErrNotAssignable},
		"unknown handle":     {func(r *reviewers.AssignRequest) { r.Handle = "nobody" }, reviewers.ErrNotAssignable},
		"prefix":             {func(r *reviewers.AssignRequest) { r.Handle = "bo" }, reviewers.ErrNotAssignable},
		"other case":         {func(r *reviewers.AssignRequest) { r.Handle = "Bob" }, reviewers.ErrNotAssignable},
		"empty handle":       {func(r *reviewers.AssignRequest) { r.Handle = "" }, reviewers.ErrNotAssignable},
		"NUL in handle":      {func(r *reviewers.AssignRequest) { r.Handle = "bob\x00" }, reviewers.ErrNotAssignable},
		"unknown pull":       {func(r *reviewers.AssignRequest) { r.PullRequestID = missingPull }, reviewers.ErrNotFound},
		"malformed pull":     {func(r *reviewers.AssignRequest) { r.PullRequestID = "1\x00" }, reviewers.ErrNotFound},
		"pull of other repo": {func(r *reviewers.AssignRequest) { r.RepositoryID = otherRepo }, reviewers.ErrNotFound},
		"no key":             {func(r *reviewers.AssignRequest) { r.IdempotencyKey = "" }, reviewers.ErrInvalid},
	} {
		r := assignBob(pr.ID, "assign")
		tt.change(&r)
		wantRefused(t, db, name, r, tt.want)
	}

	// The caller checked an account that the handle doesn't belong to.
	mixed := assignBob(pr.ID, "assign")
	for _, id := range []string{"", alice, carol, missingPull} {
		mixed.ReviewerAccountID = id
		if got, err := reviewers.Assign(t.Context(), db, mixed); !errors.Is(err, reviewers.ErrNotAssignable) {
			t.Errorf("bob's handle with the account %q: got %+v, %v, want ErrNotAssignable", id, got, err)
		}
	}

	exec(t, db, `UPDATE margit_collaboration.reviewer_listings SET expires_at = clock_timestamp() WHERE account_id = $1`, bob)
	wantRefused(t, db, "expired", assignBob(pr.ID, "assign"), reviewers.ErrNotAssignable)
	mustAdd(t, db, request("renew"))

	for state, want := range notOpen {
		setState(t, db, state)
		wantRefused(t, db, state, assignBob(pr.ID, "assign"), want)
		unlisted := assignBob(pr.ID, "assign")
		unlisted.Handle = "nobody"
		wantRefused(t, db, state+", unknown handle", unlisted, want)
		malformed := assignBob(pr.ID, "assign")
		malformed.Handle = "Bob"
		wantRefused(t, db, state+", malformed handle", malformed, reviewers.ErrNotAssignable)
	}
	setState(t, db, "open")

	wantAssignments(t, db, "refused")
	wantAssignmentKeys(t, db, "refused")
	mustAssign(t, db, assignBob(pr.ID, "assign"), true) // The refusals left the key free.
}

func TestAssignKeyConflicts(t *testing.T) {
	db, _ := newDatabase(t)
	pr := newAssignable(t, db)
	exec(t, db, `INSERT INTO margit_collaboration.profiles (account_id, handle) VALUES ($1, 'carol')`, carol)
	mustAdd(t, db, consented(csrfKey, reviewers.Request{RepositoryID: repo, AccountID: carol, Subject: issuer + "carol", IdempotencyKey: "list"}))
	other, err := pulls.Open(t.Context(), db, openRequest(alice, "open-2"))
	if err != nil {
		t.Fatal(err)
	}
	r := assignBob(pr.ID, "assign")
	mustAssign(t, db, r, true)

	otherPull, otherHandle, unknownPull, unlisted := r, r, r, r
	otherPull.PullRequestID = other.ID
	otherHandle.Handle, otherHandle.ReviewerAccountID = "carol", carol
	unknownPull.PullRequestID = missingPull
	unlisted.Handle = "nobody"
	bobsList := assignBob(pr.ID, "list")
	bobsList.AssignerAccountID = bob
	for name, r := range map[string]reviewers.AssignRequest{
		"other pull request": otherPull, "other handle": otherHandle, "unknown pull request": unknownPull,
		"unknown handle": unlisted, "key of a pull request": assignBob(pr.ID, "open"), "key of a listing": bobsList,
	} {
		wantRefused(t, db, name, r, reviewers.ErrConflict)
	}

	// Malformed requests are refused before the key is looked up.
	for _, handle := range malformedHandles {
		malformed := r
		malformed.Handle = handle
		wantRefused(t, db, fmt.Sprintf("used key with the handle %q", handle), malformed, reviewers.ErrNotAssignable)
	}
	malformedPull := r
	malformedPull.PullRequestID = "1"
	wantRefused(t, db, "used key with a malformed pull request ID", malformedPull, reviewers.ErrNotFound)
	wantRecorded(t, db, "retry after the refusals", r, true)

	mine := consented(csrfKey, reviewers.Request{RepositoryID: repo, AccountID: alice, Subject: issuer + "alice", IdempotencyKey: "assign"})
	if err := reviewers.WithdrawListing(t.Context(), db, csrfKey, mine); !errors.Is(err, reviewers.ErrConflict) {
		t.Errorf("WithdrawListing with the key of an assignment: got %v, want ErrConflict", err)
	}
	if _, err := pulls.Open(t.Context(), db, openRequest(alice, "assign")); !errors.Is(err, pulls.ErrConflict) {
		t.Errorf("Open with the key of an assignment: got %v, want ErrConflict", err)
	}
	wantAssignments(t, db, "conflicts", row(bob, alice, r.AssignerSubject))
}

func TestAssignRefusesOtherSchema(t *testing.T) {
	db, _ := newDatabase(t)
	exec(t, db, `UPDATE margit_collaboration.schema_migrations SET checksum = 'x'`)
	wantRefused(t, db, "other schema", assignBob(missingPull, "assign"), collabdb.ErrIncompatible)
}

// Concurrent requests make one assignment. With one key they all report it, and
// with a key each, the others record that they kept it.
func TestConcurrentAssign(t *testing.T) {
	for name, tt := range map[string]struct {
		key           func(i int) string
		created, keys int
	}{
		"one key":    {func(int) string { return "shared" }, 8, 1},
		"a key each": {func(i int) string { return fmt.Sprintf("key-%d", i) }, 1, 8},
	} {
		t.Run(name, func(t *testing.T) {
			db, _ := newDatabase(t)
			pr := newAssignable(t, db)
			type attempt struct {
				reviewers.Assignment
				err error
			}
			start, results := make(chan struct{}), make(chan attempt, 8)
			for i := range 8 {
				go func() {
					<-start
					a, err := reviewers.Assign(t.Context(), db, assignBob(pr.ID, tt.key(i)))
					results <- attempt{a, err}
				}()
			}
			close(start)
			created := 0
			for range 8 {
				a := <-results
				if a.err != nil || a.ReviewerAccountID != bob {
					t.Errorf("got %+v, want bob", a)
				}
				if a.Created {
					created++
				}
			}
			if created != tt.created {
				t.Errorf("%d attempts report a new assignment, want %d", created, tt.created)
			}
			if n := count(t, db, "reviewer_assignments"); n != 1 {
				t.Errorf("%d assignments, want 1", n)
			}
			if n := count(t, db, "idempotency_keys WHERE assignment_operation IS NOT NULL"); n != tt.keys {
				t.Errorf("%d keys, want %d", n, tt.keys)
			}
		})
	}
}

// An assignment that waits for another transaction checks everything again
// afterwards.
func TestAssignAfterWait(t *testing.T) {
	const (
		closePull = `UPDATE margit_collaboration.pull_requests SET state = 'closed'`
		reserve   = `UPDATE margit_collaboration.pull_requests SET state = 'merging'`
		merge     = `UPDATE margit_collaboration.pull_requests SET state = 'merged'`
		cancel    = `UPDATE margit_collaboration.pull_requests SET state = 'open'`
		withdraw  = `DELETE FROM margit_collaboration.reviewer_listings`
		expire    = `UPDATE margit_collaboration.reviewer_listings SET expires_at = clock_timestamp()`
		touch     = `SELECT FROM margit_collaboration.reviewer_listings FOR UPDATE`
		soon      = `UPDATE margit_collaboration.reviewer_listings SET expires_at = clock_timestamp() + interval '1 second'`
		assign    = `INSERT INTO margit_collaboration.reviewer_assignments
			SELECT repository_id, id, '` + bob + `', opener_account_id, opener_subject FROM margit_collaboration.pull_requests`
		lockPull = `SELECT FROM margit_collaboration.pull_requests FOR UPDATE`
	)
	for name, tt := range map[string]struct {
		before, first, second string
		want                  error
		created               bool
	}{
		"closed":               {first: closePull, want: reviewers.ErrClosed},
		"merge reserved":       {first: reserve, want: pulls.ErrMerging},
		"merged":               {before: reserve, first: merge, want: pulls.ErrMerged},
		"withdrawn":            {first: withdraw, want: reviewers.ErrNotAssignable},
		"expired by an update": {first: expire, want: reviewers.ErrNotAssignable},
		"expired by waiting":   {before: soon, first: touch, second: `SELECT pg_sleep(1.1)`, want: reviewers.ErrNotAssignable},
		"assigned":             {first: lockPull, second: assign},
		"merge canceled":       {before: reserve, first: cancel, created: true},
	} {
		t.Run(name, func(t *testing.T) {
			db, _ := newDatabase(t)
			pr := newAssignable(t, db)
			if tt.before != "" {
				exec(t, db, tt.before)
			}
			tx, err := db.BeginTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			if _, err := tx.ExecContext(t.Context(), tt.first); err != nil {
				t.Fatal(err)
			}
			type result struct {
				reviewers.Assignment
				err error
			}
			done := make(chan result, 1)
			go func() {
				a, err := reviewers.Assign(t.Context(), db, assignBob(pr.ID, "assign"))
				done <- result{a, err}
			}()
			waitForLock(t, db)
			if tt.second != "" {
				if _, err := tx.ExecContext(t.Context(), tt.second); err != nil {
					t.Fatal(err)
				}
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			got := <-done
			if !errors.Is(got.err, tt.want) || got.Created != tt.created {
				t.Errorf("got %+v, want %v and a new assignment %t", got, tt.want, tt.created)
			}
			keys := 0
			if tt.want == nil && !tt.created {
				keys = 1
			}
			if n := count(t, db, "idempotency_keys WHERE assignment_operation = 'keep'"); n != keys {
				t.Errorf("%d keys, want %d", n, keys)
			}
		})
	}
}

// beforeQuery is a pgx tracer that calls the function with each statement before
// it is sent.
type beforeQuery func(query string)

func (f beforeQuery) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	f(d.SQL)
	return ctx
}

func (beforeQuery) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// A listing made after Assign found none to lock can be withdrawn before the
// assignment commits, so it must not be used.
func TestAssignRelistedAfterLock(t *testing.T) {
	db, cfg := newDatabase(t)
	pr := newAssignable(t, db)

	// Each change commits on another connection before Assign sends the statement
	// that contains the text.
	steps := []struct {
		before string
		change func()
	}{
		{"FOR SHARE", func() { mustWithdraw(t, db, request("withdraw-1")) }},
		{"LEFT JOIN margit_collaboration.reviewer_listings", func() { mustAdd(t, db, request("relist")) }},
		{"INSERT INTO margit_collaboration.reviewer_assignments", func() { mustWithdraw(t, db, request("withdraw-2")) }},
	}
	next := 0
	traced := cfg.Copy()
	traced.Tracer = beforeQuery(func(query string) {
		if next < len(steps) && strings.Contains(query, steps[next].before) {
			next++
			steps[next-1].change()
		}
	})

	r := assignBob(pr.ID, "assign")
	if got, err := reviewers.Assign(t.Context(), connect(t, traced), r); !errors.Is(err, reviewers.ErrNotAssignable) {
		t.Errorf("got %+v, %v, want ErrNotAssignable", got, err)
	}
	if next != 2 {
		t.Fatalf("%d changes ran, want the withdrawal and the new listing", next)
	}
	wantAssignments(t, db, "relisted")
	wantAssignmentKeys(t, db, "relisted")

	// The key is free, and a retry of the assignment doesn't need the listing.
	mustAssign(t, db, r, true)
	mustWithdraw(t, db, request("withdraw-3"))
	wantRecorded(t, db, "withdrawn", r, true)
}

// waitForLock returns when a session of the database waits for a row.
func waitForLock(t *testing.T, db *sql.DB) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		var waiting bool
		err := db.QueryRowContext(t.Context(), `
SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waiting)
		if err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
	}
	t.Fatal("no session waits for a lock")
}

// Operations of one account under one key take the same locks. PostgreSQL would
// end one of them with an error if they waited for each other.
func TestAssignWithoutDeadlock(t *testing.T) {
	db, _ := newDatabase(t)
	pr := newAssignable(t, db)
	version := pulls.VersionRef{RepositoryID: repo, PullRequestID: pr.ID, VersionID: pr.Version.ID}
	actor := pulls.Actor{AccountID: bob, Subject: issuer + "bob"}
	for i := range 40 {
		key := fmt.Sprintf("key-%d", i)
		ops := map[string]func() error{
			"assign": func() error {
				r := assignBob(pr.ID, key)
				r.AssignerAccountID = bob
				_, err := reviewers.Assign(t.Context(), db, r)
				return err
			},
			"remove": func() error {
				r := removeBob(pr.ID, key)
				r.RemoverAccountID = bob
				err := reviewers.Remove(t.Context(), db, r)
				if errors.Is(err, reviewers.ErrNotAssigned) {
					return nil
				}
				return err
			},
			"list": func() error {
				_, err := reviewers.AddListing(t.Context(), db, csrfKey, request(key))
				return err
			},
			"comment": func() error {
				_, err := pulls.AddComment(t.Context(), db, pulls.CommentRequest{Version: version, Author: actor, IdempotencyKey: key, Body: "Why?"})
				return err
			},
		}
		start, results := make(chan struct{}), make(chan error, len(ops))
		for name, op := range ops {
			go func() {
				<-start
				if err := op(); err != nil && !errors.Is(err, reviewers.ErrConflict) && !errors.Is(err, pulls.ErrConflict) {
					results <- fmt.Errorf("%s: %w", name, err)
					return
				}
				results <- nil
			}()
		}
		close(start)
		for range ops {
			if err := <-results; err != nil {
				t.Error(err)
			}
		}
	}
}

func TestAssignLostReply(t *testing.T) {
	db, cfg := newDatabase(t)
	if cfg.TLSConfig != nil {
		t.Skip("the fault needs a DSN with sslmode=disable")
	}
	pr := newAssignable(t, db)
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
	r := assignBob(pr.ID, "assign")
	if got, err := reviewers.Assign(t.Context(), connect(t, faulty), r); err == nil {
		t.Errorf("got %+v without a reply to the commit", got)
	}
	if n := lost.Load(); n != 1 {
		t.Errorf("%d replies to commits were dropped, want 1", n)
	}
	wantAssignments(t, db, "lost reply", row(bob, alice, r.AssignerSubject))
	wantRecorded(t, db, "retry", r, true)
	wantAssignments(t, db, "retried", row(bob, alice, r.AssignerSubject))
}
