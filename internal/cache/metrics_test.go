package cache_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
)

// Each way a reconcile and a lock wait can end is recorded once, and every lock that was
// taken records how long it was held.
func TestMetrics(t *testing.T) {
	e := newEnv(t)
	head := e.commit()
	e.push("refs/heads/main", "", head, head)
	reg := metrics.NewRegistry()
	o := cache.Options{
		LockWait:         reg.Histogram("wait", "Wait.", metrics.DefBuckets, "mode", "result"),
		LockHold:         reg.Histogram("hold", "Hold.", metrics.DefBuckets, "mode"),
		ReconcileSeconds: reg.Histogram("reconcile", "Reconcile.", metrics.DefBuckets, "result"),
	}
	e.c = cache.New(t.TempDir(), e.s, wal.NewGuard(e.s, signingtest.Verifier(t, fake.New(time.Now))), o)
	reconciles := func(result string, n uint64) {
		t.Helper()
		if got := o.ReconcileSeconds.Count(result); got != n {
			t.Errorf("%d reconciles were %s, want %d", got, result, n)
		}
	}
	write := func(ctx context.Context, fn func()) error {
		return e.c.Write(ctx, repoID, func(string, manifest.Snapshot) error { fn(); return nil })
	}

	e.s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/packs/*", Times: 1, Fault: fake.Fail(errors.New("boom"))})
	target := e.current()
	if err := e.c.Read(t.Context(), repoID, target, func(context.Context, string, manifest.Snapshot) error { return nil }); err == nil {
		t.Fatal("a read whose pack download failed succeeded")
	}
	reconciles("error", 1)

	ctx, cancel := context.WithCancel(t.Context())
	e.s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/packs/*", Times: 2, Fault: fake.Delay(10 * time.Second)})
	time.AfterFunc(100*time.Millisecond, cancel)
	if err := write(ctx, func() {}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Write = %v, want Canceled", err)
	}
	reconciles("canceled", 1)

	e.read()
	reconciles("updated", 1)
	reconciles("current", 0)
	before := o.LockHold.Count("exclusive")
	held := func() {
		for name, call := range map[string]func(context.Context) error{
			"shared": func(ctx context.Context) error {
				return e.c.Read(ctx, repoID, target, func(context.Context, string, manifest.Snapshot) error { return nil })
			},
			"exclusive": func(ctx context.Context) error { return write(ctx, func() {}) },
		} {
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			err := call(ctx)
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%s: %v, want DeadlineExceeded", name, err)
			}
			if n := o.LockWait.Count(name, "canceled"); n != 1 {
				t.Errorf("%d canceled %s waits, want 1", n, name)
			}
		}
		if n := o.LockHold.Count("exclusive"); n != before {
			t.Errorf("%d exclusive holds while the lock is held, want %d", n, before)
		}
	}
	if err := write(t.Context(), held); err != nil {
		t.Fatal(err)
	}
	reconciles("current", 1)
	reconciles("updated", 1)
	for _, mode := range []string{"shared", "exclusive"} {
		// TryLock waits for nothing, so an eviction adds a hold without a wait.
		if waits, holds := o.LockWait.Count(mode, "acquired"), o.LockHold.Count(mode); waits == 0 || holds < waits {
			t.Errorf("%s: %d locks taken and %d released", mode, waits, holds)
		}
	}
}
