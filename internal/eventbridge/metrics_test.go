package eventbridge

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/lease"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
)

// withMetrics gives b a backlog gauge and a sweep histogram in a new
// registry, and returns the registry.
func withMetrics(b *Bridge) *metrics.Registry {
	r := metrics.NewRegistry()
	b.cfg.Backlog = r.Gauge("backlog_entries", "Backlog.", "webhook")
	b.cfg.SweepSeconds = r.Histogram("sweep_seconds", "Sweeps.", metrics.DefBuckets)
	return r
}

func sweeps(t *testing.T, r *metrics.Registry) string {
	t.Helper()
	var b strings.Builder
	if _, err := r.WriteTo(&b); err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(b.String()) {
		if strings.HasPrefix(line, "sweep_seconds_count ") {
			return strings.TrimSpace(strings.TrimPrefix(line, "sweep_seconds_count "))
		}
	}
	return "0"
}

func TestBacklog(t *testing.T) {
	e := newEnv(t)
	e.push(create("refs/heads/main", oidA))
	e.push(create("refs/heads/dev", oidB))
	ok, down, idle := newReceiver(t, "o"), newReceiver(t, "d"), newReceiver(t, "i")
	down.fail = 1 << 30
	b := e.bridge(ok.webhook("ok", "acme/app"), down.webhook("down", "acme/app"), idle.webhook("idle", "other/*"))
	r := withMetrics(b)

	// A sweep counts what each webhook lacks before it is delivered, which
	// includes the entry that created the repository. A backoff that skips the
	// failing receiver leaves its backlog as it was.
	for _, want := range []map[string]float64{
		{"ok": 3, "down": 3, "idle": 0},
		{"ok": 0, "down": 2, "idle": 0},
	} {
		e.sweep(b)
		for name, want := range want {
			if v, set := b.cfg.Backlog.Value(name); v != want || !set {
				t.Errorf("backlog of %s = %v, %v, want %v", name, v, set, want)
			}
		}
	}
	if n := sweeps(t, r); n != "2" {
		t.Fatalf("%s sweeps recorded, want 2", n)
	}

	// Once the receiver recovers, the sweep after its delivery counts 0.
	down.mu.Lock()
	down.fail = 0
	down.mu.Unlock()
	e.clock.add(minBackoff)
	e.sweep(b)
	e.sweep(b)
	if v, _ := b.cfg.Backlog.Value("down"); v != 0 {
		t.Fatalf("backlog of down = %v after it recovered, want 0", v)
	}
}

// A sweep that outlasts the lease sets no backlog and records no duration.
func TestBacklogIncompleteSweep(t *testing.T) {
	e := newEnv(t)
	e.push(create("refs/heads/main", oidA))
	b := e.bridge(newReceiver(t, "s").webhook("tekton", "acme/app"))
	b.cfg.Store = &hookStore{Store: e.s, onGet: func(key string) {
		if strings.HasPrefix(key, "events/cursors/") {
			e.clock.add(lease.Validity)
		}
	}}
	reg := withMetrics(b)
	e.sweep(b)
	if _, set := b.cfg.Backlog.Value("tekton"); set {
		t.Fatal("an incomplete sweep set the backlog")
	}
	if n := sweeps(t, reg); n != "0" {
		t.Fatalf("%s sweeps recorded, want 0", n)
	}
}

// A pod that doesn't hold the lease drops the backlog it reported.
func TestBacklogDroppedWithoutLease(t *testing.T) {
	e := newEnv(t)
	r := newReceiver(t, "s")
	holder, other := e.bridge(r.webhook("a", "acme/app")), e.bridge(r.webhook("a", "acme/app"))
	if !holder.hold(t.Context()) {
		t.Fatal("the first bridge didn't take the lease")
	}
	withMetrics(other)
	other.cfg.Backlog.Set(5, "a")

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		other.Run(ctx)
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()
	for deadline := time.Now().Add(5 * time.Second); ; {
		if _, set := other.cfg.Backlog.Value("a"); !set {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the backlog stayed without the lease")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A webhook whose cursor write fails still lacks what its receiver accepted.
func TestBacklogCursorWriteFails(t *testing.T) {
	e := newEnv(t)
	seq := e.push(create("refs/heads/main", oidA))
	r := newReceiver(t, "s")
	b := e.bridge(r.webhook("tekton", "acme/app"))
	b.writeTimeout = 100 * time.Millisecond
	withMetrics(b)

	// The first write starts the cursor, and every later one fails.
	e.s.Add(fake.Rule{Op: fake.OpPut, Key: "events/cursors/*", Skip: 1, Fault: fake.Fail(errors.New("boom"))})
	e.sweep(b)
	if len(r.got()) != 1 {
		t.Fatalf("%d events, want 1", len(r.got()))
	}
	e.sweep(b)
	if v, _ := b.cfg.Backlog.Value("tekton"); v != float64(seq) {
		t.Fatalf("backlog = %v, want %d", v, seq)
	}
}

// runBridge runs b until the returned function stops it.
func runBridge(t *testing.T, b *Bridge) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		b.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return func() {
		cancel()
		<-done
	}
}

func waitUnset(t *testing.T, g *metrics.Gauge, webhook string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; {
		if _, set := g.Value(webhook); !set {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the backlog stayed")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A pod that loses the lease during a sweep drops the backlog it reported
// without waiting for the next sweep.
func TestBacklogDroppedWhenLeaseLost(t *testing.T) {
	e := newEnv(t)
	e.push(create("refs/heads/main", oidA))
	r := newReceiver(t, "s")
	r.onCall = func() { e.clock.add(lease.Validity) }
	b := e.bridge(r.webhook("tekton", "acme/app"))
	withMetrics(b)
	b.cfg.Backlog.Set(5, "tekton")
	runBridge(t, b)
	waitUnset(t, b.cfg.Backlog, "tekton")
}

// A pod that shuts down drops the backlog with the lease.
func TestBacklogDroppedOnShutdown(t *testing.T) {
	e := newEnv(t)
	e.push(create("refs/heads/main", oidA))
	r := newReceiver(t, "s")
	b := e.bridge(r.webhook("tekton", "acme/app"))
	withMetrics(b)
	stop := runBridge(t, b)
	for deadline := time.Now().Add(5 * time.Second); ; {
		if _, set := b.cfg.Backlog.Value("tekton"); set {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no backlog after the first sweep")
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	if _, set := b.cfg.Backlog.Value("tekton"); set {
		t.Fatal("the backlog stayed after shutdown")
	}
}
