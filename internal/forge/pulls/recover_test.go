package pulls_test

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

var mergeCredential = "forge-1:" + secret

// mergeStorage answers storage's receipt and cancellation routes for one operation.
type mergeStorage struct {
	t  *testing.T
	op pulls.MergeOperation

	mu       sync.Mutex
	held     *storageapiv1.MergeReceipt
	requests []string

	// get and cancel replace the answers of the two routes.
	get, cancel http.HandlerFunc
}

func (s *mergeStorage) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Values("Authorization") != nil || r.Header.Get("Margit-Forge-Client") != mergeCredential {
		s.t.Errorf("%s %s: wrong credentials", r.Method, r.URL.Path)
	}
	const base = "/-/api/v1/repos/acme/app/review/"
	b := s.op.Binding
	var answer http.HandlerFunc
	s.mu.Lock()
	switch r.Method + " " + r.URL.RequestURI() {
	case "GET " + base + "merges/" + b.OperationId + "?repository_id=" + b.RepositoryId:
		s.requests = append(s.requests, "get")
		if answer = s.get; answer == nil {
			answer = s.answerGet
		}
	case "POST " + base + "merge-cancellations":
		s.requests = append(s.requests, "cancel")
		var got storageapiv1.MergeBinding
		if err := json.UnmarshalRead(r.Body, &got); err != nil || !reflect.DeepEqual(got, b) {
			s.t.Errorf("canceled %+v, %v, want %+v", got, err, b)
		}
		if answer = s.cancel; answer == nil {
			answer = s.answerCancel
		}
	default:
		s.t.Errorf("unexpected request %s %s", r.Method, r.URL.RequestURI())
		answer = refuse(http.StatusNotFound, "")
	}
	s.mu.Unlock()
	answer(w, r)
}

func (s *mergeStorage) answerGet(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held == nil {
		refuse(http.StatusNotFound, client.CodeReceiptNotFound)(w, r)
		return
	}
	reply(w, http.StatusOK, s.held)
}

func (s *mergeStorage) answerCancel(w http.ResponseWriter, _ *http.Request) {
	s.hold(receiptCanceled)
	s.mu.Lock()
	defer s.mu.Unlock()
	reply(w, http.StatusOK, s.held)
}

// hold records the outcome, unless there is one.
func (s *mergeStorage) hold(outcome storageapiv1.MergeReceiptOutcome) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held == nil {
		got := receipt(s.op, outcome)
		s.held = &got
	}
}

// want checks the requests since the last call.
func (s *mergeStorage) want(name, requests string) {
	s.t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if got := strings.Join(s.requests, " "); got != requests {
		s.t.Errorf("%s: requests %q, want %q", name, got, requests)
	}
	s.requests = nil
}

func newMergeStorage(t *testing.T, op pulls.MergeOperation) (*mergeStorage, *client.Client) {
	t.Helper()
	s := &mergeStorage{t: t, op: op}
	srv := httptest.NewTLSServer(s)
	t.Cleanup(srv.Close)
	return s, client.New(srv.URL, func(context.Context) (string, error) {
		t.Error("the token source ran")
		return dispatchToken, nil
	}, srv.Client())
}

func dropped(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }

// receiptOperation returns a pending merge that is in no database.
func receiptOperation() pulls.MergeOperation {
	r := fastForward()
	return pulls.MergeOperation{Org: "acme", Repo: "app", State: "pending", Binding: storageapiv1.MergeBinding{
		OperationId: "01JM0000000000000000000001", RequestDigest: strings.Repeat("0123456789abcdef", 6),
		Marker: marker, ForgeClientId: "forge-1",
		RepositoryId: repo, PullRequestId: "01JM0000000000000000000002", VersionId: "01JM0000000000000000000003",
		SourceRefRaw: []byte(r.SourceRef), TargetRefRaw: []byte(r.TargetRef),
		SourceOid: r.SourceOID, TargetOid: r.TargetOID, MergeBase: r.MergeBaseOID,
		ActorAccountId: bob, ActorSubject: issuer + "bob\x00\\000",
	}}
}

// Only storage's own statement that it has no receipt leads to a cancellation, and
// only after the deadline. No database is needed here.
func TestStoredReceipt(t *testing.T) {
	op := receiptOperation()
	other := receipt(op, storageapiv1.Committed)
	other.Binding.VersionId = "01JM0000000000000000000004"
	mismatched := func(w http.ResponseWriter, _ *http.Request) { reply(w, http.StatusOK, other) }
	malformed := func(w http.ResponseWriter, _ *http.Request) { reply(w, http.StatusOK, struct{}{}) }

	const early, late = "get", "get cancel"
	for name, tt := range map[string]struct {
		held        storageapiv1.MergeReceiptOutcome
		get, cancel http.HandlerFunc
		early       storageapiv1.MergeReceiptOutcome // "" for an error
		late        storageapiv1.MergeReceiptOutcome
		requests    string // after the deadline
	}{
		"committed":                 {held: storageapiv1.Committed, early: storageapiv1.Committed, late: storageapiv1.Committed, requests: early},
		"canceled":                  {held: receiptCanceled, early: receiptCanceled, late: receiptCanceled, requests: early},
		"no receipt":                {late: receiptCanceled, requests: late},
		"committed before cancel":   {held: storageapiv1.Committed, get: refuse(http.StatusNotFound, client.CodeReceiptNotFound), late: storageapiv1.Committed, requests: late},
		"404 without the code":      {get: refuse(http.StatusNotFound, ""), requests: early},
		"code of another status":    {get: refuse(http.StatusConflict, client.CodeReceiptNotFound), requests: early},
		"no review index":           {get: refuse(http.StatusConflict, ""), requests: early},
		"credential refused":        {get: refuse(http.StatusUnauthorized, ""), requests: early},
		"repository refused":        {get: refuse(http.StatusForbidden, ""), requests: early},
		"unreadable index":          {get: refuse(http.StatusInternalServerError, ""), requests: early},
		"timeout in storage":        {get: refuse(http.StatusServiceUnavailable, ""), requests: early},
		"no answer":                 {get: dropped, requests: early},
		"malformed receipt":         {get: malformed, requests: early},
		"receipt of another merge":  {get: mismatched, requests: early},
		"cancel refused":            {cancel: refuse(http.StatusConflict, client.CodeMergeRefused), requests: late},
		"cancel at the cap":         {cancel: refuse(http.StatusConflict, client.CodeManifestTooLarge), requests: late},
		"cancel, reused ID":         {cancel: refuse(http.StatusConflict, client.CodeOperationReused), requests: late},
		"cancel, lost races":        {cancel: refuse(http.StatusConflict, client.CodeMergeConflict), requests: late},
		"cancel, unknown outcome":   {cancel: refuse(http.StatusServiceUnavailable, client.CodeOutcomeUnknown), requests: late},
		"cancel, no answer":         {cancel: dropped, requests: late},
		"cancel, malformed receipt": {cancel: malformed, requests: late},
		"cancel, another merge":     {cancel: mismatched, requests: late},
	} {
		t.Run(name, func(t *testing.T) {
			s, c := newMergeStorage(t, op)
			s.get, s.cancel = tt.get, tt.cancel
			if tt.held != "" {
				s.hold(tt.held)
			}
			check := func(when string, expired bool, outcome storageapiv1.MergeReceiptOutcome) {
				t.Helper()
				got, err := pulls.StoredReceipt(op, t.Context(), c, mergeCredential, expired)
				if outcome == "" {
					if got != nil || err == nil {
						t.Fatalf("%s: got %+v, %v, want an error", when, got, err)
					}
					for _, secret := range []string{secret, "sentinel", op.Binding.OperationId} {
						if strings.Contains(err.Error(), secret) {
							t.Errorf("%s: %q in the error %v", when, secret, err)
						}
					}
					return
				}
				if err != nil || !reflect.DeepEqual(*got, receipt(op, outcome)) {
					t.Errorf("%s: got %+v, %v, want %s", when, got, err, outcome)
				}
			}
			check("before the deadline", false, tt.early)
			s.want("before the deadline", early)
			check("after the deadline", true, tt.late)
			s.want("after the deadline", tt.requests)
		})
	}

	t.Run("other forge client", func(t *testing.T) {
		s, c := newMergeStorage(t, op)
		if _, err := pulls.StoredReceipt(op, t.Context(), c, "forge-2:"+secret, true); !errors.Is(err, client.ErrReceiptRequest) {
			t.Errorf("got %v, want ErrReceiptRequest", err)
		}
		s.want("other forge client", "")
	})
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A slow lookup takes no time from the cancellation after it, and each of the two ends
// at its own limit.
func TestReceiptTimeouts(t *testing.T) {
	op := receiptOperation()
	const never = 24 * time.Hour
	for name, tt := range map[string]struct {
		get, cancel time.Duration // until storage answers
		requests    string
		want        error
		took        time.Duration
	}{
		"both slow":          {get: 80 * time.Second, cancel: 200 * time.Second, requests: "GET POST", took: 280 * time.Second},
		"lookup hangs":       {get: never, requests: "GET", want: context.DeadlineExceeded, took: 90 * time.Second},
		"cancellation hangs": {get: 80 * time.Second, cancel: never, requests: "GET POST", want: context.DeadlineExceeded, took: 320 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var requests []string
				c := client.New("https://storage.example", func(context.Context) (string, error) { return "", nil }, &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
					requests = append(requests, r.Method)
					delay, answer := tt.get, refuse(http.StatusNotFound, client.CodeReceiptNotFound)
					if r.Method == http.MethodPost {
						delay = tt.cancel
						answer = func(w http.ResponseWriter, _ *http.Request) { reply(w, http.StatusOK, receipt(op, receiptCanceled)) }
					}
					select {
					case <-time.After(delay):
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
					w := httptest.NewRecorder()
					answer(w, r)
					return w.Result(), nil
				})})
				began := time.Now()
				got, err := pulls.StoredReceipt(op, t.Context(), c, mergeCredential, true)
				if !errors.Is(err, tt.want) || (err == nil) != (got != nil) {
					t.Errorf("got %+v, %v, want the error %v", got, err, tt.want)
				}
				if took := time.Since(began); took != tt.took {
					t.Errorf("took %v, want %v", took, tt.took)
				}
				if sent := strings.Join(requests, " "); sent != tt.requests {
					t.Errorf("sent %q, want %q", sent, tt.requests)
				}
			})
		})
	}
}

// recovery is a reserved merge and its storage. It passes on only the two IDs, as if
// the forge had restarted.
type recovery struct {
	*mergeStorage
	db  *sql.DB
	pr  pulls.PullRequest
	run func(*sql.DB) error
}

func newRecovery(t *testing.T, db *sql.DB) recovery {
	t.Helper()
	pr := mustOpenFastForward(t, db)
	s, c := newMergeStorage(t, mustReserveMerge(t, db, merging(pr)))
	ids := pulls.MergeOperation{Binding: storageapiv1.MergeBinding{RepositoryId: repo, OperationId: s.op.Binding.OperationId}}
	return recovery{s, db, pr, func(db *sql.DB) error {
		return pulls.RecoverMerge(t.Context(), db, c, mergeCredential, ids)
	}}
}

// expire can run in a handler, so it doesn't end the test.
func (x recovery) expire() {
	x.t.Helper()
	if _, err := x.db.ExecContext(x.t.Context(), `
UPDATE margit_collaboration.merge_operations SET deadline = now() - interval '1 second'`); err != nil {
		x.t.Errorf("expire: %v", err)
	}
}

// settles runs a recovery that ends the operation, and a second one that sends nothing.
func (x recovery) settles(requests, state, outcome string) {
	x.t.Helper()
	if err := x.run(x.db); err != nil {
		x.t.Fatalf("RecoverMerge: %v", err)
	}
	x.want("recovery", requests)
	if got := mustGet(x.t, x.db, x.pr.ID); got.State != state || got.Version != x.pr.Version {
		x.t.Errorf("got %+v, want it %s at %+v", got, state, x.pr.Version)
	}
	wantOperations(x.t, x.db, outcome)
	if err := x.run(x.db); err != nil {
		x.t.Errorf("again: %v", err)
	}
	x.want("again", "")
}

// stays runs a recovery that fails with a code of storage and changes no row.
func (x recovery) stays(name, requests, code string) {
	x.t.Helper()
	before := mergeRows(x.t, x.db)
	err := x.run(x.db)
	if e, ok := errors.AsType[*client.Error](err); err == nil || code != "" && (!ok || e.Code != code) {
		x.t.Errorf("%s: got %v, want the code %q", name, err, code)
	}
	x.want(name, requests)
	if after := mergeRows(x.t, x.db); after != before {
		x.t.Errorf("%s: the rows changed from %s to %s", name, before, after)
	}
}

func TestRecoverMerge(t *testing.T) {
	const canceled = string(receiptCanceled)
	t.Run("committed", func(t *testing.T) {
		db, _ := newDatabase(t)
		x := newRecovery(t, db)
		x.stays("before the merge", "get", client.CodeReceiptNotFound)
		x.hold(storageapiv1.Committed)
		x.settles("get", "merged", "committed")
	})
	t.Run("canceled after the deadline", func(t *testing.T) {
		db, _ := newDatabase(t)
		x := newRecovery(t, db)
		x.stays("before the deadline", "get", client.CodeReceiptNotFound)
		x.expire()
		x.settles("get cancel", "open", canceled)
	})
	t.Run("merge before the cancellation", func(t *testing.T) {
		db, _ := newDatabase(t)
		x := newRecovery(t, db)
		x.expire()
		x.cancel = func(w http.ResponseWriter, r *http.Request) {
			x.hold(storageapiv1.Committed)
			x.answerCancel(w, r)
		}
		x.settles("get cancel", "merged", "committed")
	})

	// The cancellation needs a lookup that began after the deadline.
	t.Run("deadline during the lookup", func(t *testing.T) {
		db, _ := newDatabase(t)
		x := newRecovery(t, db)
		x.get = func(w http.ResponseWriter, r *http.Request) {
			x.expire()
			x.answerGet(w, r)
		}
		if err := x.run(db); err == nil {
			t.Error("got no error")
		}
		x.want("deadline during the lookup", "get")
		wantOperations(t, db, "pending")
		x.settles("get cancel", "open", canceled)
	})
	t.Run("lost reply to the cancellation", func(t *testing.T) {
		db, _ := newDatabase(t)
		x := newRecovery(t, db)
		x.expire()
		x.cancel = func(http.ResponseWriter, *http.Request) {
			x.hold(receiptCanceled)
			panic(http.ErrAbortHandler)
		}
		x.stays("lost reply", "get cancel", "")
		x.settles("get", "open", canceled)
	})

	// Storage refuses every cancellation after a restore and records no new receipt,
	// so only one that the restore kept can settle the merge.
	t.Run("restored without the receipt", func(t *testing.T) {
		db, _ := newDatabase(t)
		x := newRecovery(t, db)
		x.expire()
		x.cancel = refuse(http.StatusConflict, client.CodeMergeRefused)
		for range 2 {
			x.stays("restored", "get cancel", client.CodeMergeRefused)
		}
	})
	t.Run("restored with the receipt", func(t *testing.T) {
		db, _ := newDatabase(t)
		x := newRecovery(t, db)
		x.expire()
		x.hold(storageapiv1.Committed)
		x.cancel = refuse(http.StatusConflict, client.CodeMergeRefused)
		x.settles("get", "merged", "committed")
	})

	// Success covers only the named operation, and a later one stays pending.
	t.Run("during a later merge", func(t *testing.T) {
		db, _ := newDatabase(t)
		x := newRecovery(t, db)
		x.expire()
		x.settles("get cancel", "open", canceled)
		r := merging(x.pr)
		r.IdempotencyKey = "merge-2"
		mustReserveMerge(t, db, r)
		before := mergeRows(t, db)
		if err := x.run(db); err != nil {
			t.Errorf("RecoverMerge: %v", err)
		}
		x.want("during a later merge", "")
		if got := mustGet(t, db, x.pr.ID); got.State != "merging" {
			t.Errorf("got the state %s, want merging", got.State)
		}
		if after := mergeRows(t, db); after != before {
			t.Errorf("the rows changed from %s to %s", before, after)
		}
	})

	// Another pod can settle the operation while this one waits for storage.
	t.Run("two pods", func(t *testing.T) {
		db, _ := newDatabase(t)
		x := newRecovery(t, db)
		x.expire()
		x.cancel = func(w http.ResponseWriter, r *http.Request) {
			x.hold(receiptCanceled)
			if err := pulls.SettleMerge(t.Context(), db, receipt(x.op, receiptCanceled)); err != nil {
				t.Errorf("other pod: %v", err)
			}
			x.answerCancel(w, r)
		}
		x.settles("get cancel", "open", canceled)
	})
	t.Run("unknown operation", func(t *testing.T) {
		db, _ := newDatabase(t)
		x := newRecovery(t, db)
		exec(t, db, `DELETE FROM margit_collaboration.idempotency_keys WHERE merge_operation_id IS NOT NULL`)
		exec(t, db, `DELETE FROM margit_collaboration.merge_operations`)
		if err := x.run(db); !errors.Is(err, pulls.ErrNotFound) {
			t.Errorf("got %v, want ErrNotFound", err)
		}
		x.want("unknown operation", "")
	})
}
