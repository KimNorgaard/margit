package pulls_test

import (
	"context"
	"maps"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/internal/forge/pulls"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// observedMerger is a merger that counts the results of its merges.
type observedMerger struct {
	merger
	ctx context.Context

	mu  sync.Mutex
	got map[string]int
	age time.Duration // of the last settled merge

	took time.Duration // by the last request
}

func newObservedMerger(t *testing.T) *observedMerger {
	t.Helper()
	db, _ := newDatabase(t)
	x := &observedMerger{merger: newMerger(t, db), got: map[string]int{}}
	x.ctx = pulls.WithMergeObserver(t.Context(), pulls.MergeObserver{
		Request: func(result string, took time.Duration) {
			x.count("request " + result)
			x.mu.Lock()
			defer x.mu.Unlock()
			x.took = took
		},
		Settled: func(result string, age time.Duration) {
			x.count("settled " + result)
			x.mu.Lock()
			defer x.mu.Unlock()
			x.age = age
		},
	})
	return x
}

func (x *observedMerger) count(k string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.got[k]++
}

func (x *observedMerger) send(key string, status int) {
	x.a.t.Helper()
	x.a.want(x.request(key).WithContext(x.ctx), status)
}

func (x *observedMerger) want(name string, want map[string]int) {
	x.a.t.Helper()
	x.mu.Lock()
	defer x.mu.Unlock()
	if !maps.Equal(x.got, want) {
		x.a.t.Errorf("%s: observed %v, want %v", name, x.got, want)
	}
}

// A retry of a merge isn't another merge, and a merge that is over refuses another key.
func TestObserveMerge(t *testing.T) {
	x := newObservedMerger(t)
	x.send("merge-1", http.StatusOK)
	x.want("merge", map[string]int{"request committed": 1, "settled committed": 1})
	if x.age <= 0 || x.age > time.Minute {
		t.Errorf("the merge took %s", x.age)
	}
	x.send("merge-1", http.StatusOK)
	x.send("merge-2", http.StatusConflict)
	x.want("retries", map[string]int{"request committed": 1, "settled committed": 1, "request replayed": 1, "request conflict": 1})
}

// The request counts a lost reply as pending, and the pod that finds the receipt counts
// the merge once.
func TestObserveUnknownOutcome(t *testing.T) {
	x := newObservedMerger(t)
	x.m.send = func(http.ResponseWriter, *http.Request) {
		x.m.hold(x.m.last(), storageapiv1.Committed)
		panic(http.ErrAbortHandler)
	}
	x.send("merge-1", http.StatusServiceUnavailable)
	x.want("lost reply", map[string]int{"request pending": 1})

	op := mustPendingOnly(t, x.db)
	for range 2 {
		if err := pulls.RecoverMerge(x.ctx, x.db, x.a.client, forgeCredential, op); err != nil {
			t.Fatal(err)
		}
		if err := pulls.SettleMerge(x.ctx, x.db, receipt(op, storageapiv1.Committed)); err != nil {
			t.Fatal(err)
		}
	}
	x.want("recovery", map[string]int{"request pending": 1, "settled committed": 1})
}

// Storage's refusal leaves the merge pending. Its cancellation counts from the
// reservation.
func TestObserveRefusedMerge(t *testing.T) {
	x := newObservedMerger(t)
	x.m.send = refuse(http.StatusConflict, client.CodeMergeRefused)
	x.send("merge-1", http.StatusServiceUnavailable)
	exec(t, x.db, `UPDATE margit_collaboration.merge_operations SET deadline = now() - interval '1 second'`)
	if err := pulls.RecoverMerge(x.ctx, x.db, x.a.client, forgeCredential, mustPendingOnly(t, x.db)); err != nil {
		t.Fatal(err)
	}
	x.want("canceled", map[string]int{"request pending": 1, "settled canceled": 1})
	if x.age < 15*time.Minute || x.age > 16*time.Minute {
		t.Errorf("the merge took %s, want a little over 15 minutes", x.age)
	}
}

// The caller gets an error in place of the outcome, which still counts as a merge. The
// time of the last check of read access counts too.
func TestObserveMergeLosesRead(t *testing.T) {
	const delay = 50 * time.Millisecond
	for _, outcome := range []storageapiv1.MergeReceiptOutcome{storageapiv1.Committed, receiptCanceled} {
		x := newObservedMerger(t)
		x.m.send = func(w http.ResponseWriter, _ *http.Request) {
			x.a.mu.Lock()
			x.a.answers["repo"] = func(w http.ResponseWriter, r *http.Request) {
				time.Sleep(delay)
				refuse(http.StatusNotFound, "")(w, r)
			}
			x.a.mu.Unlock()
			reply(w, http.StatusOK, x.m.hold(x.m.last(), outcome))
		}
		x.send("merge-1", http.StatusNotFound)
		settled := "settled committed"
		if outcome == receiptCanceled {
			settled = "settled canceled"
		}
		x.want(string(outcome), map[string]int{"request error": 1, settled: 1})
		if x.took < delay {
			t.Errorf("%s: the request took %s, want at least %s", outcome, x.took, delay)
		}
	}
}

// Contradicting records are an error of the database and not a refusal.
func TestObserveInconsistentRecords(t *testing.T) {
	db, _ := newDatabase(t)
	x := newPreflight(t, db)
	first := x.version
	x.a.move()
	_, x.version = idsOf(t, x.a.want(x.a.refresh(aliceToken, "refresh", x.id, first), http.StatusCreated))
	addOpening(t, db, first)

	got := map[string]int{}
	ctx := collabdb.WithObserver(t.Context(), func(operation, result string, _ time.Duration) { got[operation+" "+result]++ })
	x.a.want(x.request("merge-1").WithContext(ctx), http.StatusServiceUnavailable)
	if got["read error"]+got["write error"] != 1 {
		t.Errorf("observed %v, want one error", got)
	}
}

// Nothing is reserved without write access or without the database.
func TestObserveNoMerge(t *testing.T) {
	x := newObservedMerger(t)
	r := x.request("merge-1").WithContext(x.ctx)
	r.Header.Del("Margit-Write-Intent")
	x.a.want(r, http.StatusBadRequest)
	exec(t, x.db, `ALTER TABLE margit_collaboration.merge_operations RENAME TO hidden`)
	x.send("merge-1", http.StatusServiceUnavailable)
	x.want("refusals", map[string]int{"request denied": 1, "request error": 1})
}
