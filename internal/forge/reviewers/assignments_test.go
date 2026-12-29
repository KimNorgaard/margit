package reviewers_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/forge/reviewers"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	staleIntent = "intent value is stale"
	keyReused   = "the Idempotency-Key was used for another request"
	pullClosed  = "the pull request is closed"
	pullMerging = "a merge of the pull request is pending"
	pullMerged  = "the pull request is already merged"
	unavailable = http.StatusServiceUnavailable
)

func reviewersOf(repoName, pullID string) string {
	return "/-/forge/v1/repos/acme/" + repoName + "/pulls/" + url.PathEscape(pullID) + "/reviewers"
}

// change returns a request with the intent value of the token's account.
func (a *selfAPI) change(method, tok, path, key, body string) *http.Request {
	r := httptest.NewRequestWithContext(a.t.Context(), method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+tok)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Idempotency-Key", key)
	account, ok := a.callers[tok]["account_id"].(string)
	if !ok {
		account = alice
	}
	r.Header.Set("Margit-Write-Intent", pulls.WriteIntent(a.key, account, repo))
	return r
}

func (a *selfAPI) assign(tok, pullID, key, handle string) *http.Request {
	return a.change(http.MethodPost, tok, reviewersOf("app", pullID), key, `{"handle":"`+handle+`"}`)
}

func (a *selfAPI) remove(tok, pullID, key, handle string) *http.Request {
	return a.change(http.MethodDelete, tok, reviewersOf("app", pullID)+"/"+url.PathEscape(handle), key, "")
}

// wantAssigned checks the exact body of a success, so that nothing but the
// handle is in it.
func (a *selfAPI) wantAssigned(r *http.Request, status int) {
	a.t.Helper()
	if text, _ := a.send(r, status); text != `{"handle":"bob"}` {
		a.t.Errorf("got %s, want bob's handle", text)
	}
}

func wantAssignmentCounts(t *testing.T, db *sql.DB, what string, assignments, keys int) {
	t.Helper()
	a, k := count(t, db, "reviewer_assignments"), count(t, db, "idempotency_keys WHERE assignment_operation IS NOT NULL")
	if a != assignments || k != keys {
		t.Errorf("%s: %d assignments and %d keys, want %d and %d", what, a, k, assignments, keys)
	}
}

func TestHandlerAssignAndRemove(t *testing.T) {
	db, _ := newDatabase(t)
	a := newSelfAPI(t, db)
	pr := newAssignable(t, db)

	a.batches = nil
	a.wantAssigned(a.assign("mgt_alice", pr.ID, "assign", "bob"), http.StatusCreated)
	if got := a.batches; len(got) != 3 || got[0] != 0 || got[1] != 1 || got[2] != 0 {
		t.Errorf("active accounts requests of %v IDs, want bob's between two without any", got)
	}
	assigned := row(bob, alice, issuer+"alice")
	wantAssignments(t, db, "assigned", assigned)
	a.wantHandles(reviewersOf("app", pr.ID), "", "", "bob")

	// Another writer keeps the assignment, and each retry gets its first answer.
	a.wantAssigned(a.assign("mgt_bob", pr.ID, "keep", "bob"), http.StatusOK)
	a.wantAssigned(a.assign("mgt_bob2", pr.ID, "keep", "bob"), http.StatusOK)
	a.batches = nil
	a.wantAssigned(a.assign("mgt_alice", pr.ID, "assign", "bob"), http.StatusCreated)
	if got := a.batches; len(got) != 2 || got[0] != 0 || got[1] != 0 {
		t.Errorf("a retry made active accounts requests of %v IDs, want two without any", got)
	}
	a.wantConflict(a.assign("mgt_alice", pr.ID, "assign", "alice"), keyReused)
	a.wantConflict(a.assign("mgt_alice", pr.ID, "open", "bob"), keyReused)
	a.wantConflict(a.remove("mgt_alice", pr.ID, "assign", "bob"), keyReused)

	// The key decides before the pull request that doesn't exist.
	a.wantConflict(a.assign("mgt_alice", missingPull, "assign", "bob"), keyReused)
	a.wantConflict(a.remove("mgt_alice", missingPull, "assign", "bob"), keyReused)
	wantAssignments(t, db, "kept", assigned)
	wantAssignmentCounts(t, db, "kept", 1, 2)

	// A reviewer who has withdrawn can still be removed. bob does it with the
	// second login, and the first one retries.
	mustWithdraw(t, db, request("withdraw"))
	a.want(a.remove("mgt_bob2", pr.ID, "remove", "bob"), http.StatusNoContent)
	a.wantHandles(reviewersOf("app", pr.ID), "", "")
	wantAssignmentKeys(t, db, "removed",
		row("assign assign "+bob, alice, issuer+"alice"), row("keep keep "+bob, bob, issuer+"bob\x00\\000"),
		row("remove remove "+bob, bob, issuer+"second"))
	a.want(a.remove("mgt_bob", pr.ID, "remove", "bob"), http.StatusNoContent)
	a.want(a.remove("mgt_bob", pr.ID, "remove-2", "bob"), http.StatusNotFound)

	// Late retries change nothing, whatever happened since.
	exec(t, db, `UPDATE margit_collaboration.profiles SET handle = 'robert' WHERE account_id = $1`, bob)
	a.wantAssigned(a.assign("mgt_alice", pr.ID, "assign", "bob"), http.StatusCreated)
	exec(t, db, `UPDATE margit_collaboration.pull_requests SET state = 'closed'`)
	a.wantAssigned(a.assign("mgt_alice", pr.ID, "assign", "bob"), http.StatusCreated)
	a.want(a.remove("mgt_bob", pr.ID, "remove", "bob"), http.StatusNoContent)
	a.wantConflict(a.assign("mgt_alice", pr.ID, "assign-2", "robert"), pullClosed)
	a.wantConflict(a.remove("mgt_alice", pr.ID, "remove-2", "robert"), pullClosed)
	wantAssignmentCounts(t, db, "retried", 0, 3)
}

// Each state has a message of its own. A refusal changes nothing and leaves the key
// free, so the same request succeeds after the merge is canceled, and a retry of an
// earlier change gets its first answer in every state.
func TestHandlerAssignmentMergeStates(t *testing.T) {
	db, _ := newDatabase(t)
	a := newSelfAPI(t, db)
	pr := newAssignable(t, db)
	addPerson(t, db, 0, repo, "carl")
	a.wantAssigned(a.assign("mgt_alice", pr.ID, "first", "bob"), http.StatusCreated)
	a.want(a.remove("mgt_alice", pr.ID, "first-remove", "bob"), http.StatusNoContent)
	a.wantAssigned(a.assign("mgt_alice", pr.ID, "again", "bob"), http.StatusCreated)

	assign := func() *http.Request { return a.assign("mgt_alice", pr.ID, "assign", "carl") }
	// The CLI sends {} so singleSend can prevent a transport retry (ADR 0128).
	remove := func() *http.Request {
		return a.change(http.MethodDelete, "mgt_alice", reviewersOf("app", pr.ID)+"/bob", "remove", "{}")
	}
	for state, message := range map[string]string{"merging": pullMerging, "merged": pullMerged, "closed": pullClosed} {
		setState(t, db, state)
		a.wantConflict(assign(), message)
		a.wantConflict(remove(), message)
		a.wantConflict(a.assign("mgt_alice", pr.ID, "first", "carl"), keyReused)
		a.wantAssigned(a.assign("mgt_alice", pr.ID, "first", "bob"), http.StatusCreated)
		a.want(a.remove("mgt_alice", pr.ID, "first-remove", "bob"), http.StatusNoContent)
		wantAssignmentCounts(t, db, state, 1, 3)
		a.wantHandles(reviewersOf("app", pr.ID), "", "", "bob")

		// Only a writer may learn the state from a refusal.
		for _, build := range []func() *http.Request{assign, remove} {
			a.batches = nil
			a.onActive = func([]string) { a.writers["mgt_alice"] = len(a.batches) < 2 }
			a.want(build(), http.StatusForbidden)
			a.onActive, a.writers["mgt_alice"] = nil, true
		}
	}

	setState(t, db, "open")
	if text, _ := a.send(assign(), http.StatusCreated); text != `{"handle":"carl"}` {
		t.Errorf("got %s, want carl's handle", text)
	}
	a.want(remove(), http.StatusNoContent)
	wantAssignmentCounts(t, db, "canceled", 1, 5)
}

// The suspended reviewer's own credentials no longer work, so another writer
// removes them.
func TestHandlerRemoveSuspended(t *testing.T) {
	db, _ := newDatabase(t)
	a := newSelfAPI(t, db)
	pr := newAssigned(t, db)
	mustWithdraw(t, db, request("withdraw"))
	a.suspended[bob] = true
	for range 2 {
		a.want(a.remove("mgt_alice", pr.ID, "remove", "bob"), http.StatusNoContent)
		wantAssignments(t, db, "removed")
		wantAssignmentKeys(t, db, "removed", assignedKey, row("remove remove "+bob, alice, issuer+"alice"))
	}
}

// The answer doesn't say why a person can't be assigned.
func TestHandlerAssignRefused(t *testing.T) {
	db, _ := newDatabase(t)
	a := newSelfAPI(t, db)
	pr := newAssignable(t, db)
	exec(t, db, `INSERT INTO margit_collaboration.profiles (account_id, handle) VALUES ($1, 'alice')`, alice)
	mustAdd(t, db, consented(csrfKey, reviewers.Request{RepositoryID: repo, AccountID: alice, Subject: issuer + "alice", IdempotencyKey: "list-self"}))
	exec(t, db, `INSERT INTO margit_collaboration.profiles (account_id, handle) VALUES ($1, 'unlisted')`, carol)
	addPerson(t, db, 0, repo, "expired")
	exec(t, db, `UPDATE margit_collaboration.reviewer_listings SET expires_at = clock_timestamp() WHERE account_id = $1`, person(0))
	addPerson(t, db, 1, repo, "suspended")
	a.suspended[person(1)] = true
	addPerson(t, db, 2, otherRepo, "elsewhere")

	const refusal = `{"message":"nobody with this handle can be assigned"}`
	for _, handle := range []string{"nobody", "unlisted", "expired", "suspended", "elsewhere", "alice", "bo", "Bob", "", `bob\u0000`, strings.Repeat("b", 65)} {
		if text, _ := a.send(a.assign("mgt_alice", pr.ID, "assign", handle), http.StatusUnprocessableEntity); text != refusal {
			t.Errorf("%q: got %s, want %s", handle, text, refusal)
		}
	}
	missing := a.change(http.MethodPost, "mgt_alice", reviewersOf("app", pr.ID), "assign", "{}")
	if text, _ := a.send(missing, http.StatusUnprocessableEntity); text != refusal {
		t.Errorf("no handle: got %s, want %s", text, refusal)
	}
	for _, handle := range []string{"nobody", "unlisted", "suspended", "bob", "Bob", "bob/x", "bob\x00"} {
		a.want(a.remove("mgt_alice", pr.ID, "remove", handle), http.StatusNotFound)
	}
	for _, id := range []string{missingPull, "1", strings.ToLower(pr.ID), "\x00"} {
		a.want(a.assign("mgt_alice", id, "assign", "bob"), http.StatusNotFound)
		a.want(a.remove("mgt_alice", id, "remove", "bob"), http.StatusNotFound)
	}

	// The pull request is in another repository than the path.
	for _, r := range []*http.Request{
		a.change(http.MethodPost, "mgt_alice", reviewersOf("other", pr.ID), "assign", `{"handle":"bob"}`),
		a.change(http.MethodDelete, "mgt_alice", reviewersOf("other", pr.ID)+"/bob", "remove", ""),
	} {
		r.Header.Set("Margit-Write-Intent", pulls.WriteIntent(csrfKey, alice, otherRepo))
		a.want(r, http.StatusNotFound)
	}
	wantAssignmentCounts(t, db, "refused", 0, 0)
	a.wantAssigned(a.assign("mgt_alice", pr.ID, "assign", "bob"), http.StatusCreated) // The key is still free.
}

// Another attempt with the key assigns bob and bob is suspended, both after this
// attempt's first lookup.
func TestHandlerAssignConcurrentRetry(t *testing.T) {
	db, _ := newDatabase(t)
	a := newSelfAPI(t, db)
	pr := newAssignable(t, db)
	first := assignBob(pr.ID, "assign")
	a.onActive = func(ids []string) {
		if len(ids) == 1 {
			mustAssign(t, db, first, true)
			a.suspended[bob] = true
		}
	}
	a.wantAssigned(a.assign("mgt_alice", pr.ID, "assign", "bob"), http.StatusCreated)
	wantAssignments(t, db, "assigned once", row(bob, alice, first.AssignerSubject))
}

// Whatever storage request fails, the answer and the requests before it are the
// same for everyone who can't be assigned.
func TestHandlerAssignRefusedAlike(t *testing.T) {
	db, _ := newDatabase(t)
	a := newSelfAPI(t, db)
	pr := newAssignable(t, db)
	addPerson(t, db, 0, repo, "suspended")
	a.suspended[person(0)] = true
	addPerson(t, db, 1, repo, "expired")
	exec(t, db, `UPDATE margit_collaboration.reviewer_listings SET expires_at = clock_timestamp() WHERE account_id = $1`, person(1))
	exec(t, db, `INSERT INTO margit_collaboration.profiles (account_id, handle) VALUES ($1, 'alice'), ($2, 'unlisted')`, alice, carol)
	mustAdd(t, db, consented(csrfKey, reviewers.Request{RepositoryID: repo, AccountID: alice, Subject: issuer + "alice", IdempotencyKey: "list-self"}))

	for name, tt := range map[string]struct {
		fail     func(n int, ids []string) bool // whether the nth request fails
		how      func()
		status   int
		requests []int
	}{
		"no failure":    {func(int, []string) bool { return false }, nil, http.StatusUnprocessableEntity, []int{0, 1, 0}},
		"account state": {func(_ int, ids []string) bool { return len(ids) > 0 }, func() { a.answers["active"] = searchRefuse(http.StatusInternalServerError, "") }, unavailable, []int{0, 1}},
		"busy":          {func(_ int, ids []string) bool { return len(ids) > 0 }, func() { a.answers["active"] = searchRefuse(http.StatusTooManyRequests, "") }, http.StatusTooManyRequests, []int{0, 1}},
		"access lost":   {func(n int, _ []string) bool { return n == 2 }, func() { a.writers["mgt_alice"] = false }, http.StatusForbidden, []int{0, 1}},
		"access lost before the answer": {
			func(n int, _ []string) bool { return n == 3 }, func() { a.writers["mgt_alice"] = false }, http.StatusForbidden, []int{0, 1, 0},
		},
		"other repository": {func(n int, _ []string) bool { return n == 2 }, func() { a.repos["app"] = otherRepo }, unavailable, []int{0, 1}},
		"other repository before the answer": {
			func(n int, _ []string) bool { return n == 3 }, func() { a.repos["app"] = otherRepo }, unavailable, []int{0, 1, 0},
		},
	} {
		t.Run(name, func(t *testing.T) {
			parent := a.t
			a.t = t
			defer func() { a.t = parent }()
			var first string
			for i, handle := range []string{"suspended", "nobody", "unlisted", "expired", "alice", "Bob"} {
				a.batches = nil
				a.onActive = func(ids []string) {
					if tt.fail(len(a.batches), ids) {
						tt.how()
					}
				}
				text, _ := a.send(a.assign("mgt_alice", pr.ID, "assign", handle), tt.status)
				if i == 0 {
					first = text
				}
				if text != first || !slices.Equal(a.batches, tt.requests) {
					t.Errorf("%q: got %s after active accounts requests of %v IDs, want %s after %v", handle, text, a.batches, first, tt.requests)
				}
				a.onActive, a.answers = nil, map[string]http.HandlerFunc{}
				a.writers["mgt_alice"], a.repos["app"] = true, repo
			}
		})
	}
	wantAssignmentCounts(t, db, "refused", 0, 0)
}

// Every attempt checks write access before it looks anything up, before it
// assigns and before it answers, also with a refusal.
func TestHandlerAssignmentAccess(t *testing.T) {
	db, _ := newDatabase(t)
	a := newSelfAPI(t, db)
	pr := newAssignable(t, db)

	// lose makes the nth active accounts request end the caller's access, and in a
	// second attempt lead the name to another repository.
	lose := func(what string, n int, build func() *http.Request) {
		t.Helper()
		a.batches = nil
		a.onActive = func([]string) { a.writers["mgt_alice"] = len(a.batches) < n }
		a.want(build(), http.StatusForbidden)
		if len(a.batches) != n {
			t.Errorf("%s: %d active accounts requests, want %d", what, len(a.batches), n)
		}
		a.writers["mgt_alice"], a.batches = true, nil
		a.onActive = func([]string) {
			if len(a.batches) == n {
				a.repos["app"] = otherRepo
			}
		}
		a.want(build(), unavailable)
		a.onActive, a.repos["app"] = nil, repo
	}
	assign := func() *http.Request { return a.assign("mgt_alice", pr.ID, "assign", "bob") }
	remove := func() *http.Request { return a.remove("mgt_alice", pr.ID, "remove", "bob") }

	for _, build := range []func() *http.Request{assign, remove} {
		for tok, status := range map[string]int{
			"mgt_unknown": http.StatusUnauthorized, "mgt_reader": http.StatusForbidden,
			"mgt_unbound": http.StatusForbidden, "mgt_ci": http.StatusForbidden,
		} {
			r := build()
			r.Header.Set("Authorization", "Bearer "+tok)
			a.want(r, status)
		}
		r := build()
		r.Header.Del("Authorization")
		r.Header.Set("Cookie", "session=mgt_alice")
		a.want(r, http.StatusUnauthorized)
	}
	lose("before the lookup", 1, assign)
	lose("before the assignment", 2, assign)
	lose("before the removal", 1, remove)
	lose("not assigned", 2, remove)
	lose("not assignable", 2, func() *http.Request { return a.assign("mgt_alice", pr.ID, "assign", "nobody") })
	lose("no pull request", 2, func() *http.Request { return a.assign("mgt_alice", missingPull, "assign", "bob") })
	wantAssignmentCounts(t, db, "refused", 0, 0)

	// The change stays when only the answer is withheld, and a retry reports it.
	a.batches = nil
	a.onActive = func([]string) { a.writers["mgt_alice"] = len(a.batches) < 3 }
	a.want(assign(), http.StatusForbidden)
	a.onActive, a.writers["mgt_alice"] = nil, true
	wantAssignmentCounts(t, db, "assigned without an answer", 1, 1)
	lose("retry", 1, assign)
	lose("answer to a retry", 2, assign)
	a.wantAssigned(assign(), http.StatusCreated)

	// The same goes for a name that leads to another repository after the commit.
	a.batches = nil
	a.onActive = func([]string) {
		if len(a.batches) == 3 {
			a.repos["app"] = otherRepo
		}
	}
	again := func() *http.Request { return a.assign("mgt_alice", pr.ID, "assign-2", "bob") }
	exec(t, db, `DELETE FROM margit_collaboration.reviewer_assignments`)
	a.want(again(), unavailable)
	a.onActive, a.repos["app"] = nil, repo
	wantAssignmentCounts(t, db, "assigned while the name moved", 1, 2)
	a.wantAssigned(again(), http.StatusCreated)

	lose("removed without an answer", 2, remove)
	wantAssignmentCounts(t, db, "removed without an answer", 0, 3)
	lose("retry of the removal", 1, remove)
	a.want(remove(), http.StatusNoContent)
	wantAssignmentCounts(t, db, "retried", 0, 3)
}

// Without a database, a request that got past the checks would panic.
func TestHandlerAssignmentIntent(t *testing.T) {
	a := newSelfAPI(t, nil)
	valid := pulls.WriteIntent(csrfKey, alice, repo)
	for _, build := range []func(tok string) *http.Request{
		func(tok string) *http.Request { return a.assign(tok, missingPull, "key", "bob") },
		func(tok string) *http.Request { return a.remove(tok, missingPull, "key", "bob") },
	} {
		for _, values := range [][]string{nil, {""}, {valid, valid}, {valid[1:]}, {valid[:62] + "=="}, {valid[:60] + "\r\n\r\n"}} {
			r := build("mgt_alice")
			r.Header["Margit-Write-Intent"] = values
			a.want(r, http.StatusBadRequest)
		}
		for _, value := range []string{
			pulls.WriteIntent(newKey, alice, repo), pulls.WriteIntent(csrfKey, bob, repo),
			pulls.WriteIntent(csrfKey, alice, otherRepo), reviewers.ConsentValue(csrfKey, alice, repo),
		} {
			r := build("mgt_alice")
			r.Header.Set("Margit-Write-Intent", value)
			a.wantConflict(r, staleIntent)
		}

		// Someone without write access doesn't learn whether a value is stale.
		r := build("mgt_reader")
		r.Header.Set("Margit-Write-Intent", "x")
		a.want(r, http.StatusForbidden)
	}
}

func TestHandlerAssignmentInput(t *testing.T) {
	a := newSelfAPI(t, nil)
	const good = `{"handle":"bob"}`
	for name, tt := range map[string]struct {
		body   string
		change func(http.Header)
		status int
	}{
		"empty":         {"", nil, http.StatusBadRequest},
		"null":          {"null", nil, http.StatusBadRequest},
		"array":         {`["bob"]`, nil, http.StatusBadRequest},
		"null handle":   {`{"handle":null}`, nil, http.StatusBadRequest},
		"number":        {`{"handle":1}`, nil, http.StatusBadRequest},
		"unknown field": {`{"handle":"bob","account_id":"x"}`, nil, http.StatusBadRequest},
		"repeated":      {`{"handle":"ann","handle":"bob"}`, nil, http.StatusBadRequest},
		"two objects":   {good + good, nil, http.StatusBadRequest},
		"too large":     {good + strings.Repeat(" ", 16<<10), nil, http.StatusRequestEntityTooLarge},
		"form":          {good, func(h http.Header) { h.Set("Content-Type", "text/plain") }, http.StatusUnsupportedMediaType},
		"no key":        {good, func(h http.Header) { h.Del("Idempotency-Key") }, http.StatusBadRequest},
		"two keys":      {good, func(h http.Header) { h.Add("Idempotency-Key", "b") }, http.StatusBadRequest},
		"malformed key": {good, func(h http.Header) { h.Set("Idempotency-Key", "a b") }, http.StatusUnprocessableEntity},
	} {
		t.Run(name, func(t *testing.T) {
			post := a.change(http.MethodPost, "mgt_alice", reviewersOf("app", missingPull), "key", tt.body)
			requests := []*http.Request{post}
			if tt.change != nil {
				tt.change(post.Header)
			}
			if tt.body == good && name != "form" {
				del := a.remove("mgt_alice", missingPull, "key", "bob")
				tt.change(del.Header)
				requests = append(requests, del)
			}
			for _, r := range requests {
				a.want(r, tt.status)
			}
		})
	}
	a.want(a.change(http.MethodDelete, "mgt_alice", reviewersOf("app", missingPull)+"/bob", "key", good), http.StatusBadRequest)
	for _, path := range []string{reviewersOf("app", missingPull) + "/", reviewersOf("app", missingPull) + "/bob/"} {
		a.want(a.change(http.MethodPost, "mgt_alice", path, "key", good), http.StatusNotFound)
		a.want(a.change(http.MethodDelete, "mgt_alice", path, "key", ""), http.StatusNotFound)
	}
	if len(a.batches) != 0 {
		t.Error("storage was asked for write access")
	}
}

func TestHandlerAssignmentFails(t *testing.T) {
	db, _ := newDatabase(t)
	a := newSelfAPI(t, db)
	pr := newAssignable(t, db)
	addPerson(t, db, 0, repo, "zz_private")
	assign := func() *http.Request { return a.assign("mgt_alice", pr.ID, "zz_key", "zz_private") }
	remove := func() *http.Request { return a.remove("mgt_alice", pr.ID, "zz_key", "zz_private") }
	want := func(r *http.Request, status int) {
		t.Helper()
		text, _ := a.send(r, status)
		if strings.Contains(text+a.log.String(), "zz_") {
			t.Errorf("%s: the handle or the key is in the body %s or the log %s", r.Method, text, a.log.String())
		}
	}
	for _, tt := range []struct {
		step   string
		answer http.HandlerFunc
		status int
	}{
		{"caller", searchRefuse(http.StatusNotFound, ""), unavailable},
		{"repo", searchRefuse(http.StatusNotFound, ""), http.StatusNotFound},
		{"active", searchRefuse(http.StatusNotFound, ""), unavailable},
		{"active", searchRefuse(http.StatusTooManyRequests, ""), http.StatusTooManyRequests},
		{"active", searchRefuse(http.StatusForbidden, client.CodeInvalidReviewerClient), unavailable},
	} {
		a.answers = map[string]http.HandlerFunc{tt.step: tt.answer}
		want(assign(), tt.status)
		want(remove(), tt.status)
	}

	// Storage can't say whether the reviewer is active.
	a.answers = map[string]http.HandlerFunc{}
	a.onActive = func(ids []string) {
		if len(ids) == 1 {
			a.answers["active"] = searchRefuse(http.StatusInternalServerError, "")
		}
	}
	want(assign(), unavailable)
	a.onActive, a.answers = nil, nil
	wantAssignmentCounts(t, db, "storage failed", 0, 0)

	_ = db.Close()
	a.log.Reset()
	want(assign(), unavailable)
	want(remove(), unavailable)
	for _, route := range []string{
		"POST /-/forge/v1/repos/{org}/{repo}/pulls/{id}/reviewers", "DELETE /-/forge/v1/repos/{org}/{repo}/pulls/{id}/reviewers/{handle}",
	} {
		if !strings.Contains(a.log.String(), `"route":"`+route+`"`) {
			t.Errorf("no %s in the log %s", route, a.log.String())
		}
	}
}

// backUp copies the database of cfg, which nothing may have open, and returns
// the configuration of the copy. Like newDatabase, it connects to the database
// that the DSN names, because the role may have no access to another one.
func backUp(t *testing.T, cfg *pgx.ConnConfig) *pgx.ConnConfig {
	t.Helper()
	server, err := pgx.ParseConfig(os.Getenv("MARGIT_TEST_POSTGRES_DSN"))
	if err != nil {
		t.Fatal("invalid MARGIT_TEST_POSTGRES_DSN")
	}
	admin := connect(t, server)
	backup := cfg.Copy()
	backup.Database = "margit_test_" + strings.ToLower(rand.Text())
	exec(t, admin, "CREATE DATABASE "+backup.Database+" TEMPLATE "+cfg.Database)
	t.Cleanup(func() {
		if _, err := admin.ExecContext(context.WithoutCancel(t.Context()), "DROP DATABASE "+backup.Database+" WITH (FORCE)"); err != nil {
			t.Errorf("drop %s: %v", backup.Database, err)
		}
	})
	return backup
}

// Requests from before a restore arrive after it, when bob is listed again and,
// for the removal, assigned again.
func TestAssignmentAfterRestore(t *testing.T) {
	for name, restoresDatabase := range map[string]bool{
		"database": true,

		// The database stays, and the requests never reached the forge before.
		"bucket or manifest": false,
	} {
		t.Run(name, func(t *testing.T) {
			live, cfg := newDatabase(t)
			pr := newAssignable(t, live)
			restored := cfg
			_ = live.Close()
			if restoresDatabase {
				// The backup is from before the assignment and its removal.
				restored = backUp(t, cfg)
				live = connect(t, cfg)
				before := newSelfAPI(t, live)
				before.wantAssigned(before.assign("mgt_alice", pr.ID, "assign", "bob"), http.StatusCreated)
				before.want(before.remove("mgt_alice", pr.ID, "remove", "bob"), http.StatusNoContent)
				wantAssignmentCounts(t, live, "before the restore", 0, 2)
				_ = live.Close()
			}

			db := connect(t, restored)
			a := newSelfAPI(t, db)
			assign := func() *http.Request { return a.assign("mgt_alice", pr.ID, "assign", "bob") }
			remove := func() *http.Request { return a.remove("mgt_alice", pr.ID, "remove", "bob") }
			delayedAssign, delayedRemove := assign(), remove()
			intent := delayedAssign.Header.Get("Margit-Write-Intent")

			// The operator deletes the listings and replaces the CSRF key, and bob
			// agrees again with a new consent value.
			exec(t, db, `DELETE FROM margit_collaboration.reviewer_listings`)
			a.useKey(newKey)
			a.want(a.request(http.MethodPost, "mgt_bob", "relist", a.consent("mgt_bob")), http.StatusOK)
			a.wantConflict(delayedAssign, staleIntent)
			wantAssignmentCounts(t, db, "delayed assignment", 0, 0)
			a.wantAssigned(a.assign("mgt_bob", pr.ID, "after", "bob"), http.StatusCreated)
			a.wantConflict(delayedRemove, staleIntent)
			wantAssignmentCounts(t, db, "delayed removal", 1, 1)

			// The old CSRF key lets them through, so the restore needs a new one.
			a.useKey(csrfKey)
			if got := remove().Header.Get("Margit-Write-Intent"); got != intent {
				t.Fatalf("intent value %s, want that of the delayed requests %s", got, intent)
			}
			a.want(remove(), http.StatusNoContent)
			wantAssignmentCounts(t, db, "removal with the old key", 0, 2)
			a.wantAssigned(assign(), http.StatusCreated)
			wantAssignmentCounts(t, db, "assignment with the old key", 1, 3)
		})
	}
}

// A request whose reply was lost can finish with a new intent value and the same
// idempotency key.
func TestAssignmentLostReply(t *testing.T) {
	db, _ := newDatabase(t)
	a := newSelfAPI(t, db)
	pr := newAssignable(t, db)
	assign := func() *http.Request { return a.assign("mgt_alice", pr.ID, "assign", "bob") }
	remove := func() *http.Request { return a.remove("mgt_alice", pr.ID, "remove", "bob") }
	a.wantAssigned(assign(), http.StatusCreated)
	a.want(remove(), http.StatusNoContent)

	a.useKey(csrfKey) // another pod
	a.wantAssigned(assign(), http.StatusCreated)
	a.want(remove(), http.StatusNoContent)

	staleAssign, staleRemove := assign(), remove()
	a.useKey(newKey)
	a.wantConflict(staleAssign, staleIntent)
	a.wantConflict(staleRemove, staleIntent)
	a.wantAssigned(assign(), http.StatusCreated)
	a.want(remove(), http.StatusNoContent)
	wantAssignmentCounts(t, db, "retried", 0, 2)
}
