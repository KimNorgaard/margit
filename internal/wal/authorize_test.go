package wal_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// TestPushAuthorize checks that each attempt is authorized once on the manifest it
// replaces, after its entry upload and before its CAS, and that a resend of the
// same CAS isn't authorized again.
func TestPushAuthorize(t *testing.T) {
	errRevoked := errors.New("revoked")
	for name, tc := range map[string]struct {
		// rivals is how many of the push's CASes lose to another write.
		rivals int
		// faults hit the push's first CAS.
		faults []fake.Fault
		// refuse is the call that fails, or 0 for none.
		refuse int
		// seqs are those of the manifests to authorize, and cas counts the push's
		// manifest Puts.
		seqs []uint64
		cas  int
	}{
		"first attempt":         {seqs: []uint64{1}, cas: 1},
		"first attempt refused": {refuse: 1, seqs: []uint64{1}},
		"retry":                 {rivals: 1, seqs: []uint64{1, 2}, cas: 2},
		"retry refused":         {rivals: 1, refuse: 2, seqs: []uint64{1, 2}, cas: 1},
		"resend":                {faults: []fake.Fault{fake.Fail(objectstore.ErrUnknownOutcome)}, refuse: 2, seqs: []uint64{1}, cas: 2},
		"lost reply":            {faults: []fake.Fault{fake.DropResponse()}, refuse: 2, seqs: []uint64{1}, cas: 1},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := fake.New(nil)
				snap := setup(t, s)
				r := &rival{writerStore: s, s: s, t: t, times: tc.rivals, write: pushRef("refs/heads/dev", "")}
				for _, f := range tc.faults {
					s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Times: 1, Fault: f})
				}
				entries := func() int {
					n := 0
					for _, k := range keys(t, s) {
						if strings.Contains(k, "/wal/") {
							n++
						}
					}
					return n
				}
				var seqs []uint64
				authorize := func(_ context.Context, m *margitv1.Manifest) error {
					seqs = append(seqs, m.GetSeq())

					// Setup and each rival leave one entry, and each attempt uploads one.
					if got, want := entries(), 2*len(seqs); got != want {
						t.Errorf("%d entries at check %d, want %d", got, len(seqs), want)
					}
					if r.cas != len(seqs)-1 {
						t.Errorf("%d CAS requests before check %d", r.cas, len(seqs))
					}
					if len(seqs) == tc.refuse {
						return errRevoked
					}
					return nil
				}

				_, err := wal.NewWriter(r, guard(t, r), signingtest.Signer(), clock).PushReview(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB), fakePack(""), noRecheck, wal.Review{Authorize: authorize})
				main := oidB
				if tc.refuse == len(tc.seqs) {
					main = oidA
					if err != errRevoked { //nolint:errorlint // PushReview returns the error unwrapped.
						t.Errorf("PushReview = %v, want the refusal", err)
					}
				} else if err != nil {
					t.Errorf("PushReview = %v", err)
				}
				if got := mainAt(t, s); got != main {
					t.Errorf("main at %s, want %s", got, main)
				}
				if !slices.Equal(seqs, tc.seqs) || r.cas != tc.cas {
					t.Errorf("authorized on seqs %v with %d CAS requests, want %v and %d", seqs, r.cas, tc.seqs, tc.cas)
				}
			})
		})
	}
}

// TestPushAuthorizeConflict checks that an authorization error that wraps ErrConflict
// ends the push unchanged and isn't retried as a lost CAS.
func TestPushAuthorizeConflict(t *testing.T) {
	refusal := fmt.Errorf("authorizer: %w", wal.ErrConflict)
	for name, rivals := range map[string]int{"first attempt": 0, "retry": 1} {
		t.Run(name, func(t *testing.T) {
			s := fake.New(nil)
			snap := setup(t, s)
			r := &rival{writerStore: s, s: s, t: t, times: rivals, write: rewrite}
			checks, rechecks := 0, 0
			authorize := func(context.Context, *margitv1.Manifest) error {
				checks++
				if checks > rivals {
					return refusal
				}
				return nil
			}
			recheck := func(context.Context, *margitv1.Manifest, *margitv1.Manifest) error {
				rechecks++
				return nil
			}
			_, err := wal.NewWriter(r, guard(t, r), signingtest.Signer(), clock).PushReview(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB), nil, recheck, wal.Review{Authorize: authorize})
			if err != refusal { //nolint:errorlint // PushReview returns the error unwrapped.
				t.Errorf("PushReview = %v, want the authorization error itself", err)
			}
			if checks != rivals+1 || rechecks != rivals || r.cas != rivals {
				t.Errorf("%d checks, %d rechecks and %d CAS requests, want %d, %d and %d", checks, rechecks, r.cas, rivals+1, rivals, rivals)
			}
			if got := mainAt(t, s); got != oidA {
				t.Errorf("main at %s, want %s", got, oidA)
			}
		})
	}
}

// lateTimer is a context past whose deadline Err stays nil, as it does until the
// runtime runs the context's timer.
type lateTimer struct {
	context.Context
	deadline time.Time
}

func (c lateTimer) Deadline() (time.Time, bool) { return c.deadline, true }

// TestPushAuthorizeLateTimer checks that an answer at the deadline stops the push even
// if the context hasn't expired yet.
func TestPushAuthorizeLateTimer(t *testing.T) {
	const timeout = 5 * time.Second
	for name, tc := range map[string]struct {
		rivals int
		wait   time.Duration
		ok     bool
	}{
		"first in time": {wait: timeout - 1, ok: true},
		"first late":    {wait: timeout},
		"retry in time": {rivals: 1, wait: timeout - 1, ok: true},
		"retry late":    {rivals: 1, wait: timeout},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := fake.New(nil)
				snap := setup(t, s)
				r := &rival{writerStore: s, s: s, t: t, times: tc.rivals, write: rewrite}
				checks := 0
				authorize := func(ctx context.Context, _ *margitv1.Manifest) error {
					checks++
					if checks > tc.rivals {
						time.Sleep(tc.wait)
						if err := ctx.Err(); err != nil {
							t.Errorf("context ended with %v, so this doesn't test a late timer", err)
						}
					}
					return nil
				}
				ctx := lateTimer{Context: t.Context(), deadline: time.Now().Add(timeout)}
				_, err := wal.NewWriter(r, guard(t, r), signingtest.Signer(), time.Now).PushReview(ctx, wal.Actor{}, repo, snap, move(oidA, oidB), nil, noRecheck, wal.Review{Authorize: authorize})
				main, cas := oidA, tc.rivals
				if tc.ok {
					main, cas = oidB, tc.rivals+1
				}
				if tc.ok && err != nil || !tc.ok && !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("PushReview = %v, want success %v", err, tc.ok)
				}
				if got := mainAt(t, s); got != main || r.cas != cas || checks != tc.rivals+1 {
					t.Errorf("main at %s after %d CAS requests and %d checks, want %s, %d and %d", got, r.cas, checks, main, cas, tc.rivals+1)
				}
			})
		})
	}
}

// TestPushAuthorizeBudget checks that the first attempt's check gets ten seconds, a
// retry's only what is left of the retry window, and that a late answer stops the
// push even if it allows it. After a VM suspend only the wall clock shows that an
// answer is late.
func TestPushAuthorizeBudget(t *testing.T) {
	for name, tc := range map[string]struct {
		// waits are how long each check takes.
		waits []time.Duration
		// suspend is how far the writer's wall clock jumps during the last check,
		// while the context's clock stands still.
		suspend time.Duration
		// left is the time that the last check gets.
		left time.Duration
		ok   bool
		cas  int
	}{
		"first in time": {waits: []time.Duration{10*time.Second - 1}, left: 10 * time.Second, ok: true, cas: 1},
		"first late":    {waits: []time.Duration{10 * time.Second}, left: 10 * time.Second},
		"retry in time": {waits: []time.Duration{4 * time.Second, 6*time.Second - 1}, left: 6 * time.Second, ok: true, cas: 2},
		"retry late":    {waits: []time.Duration{4 * time.Second, 6 * time.Second}, left: 6 * time.Second, cas: 1},

		"first resumed in time": {waits: []time.Duration{0}, suspend: 10*time.Second - 1, left: 10 * time.Second, ok: true, cas: 1},
		"first resumed late":    {waits: []time.Duration{0}, suspend: 10 * time.Second, left: 10 * time.Second},
		"retry resumed in time": {waits: []time.Duration{4 * time.Second, 0}, suspend: 6*time.Second - 1, left: 6 * time.Second, ok: true, cas: 2},
		"retry resumed late":    {waits: []time.Duration{4 * time.Second, 0}, suspend: 6 * time.Second, left: 6 * time.Second, cas: 1},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := fake.New(nil)
				snap := setup(t, s)
				r := &rival{writerStore: s, s: s, t: t, times: len(tc.waits) - 1, write: rewrite}
				calls := 0
				var suspended time.Duration
				now := func() time.Time { return time.Now().Round(0).Add(suspended) }
				authorize := func(ctx context.Context, _ *margitv1.Manifest) error {
					calls++
					if calls == len(tc.waits) {
						if d, ok := ctx.Deadline(); !ok || time.Until(d) != tc.left {
							t.Errorf("check %d has %v left, want %v", calls, time.Until(d), tc.left)
						}
						suspended = tc.suspend
					}
					time.Sleep(tc.waits[calls-1])
					synctest.Wait()
					return nil
				}
				_, err := wal.NewWriter(r, guard(t, r), signingtest.Signer(), now).PushReview(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB), nil, noRecheck, wal.Review{Authorize: authorize})
				main := oidB
				if !tc.ok {
					main = oidA
				}
				if tc.ok && err != nil || !tc.ok && !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("PushReview = %v, want success %v", err, tc.ok)
				}
				if got := mainAt(t, s); got != main || r.cas != tc.cas || calls != len(tc.waits) {
					t.Errorf("main at %s after %d CAS requests and %d checks, want %s, %d and %d", got, r.cas, calls, main, tc.cas, len(tc.waits))
				}
			})
		})
	}
}
