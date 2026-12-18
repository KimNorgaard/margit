package maintenance

import (
	"context"
	"fmt"
	"io"
	"iter"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/lease"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/ulid"
)

// gateStore counts manifest reads in flight. Once want of them are in flight
// at the same time it lets them all go, so a sweep with fewer workers than
// want waits for the timeout.
type gateStore struct {
	*fake.Store
	want int

	mu       sync.Mutex
	inFlight int
	peak     int
	open     chan struct{}
}

func (s *gateStore) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	if !strings.HasSuffix(key, "/manifest") {
		return s.Store.Get(ctx, key, ifNoneMatch)
	}
	s.mu.Lock()
	s.inFlight++
	s.peak = max(s.peak, s.inFlight)
	if s.inFlight >= s.want {
		select {
		case <-s.open:
		default:
			close(s.open)
		}
	}
	s.mu.Unlock()
	select {
	case <-s.open:
	case <-time.After(5 * time.Second):
	}
	s.mu.Lock()
	s.inFlight--
	s.mu.Unlock()
	return s.Store.Get(ctx, key, ifNoneMatch)
}

// TestSweepWorkers checks that a sweep reads as many manifests at once as it
// has workers, and one at a time with one worker.
func TestSweepWorkers(t *testing.T) {
	for _, workers := range []int{1, 4} {
		t.Run(fmt.Sprint(workers), func(t *testing.T) {
			e := newEnv(t)
			for i := range 4 {
				e.addRepo(ulid.New(time.Now()), fmt.Sprint("r", i))
			}
			m := e.maintainer()
			m.cfg.Workers = workers
			s := &gateStore{Store: e.s, want: workers, open: make(chan struct{})}
			m.cfg.Store = s
			m.sweep(t.Context())
			if s.peak != workers {
				t.Fatalf("%d manifest reads at once with %d workers", s.peak, workers)
			}
		})
	}
}

// blockStore holds each checkpoint upload until release closes or its
// context ends, and counts the uploads it holds.
type blockStore struct {
	*fake.Store
	release chan struct{}

	mu      sync.Mutex
	running int
	peak    int
}

func (s *blockStore) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if !strings.Contains(key, "/checkpoints/") {
		return s.Store.Put(ctx, key, body, size, cond)
	}
	s.mu.Lock()
	s.running++
	s.peak = max(s.peak, s.running)
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.running--
		s.mu.Unlock()
	}()
	select {
	case <-s.release:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	return s.Store.Put(ctx, key, body, size, cond)
}

func (s *blockStore) count() (running, peak int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running, s.peak
}

// TestCompactionQueue checks that the sweep doesn't wait for compactions,
// that no more than MaxCompactions run at once, that a repository is queued
// only once, and that every queued repository is compacted.
func TestCompactionQueue(t *testing.T) {
	e := newEnv(t)
	ids := make([]string, 0, 3)
	ids = append(ids, repoID)
	for i := range 2 {
		id := ulid.New(time.Now())
		e.addRepo(id, fmt.Sprint("r", i))
		ids = append(ids, id)
	}
	for _, id := range ids {
		e.pushTo(id, FoldAt)
	}
	m := e.maintainer()
	m.cfg.MaxCompactions = 2
	bs := &blockStore{Store: e.s, release: make(chan struct{})}
	m.cfg.Compactor = compact.New(bs, gitexectest.Runner(), t.TempDir(), e.clock.now)

	ctx, cancel := context.WithCancel(t.Context())
	wait := m.startCompactors(ctx)
	defer wait()
	defer cancel()
	m.sweep(ctx)
	e.clock.add(FoldAge)
	m.sweep(ctx)
	waitFor(t, "two compactions", func() bool { r, _ := bs.count(); return r == 2 })

	m.sweep(ctx)
	m.mu.Lock()
	queued := len(m.queue)
	m.mu.Unlock()
	if queued != 1 {
		t.Fatalf("%d repositories queued, want the one not compacting", queued)
	}

	close(bs.release)
	for _, id := range ids {
		waitFor(t, "compaction of "+id, func() bool {
			snap := e.snapOf(id)
			return snap.Manifest.GetCheckpoint() != nil
		})
	}
	if _, peak := bs.count(); peak != 2 {
		t.Fatalf("%d compactions at once, want 2", peak)
	}
}

// TestQueueOrder checks that a repository that is due on every sweep joins
// the queue again only after its compaction ends, behind those already
// waiting.
func TestQueueOrder(t *testing.T) {
	e := newEnv(t)
	other := ulid.New(time.Now())
	e.addRepo(other, "other")
	m := e.maintainer()
	busy, waiting := job{"acme/app", repoID}, job{"acme/other", other}
	m.enqueue(busy)
	m.enqueue(waiting)
	if j, _ := m.take(); j != busy {
		t.Fatalf("first job %v, want %v", j, busy)
	}
	m.enqueue(busy)
	m.compact(t.Context(), busy)
	m.enqueue(busy)
	for _, want := range []job{waiting, busy} {
		if j, ok := m.take(); !ok || j != want {
			t.Fatalf("next = %v, %v, want %v", j, ok, want)
		}
	}
	if j, ok := m.take(); ok {
		t.Fatalf("next = %v after the queue emptied", j)
	}
}

// TestHoldWaitsForCompactions checks that hold returns only after its
// compactions stop when the lease is lost.
func TestHoldWaitsForCompactions(t *testing.T) {
	e := newEnv(t)
	e.push(FoldAt)
	m := e.maintainer()
	m.cfg.Now = time.Now
	m.lease = lease.New(e.s, LeaseKey, []byte("0123456789abcdef"), time.Now)
	m.sweepEvery, m.renewEvery = time.Hour, time.Millisecond
	m.seen[repoID] = []reading{{e.snap().Manifest.GetSeq(), time.Now().Add(-FoldAge)}}
	bs := &blockStore{Store: e.s, release: make(chan struct{})}
	m.cfg.Compactor = compact.New(bs, gitexectest.Runner(), t.TempDir(), time.Now)
	if ok, err := m.lease.TryAcquire(t.Context()); !ok || err != nil {
		t.Fatalf("TryAcquire = %v, %v", ok, err)
	}
	done := make(chan struct{})
	go func() {
		m.hold(t.Context())
		close(done)
	}()
	waitFor(t, "the compaction", func() bool { r, _ := bs.count(); return r == 1 })

	takeOver(t, e.s)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("hold went on after the lease was lost")
	}
	if r, _ := bs.count(); r != 0 {
		t.Fatal("hold returned while a compaction ran")
	}
}

// TestNextStopsWhenCanceled checks that a compactor takes no more work once
// the lease is lost, even with repositories queued.
func TestNextStopsWhenCanceled(t *testing.T) {
	m := newEnv(t).maintainer()
	m.enqueue(job{"acme/app", repoID})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if j, ok := m.next(ctx); ok {
		t.Fatalf("next = %v after cancel", j)
	}
}

// TestHoldPanicReleases checks that a panic in the sweep cancels the
// compactors before hold waits for them, so hold doesn't hang.
func TestHoldPanicReleases(t *testing.T) {
	e := newEnv(t)
	m := e.maintainer()
	m.cfg.Now = time.Now
	m.lease = lease.New(e.s, LeaseKey, []byte("0123456789abcdef"), time.Now)
	m.cfg.Store = panicList{m.cfg.Store}
	if ok, err := m.lease.TryAcquire(t.Context()); !ok || err != nil {
		t.Fatalf("TryAcquire = %v, %v", ok, err)
	}
	done := make(chan any)
	go func() {
		defer func() { done <- recover() }()
		m.hold(t.Context())
	}()
	select {
	case v := <-done:
		if v == nil {
			t.Fatal("hold returned without the panic")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("hold hung after a panic")
	}
}

// panicList panics when the sweep lists repositories.
type panicList struct{ store }

func (panicList) List(context.Context, string, string) iter.Seq2[objectstore.Entry, error] {
	panic("list")
}
