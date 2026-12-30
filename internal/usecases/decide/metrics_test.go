package decide_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/tracingtest"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/wal"
)

func decisionSeconds() *metrics.Histogram {
	return metrics.NewRegistry().Histogram("decisions", "Decisions.", metrics.DefBuckets, "operation", "result")
}

// decided fails the test unless h holds exactly want for operation.
func decided(t *testing.T, h *metrics.Histogram, operation string, want map[string]uint64) {
	t.Helper()
	for _, r := range []string{"committed", "replayed", "denied", "conflict", "unknown_outcome", "error"} {
		if got := h.Count(operation, r); got != want[r] {
			t.Errorf("%d of %s ended as %s, want %d", got, operation, r, want[r])
		}
	}
}

// A request is recorded once with its result, however many CASes it sent, and a repeated
// one counts as replayed.
func TestApprovalSeconds(t *testing.T) {
	e := newEnv(t)
	h := decisionSeconds()
	rec, next := tracingtest.Collector(t)
	pod := func(before func()) decide.Decider {
		d := e.pod(before)
		d.Seconds, d.Tracing = h, rec
		return d
	}

	// A push to another branch wins the first CAS.
	raced := false
	e.must(e.approve(pod(func() {
		if !raced {
			raced = true
			e.move(carol, nil, "refs/heads/other", "", e.base)
		}
	}), bob, e.approval(op1, 0)))
	if !raced {
		t.Fatal("the approval sent no CAS")
	}
	decided(t, h, "approval", map[string]uint64{"committed": 1})
	e.must(e.approve(pod(nil), bob, e.approval(op1, 0)))
	decided(t, h, "approval", map[string]uint64{"committed": 1, "replayed": 1})

	stale := e.approval(op2, 0)
	stale.SourceOid = e.base
	if _, err := e.approve(pod(nil), bob, stale); err == nil {
		t.Fatal("an approval of other commits succeeded")
	}
	by := caller(bob)
	by.Authorize = func(context.Context, authz.Action) (wal.Actor, error) {
		return wal.Actor{}, errors.New("private authorization failure")
	}
	if _, err := pod(nil).Approve(t.Context(), by, repoID, here, e.approval(op2, 0)); err == nil {
		t.Fatal("an approval whose authorization failed succeeded")
	}
	decided(t, h, "approval", map[string]uint64{"committed": 1, "replayed": 1, "denied": 1, "error": 1})

	e.must(e.withdraw(pod(nil), bob, withdrawal(op3, bob)))
	e.must(e.withdraw(pod(nil), bob, withdrawal(op3, bob)))
	decided(t, h, "withdrawal", map[string]uint64{"committed": 1, "replayed": 1})
	checkDecisionTraces(t, rec, next, "approval", "committed", "replayed", "denied", "error")
}

// A merge with a lost reply is unknown, and its retry finds the receipt.
func TestMergeSeconds(t *testing.T) {
	e := newMergeEnv(t)
	h := decisionSeconds()
	rec, next := tracingtest.Collector(t)
	d := e.pod(nil)
	d.Seconds, d.Tracing = h, rec
	e.protect(1)
	if _, err := e.merge(merger(d)); err == nil {
		t.Fatal("a merge without its approval succeeded")
	}
	decided(t, h, "merge", map[string]uint64{"denied": 1})
	e.approveMerge(bob, op2)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d.WAL = wal.NewWriter(&casHook{e.s, nil, cancel}, d.Guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repoID: marker})
	e.s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(repoID), Times: 1, Fault: fake.DropResponse()})
	if _, err := merger(d).Merge(ctx, mergeBy(alice, e.binding(nil))); !errors.Is(err, wal.ErrUnknownOutcome) {
		t.Fatalf("Merge = %v, want ErrUnknownOutcome", err)
	}
	again := e.pod(nil)
	again.Seconds, again.Tracing = h, rec
	e.must(e.merge(merger(again)))
	decided(t, h, "merge", map[string]uint64{"denied": 1, "unknown_outcome": 1, "replayed": 1})

	// The cancellation finds the merge.
	e.must(e.cancel(again))
	decided(t, h, "merge_cancellation", map[string]uint64{"replayed": 1})
	checkDecisionTraces(t, rec, next, "merge", "denied", "unknown_outcome", "replayed")
}

func TestCancelMergeSeconds(t *testing.T) {
	e := newMergeEnv(t)
	d := e.pod(nil)
	d.Seconds = decisionSeconds()
	e.must(e.cancel(d))
	decided(t, d.Seconds, "merge_cancellation", map[string]uint64{"committed": 1})
	decided(t, d.Seconds, "merge", nil)
}

func TestConfirmMergeSeconds(t *testing.T) {
	b := newMergeBrowser(t)
	m := b.confirmer(nil, nil)
	m.Decider.Seconds = decisionSeconds()
	rec, next := tracingtest.Collector(t)
	m.Decider.Tracing = rec
	r := b.confirmation(b.bobsBinding(nil))
	b.must(b.confirm(m, r))
	b.must(b.confirm(m, r))
	b.denied[authz.Write] = true
	if _, err := b.confirm(m, r); !errors.Is(err, decide.ErrNoAccess) {
		t.Fatalf("ConfirmMerge without access = %v, want ErrNoAccess", err)
	}
	decided(t, m.Decider.Seconds, "merge", map[string]uint64{"committed": 1, "replayed": 1, "denied": 1})
	checkDecisionTraces(t, rec, next, "merge", "committed", "replayed", "denied")
}

// Every CAS loses, so the request ends as a conflict.
func TestApprovalSecondsConflict(t *testing.T) {
	e := newEnv(t)
	h, n := decisionSeconds(), 0
	rec, next := tracingtest.Collector(t)
	d := e.pod(func() {
		n++
		e.move(carol, nil, "refs/heads/other"+string(rune('a'+n)), "", e.base)
	})
	d.Seconds, d.Tracing = h, rec
	if _, err := e.approve(d, bob, e.approval(op1, 0)); !errors.Is(err, wal.ErrConflict) {
		t.Fatalf("Approve = %v, want ErrConflict", err)
	}
	if n < 2 {
		t.Errorf("%d CASes, want retries", n)
	}
	decided(t, h, "approval", map[string]uint64{"conflict": 1})
	checkDecisionTraces(t, rec, next, "approval", "conflict")
}
