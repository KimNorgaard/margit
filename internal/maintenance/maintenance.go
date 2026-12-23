// Package maintenance runs compaction and GC in one pod at a time. See
// docs/adr/0029-compaction-and-gc.md.
package maintenance

import (
	"context"
	"crypto/rand"
	"errors"
	"iter"
	"log/slog"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/gc"
	"github.com/KimNorgaard/margit/internal/lease"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	// LeaseKey picks the pod that maintains every repository.
	LeaseKey = "maintenance/lease"

	// SweepEvery is how often the holder checks every repository.
	SweepEvery = time.Minute

	// FoldAt is the number of foldable entries at which a repository is
	// compacted.
	FoldAt = 256

	// GCEvery is how often the holder runs GC.
	GCEvery = time.Hour

	// FirstBackoff is how long a repository waits after its first failed
	// compaction. Each further failure in a row doubles the wait, up to
	// MaxBackoff. See docs/adr/0066-compaction-failures-and-gc-timing.md.
	FirstBackoff = 5 * time.Minute

	// MaxBackoff is the longest a repository waits after failed compactions.
	MaxBackoff = time.Hour

	// FoldAge is how long ago the holder must have seen an entry in a
	// manifest before it folds it, so the entry's writer finds it during its
	// read-back (ADR 0010).
	FoldAge = 2 * wal.CommitTimeout
)

type store interface {
	objectstore.Getter
	objectstore.Putter
	List(ctx context.Context, prefix, delimiter string) iter.Seq2[objectstore.Entry, error]
}

// Config wires a Maintainer.
type Config struct {
	Store     store
	Compactor *compact.Compactor
	GC        *gc.GC
	Log       *slog.Logger

	// CompactSeconds records each compaction that committed.
	CompactSeconds *metrics.Histogram

	// Now must carry a monotonic reading, as time.Now does. The fold age and
	// the lease use only differences between its readings.
	Now func() time.Time

	// Workers is the number of repositories a sweep handles at once, and
	// MaxCompactions the number of compactions that run at once. Below 1
	// means 1.
	Workers        int
	MaxCompactions int
}

// Maintainer compacts repositories and runs GC while it holds the
// maintenance lease.
type Maintainer struct {
	cfg   Config
	lease *lease.Lease

	// mu guards ids, seen, queue, pending and the backoffs. It is never held
	// across store I/O.
	mu sync.Mutex

	// ids caches name claims, whose repository IDs never change.
	ids map[string]string

	// seen holds, per repository, the manifest seqs this process read and
	// when.
	seen map[string][]reading

	// queue holds the repositories due for compaction, first in, first out.
	// pending holds the IDs that are queued or compacting, so a repository
	// joins the queue again only after its compaction ends.
	queue   []job
	pending map[string]bool

	// repackBackoff holds the repositories whose repack failed, and
	// compactBackoff those whose whole compaction failed.
	repackBackoff, compactBackoff map[string]*backoff

	// wake tells a compaction goroutine that the queue has work.
	wake chan struct{}

	// lastGC is when GC last started, or zero.
	lastGC time.Time

	// Tests shorten these.
	sweepEvery, renewEvery, acquireEvery time.Duration
}

type job struct{ name, id string }

// backoff counts failures in a row and holds when the next try may start.
type backoff struct {
	fails int
	until time.Time
}

// fail records a failure at now in b, which may be nil, and returns it.
func (b *backoff) fail(now time.Time) *backoff {
	if b == nil {
		b = &backoff{}
	}
	b.until = now.Add(min(FirstBackoff<<b.fails, MaxBackoff))
	if FirstBackoff<<b.fails < MaxBackoff {
		b.fails++
	}
	return b
}

// waits reports whether b, which may be nil, still holds back a try at now.
func (b *backoff) waits(now time.Time) bool {
	return b != nil && now.Before(b.until)
}

type reading struct {
	seq uint64
	at  time.Time
}

// New returns a Maintainer for cfg.
func New(cfg Config) *Maintainer {
	holder := make([]byte, 16)
	_, _ = rand.Read(holder)
	return &Maintainer{
		cfg:            cfg,
		lease:          lease.New(cfg.Store, LeaseKey, holder, cfg.Now),
		ids:            map[string]string{},
		seen:           map[string][]reading{},
		pending:        map[string]bool{},
		repackBackoff:  map[string]*backoff{},
		compactBackoff: map[string]*backoff{},
		wake:           make(chan struct{}, 1),
		sweepEvery:     SweepEvery,
		renewEvery:     lease.RenewEvery / 2,
		acquireEvery:   lease.RenewEvery,
	}
}

// Run takes the lease when it can and sweeps while it holds it, until ctx
// ends. It then writes the lease free.
func (m *Maintainer) Run(ctx context.Context) {
	for ctx.Err() == nil {
		ok, err := m.lease.TryAcquire(ctx)
		if err != nil {
			m.cfg.Log.WarnContext(ctx, "take maintenance lease", "error", err)
		}
		if ok {
			m.hold(ctx)
			continue
		}
		select {
		case <-ctx.Done():
		case <-time.After(m.acquireEvery):
		}
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := m.lease.Release(rctx); err != nil {
		m.cfg.Log.WarnContext(rctx, "release maintenance lease", "error", err)
	}
}

// hold sweeps until the lease is lost or ctx ends. A goroutine renews the
// lease, so a long repack doesn't outlast it, and cancels the work when the
// lease is lost. It alone touches the lease until hold returns. The work
// stops at the lease's deadline even when a renew hangs. Compactions run on
// their own goroutines, and hold returns only after they stop.
func (m *Maintainer) hold(ctx context.Context) {
	work, cancel := m.lease.Context(ctx)
	defer cancel()
	m.mu.Lock()
	m.repackBackoff, m.compactBackoff = map[string]*backoff{}, map[string]*backoff{}
	m.mu.Unlock()
	renewed := make(chan struct{})
	go func() {
		defer close(renewed)
		defer cancel()
		m.renew(work)
	}()

	wait := m.startCompactors(work)

	// Compactors and GC stop only when work ends, so a panic must cancel
	// first.
	var gcDone chan struct{}
	defer func() {
		cancel()
		wait()
		if gcDone != nil {
			<-gcDone
		}
	}()

	for work.Err() == nil {
		m.sweep(work)
		gcDone = m.collect(work, gcDone)
		select {
		case <-work.Done():
		case <-time.After(m.sweepEvery):
		}
	}
	<-renewed
}

// collect starts GC on its own goroutine when it last started GCEvery ago or
// more, or never, and the run that running reports has ended. It returns the
// channel that the running GC closes when it ends, or nil.
func (m *Maintainer) collect(ctx context.Context, running chan struct{}) chan struct{} {
	if running != nil {
		select {
		case <-running:
		default:
			return running
		}
	}
	now := m.cfg.Now()
	if ctx.Err() != nil || now.Sub(m.lastGC) < GCEvery {
		return nil
	}
	m.lastGC = now
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := m.cfg.GC.Run(ctx); err != nil && ctx.Err() == nil {
			m.cfg.Log.ErrorContext(ctx, "gc", "error", err)
		}
	}()
	return done
}

// renew renews the lease until it is lost or ctx ends.
func (m *Maintainer) renew(ctx context.Context) {
	t := time.NewTicker(m.renewEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		err := m.lease.Renew(ctx)
		switch {
		case errors.Is(err, lease.ErrLost):
			m.cfg.Log.WarnContext(ctx, "lost maintenance lease")
			return
		case err != nil:
			m.cfg.Log.WarnContext(ctx, "renew maintenance lease", "error", err)
		}
	}
}

// sweep reads every repository's manifest on cfg.Workers goroutines and
// queues those due for compaction.
func (m *Maintainer) sweep(ctx context.Context) {
	repos := make(chan string)
	var wg sync.WaitGroup
	for range max(m.cfg.Workers, 1) {
		wg.Go(func() {
			for name := range repos {
				m.check(ctx, name)
			}
		})
	}
	defer wg.Wait()
	defer close(repos)
	for e, err := range m.cfg.Store.List(ctx, "names/", "") {
		if err != nil {
			if ctx.Err() == nil {
				m.cfg.Log.ErrorContext(ctx, "list repositories", "error", err)
			}
			return
		}
		if ctx.Err() != nil {
			return
		}
		repos <- strings.TrimPrefix(e.Key, "names/")
	}
}

// check records the manifest's seq of the repository name, org/repo, and
// queues it when it lists RepackAt packs or more and Rollup picks some, or
// FoldAt entries or more that are old enough to fold.
func (m *Maintainer) check(ctx context.Context, name string) {
	if ctx.Err() != nil {
		return
	}
	m.mu.Lock()
	id, ok := m.ids[name]
	m.mu.Unlock()
	if !ok {
		org, repo := path.Split(name)
		c, err := names.Read(ctx, m.cfg.Store, strings.TrimSuffix(org, "/"), repo)
		if err != nil {
			if ctx.Err() == nil {
				m.cfg.Log.ErrorContext(ctx, "read name claim", "repo", name, "error", err)
			}
			return
		}
		id = c.GetRepoId()
		m.mu.Lock()
		m.ids[name] = id
		m.mu.Unlock()
	}
	snap, err := manifest.Read(ctx, m.cfg.Store, id)
	if err != nil {
		if ctx.Err() == nil {
			m.cfg.Log.ErrorContext(ctx, "read manifest", "repo", name, "error", err)
		}
		return
	}
	foldTo := m.observe(id, snap.Manifest.GetSeq())
	now := m.cfg.Now()
	m.mu.Lock()
	whole, repack := m.compactBackoff[id].waits(now), !m.repackBackoff[id].waits(now)
	m.mu.Unlock()
	if !whole && due(snap.Manifest, foldTo, repack) {
		m.enqueue(job{name, id})
	}
}

// startCompactors empties the queue and starts cfg.MaxCompactions goroutines
// that compact what it holds until ctx ends. wait returns once they stop.
func (m *Maintainer) startCompactors(ctx context.Context) (wait func()) {
	m.mu.Lock()
	m.queue, m.pending = nil, map[string]bool{}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for range max(m.cfg.MaxCompactions, 1) {
		wg.Go(func() {
			for j, ok := m.next(ctx); ok; j, ok = m.next(ctx) {
				m.compact(ctx, j)
			}
		})
	}
	return wg.Wait
}

// enqueue adds j to the queue unless its repository is queued or compacting.
func (m *Maintainer) enqueue(j job) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pending[j.id] {
		return
	}
	m.pending[j.id] = true
	m.queue = append(m.queue, j)
	m.signal()
}

// signal wakes one waiting compaction goroutine. m.mu must be held.
func (m *Maintainer) signal() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// next takes the oldest job from the queue, waiting for one until ctx ends.
// It takes none once ctx has ended.
func (m *Maintainer) next(ctx context.Context) (job, bool) {
	for {
		if ctx.Err() != nil {
			return job{}, false
		}
		if j, ok := m.take(); ok {
			return j, true
		}
		select {
		case <-ctx.Done():
			return job{}, false
		case <-m.wake:
		}
	}
}

// take removes and returns the oldest job, if any.
func (m *Maintainer) take() (job, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.queue) == 0 {
		return job{}, false
	}
	j := m.queue[0]
	m.queue = m.queue[1:]

	// One wake may stand for several jobs.
	if len(m.queue) > 0 {
		m.signal()
	}
	return j, true
}

// compact compacts j's repository, folding the entries this process saw at
// least FoldAge ago, and lets the repository join the queue again.
func (m *Maintainer) compact(ctx context.Context, j job) {
	defer func() {
		m.mu.Lock()
		delete(m.pending, j.id)
		m.mu.Unlock()
	}()
	start := m.cfg.Now()
	m.mu.Lock()
	repack := !m.repackBackoff[j.id].waits(start)
	m.mu.Unlock()
	got, err := m.cfg.Compactor.Compact(ctx, j.id, m.foldable(j.id), repack)
	m.backOff(ctx, j.id, repack, got.Manifest != nil, err)
	switch {
	case err == nil:
		m.cfg.CompactSeconds.Observe(m.cfg.Now().Sub(start).Seconds())
		m.cfg.Log.InfoContext(ctx, "compacted", "repo", j.name)
	case ctx.Err() != nil:
	case errors.Is(err, compact.ErrConflict) && !errors.Is(err, compact.ErrRepack):
		m.cfg.Log.InfoContext(ctx, "compaction lost to another write", "repo", j.name, "error", err)
	default:
		m.cfg.Log.ErrorContext(ctx, "compact", "repo", j.name, "error", err)
	}
}

// backOff updates id's backoffs after a compaction that tried to repack when
// repack is set, returned a snapshot when got is set, and returned err.
// ErrConflict and a canceled context aren't failures. Only a compaction that
// succeeded clears the repack backoff, and only one that returned a snapshot
// without a fold error clears the other, so an error before the repack, or a
// failed repack with nothing to fold, keeps the waits doubling.
func (m *Maintainer) backOff(ctx context.Context, id string, repack, got bool, err error) {
	if ctx.Err() != nil {
		return
	}
	repackErr, foldErr := split(err)
	now := m.cfg.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case repackErr != nil:
		m.repackBackoff[id] = m.repackBackoff[id].fail(now)
	case repack && err == nil:
		delete(m.repackBackoff, id)
	}
	switch {
	case foldErr == nil && got:
		delete(m.compactBackoff, id)
	case !errors.Is(foldErr, compact.ErrConflict):
		m.compactBackoff[id] = m.compactBackoff[id].fail(now)
	}
}

// split separates the repack error in err from the rest.
func split(err error) (repackErr, rest error) {
	errs := []error{err}
	if j, ok := err.(interface{ Unwrap() []error }); ok { // Only errors.Join holds two errors.
		errs = j.Unwrap()
	}
	var others []error
	for _, e := range errs {
		if errors.Is(e, compact.ErrRepack) {
			repackErr = e
		} else if e != nil {
			others = append(others, e)
		}
	}
	return repackErr, errors.Join(others...)
}

// observe records that id's manifest was at seq now, and returns the highest
// seq it saw at least FoldAge ago, or 0.
func (m *Maintainer) observe(id string, seq uint64) uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.cfg.Now()
	m.seen[id] = append(m.seen[id], reading{seq, now})
	rs := m.seen[id]
	var foldTo uint64

	// Readings old enough to fold only matter for the newest of them.
	keep := 0
	for i, r := range rs {
		if now.Sub(r.at) >= FoldAge {
			foldTo = r.seq
			keep = i
		}
	}
	m.seen[id] = rs[keep:]
	return foldTo
}

// foldable returns the highest seq of id's manifest that this process saw at
// least FoldAge ago, or 0. It reads the clock under m.mu, so it is never
// earlier than an observe that already dropped the readings it would need.
func (m *Maintainer) foldable(id string) uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.cfg.Now()
	var foldTo uint64
	for _, r := range m.seen[id] {
		if now.Sub(r.at) >= FoldAge {
			foldTo = r.seq
		}
	}
	return foldTo
}

// due reports whether m needs compaction with entries up to foldTo foldable,
// counting its packs only when repack is set. Entries run without a gap up to
// m's seq, so those at or below foldTo are the first len(entries) - (seq -
// foldTo), or none when seq - foldTo is larger.
func due(m *margitv1.Manifest, foldTo uint64, repack bool) bool {
	if repack && len(m.GetPacks()) >= compact.RepackAt && compact.Rollup(m.GetPacks()) != nil {
		return true
	}
	entries := uint64(len(m.GetEntries()))
	young := m.GetSeq() - min(foldTo, m.GetSeq())

	// After a compaction young can be far above entries, so neither
	// entries - young nor young + FoldAt is safe to compute.
	return entries >= FoldAt && young <= entries-FoldAt
}
