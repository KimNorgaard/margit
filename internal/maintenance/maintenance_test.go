package maintenance

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/gc"
	"github.com/KimNorgaard/margit/internal/lease"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"

	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
)

func TestMain(m *testing.M) { gitexectest.Main(m) }

const repoID = "01JF8ZQ3V5X6Y7Z8A9B0C1D2E3"

// progression returns n packs of 1, 2, 4 ... bytes.
func progression(n int) []*margitv1.Pack {
	out := make([]*margitv1.Pack, n)
	for i := range out {
		out[i] = &margitv1.Pack{Data: &margitv1.ObjectRef{Size: 1 << i}}
	}
	return out
}

func TestDue(t *testing.T) {
	entries := func(n int) []*margitv1.ObjectRef { return make([]*margitv1.ObjectRef, n) }
	packs := func(n int) []*margitv1.Pack {
		out := make([]*margitv1.Pack, n)
		for i := range out {
			out[i] = &margitv1.Pack{Data: &margitv1.ObjectRef{Size: 1}}
		}
		return out
	}
	for _, tc := range []struct {
		m      *margitv1.Manifest
		foldTo uint64
		want   bool
	}{
		{&margitv1.Manifest{Seq: 300, Entries: entries(300)}, 0, false},
		{&margitv1.Manifest{Seq: 300, Entries: entries(300)}, 255, false},
		{&margitv1.Manifest{Seq: 300, Entries: entries(300)}, 256, true},
		{&margitv1.Manifest{Seq: 300, Entries: entries(256)}, 300, true},
		{&margitv1.Manifest{Seq: 300, Entries: entries(255)}, 300, false},
		// Entries 45 to 300, of which 45 to 300 are foldable: 256.
		{&margitv1.Manifest{Seq: 300, Entries: entries(256)}, 300, true},
		// Entries 45 to 300, of which 45 to 299 are foldable: 255.
		{&margitv1.Manifest{Seq: 300, Entries: entries(256)}, 299, false},
		// After a compaction seq - foldTo can be far above the entry count.
		{&margitv1.Manifest{Seq: 1000}, 0, false},
		{&margitv1.Manifest{Seq: 1000, Entries: entries(300)}, 0, false},
		{&margitv1.Manifest{Seq: 1<<32 + 1, Entries: entries(300)}, 1, false},
		{&margitv1.Manifest{Seq: 1 << 63, Entries: entries(300)}, 0, false},
		{&margitv1.Manifest{Seq: math.MaxUint64, Entries: entries(255)}, 0, false},
		{&margitv1.Manifest{Seq: math.MaxUint64, Entries: entries(300)}, 0, false},
		{&margitv1.Manifest{Seq: math.MaxUint64, Entries: entries(300)}, math.MaxUint64 - 45, false},
		{&margitv1.Manifest{Seq: math.MaxUint64, Entries: entries(300)}, math.MaxUint64 - 44, true},
		{&margitv1.Manifest{Seq: math.MaxUint64, Entries: entries(256)}, math.MaxUint64, true},
		{&margitv1.Manifest{Seq: math.MaxUint64, Entries: entries(255)}, math.MaxUint64, false},
		{&margitv1.Manifest{Seq: 1, Packs: packs(compact.RepackAt)}, 0, true},
		{&margitv1.Manifest{Seq: 1, Packs: packs(compact.RepackAt - 1)}, 0, false},
		// Packs of 1, 2, 4 ... bytes leave nothing to merge.
		{&margitv1.Manifest{Seq: 1, Packs: progression(compact.RepackAt)}, 0, false},
	} {
		if got := due(tc.m, tc.foldTo, true); got != tc.want {
			t.Errorf("due(seq %d, %d entries, %d packs, foldTo %d) = %v, want %v",
				tc.m.GetSeq(), len(tc.m.GetEntries()), len(tc.m.GetPacks()), tc.foldTo, got, tc.want)
		}
	}

	// A repository whose repack backs off is due only by the fold rule.
	if due(&margitv1.Manifest{Seq: 1, Packs: packs(compact.RepackAt)}, 0, false) {
		t.Error("due without repack counted the packs")
	}
	if !due(&margitv1.Manifest{Seq: 300, Entries: entries(300), Packs: packs(compact.RepackAt)}, 300, false) {
		t.Error("due without repack ignored the entries")
	}
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// TestFoldAge pins FoldAge to the spec's 120 seconds, twice the commit bound,
// so a writer's read-back still finds its entry.
func TestFoldAge(t *testing.T) {
	if FoldAge != 120*time.Second {
		t.Errorf("FoldAge = %v, want 120s", FoldAge)
	}
	if FoldAge != 2*wal.CommitTimeout {
		t.Errorf("FoldAge = %v, want twice wal.CommitTimeout %v", FoldAge, wal.CommitTimeout)
	}
}

func TestObserve(t *testing.T) {
	c := &clock{t: time.Now()}
	m := New(Config{Store: fake.New(nil), Now: c.now})
	for _, step := range []struct {
		after time.Duration
		seq   uint64
		want  uint64
	}{
		{0, 5, 0},
		{FoldAge - time.Nanosecond, 7, 0},
		{time.Nanosecond, 9, 5},
		{FoldAge - time.Nanosecond, 9, 7},
		{time.Nanosecond, 10, 9},
	} {
		c.add(step.after)
		if got := m.observe(repoID, step.seq); got != step.want {
			t.Fatalf("observe(%d) after %v = %d, want %d", step.seq, step.after, got, step.want)
		}
	}
	if n := len(m.seen[repoID]); n != 3 {
		t.Fatalf("%d readings kept, want the newest old one and the two after", n)
	}
}

// env is a repository acme/app in the fake store.
type env struct {
	t     *testing.T
	s     *fake.Store
	w     *wal.Writer
	clock *clock
	log   *lockedBuffer
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, s: fake.New(nil), clock: &clock{t: time.Now()}, log: &lockedBuffer{}}
	e.w = wal.NewWriter(e.s, wal.NewGuard(e.s, signingtest.Verifier(t, fake.New(time.Now))), signingtest.Signer(), time.Now)
	e.addRepo(repoID, "app")
	return e
}

// addRepo creates and names the repository acme/name with the ID id.
func (e *env) addRepo(id, name string) {
	e.t.Helper()
	if _, err := e.w.Create(e.t.Context(), wal.Actor{}, id, "acme", name, []byte("refs/heads/main")); err != nil {
		e.t.Fatal(err)
	}
	b, err := names.Encode(&margitv1.NameClaim{SchemaVersion: names.SchemaVersion, RepoId: id})
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.s.Put(e.t.Context(), names.Key("acme", name), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		e.t.Fatal(err)
	}
}

// sweep sweeps, then runs every compaction the sweep queued.
func (e *env) sweep(m *Maintainer) {
	e.t.Helper()
	m.sweep(e.t.Context())
	for j, ok := m.take(); ok; j, ok = m.take() {
		m.compact(e.t.Context(), j)
	}
}

func (e *env) maintainer() *Maintainer {
	m := New(Config{
		Store:     e.s,
		Compactor: compact.New(e.s, gitexectest.Runner(), e.t.TempDir(), e.clock.now),
		GC:        gc.New(e.s, e.clock.now, slog.New(slog.NewTextHandler(e.log, nil))),
		Log:       slog.New(slog.NewTextHandler(e.log, nil)),
		Now:       e.clock.now,
	})
	return m
}

// push commits n ref updates without packs.
func (e *env) push(n int) {
	e.t.Helper()
	e.pushTo(repoID, n)
}

func (e *env) pushTo(id string, n int) {
	e.t.Helper()
	for range n {
		snap, err := manifest.Read(e.t.Context(), e.s, id)
		if err != nil {
			e.t.Fatal(err)
		}
		oid := fmt.Sprintf("%040x", snap.Manifest.GetSeq())
		if _, err := e.w.Push(e.t.Context(), wal.Actor{}, id, snap, []*margitv1.RefUpdate{{Ref: []byte("refs/heads/b" + oid[32:]), NewOid: oid}}, nil, nil); err != nil {
			e.t.Fatal(err)
		}
	}
}

func (e *env) snap() manifest.Snapshot {
	e.t.Helper()
	return e.snapOf(repoID)
}

func (e *env) snapOf(id string) manifest.Snapshot {
	e.t.Helper()
	snap, err := manifest.Read(e.t.Context(), e.s, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return snap
}

// TestSweepFoldsSeenEntries checks that a sweep folds only entries it saw in
// a manifest at least FoldAge earlier, and only once FoldAt of them are
// foldable.
func TestSweepFoldsSeenEntries(t *testing.T) {
	e := newEnv(t)
	m := e.maintainer()
	e.push(FoldAt)
	seen := e.snap().Manifest.GetSeq()

	e.sweep(m)
	if e.snap().Manifest.GetCheckpoint() != nil {
		t.Fatal("the first sweep folded entries it had just seen")
	}
	e.clock.add(FoldAge - time.Nanosecond)
	e.push(1)
	e.sweep(m)
	if e.snap().Manifest.GetCheckpoint() != nil {
		t.Fatal("a sweep folded entries seen less than FoldAge ago")
	}

	e.clock.add(time.Nanosecond)
	e.push(1)
	e.sweep(m)
	snap := e.snap()
	if snap.Manifest.GetCheckpoint() == nil {
		t.Fatal("no fold once the entries were seen FoldAge ago")
	}
	if n := uint64(len(snap.Manifest.GetEntries())); n != snap.Manifest.GetSeq()-seen {
		t.Fatalf("%d entries left, want those above seq %d", n, seen)
	}
}

// lockedBuffer is a log destination that the test reads while Run writes.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func holder(t *testing.T, s *fake.Store) []byte {
	t.Helper()
	o, err := s.Get(t.Context(), LeaseKey, "")
	if err != nil {
		return nil
	}
	defer o.Body.Close() //nolint:errcheck // Read only.
	var b bytes.Buffer
	if _, err := b.ReadFrom(o.Body); err != nil {
		t.Fatal(err)
	}
	l, err := lease.Decode(b.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return l.GetHolder()
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestHoldStopsWhenLeaseLost checks that the sweeps stop when another pod
// takes the lease over.
func TestHoldStopsWhenLeaseLost(t *testing.T) {
	e := newEnv(t)
	m := e.maintainer()
	m.cfg.Now = time.Now
	m.lease = lease.New(e.s, LeaseKey, []byte("0123456789abcdef"), time.Now)
	m.sweepEvery, m.renewEvery = time.Millisecond, time.Millisecond
	if ok, err := m.lease.TryAcquire(t.Context()); !ok || err != nil {
		t.Fatalf("TryAcquire = %v, %v", ok, err)
	}
	done := make(chan struct{})
	go func() {
		m.hold(t.Context())
		close(done)
	}()

	takeOver(t, e.s)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("hold went on after the lease was lost")
	}
}

// takeOver writes the lease to another pod, racing the holder's renewals.
func takeOver(t *testing.T, s *fake.Store) {
	t.Helper()
	b, err := proto.Marshal(&margitv1.Lease{SchemaVersion: lease.SchemaVersion, WriterToken: []byte("other"), Holder: []byte("fedcba9876543210")})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the takeover", func() bool {
		o, err := s.Get(t.Context(), LeaseKey, "")
		if err != nil {
			t.Fatal(err)
		}
		_ = o.Body.Close()
		_, err = s.Put(t.Context(), LeaseKey, bytes.NewReader(b), int64(len(b)), objectstore.IfMatch(o.Version))
		return err == nil
	})
}

// TestRunReleases checks that Run writes the lease free when it ends while
// holding it.
func TestRunReleases(t *testing.T) {
	e := newEnv(t)
	m := e.maintainer()
	m.cfg.Now = time.Now
	m.lease = lease.New(e.s, LeaseKey, []byte("0123456789abcdef"), time.Now)
	m.sweepEvery, m.renewEvery, m.acquireEvery = time.Millisecond, time.Millisecond, time.Hour

	runCtx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		m.Run(runCtx)
		close(done)
	}()
	waitFor(t, "the lease", func() bool { return len(holder(t, e.s)) > 0 })
	stop()
	<-done
	if got := holder(t, e.s); len(got) != 0 {
		t.Fatalf("holder after Run = %q, want free", got)
	}
}

// TestGCHourly checks that the holder runs GC on its first sweep and then
// once GCEvery has passed.
func TestGCHourly(t *testing.T) {
	e := newEnv(t)
	m := e.maintainer()
	m.lease = lease.New(e.s, LeaseKey, []byte("0123456789abcdef"), time.Now)
	m.sweepEvery, m.renewEvery = time.Millisecond, time.Millisecond
	if ok, err := m.lease.TryAcquire(t.Context()); !ok || err != nil {
		t.Fatalf("TryAcquire = %v, %v", ok, err)
	}
	probe := func(b string) string {
		k := "probe/" + strings.Repeat(b, 16)
		if _, err := e.s.Put(t.Context(), k, strings.NewReader("x"), 1, objectstore.CreateOnly()); err != nil {
			t.Fatal(err)
		}
		return k
	}
	exists := func(k string) bool {
		o, err := e.s.Get(t.Context(), k, "")
		if err != nil {
			return false
		}
		_ = o.Body.Close()
		return true
	}

	first := probe("ab")
	e.clock.add(gc.Retention + time.Second)
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		m.hold(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		stop()
		<-done
	})
	waitFor(t, "the first GC", func() bool { return !exists(first) })

	// The store dates the second probe by the real clock, so it is already
	// past the retention window on the test clock.
	second := probe("cd")
	e.clock.add(GCEvery - time.Nanosecond)
	time.Sleep(50 * time.Millisecond)
	if !exists(second) {
		t.Fatal("GC ran again before GCEvery")
	}
	e.clock.add(time.Nanosecond)
	waitFor(t, "the second GC", func() bool { return !exists(second) })
}

// TestCollectCanceled checks that a run canceled before it starts doesn't
// count as the hour's GC.
func TestCollectCanceled(t *testing.T) {
	m := newEnv(t).maintainer()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if m.collect(ctx, nil) != nil || !m.lastGC.IsZero() {
		t.Fatal("a canceled collect set lastGC")
	}
}

// TestHoldStopsAtDeadline checks that a sweep stops at the lease's deadline
// before the first renew, as after an acquire whose reply was slow.
func TestHoldStopsAtDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t)
		m := e.maintainer()
		m.cfg.Now = time.Now
		m.lease = lease.New(e.s, LeaseKey, []byte("0123456789abcdef"), time.Now)
		if ok, err := m.lease.TryAcquire(t.Context()); !ok || err != nil {
			t.Fatalf("TryAcquire = %v, %v", ok, err)
		}
		time.Sleep(lease.Validity - time.Second)
		e.s.Add(fake.Rule{Op: fake.OpList, Key: "names/", Fault: fake.Delay(time.Hour)})
		start := time.Now()
		m.hold(t.Context())
		if d := time.Since(start); d > time.Second {
			t.Fatalf("hold returned %v after the sweep began, %v past the deadline", d, d-time.Second)
		}
	})
}
