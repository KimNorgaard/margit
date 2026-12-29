package wal_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Each CAS sent counts with the store's answer, and each commit that uploaded anything is
// recorded once with its outcome.
func TestMetrics(t *testing.T) {
	const cas = "repos/*/manifest"
	push := func(ctx context.Context, w *wal.Writer, s *fake.Store) error {
		_, err := w.Push(ctx, wal.Actor{}, repo, setup(t, s), move(oidA, oidB), fakePack(""), nil)
		return err
	}
	for name, tc := range map[string]struct {
		rules  []fake.Rule
		write  func(context.Context, *wal.Writer, *fake.Store) error
		op     string
		cas    map[string]float64
		result string
	}{
		"committed": {write: push, op: "push", cas: map[string]float64{"committed": 1}, result: "committed"},
		"settings": {write: func(ctx context.Context, w *wal.Writer, s *fake.Store) error {
			_, err := w.SetVisibility(ctx, wal.Actor{}, repo, setup(t, s), margitv1.Visibility_VISIBILITY_PUBLIC)
			return err
		}, op: "settings", cas: map[string]float64{"committed": 1}, result: "committed"},
		"create": {write: func(ctx context.Context, w *wal.Writer, _ *fake.Store) error {
			_, err := w.Create(ctx, wal.Actor{}, repo, "org", "repo", []byte("refs/heads/main"))
			return err
		}, op: "create_repository", cas: map[string]float64{"committed": 1}, result: "committed"},
		"lost to another push": {write: func(ctx context.Context, w *wal.Writer, s *fake.Store) error {
			snap := setup(t, s)
			other := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock)
			if _, err := other.Push(ctx, wal.Actor{}, repo, snap, move(oidA, oidC), nil, nil); err != nil {
				t.Fatal(err)
			}
			_, err := w.Push(ctx, wal.Actor{}, repo, snap, move(oidA, oidB), fakePack(""), nil)
			return err
		}, op: "push", cas: map[string]float64{"conflict": 1}, result: "conflict"},

		// The read-back finds the write, so the outcome is known although the reply is lost.
		"lost reply": {
			rules: []fake.Rule{{Op: fake.OpPut, Key: cas, Skip: 1, Times: 1, Fault: fake.DropResponse()}},
			write: push, op: "push", cas: map[string]float64{"unknown_outcome": 1}, result: "committed",
		},
		"unknown outcome": {
			rules: []fake.Rule{
				{Op: fake.OpPut, Key: cas, Skip: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)},
			},
			write: push, op: "push", cas: map[string]float64{"unknown_outcome": 4}, result: "unknown_outcome",
		},
		"store error": {
			rules: []fake.Rule{{Op: fake.OpPut, Key: cas, Skip: 1, Fault: fake.Fail(errors.New("boom"))}},
			write: push, op: "push", cas: map[string]float64{"error": 1}, result: "error",
		},
		"failed upload": {
			rules: []fake.Rule{{Op: fake.OpPut, Key: "repos/*/packs/*", Fault: fake.Fail(errors.New("boom"))}},
			write: push, op: "push", result: "error",
		},
		"damaged pack": {write: func(ctx context.Context, w *wal.Writer, s *fake.Store) error {
			pack := fakePack("")
			pack.Data = strings.NewReader("not the bytes that the checksum covers")
			_, err := w.Push(ctx, wal.Actor{}, repo, setup(t, s), move(oidA, oidB), pack, nil)
			if !errors.Is(err, wal.ErrDamagedPack) {
				t.Errorf("Push = %v, want ErrDamagedPack", err)
			}
			return err
		}, op: "push"},
		"refused before the upload": {write: func(ctx context.Context, w *wal.Writer, s *fake.Store) error {
			_, err := w.Push(ctx, wal.Actor{}, repo, setup(t, s), move(oidC, oidB), fakePack(""), nil)
			return err
		}, op: "push"},
	} {
		t.Run(name, func(t *testing.T) {
			s, reg := fake.New(nil), metrics.NewRegistry()
			seconds := reg.Histogram("publish", "Publish.", metrics.DefBuckets, "result")
			count := reg.Counter("cas", "CAS.", "operation", "result")
			w := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).WithMetrics(seconds, count)
			for _, r := range tc.rules {
				s.Add(r)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			if err := tc.write(ctx, w, s); (err == nil) != (tc.result == "committed") {
				t.Errorf("write = %v, want the result %q", err, tc.result)
			}
			for _, r := range []string{"committed", "conflict", "unknown_outcome", "error"} {
				if got := count.Value(tc.op, r); got != tc.cas[r] {
					t.Errorf("%v CASes of %s with %s, want %v", got, tc.op, r, tc.cas[r])
				}
			}
			for _, r := range []string{"committed", "conflict", "denied", "unknown_outcome", "error"} {
				var want uint64
				if r == tc.result {
					want = 1
				}
				if got := seconds.Count(r); got != want {
					t.Errorf("%d publications ended as %s, want %d", got, r, want)
				}
			}
		})
	}
}
