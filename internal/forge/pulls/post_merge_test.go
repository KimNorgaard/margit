package pulls_test

import (
	"context"
	"crypto/sha512"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

var (
	formActor  = pulls.Actor{AccountID: alice, Subject: issuer + "alice"}
	otherLogin = pulls.Actor{AccountID: alice, Subject: issuer + "alice-cli"}
)

// keyDigest is the digest that the forge stores with an idempotency key. Stored ones
// outlive a release, so the tests compute it themselves.
func keyDigest(fields ...string) []byte {
	sum := sha512.Sum384([]byte(strings.Join(fields, "\x00")))
	return sum[:]
}

func mergePost(pull, version, key string) pulls.MergePost {
	return pulls.MergePost(closePost(pull, version, key))
}

// browserMerger is a pod with the merge route of the API and the web UI's merge form.
type browserMerger struct {
	merger
}

func newBrowserMerger(t *testing.T, db *sql.DB) browserMerger {
	t.Helper()
	return browserMerger{newMerger(t, db)}
}

// post sends p as tok. Storage may get no request to merge, to cancel, for a receipt or
// for a ticket.
func (x browserMerger) post(tok string, p pulls.MergePost) error {
	x.a.t.Helper()
	x.a.merges = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		x.a.t.Errorf("the form sent %s %s", r.Method, r.URL.Path)
		refuse(http.StatusConflict, client.CodeMergeRefused)(w, r)
	})
	defer func() { x.a.merges = x.m }()
	return pulls.PostMerge(x.a.t.Context(), x.db, x.a.client.WithToken(tok), x.a.forge, p)
}

func (x browserMerger) mustPost(tok, key string, lookups int) {
	x.a.t.Helper()
	if err := x.post(tok, mergePost(x.id, x.version, key)); err != nil {
		x.a.t.Fatalf("PostMerge: %v", err)
	}
	x.s.want(key, lookups, 0)
}

// refusesPost checks that p gets status and changes no row, for another reason than a
// pending merge.
func (x browserMerger) refusesPost(name string, p pulls.MergePost, status, lookups int) {
	x.a.t.Helper()
	if err := x.postRefused(name, p, status, lookups); errors.Is(err, pulls.ErrMerging) {
		x.a.t.Errorf("%s: got %v, want another reason than a pending merge", name, err)
	}
}

func (x browserMerger) refusesPending(name string, p pulls.MergePost) {
	x.a.t.Helper()
	if err := x.postRefused(name, p, http.StatusConflict, 0); !errors.Is(err, pulls.ErrMerging) {
		x.a.t.Errorf("%s: got %v, want ErrMerging", name, err)
	}
}

func (x browserMerger) postRefused(name string, p pulls.MergePost, status, lookups int) error {
	x.a.t.Helper()
	before := mergeRows(x.a.t, x.db)
	err := x.post(aliceToken, p)
	wantNothingShown(x.a.t, false, err, status)
	x.s.want(name, lookups, 0)
	if after := mergeRows(x.a.t, x.db); after != before {
		x.a.t.Errorf("%s: the rows changed from %s to %s", name, before, after)
	}
	return err
}

// wantConfirmable checks whether actor can confirm the pending merge.
func (x browserMerger) wantConfirmable(name string, actor pulls.Actor, want bool) {
	x.a.t.Helper()
	got, err := pulls.PendingBrowserMerge(x.a.t.Context(), x.db, repo, x.id, actor)
	if want {
		if op := mustPendingOnly(x.a.t, x.db); err != nil || !reflect.DeepEqual(got, op) {
			x.a.t.Errorf("%s: got %+v, %v, want %+v", name, got, err, op)
		}
		return
	}
	if !errors.Is(err, pulls.ErrNotFound) || !reflect.ValueOf(got).IsZero() {
		x.a.t.Errorf("%s: got %+v, %v, want ErrNotFound", name, got, err)
	}
}

func (x browserMerger) expire() {
	x.a.t.Helper()
	exec(x.a.t, x.db, `UPDATE margit_collaboration.merge_operations SET deadline = now() - interval '1 second' WHERE state = 'pending'`)
}

// The form reserves the merge as the visitor and sends nothing. A retry changes
// nothing, whatever storage would say now.
func TestPostMerge(t *testing.T) {
	db, _ := newDatabase(t)
	x := newBrowserMerger(t, db)
	x.mustPost(aliceToken, "form-1", 1)

	op := mustPendingOnly(t, db)
	if b := op.Binding; op.Org != "acme" || op.Repo != "app" || b.RepositoryId != repo || b.PullRequestId != x.id || b.VersionId != x.version ||
		b.ForgeClientId != "forge" || b.Marker != marker || b.ActorAccountId != alice || b.ActorSubject != formActor.Subject {
		t.Errorf("reserved %+v", op)
	}
	if got := mustGet(t, db, x.id); got.State != "merging" {
		t.Errorf("got the state %s, want merging", got.State)
	}
	var digest []byte
	if err := db.QueryRowContext(t.Context(), `
SELECT request_digest FROM margit_collaboration.idempotency_keys WHERE merge_operation_id = $1`, op.Binding.OperationId).Scan(&digest); err != nil {
		t.Fatal(err)
	}
	if want := keyDigest("browser-merge", x.id, x.version); !reflect.DeepEqual(digest, want) {
		t.Errorf("the digest of the key is %x, want %x", digest, want)
	}

	x.a.review = reviewOff
	before := mergeRows(t, db)
	x.mustPost(aliceToken, "form-1", 0)
	x.mustPost(secondLogin, "form-1", 0)
	x.wantConfirmable("reserving login", formActor, true)
	x.wantConfirmable("another login", otherLogin, false)
	if after := mergeRows(t, db); after != before {
		t.Errorf("the rows changed from %s to %s", before, after)
	}
	x.refusesPending("another key", mergePost(x.id, x.version, "form-2"))

	x.a.want(x.a.close(aliceToken, "close", x.id, x.version), http.StatusConflict)
	mustSettle(t, db, receipt(op, storageapiv1.Committed))
	x.mustPost(aliceToken, "form-1", 0)
	x.wantConfirmable("committed", formActor, false)
	x.sends("all requests", 0)
}

// Neither the API nor the form continues or repeats a merge of the other, whether it is
// pending or was canceled.
func TestPostMergeOtherKind(t *testing.T) {
	t.Run("form first", func(t *testing.T) {
		db, _ := newDatabase(t)
		x := newBrowserMerger(t, db)
		x.mustPost(aliceToken, "key-1", 1)
		op := mustPendingOnly(t, db)
		x.refuses("pending", x.request("key-1"), http.StatusConflict, "used for another request", 0)
		x.refuses("another key", x.request("key-2"), http.StatusConflict, "a merge of the pull request is pending", 0)
		mustSettle(t, db, receipt(op, receiptCanceled))
		x.refuses("canceled", x.request("key-1"), http.StatusConflict, "used for another request", 0)
		x.sends("API with the key of the form", 0)
	})
	t.Run("API first", func(t *testing.T) {
		db, _ := newDatabase(t)
		x := newBrowserMerger(t, db)
		x.m.send = refuse(http.StatusConflict, client.CodeMergeRefused)
		x.answers("API", x.request("key-1"), http.StatusServiceUnavailable, mergePending)
		x.s.want("API", 1, 0)
		op := mustPendingOnly(t, db)
		x.wantConfirmable("reserved by the API", formActor, false)
		x.refusesPost("pending", mergePost(x.id, x.version, "key-1"), http.StatusConflict, 0)
		x.refusesPending("another key", mergePost(x.id, x.version, "key-2"))
		x.answers("API retry", x.request("key-1"), http.StatusServiceUnavailable, mergePending)
		mustSettle(t, db, receipt(op, receiptCanceled))
		x.refusesPost("canceled", mergePost(x.id, x.version, "key-1"), http.StatusConflict, 0)
		wantOperations(t, db, string(receiptCanceled))
		x.sends("all requests", 1)
	})
	t.Run("other operations", func(t *testing.T) {
		db, _ := newDatabase(t)
		x := newBrowserMerger(t, db)
		x.refusesPost("key of the open", mergePost(x.id, x.version, "setup"), http.StatusConflict, 0)
		x.mustPost(aliceToken, "key-1", 1)
		x.refuses("close", x.a.close(aliceToken, "key-1", x.id, x.version), http.StatusConflict, "used for another request", 0)
	})
}

// Recovery ends a merge that nobody confirmed. Its key is used up, and a new one
// reserves another operation.
func TestPostMergeRecovered(t *testing.T) {
	db, _ := newDatabase(t)
	x := newBrowserMerger(t, db)
	x.mustPost(aliceToken, "form-1", 1)
	first := mustPendingOnly(t, db)

	x.expire()
	x.wantConfirmable("after the deadline", formActor, false)
	x.mustPost(aliceToken, "form-1", 0)
	x.recover()
	wantOperations(t, db, string(receiptCanceled))
	x.wantConfirmable("canceled", formActor, false)
	x.refusesPost("canceled", mergePost(x.id, x.version, "form-1"), http.StatusConflict, 0)

	x.mustPost(aliceToken, "form-2", 1)
	second := mustPendingOnly(t, db)
	if second.Binding.OperationId == first.Binding.OperationId {
		t.Error("the new key returned the canceled operation")
	}
	x.wantConfirmable("second merge", formActor, true)
	x.refusesPost("first key during the second merge", mergePost(x.id, x.version, "form-1"), http.StatusConflict, 0)

	// Storage's page committed the merge, and the forge learns it only from the receipt.
	x.m.hold(second.Binding, storageapiv1.Committed)
	x.recover()
	if got := mustGet(t, db, x.id); got.State != "merged" {
		t.Errorf("got the state %s, want merged", got.State)
	}
	x.sends("all requests", 0)
}

func TestPendingBrowserMergeScope(t *testing.T) {
	db, _ := newDatabase(t)
	x := newBrowserMerger(t, db)
	x.wantConfirmable("no merge", formActor, false)
	x.mustPost(aliceToken, "form-1", 1)
	x.wantConfirmable("reserved", formActor, true)
	x.wantConfirmable("another account", pulls.Actor{AccountID: bob, Subject: formActor.Subject}, false)
	for name, ids := range map[string][2]string{"another repository": {otherRepo, x.id}, "another pull request": {repo, x.version}} {
		if got, err := pulls.PendingBrowserMerge(t.Context(), db, ids[0], ids[1], formActor); !errors.Is(err, pulls.ErrNotFound) || !reflect.ValueOf(got).IsZero() {
			t.Errorf("%s: got %+v, %v, want ErrNotFound", name, got, err)
		}
	}

	// A digest for another version isn't that of this merge's form.
	exec(t, db, `UPDATE margit_collaboration.idempotency_keys SET request_digest = $1 WHERE merge_operation_id IS NOT NULL`,
		keyDigest("browser-merge", x.id, x.id))
	x.wantConfirmable("digest of another version", formActor, false)

	_ = db.Close()
	if _, err := pulls.PendingBrowserMerge(t.Context(), db, repo, x.id, formActor); err == nil || errors.Is(err, pulls.ErrNotFound) {
		t.Errorf("without a database: got %v, want another error than ErrNotFound", err)
	}
}

// The transaction of the lookup starts before the deadline and then waits for a migrator
// until the deadline has passed.
func TestPendingBrowserMergeWaitsPastDeadline(t *testing.T) {
	db, _ := newDatabase(t)
	x := newBrowserMerger(t, db)
	x.mustPost(aliceToken, "form-1", 1)

	release := holding(t, db, `SELECT pg_advisory_xact_lock(x'6d61726769740001'::bigint)`) // collabdb's lockKey
	type result struct {
		op  pulls.MergeOperation
		err error
	}
	done := make(chan result, 1)
	go func() {
		op, err := pulls.PendingBrowserMerge(t.Context(), db, repo, x.id, formActor)
		done <- result{op, err}
	}()
	waitForLocks(t, db, 1)

	// This deadline is after the start of the waiting transaction.
	exec(t, db, `UPDATE margit_collaboration.merge_operations SET deadline = clock_timestamp()`)
	release()
	if got := <-done; !errors.Is(got.err, pulls.ErrNotFound) || !reflect.ValueOf(got.op).IsZero() {
		t.Errorf("got %+v, %v, want ErrNotFound", got.op, got.err)
	}
}

// Nothing is reserved unless storage confirms the registration now and the visitor can
// still write after that.
func TestPostMergeNotReserved(t *testing.T) {
	db, _ := newDatabase(t)
	x := newBrowserMerger(t, db)
	p := mergePost(x.id, x.version, "form-1")

	x.a.review = reviewOff // As after a restore.
	x.refusesPost("unconfirmed", p, http.StatusConflict, 1)
	x.a.review = reviewOn

	// second runs f in place of the second check of write access, after storage's answer.
	second := func(f func() (string, error)) pulls.MergePost {
		checks, p := 0, p
		p.WriteAccess = func(context.Context) (string, error) {
			if checks++; checks == 2 {
				return f()
			}
			return repo, nil
		}
		return p
	}
	x.refusesPost("write access lost", second(func() (string, error) {
		return "", fmt.Errorf("%w: %w", client.ErrWriteDenied, &client.Error{StatusCode: http.StatusForbidden, Message: "sentinel"})
	}), http.StatusForbidden, 1)

	x.a.forge = ""
	x.refusesPost("no credential", p, http.StatusServiceUnavailable, 0)
	x.a.forge = forgeCredential

	unregistered := request()
	unregistered.IdempotencyKey = "unregistered"
	pr := mustOpen(t, db, unregistered)
	x.refusesPost("not registered", mergePost(pr.ID, pr.Version.ID, "form-1"), http.StatusUnprocessableEntity, 0)
	x.refusesPost("unknown version", mergePost(x.id, repo, "form-1"), http.StatusNotFound, 0)

	// The reservation stays when the visitor can't read its answer, and a retry gets it.
	wantNothingShown(t, false, x.post(aliceToken, second(func() (string, error) {
		x.a.mu.Lock()
		defer x.a.mu.Unlock()
		x.a.answers["repo"] = refuse(http.StatusNotFound, "")
		return repo, nil
	})), http.StatusNotFound)
	x.s.want("read access lost", 1, 0)
	wantOperations(t, db, "pending")
	delete(x.a.answers, "repo")
	x.mustPost(aliceToken, "form-1", 0)

	mustSettle(t, db, receipt(mustPendingOnly(t, db), receiptCanceled))
	mustClose(t, db, closing(mustGet(t, db, x.id)))
	x.refusesPost("closed", mergePost(x.id, x.version, "form-2"), http.StatusConflict, 0)
	x.sends("all requests", 0)
}

// Storage is sure to refuse a merge that isn't a fast-forward, so the form reserves none,
// keeps its key free and asks storage for no registration. The API still reserves one.
func TestPostMergeNotFastForward(t *testing.T) {
	base, other := strings.Repeat("3", 40), strings.Repeat("7", 40)
	for name, tips := range map[string]struct{ source, target string }{
		"diverged":               {strings.Repeat("1", 40), other},
		"target contains source": {base, other},
		"equal tips":             {base, base},
	} {
		t.Run(name, func(t *testing.T) {
			db, _ := newDatabase(t)
			x := newBrowserMerger(t, db)
			allowed := x
			x.a.branches[topic], x.a.branches[main] = tips.source, tips.target
			x.id, x.version = x.a.openAlice("impossible")
			x.s.want("open", 0, 1)

			p := mergePost(x.id, x.version, "form-1")
			for range 2 {
				x.refusesPost("form", p, http.StatusUnprocessableEntity, 0)
			}

			// The refusal tells about the pull request, so it needs read access until the end.
			lost := p
			lost.WriteAccess = func(context.Context) (string, error) {
				x.a.mu.Lock()
				defer x.a.mu.Unlock()
				x.a.answers["repo"] = refuse(http.StatusNotFound, "")
				return repo, nil
			}
			x.refusesPost("read access lost", lost, http.StatusNotFound, 0)
			delete(x.a.answers, "repo")

			allowed.mustPost(aliceToken, "form-1", 1)

			x.m.send = refuse(http.StatusConflict, client.CodeMergeRefused)
			x.answers("API", x.request("api-1"), http.StatusServiceUnavailable, mergePending)
			x.s.want("API", 1, 0)
		})
	}
}

// A key that has a merge gets the state of that merge, also if the version now looks as if
// it could never be merged.
func TestPostMergeReplayNotFastForward(t *testing.T) {
	db, _ := newDatabase(t)
	x := newBrowserMerger(t, db)
	x.mustPost(aliceToken, "form-1", 1)
	op := mustPendingOnly(t, db)
	exec(t, db, `UPDATE margit_collaboration.pull_request_versions SET merge_base_oid = repeat('9', 40)`)

	x.mustPost(aliceToken, "form-1", 0)
	x.refusesPending("another key", mergePost(x.id, x.version, "form-2"))
	mustSettle(t, db, receipt(op, receiptCanceled))
	x.refusesPost("canceled", mergePost(x.id, x.version, "form-1"), http.StatusConflict, 0)
	x.refusesPost("new key", mergePost(x.id, x.version, "form-2"), http.StatusUnprocessableEntity, 0)
}

// Nothing here reaches the database, which is nil.
func TestPostMergeRefused(t *testing.T) {
	storageError := func(status int) error { return &client.Error{StatusCode: status, Message: "sentinel"} }
	for name, tt := range map[string]struct {
		tok    string
		id     string // from the write check, or "" for repo
		write  error
		change func(*pulls.MergePost)
		status int
	}{
		"token refused":      {tok: "mgt_unknown", status: 401},
		"service account":    {tok: "mgt_ci", status: 403},
		"write denied":       {write: fmt.Errorf("%w: %w", client.ErrWriteDenied, storageError(403)), status: 403},
		"session ended":      {write: storageError(401), status: 401},
		"wrong forge secret": {write: storageError(403), status: 503},
		"another repository": {id: otherRepo, status: 503},
		"malformed version":  {change: func(p *pulls.MergePost) { p.VersionID = "x" }, status: 422},
		"no key":             {change: func(p *pulls.MergePost) { p.IdempotencyKey = "" }, status: 422},
		"malformed pull":     {change: func(p *pulls.MergePost) { p.PullRequestID = "x" }, status: 404},
	} {
		t.Run(name, func(t *testing.T) {
			_, c := newStorage(t)
			if tt.tok == "" {
				tt.tok = "mgt_alice"
			}
			p := mergePost(repo, repo, "form-1")
			p.WriteAccess = func(context.Context) (string, error) {
				if tt.id != "" {
					return tt.id, nil
				}
				return repo, tt.write
			}
			if tt.change != nil {
				tt.change(&p)
			}
			wantNothingShown(t, false, pulls.PostMerge(t.Context(), nil, c.WithToken(tt.tok), forgeCredential, p), tt.status)
		})
	}

	// An error from Confirm stops everything after it and comes back as it is.
	refused := errors.New("not this form")
	p := mergePost(repo, repo, "form-1")
	p.Confirm = func(accountID, repositoryID string) error {
		if accountID != alice || repositoryID != repo {
			t.Errorf("confirm got %s and %s", accountID, repositoryID)
		}
		return refused
	}
	p.WriteAccess = func(context.Context) (string, error) {
		t.Error("write access checked for a refused form")
		return repo, nil
	}
	_, c := newStorage(t)
	if err := pulls.PostMerge(t.Context(), nil, c.WithToken("mgt_alice"), forgeCredential, p); !errors.Is(err, refused) {
		t.Errorf("got %v, want the error from Confirm", err)
	}
}
