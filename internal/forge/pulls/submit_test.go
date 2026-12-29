package pulls_test

import (
	"database/sql"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"path"
	"reflect"
	"sync"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	mergesPath   = "/-/api/v1/repos/acme/app/review/merge"
	mergePending = "the merge is pending, so send the same request again later"
	mergeEnded   = "the merge was canceled, so a new merge needs a new Idempotency-Key"
)

// merges answers storage's routes to send, cancel and look up a merge. Like storage, it
// keeps one receipt for each operation.
type merges struct {
	t *testing.T

	mu   sync.Mutex
	held map[string]storageapiv1.MergeReceipt // by operation ID
	sent []storageapiv1.MergeBinding

	// send replaces the answer to a send. It runs without mu.
	send http.HandlerFunc
}

func (s *merges) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Margit-Forge-Client") != forgeCredential {
		s.t.Errorf("%s %s: wrong forge credential", r.Method, r.URL.Path)
	}
	isSend := r.Method == http.MethodPost && r.URL.Path == mergesPath+"s"
	if got := r.Header.Get("Authorization"); isSend != (got == "Bearer "+aliceToken) || !isSend && got != "" {
		s.t.Errorf("%s %s: sent as %q", r.Method, r.URL.Path, got)
	}
	if r.Method == http.MethodGet {
		s.mu.Lock()
		got, ok := s.held[path.Base(r.URL.Path)]
		s.mu.Unlock()
		if !ok {
			refuse(http.StatusNotFound, client.CodeReceiptNotFound)(w, r)
			return
		}
		reply(w, http.StatusOK, got)
		return
	}

	var b storageapiv1.MergeBinding
	if err := json.UnmarshalRead(r.Body, &b); err != nil {
		s.t.Errorf("%s: %v", r.URL.Path, err)
	}
	if !isSend {
		reply(w, http.StatusOK, s.hold(b, receiptCanceled))
		return
	}
	s.mu.Lock()
	s.sent = append(s.sent, b)
	send := s.send
	s.mu.Unlock()
	if send != nil {
		send(w, r)
		return
	}
	reply(w, http.StatusOK, s.hold(b, storageapiv1.Committed))
}

// hold records the outcome, unless there is one, and returns the receipt.
func (s *merges) hold(b storageapiv1.MergeBinding, outcome storageapiv1.MergeReceiptOutcome) storageapiv1.MergeReceipt {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.held[b.OperationId]; !ok {
		s.held[b.OperationId] = receipt(pulls.MergeOperation{Binding: b}, outcome)
	}
	return s.held[b.OperationId]
}

// last returns the binding of the last send.
func (s *merges) last() storageapiv1.MergeBinding {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sent[len(s.sent)-1]
}

// merger is a preflight on a pod with the whole merge route.
type merger struct {
	preflight
	m *merges
}

func newMerger(t *testing.T, db *sql.DB) merger {
	t.Helper()
	x := merger{newPreflight(t, db), &merges{t: t, held: map[string]storageapiv1.MergeReceipt{}}}
	x.a.merges = x.m
	x.a.usePod(db, csrfKey, true)
	return x
}

// sends checks how many merges were sent since the start.
func (x merger) sends(name string, want int) {
	x.a.t.Helper()
	x.m.mu.Lock()
	defer x.m.mu.Unlock()
	if len(x.m.sent) != want {
		x.a.t.Errorf("%s: %d sends, want %d", name, len(x.m.sent), want)
	}
}

// answers checks the status and the message of a refusal.
func (x merger) answers(name string, r *http.Request, status int, message string) {
	x.a.t.Helper()
	if got := x.a.want(r, status)["message"]; got != message {
		x.a.t.Errorf("%s: got %q, want %q", name, got, message)
	}
}

// changesNothing checks that f, which sends retries, changes no row and asks storage for
// no registration.
func (x merger) changesNothing(name string, f func()) {
	x.a.t.Helper()
	before := mergeRows(x.a.t, x.db)
	f()
	x.s.want(name, 0, 0)
	if after := mergeRows(x.a.t, x.db); after != before {
		x.a.t.Errorf("%s: the rows changed from %s to %s", name, before, after)
	}
}

// recover makes one attempt to recover the pending merge.
func (x merger) recover() {
	x.a.t.Helper()
	op := mustPendingOnly(x.a.t, x.db)
	if err := pulls.RecoverMerge(x.a.t.Context(), x.db, x.a.client, forgeCredential, op); err != nil {
		x.a.t.Fatalf("RecoverMerge: %v", err)
	}
}

// Clients distinguish refusals by route, status and the whole message (Spec 14).
func TestHandlerWriteConflicts(t *testing.T) {
	db, _ := newDatabase(t)
	x := newMerger(t, db)
	a := x.a
	a.want(a.comment(aliceToken, "key-1", x.id, x.version, "Why?"), http.StatusCreated)
	for _, r := range []*http.Request{
		a.request(aliceToken, pullsPath, openBody),
		a.comment(aliceToken, "key-1", x.id, x.version, "When?"),
		a.refresh(aliceToken, "key-1", x.id, x.version),
		a.close(aliceToken, "key-1", x.id, x.version),
		x.request("key-1"),
	} {
		x.answers(r.URL.Path, r, http.StatusConflict, reusedKey)
	}

	state := func(version, message string) {
		t.Helper()
		for _, r := range []*http.Request{
			a.refresh(aliceToken, "unused", x.id, version),
			a.close(aliceToken, "unused", x.id, version),
			a.merge(aliceToken, "unused", x.id, version),
		} {
			x.answers(r.URL.Path, r, http.StatusConflict, message)
		}
	}
	a.move()
	_, next := idsOf(t, a.want(a.refresh(aliceToken, "refresh", x.id, x.version), http.StatusCreated))
	state(x.version, "version_id is not the current version of the pull request")
	a.want(a.close(aliceToken, "close", x.id, next), http.StatusOK)
	state(next, "the pull request is already closed")
}

// The merge is sent once, with the binding that is already recorded. Every retry gets the
// answer of the first request and sends nothing, whatever storage would say now.
func TestMerge(t *testing.T) {
	db, _ := newDatabase(t)
	x := newMerger(t, db)
	x.m.send = func(w http.ResponseWriter, r *http.Request) {
		b := x.m.last()
		op, err := pulls.ReplayMerge(r.Context(), db, pulls.MergeRequest{
			Version: pulls.VersionRef{RepositoryID: repo, PullRequestID: x.id, VersionID: x.version},
			Actor:   pulls.Actor{AccountID: alice}, IdempotencyKey: "merge-1",
		})
		if err != nil || op.State != "pending" || !reflect.DeepEqual(op.Binding, b) {
			t.Errorf("sent %+v while the forge held %+v, %v", b, op, err)
		}
		reply(w, http.StatusOK, x.m.hold(b, storageapiv1.Committed))
	}
	first := x.a.want(x.request("merge-1"), http.StatusOK)
	id, version := idsOf(t, first)
	if id != x.id || version != x.version || first["state"] != "merged" {
		t.Errorf("got %v, want the merged pull request", first)
	}
	x.sends("merge", 1)
	wantOperations(t, db, "committed")

	x.a.review = reviewOff
	for name, tok := range map[string]string{"retry": aliceToken, "another login": secondLogin} {
		if got := x.a.want(x.a.merge(tok, "merge-1", x.id, x.version), http.StatusOK); !reflect.DeepEqual(got, first) {
			t.Errorf("%s: got %v, want %v", name, got, first)
		}
	}
	x.answers("another key", x.request("merge-2"), http.StatusConflict, "the pull request is already merged")
	x.answers("close", x.a.close(aliceToken, "close", x.id, x.version), http.StatusConflict, "the pull request is already merged")
	x.sends("retries", 1)
}

// After a lost reply the merge can have committed, so only its receipt decides.
func TestMergeLostReply(t *testing.T) {
	db, _ := newDatabase(t)
	x := newMerger(t, db)
	x.m.send = func(http.ResponseWriter, *http.Request) {
		x.m.hold(x.m.last(), storageapiv1.Committed)
		panic(http.ErrAbortHandler)
	}
	for _, name := range []string{"lost reply", "retry"} {
		x.answers(name, x.request("merge-1"), http.StatusServiceUnavailable, mergePending)
		wantOperations(t, db, "pending")
	}
	x.answers("another login", x.a.merge(secondLogin, "merge-1", x.id, x.version), http.StatusServiceUnavailable, mergePending)
	x.answers("another key", x.request("merge-2"), http.StatusConflict, "a merge of the pull request is pending")
	x.recover()
	if got := x.a.want(x.request("merge-1"), http.StatusOK); got["state"] != "merged" {
		t.Errorf("got %v, want the merged pull request", got)
	}
	x.sends("all requests", 1)
}

// A refusal releases nothing. Recovery cancels the merge after the deadline, and the
// key then never merges, but another one does.
func TestMergeRefused(t *testing.T) {
	db, _ := newDatabase(t)
	x := newMerger(t, db)
	x.m.send = refuse(http.StatusConflict, client.CodeMergeRefused)
	for _, name := range []string{"refused", "retry"} {
		x.answers(name, x.request("merge-1"), http.StatusServiceUnavailable, mergePending)
		wantOperations(t, db, "pending")
	}
	x.answers("close", x.a.close(aliceToken, "close", x.id, x.version), http.StatusConflict, "a merge of the pull request is pending")

	exec(t, db, `UPDATE margit_collaboration.merge_operations SET deadline = now() - interval '1 second'`)
	x.recover()
	for range 2 {
		x.answers("canceled", x.request("merge-1"), http.StatusConflict, mergeEnded)
	}
	x.sends("first key", 1)

	x.m.send = nil
	x.a.want(x.request("merge-2"), http.StatusOK)
	x.answers("first key after the second merge", x.request("merge-1"), http.StatusConflict, mergeEnded)
	x.sends("second key", 2)
}

// A proxy can deliver the merge twice, so it can commit after storage refused one
// delivery.
func TestMergeCommitsAfterRefusal(t *testing.T) {
	db, _ := newDatabase(t)
	x := newMerger(t, db)
	x.m.send = refuse(http.StatusConflict, client.CodeManifestTooLarge)
	x.answers("refused", x.request("merge-1"), http.StatusServiceUnavailable, mergePending)
	x.m.hold(x.m.last(), storageapiv1.Committed)
	x.recover()
	if got := x.a.want(x.request("merge-1"), http.StatusOK); got["state"] != "merged" {
		t.Errorf("got %v, want the merged pull request", got)
	}
	x.sends("all requests", 1)
}

// A cancellation can come before the merge, and storage then answers with its receipt.
func TestMergeCanceledFirst(t *testing.T) {
	db, _ := newDatabase(t)
	x := newMerger(t, db)
	x.m.send = func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, x.m.hold(x.m.last(), receiptCanceled))
	}
	x.answers("canceled", x.request("merge-1"), http.StatusConflict, mergeEnded)
	wantOperations(t, db, string(receiptCanceled))
	if got := mustGet(t, db, x.id); got.State != "open" {
		t.Errorf("got the state %s, want open", got.State)
	}
}

// A pod that stopped after the reservation can have sent the merge, so no retry sends
// it, even if it never left.
func TestMergeStoppedBeforeSend(t *testing.T) {
	db, _ := newDatabase(t)
	x := newMerger(t, db)
	x.a.serveMerge(db, csrfKey)
	x.must(x.request("merge-1"), "pending", 1)
	x.a.usePod(db, csrfKey, true)
	x.answers("retry", x.request("merge-1"), http.StatusServiceUnavailable, mergePending)
	x.sends("retry", 0)
}

// A new CSRF key doesn't detach a retry from the merge that its key reserved. The old
// intent value changes nothing. With a new one, the retry reads the operation without
// asking for the registration again, and gets the outcome that recovery recorded.
func TestMergeStoppedBeforeNewCSRFKey(t *testing.T) {
	db, _ := newDatabase(t)
	x := newMerger(t, db)
	x.a.serveMerge(db, csrfKey)
	op := x.must(x.request("merge-1"), "pending", 1)
	stale := x.request("merge-1")

	x.a.usePod(db, newKey, true)
	x.changesNothing("old value", func() { x.a.wantStale(stale) })
	x.changesNothing("new value", func() {
		x.answers("new value", x.request("merge-1"), http.StatusServiceUnavailable, mergePending)
	})
	if got := mustPendingOnly(t, db).Binding.OperationId; got != op {
		t.Errorf("got the operation %s, want %s", got, op)
	}

	// Storage never got the merge, so recovery cancels it.
	exec(t, db, `UPDATE margit_collaboration.merge_operations SET deadline = now() - interval '1 second'`)
	x.recover()
	x.changesNothing("recovered", func() {
		for range 2 {
			x.answers("recovered", x.request("merge-1"), http.StatusConflict, mergeEnded)
		}
	})
	wantOperations(t, db, string(receiptCanceled))
	x.sends("all requests", 0)
}

// If the forge can't record the receipt, it doesn't acknowledge the merge.
func TestMergeNotRecorded(t *testing.T) {
	db, _ := newDatabase(t)
	x := newMerger(t, db)
	rename := func(from, to string) {
		if _, err := db.ExecContext(t.Context(), "ALTER TABLE margit_collaboration."+from+" RENAME TO "+to); err != nil {
			t.Errorf("rename %s: %v", from, err)
		}
	}
	x.m.send = func(w http.ResponseWriter, _ *http.Request) {
		rename("merge_operations", "hidden")
		reply(w, http.StatusOK, x.m.hold(x.m.last(), storageapiv1.Committed))
	}
	x.answers("not recorded", x.request("merge-1"), http.StatusServiceUnavailable, mergePending)
	rename("hidden", "merge_operations")
	wantOperations(t, db, "pending")
	x.recover()
	x.a.want(x.request("merge-1"), http.StatusOK)
	x.sends("all requests", 1)
}

// Storage's receipt is recorded even if the caller loses read access before the answer.
// The refusal doesn't say what became of the merge, and a retry does once access is back.
func TestMergeLosesRead(t *testing.T) {
	for _, tt := range []struct {
		outcome storageapiv1.MergeReceiptOutcome
		state   string // of the pull request
		retry   func(x merger)
	}{
		{storageapiv1.Committed, "merged", func(x merger) { x.a.want(x.request("merge-1"), http.StatusOK) }},
		{receiptCanceled, "open", func(x merger) {
			x.answers("retry", x.request("merge-1"), http.StatusConflict, mergeEnded)
		}},
	} {
		t.Run(string(tt.outcome), func(t *testing.T) {
			db, _ := newDatabase(t)
			x := newMerger(t, db)
			x.m.send = func(w http.ResponseWriter, _ *http.Request) {
				x.a.mu.Lock()
				x.a.answers["repo"] = refuse(http.StatusNotFound, "")
				x.a.mu.Unlock()
				reply(w, http.StatusOK, x.m.hold(x.m.last(), tt.outcome))
			}
			// The whole message, because a longer one could tell the outcome.
			if got := x.a.want(x.request("merge-1"), http.StatusNotFound)["message"]; got != "repository not found" {
				t.Errorf("lost read access: message %q, want only %q", got, "repository not found")
			}
			wantOperations(t, db, string(tt.outcome))
			if got := mustGet(t, db, x.id); got.State != tt.state {
				t.Errorf("got the state %s, want %s", got.State, tt.state)
			}
			delete(x.a.answers, "repo")
			tt.retry(x)
			x.sends("all requests", 1)
		})
	}
}

// Requests with one key at the same time send one merge.
func TestConcurrentMerge(t *testing.T) {
	db, _ := newDatabase(t)
	x := newMerger(t, db)
	var wg sync.WaitGroup
	for range 8 {
		r := x.request("merge-1")
		wg.Go(func() {
			w := httptest.NewRecorder()
			x.a.handler.ServeHTTP(w, r)
			if w.Code != http.StatusOK && w.Code != http.StatusServiceUnavailable {
				t.Errorf("status %d: %s", w.Code, w.Body)
			}
		})
	}
	wg.Wait()
	x.sends("concurrent requests", 1)
	wantOperations(t, db, "committed")
	x.a.want(x.request("merge-1"), http.StatusOK)
	x.sends("retry", 1)
}

// Each of these reserves nothing, sends nothing and leaves the key free.
func TestMergeNotReserved(t *testing.T) {
	db, _ := newDatabase(t)
	x := newMerger(t, db)
	r := request()
	r.IdempotencyKey = "unregistered"
	unregistered := mustOpen(t, db, r)
	x.refuses("opened without registration", x.a.merge(aliceToken, "merge-1", unregistered.ID, unregistered.Version.ID),
		http.StatusUnprocessableEntity, "the version isn't registered in storage, so it can't be merged", 0)
	x.a.review = reviewOff
	x.refuses("review ended", x.request("merge-1"), http.StatusConflict,
		"storage doesn't confirm the registration of the version, so it can't be merged now", 1)
	x.a.review = reviewOn

	if _, err := pulls.ReplayMerge(t.Context(), db, pulls.MergeRequest{
		Version: pulls.VersionRef{RepositoryID: repo}, Actor: pulls.Actor{AccountID: alice}, IdempotencyKey: "merge-1",
	}); !errors.Is(err, pulls.ErrNotFound) {
		t.Errorf("got %v, want an unused key", err)
	}
	x.sends("refused", 0)
	x.a.want(x.request("merge-1"), http.StatusOK)
	x.sends("merged", 1)
}
