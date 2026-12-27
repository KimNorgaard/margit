package reviewers_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/forge/reviewers"
)

// newAssigned opens a pull request of alice, lists bob and lets alice assign
// them with the key "assign".
func newAssigned(t *testing.T, db *sql.DB) pulls.PullRequest {
	t.Helper()
	pr := newAssignable(t, db)
	mustAssign(t, db, assignBob(pr.ID, "assign"), true)
	return pr
}

// removeBob is a request of carol, who neither opened the pull request nor
// assigned bob.
func removeBob(pullID, key string) reviewers.RemoveRequest {
	return reviewers.RemoveRequest{
		RepositoryID: repo, PullRequestID: pullID,
		RemoverAccountID: carol, RemoverSubject: issuer + "carol\x00\\000",
		Handle: "bob", IdempotencyKey: key,
	}
}

func wantRemove(t *testing.T, db *sql.DB, what string, r reviewers.RemoveRequest, want error) {
	t.Helper()
	if err := reviewers.Remove(t.Context(), db, r); !errors.Is(err, want) {
		t.Errorf("%s: Remove: got %v, want %v", what, err, want)
	}
}

// Rows as wantAssignments and wantAssignmentKeys expect them.
var (
	bobAssigned = row(bob, alice, assignBob("", "").AssignerSubject)
	assignedKey = row("assign assign "+bob, alice, assignBob("", "").AssignerSubject)
	removedKey  = row("remove remove "+bob, carol, removeBob("", "").RemoverSubject)
)

// A removal needs no listing. A retry succeeds whatever happened since, and
// changes nothing.
func TestRemoveAndReplay(t *testing.T) {
	db, _ := newDatabase(t)
	pr := newAssigned(t, db)
	other, err := pulls.Open(t.Context(), db, openRequest(alice, "open-2"))
	if err != nil {
		t.Fatal(err)
	}
	elsewhere := assignBob(other.ID, "assign-2")
	mustAssign(t, db, elsewhere, true)
	otherKey := row("assign-2 assign "+bob, alice, elsewhere.AssignerSubject)
	mustWithdraw(t, db, request("withdraw"))

	r := removeBob(pr.ID, "remove")
	wantRemove(t, db, "withdrawn", r, nil)
	wantAssignments(t, db, "removed, with the other pull request's left", bobAssigned)
	wantAssignmentKeys(t, db, "removed", assignedKey, otherKey, removedKey)
	wantRemove(t, db, "new key", removeBob(pr.ID, "remove-2"), reviewers.ErrNotAssigned)

	retry := r
	retry.RemoverSubject = issuer + "carol-cli"
	wantRemove(t, db, "other login", retry, nil)

	// A late retry doesn't undo a new assignment, and a late retry of the first
	// assignment doesn't undo the removal.
	wantRecorded(t, db, "retry of the assignment", assignBob(pr.ID, "assign"), true)
	wantAssignments(t, db, "assignment retried", bobAssigned)
	mustAdd(t, db, request("relist"))
	mustAssign(t, db, assignBob(pr.ID, "assign-3"), true)
	wantRemove(t, db, "assigned again", retry, nil)
	wantAssignments(t, db, "assigned again", bobAssigned, bobAssigned)

	exec(t, db, `UPDATE margit_collaboration.profiles SET handle = 'robert' WHERE account_id = $1`, bob)
	wantRemove(t, db, "renamed", retry, nil)
	exec(t, db, `UPDATE margit_collaboration.pull_requests SET state = 'closed'`)
	wantRemove(t, db, "closed", retry, nil)
	wantAssignments(t, db, "closed", bobAssigned, bobAssigned)
	wantAssignmentKeys(t, db, "retried", assignedKey, otherKey, row("assign-3 assign "+bob, alice, elsewhere.AssignerSubject), removedKey)
}

func TestRemoveExpiredListing(t *testing.T) {
	db, _ := newDatabase(t)
	pr := newAssigned(t, db)
	exec(t, db, `UPDATE margit_collaboration.reviewer_listings SET expires_at = clock_timestamp()`)
	wantRemove(t, db, "expired", removeBob(pr.ID, "remove"), nil)
	wantAssignments(t, db, "expired")
}

func TestRemoveRefused(t *testing.T) {
	db, _ := newDatabase(t)
	pr := newAssigned(t, db)
	exec(t, db, `INSERT INTO margit_collaboration.profiles (account_id, handle) VALUES ($1, 'carol')`, carol)
	for name, tt := range map[string]struct {
		change func(*reviewers.RemoveRequest)
		want   error
	}{
		"not assigned":       {func(r *reviewers.RemoveRequest) { r.Handle = "carol" }, reviewers.ErrNotAssigned},
		"unknown handle":     {func(r *reviewers.RemoveRequest) { r.Handle = "nobody" }, reviewers.ErrNotAssigned},
		"prefix":             {func(r *reviewers.RemoveRequest) { r.Handle = "bo" }, reviewers.ErrNotAssigned},
		"other case":         {func(r *reviewers.RemoveRequest) { r.Handle = "Bob" }, reviewers.ErrNotAssigned},
		"empty handle":       {func(r *reviewers.RemoveRequest) { r.Handle = "" }, reviewers.ErrNotAssigned},
		"NUL in handle":      {func(r *reviewers.RemoveRequest) { r.Handle = "bob\x00" }, reviewers.ErrNotAssigned},
		"unknown pull":       {func(r *reviewers.RemoveRequest) { r.PullRequestID = missingPull }, reviewers.ErrNotFound},
		"malformed pull":     {func(r *reviewers.RemoveRequest) { r.PullRequestID = "1\x00" }, reviewers.ErrNotFound},
		"pull of other repo": {func(r *reviewers.RemoveRequest) { r.RepositoryID = otherRepo }, reviewers.ErrNotFound},
		"no key":             {func(r *reviewers.RemoveRequest) { r.IdempotencyKey = "" }, reviewers.ErrInvalid},
	} {
		r := removeBob(pr.ID, "remove")
		tt.change(&r)
		wantRemove(t, db, name, r, tt.want)
	}
	for state, want := range notOpen {
		setState(t, db, state)
		wantRemove(t, db, state, removeBob(pr.ID, "remove"), want)
		unassigned := removeBob(pr.ID, "remove")
		unassigned.Handle = "carol"
		wantRemove(t, db, state+", not assigned", unassigned, want)
		malformed := removeBob(pr.ID, "remove")
		malformed.Handle = "Bob"
		wantRemove(t, db, state+", malformed handle", malformed, reviewers.ErrNotAssigned)
	}
	setState(t, db, "open")

	wantAssignments(t, db, "refused", bobAssigned)
	wantAssignmentKeys(t, db, "refused", assignedKey)
	wantRemove(t, db, "the refusals left the key free", removeBob(pr.ID, "remove"), nil)

	exec(t, db, `UPDATE margit_collaboration.schema_migrations SET checksum = 'x'`)
	wantRemove(t, db, "other schema", removeBob(pr.ID, "remove"), collabdb.ErrIncompatible)
}

func TestRemoveKeyConflicts(t *testing.T) {
	db, _ := newDatabase(t)
	pr := newAssigned(t, db)

	// Alice's keys belong to opening the pull request and to the assignment, and
	// bob's to the listing.
	for key, account := range map[string]string{"open": alice, "assign": alice, "list": bob} {
		r := removeBob(pr.ID, key)
		r.RemoverAccountID = account
		wantRemove(t, db, "key "+key, r, reviewers.ErrConflict)
	}
	wantAssignments(t, db, "conflicts", bobAssigned)

	r := removeBob(pr.ID, "remove")
	wantRemove(t, db, "first", r, nil)
	otherHandle, otherPull := r, r
	otherHandle.Handle, otherPull.PullRequestID = "nobody", missingPull
	wantRemove(t, db, "other handle", otherHandle, reviewers.ErrConflict)
	wantRemove(t, db, "other pull request", otherPull, reviewers.ErrConflict)

	// Malformed requests are refused before the key is looked up.
	for _, handle := range malformedHandles {
		malformed := r
		malformed.Handle = handle
		wantRemove(t, db, fmt.Sprintf("used key with the handle %q", handle), malformed, reviewers.ErrNotAssigned)
	}
	malformedPull := r
	malformedPull.PullRequestID = "1"
	wantRemove(t, db, "used key with a malformed pull request ID", malformedPull, reviewers.ErrNotFound)
	wantRemove(t, db, "retry after the refusals", r, nil)
	wantAssignmentKeys(t, db, "refusals", assignedKey, removedKey)

	assign := assignBob(pr.ID, "remove")
	assign.AssignerAccountID = carol
	wantRefused(t, db, "assignment with the key of a removal", assign, reviewers.ErrConflict)
	wantAssignments(t, db, "assignment refused")
}

// Of concurrent requests with a key each, one removes the assignment and the
// others are refused. With one key they all report the removal.
func TestConcurrentRemove(t *testing.T) {
	for name, tt := range map[string]struct {
		key  func(i int) string
		done int
	}{
		"one key":    {func(int) string { return "shared" }, 8},
		"a key each": {func(i int) string { return fmt.Sprintf("key-%d", i) }, 1},
	} {
		t.Run(name, func(t *testing.T) {
			db, _ := newDatabase(t)
			pr := newAssigned(t, db)
			start, results := make(chan struct{}), make(chan error, 8)
			for i := range 8 {
				go func() {
					<-start
					results <- reviewers.Remove(t.Context(), db, removeBob(pr.ID, tt.key(i)))
				}()
			}
			close(start)
			done := 0
			for range 8 {
				switch err := <-results; {
				case err == nil:
					done++
				case !errors.Is(err, reviewers.ErrNotAssigned):
					t.Errorf("got %v, want ErrNotAssigned", err)
				}
			}
			if done != tt.done {
				t.Errorf("%d attempts report the removal, want %d", done, tt.done)
			}
			wantAssignments(t, db, "removed")
			if n := count(t, db, "idempotency_keys WHERE assignment_operation = 'remove'"); n != 1 {
				t.Errorf("%d keys, want 1", n)
			}
		})
	}
}

// A removal that waits for another transaction acts on what that one changed.
func TestRemoveAfterWait(t *testing.T) {
	const (
		closePull = `UPDATE margit_collaboration.pull_requests SET state = 'closed'`
		reserve   = `UPDATE margit_collaboration.pull_requests SET state = 'merging'`
		merge     = `UPDATE margit_collaboration.pull_requests SET state = 'merged'`
		cancel    = `UPDATE margit_collaboration.pull_requests SET state = 'open'`
		lock      = `SELECT FROM margit_collaboration.pull_requests FOR NO KEY UPDATE`
		remove    = `DELETE FROM margit_collaboration.reviewer_assignments`
		assign    = `INSERT INTO margit_collaboration.reviewer_assignments
			SELECT repository_id, id, '` + bob + `', opener_account_id, opener_subject FROM margit_collaboration.pull_requests`
	)
	for name, tt := range map[string]struct {
		before, first, second string
		want                  error
		left                  int
	}{
		"closed":         {first: closePull, want: reviewers.ErrClosed, left: 1},
		"merge reserved": {first: reserve, want: pulls.ErrMerging, left: 1},
		"merged":         {before: reserve, first: merge, want: pulls.ErrMerged, left: 1},
		"merge canceled": {before: reserve, first: cancel},
		"removed":        {first: lock, second: remove, want: reviewers.ErrNotAssigned},
		"assigned":       {before: remove, first: lock, second: assign},
	} {
		t.Run(name, func(t *testing.T) {
			db, _ := newDatabase(t)
			pr := newAssigned(t, db)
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
			done := make(chan error, 1)
			go func() { done <- reviewers.Remove(t.Context(), db, removeBob(pr.ID, "remove")) }()
			waitForLock(t, db)
			if tt.second != "" {
				if _, err := tx.ExecContext(t.Context(), tt.second); err != nil {
					t.Fatal(err)
				}
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; !errors.Is(err, tt.want) {
				t.Errorf("got %v, want %v", err, tt.want)
			}
			if n := count(t, db, "reviewer_assignments"); n != tt.left {
				t.Errorf("%d assignments, want %d", n, tt.left)
			}
		})
	}
}

func TestRemoveLostReply(t *testing.T) {
	db, cfg := newDatabase(t)
	if cfg.TLSConfig != nil {
		t.Skip("the fault needs a DSN with sslmode=disable")
	}
	pr := newAssigned(t, db)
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
	r := removeBob(pr.ID, "remove")
	if err := reviewers.Remove(t.Context(), connect(t, faulty), r); err == nil {
		t.Error("got no error without a reply to the commit")
	}
	if n := lost.Load(); n != 1 {
		t.Errorf("%d replies to commits were dropped, want 1", n)
	}
	wantAssignments(t, db, "lost reply")
	wantRemove(t, db, "retry", r, nil)
	wantAssignmentKeys(t, db, "retried", assignedKey, removedKey)
}
