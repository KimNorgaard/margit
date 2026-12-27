package reviewers_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/forge/reviewers"
)

// assignmentPost sends a form of acme/app as tok, to assign the person or to
// remove them. check answers for the session as in page. A form that uses the
// wrong route fails the test.
func (s *searchStorage) assignmentPost(t *testing.T, tok string, assign bool, p reviewers.AssignmentPost, check sessionCheck) error {
	t.Helper()
	p.Org, p.Repo = "acme", "app"
	if check == nil {
		check = func(ctx context.Context, ids []string) (string, []string, error) {
			got, err := s.client.WithToken(tok).ActiveAccounts(ctx, "acme", "app", searchSecret, ids)
			if err != nil {
				return "", nil, err
			}
			return got.RepositoryId, got.AccountIds, nil
		}
	}
	if p.Confirm == nil {
		p.Confirm = func(accountID, repositoryID string) error {
			if accountID != s.callers[tok]["account_id"] || repositoryID != repo {
				t.Errorf("asked to confirm %s in %s", accountID, repositoryID)
			}
			return nil
		}
	}
	p.WriteAccess = func(ctx context.Context) (string, error) {
		if assign {
			t.Error("an assignment used the write access route")
		}
		id, _, err := check(ctx, nil)
		return id, err
	}
	p.ActiveAccounts = func(ctx context.Context, credential string, ids []string) (string, []string, error) {
		if !assign || credential != searchSecret {
			t.Errorf("active accounts request with assign %v and the credential %q", assign, credential)
		}
		return check(ctx, append([]string{}, ids...))
	}
	if assign {
		return reviewers.PostAssignment(t.Context(), s.db, s.client.WithToken(tok), searchSecret, p)
	}
	return reviewers.PostRemoval(t.Context(), s.db, s.client.WithToken(tok), p)
}

func TestPostAssignmentAndRemoval(t *testing.T) {
	db, _ := newDatabase(t)
	a := newSelfAPI(t, db)
	pr := newAssignable(t, db)
	send := func(tok string, assign bool, key, handle string) error {
		t.Helper()
		return a.assignmentPost(t, tok, assign, reviewers.AssignmentPost{PullRequestID: pr.ID, Handle: handle, IdempotencyKey: key}, nil)
	}
	must := func(tok string, assign bool, key string) {
		t.Helper()
		if err := send(tok, assign, key, "bob"); err != nil {
			t.Fatalf("%s: %v", key, err)
		}
	}
	want := func(status int, err error) {
		t.Helper()
		wantStatus(t, nil, "", err, status)
	}

	a.batches = nil
	must("mgt_alice", true, "assign")
	if !slices.Equal(a.batches, []int{0, 1, 0}) {
		t.Errorf("active accounts requests of %v IDs, want bob's between two without any", a.batches)
	}
	wantAssignments(t, db, "assigned", row(bob, alice, issuer+"alice"))
	must("mgt_alice", true, "keep")

	// The API and the forms share the keys and the results.
	a.wantAssigned(a.assign("mgt_alice", pr.ID, "assign", "bob"), http.StatusCreated)
	want(http.StatusConflict, send("mgt_alice", true, "assign", "bo"))
	want(http.StatusConflict, send("mgt_alice", false, "assign", "bob"))
	wantAssignmentCounts(t, db, "retried", 1, 2)

	// A suspended reviewer without a listing can still be removed, by the other
	// login of another writer too. The late retries change nothing.
	mustWithdraw(t, db, request("withdraw"))
	a.suspended[bob] = true
	must("mgt_bob", false, "remove")
	must("mgt_bob2", false, "remove")
	must("mgt_alice", true, "assign")
	wantAssignmentCounts(t, db, "removed", 0, 3)
	want(http.StatusNotFound, send("mgt_alice", false, "remove-2", "bob"))
	want(http.StatusUnprocessableEntity, send("mgt_alice", true, "assign-2", "bob"))

	exec(t, db, `UPDATE margit_collaboration.pull_requests SET state = 'closed'`)
	must("mgt_alice", true, "assign")
	must("mgt_bob", false, "remove")
	want(http.StatusConflict, send("mgt_alice", true, "assign-2", "bob"))
	want(http.StatusConflict, send("mgt_alice", false, "remove-2", "bob"))
	wantAssignmentCounts(t, db, "closed", 0, 3)
}

// The web UI explains a pending and a finished merge, so the refusals say which it
// is. The same form succeeds after the merge is canceled.
func TestPostAssignmentMergeStates(t *testing.T) {
	db, _ := newDatabase(t)
	a := newSelfAPI(t, db)
	pr := newAssignable(t, db)
	for _, assign := range []bool{true, false} {
		send := func() error {
			return a.assignmentPost(t, "mgt_alice", assign, reviewers.AssignmentPost{
				PullRequestID: pr.ID, Handle: "bob", IdempotencyKey: map[bool]string{true: "assign", false: "remove"}[assign],
			}, nil)
		}
		for state, want := range notOpen {
			setState(t, db, state)
			err := send()
			wantStatus(t, nil, "", err, http.StatusConflict)
			for _, reason := range []error{pulls.ErrMerging, pulls.ErrMerged} {
				if got := errors.Is(err, reason); got != (reason == want) { //nolint:errorlint // Both are sentinel values.
					t.Errorf("assign %t, %s: is %v: %t", assign, state, reason, got)
				}
			}
		}
		setState(t, db, "open")
		if err := send(); err != nil {
			t.Errorf("assign %t after the cancellation: %v", assign, err)
		}
	}
	wantAssignmentCounts(t, db, "assigned and removed", 0, 2)
}

// Nobody learns from a form why a person can't be assigned, also while storage
// can't read account states.
func TestPostAssignmentRefusedAlike(t *testing.T) {
	db, _ := newDatabase(t)
	a := newSelfAPI(t, db)
	pr := newAssignable(t, db)
	addPerson(t, db, 0, repo, "suspended")
	a.suspended[person(0)] = true
	addPerson(t, db, 1, repo, "expired")
	exec(t, db, `UPDATE margit_collaboration.reviewer_listings SET expires_at = clock_timestamp() WHERE account_id = $1`, person(1))
	exec(t, db, `INSERT INTO margit_collaboration.profiles (account_id, handle) VALUES ($1, 'alice'), ($2, 'unlisted')`, alice, carol)
	mustAdd(t, db, consented(csrfKey, reviewers.Request{RepositoryID: repo, AccountID: alice, Subject: issuer + "alice", IdempotencyKey: "list-self"}))

	down := bothRoutes(t, http.StatusServiceUnavailable, `{"message":"sentinel","request_id":"r"}`)
	for name, tt := range map[string]struct {
		check    sessionCheck // for a request with an account ID
		status   int
		requests []int
	}{
		"storage works":     {nil, http.StatusUnprocessableEntity, []int{0, 1, 0}},
		"no account states": {down, 0, []int{0, 1}},
	} {
		t.Run(name, func(t *testing.T) {
			var first string
			for i, handle := range []string{"suspended", "nobody", "unlisted", "expired", "alice", "bo", "Bob", ""} {
				var requests []int
				err := a.assignmentPost(t, "mgt_alice", true, reviewers.AssignmentPost{PullRequestID: pr.ID, Handle: handle, IdempotencyKey: "key"},
					func(ctx context.Context, ids []string) (string, []string, error) {
						requests = append(requests, len(ids))
						if len(ids) > 0 && tt.check != nil {
							return tt.check(ctx, ids)
						}
						return repo, slices.DeleteFunc(ids, func(id string) bool { return a.suspended[id] }), nil
					})
				wantStatus(t, nil, "", err, tt.status)
				if i == 0 {
					first = err.Error()
				}
				if err.Error() != first || !slices.Equal(requests, tt.requests) {
					t.Errorf("%q: got %q after requests of %v IDs, want %q after %v", handle, err, requests, first, tt.requests)
				}
			}
		})
	}
	wantAssignmentCounts(t, db, "refused", 0, 0)
}

// Write access is checked again before the answer. A change stays when only the
// answer is withheld, and a retry reports it.
func TestPostAssignmentAccessLost(t *testing.T) {
	db, _ := newDatabase(t)
	a := newSelfAPI(t, db)
	pr := newAssignable(t, db)
	denied := bothRoutes(t, http.StatusForbidden, `{"message":"sentinel","code":"write_denied","request_id":"r"}`)

	// lostAt is the check of a session that loses write access at the nth request.
	lostAt := func(n int) sessionCheck {
		calls := 0
		return func(ctx context.Context, ids []string) (string, []string, error) {
			if calls++; calls >= n {
				return denied(ctx, ids)
			}
			return repo, ids, nil
		}
	}
	for _, tt := range []struct {
		assign            bool
		n                 int
		pull              string
		assignments, keys int
	}{
		{true, 1, pr.ID, 0, 0},
		{true, 2, pr.ID, 0, 0},
		{true, 2, missingPull, 0, 0},
		{true, 3, pr.ID, 1, 1}, // after the assignment
		{false, 1, pr.ID, 1, 1},
		{false, 2, missingPull, 1, 1},
		{false, 2, pr.ID, 0, 2}, // after the removal
	} {
		p := reviewers.AssignmentPost{PullRequestID: tt.pull, Handle: "bob", IdempotencyKey: map[bool]string{true: "assign", false: "remove"}[tt.assign]}
		wantStatus(t, nil, "", a.assignmentPost(t, "mgt_alice", tt.assign, p, lostAt(tt.n)), http.StatusForbidden)
		wantAssignmentCounts(t, db, "access lost", tt.assignments, tt.keys)
		if tt.pull == pr.ID && (tt.assign && tt.n == 3 || !tt.assign && tt.n == 2) {
			if err := a.assignmentPost(t, "mgt_alice", tt.assign, p, nil); err != nil {
				t.Errorf("retry: %v", err)
			}
			wantAssignmentCounts(t, db, "retried", tt.assignments, tt.keys)
		}
	}
}

// Each refusal comes before the database is used, which a nil one shows.
func TestPostAssignmentRefused(t *testing.T) {
	stale := errors.New("stale form")
	answer := func(status int, body string) sessionCheck { return bothRoutes(t, status, body) }
	for name, tt := range map[string]struct {
		tok    string
		check  sessionCheck
		change func(*searchStorage, *reviewers.AssignmentPost)
		status int // 0 for an error without a status
	}{
		"confirm": {tok: "mgt_alice", change: func(_ *searchStorage, p *reviewers.AssignmentPost) {
			p.Confirm = func(string, string) error { return stale }
		}, check: func(context.Context, []string) (string, []string, error) {
			t.Error("write access checked first")
			return repo, nil, nil
		}},
		"unknown token":   {tok: "mgt_none", status: 401},
		"no account":      {tok: "mgt_unbound", status: 403},
		"service account": {tok: "mgt_ci", status: 403},
		"malformed key":   {tok: "mgt_alice", status: 422, change: func(_ *searchStorage, p *reviewers.AssignmentPost) { p.IdempotencyKey = "" }},
		"unreadable": {tok: "mgt_alice", status: 404, change: func(s *searchStorage, _ *reviewers.AssignmentPost) {
			s.answers["repo"] = searchRefuse(http.StatusForbidden, "")
		}},
		"missing": {tok: "mgt_alice", status: 404, change: func(s *searchStorage, _ *reviewers.AssignmentPost) {
			s.answers["repo"] = searchRefuse(http.StatusNotFound, "")
		}},
		"write denied":    {tok: "mgt_reader", status: 403, check: answer(403, `{"message":"sentinel","code":"write_denied","request_id":"r"}`)},
		"session refused": {tok: "mgt_alice", status: 401, check: answer(401, `{}`)},
		"repository gone": {tok: "mgt_alice", status: 404, check: answer(404, `{"message":"repository not found","request_id":"r"}`)},
		"storage busy":    {tok: "mgt_alice", status: 429, check: answer(429, `{}`)},
		"older storage":   {tok: "mgt_alice", check: answer(404, `{}`)},
		"session secret":  {tok: "mgt_alice", check: answer(403, `{"message":"sentinel"}`)},
		"reviewer secret": {tok: "mgt_alice", check: answer(403, `{"message":"sentinel","code":"invalid_reviewer_client","request_id":"r"}`)},
		"outage":          {tok: "mgt_alice", check: answer(500, `{"message":"sentinel"}`)},
		"two repositories": {tok: "mgt_alice", check: func(context.Context, []string) (string, []string, error) {
			return otherRepo, nil, nil
		}},
	} {
		for operation, assign := range map[string]bool{"assign": true, "remove": false} {
			t.Run(name+"/"+operation, func(t *testing.T) {
				s := newSearchStorage(t, nil)
				p := reviewers.AssignmentPost{PullRequestID: missingPull, Handle: "zz_bob", IdempotencyKey: "key"}
				if tt.change != nil {
					tt.change(s, &p)
				}
				err := s.assignmentPost(t, tt.tok, assign, p, tt.check)
				wantStatus(t, nil, "", err, tt.status)
				if name == "confirm" && !errors.Is(err, stale) {
					t.Errorf("got %v, want the error of Confirm", err)
				}
			})
		}
	}
}
