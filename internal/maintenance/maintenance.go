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
}

// Maintainer compacts repositories and runs GC while it holds the
// maintenance lease.
type Maintainer struct {
	cfg   Config
	lease *lease.Lease

	// ids caches name claims, whose repository IDs never change.
	ids map[string]string

	// seen holds, per repository, the manifest seqs this process read and
	// when.
	seen map[string][]reading

	// lastGC is when GC last started, or zero.
	lastGC time.Time

	// Tests shorten these.
	sweepEvery, renewEvery, acquireEvery time.Duration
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
		cfg:          cfg,
		lease:        lease.New(cfg.Store, LeaseKey, holder, cfg.Now),
		ids:          map[string]string{},
		seen:         map[string][]reading{},
		sweepEvery:   SweepEvery,
		renewEvery:   lease.RenewEvery / 2,
		acquireEvery: lease.RenewEvery,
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
// lease, so a long repack doesn't outlast it, and cancels the sweep when the
// lease is lost. It alone touches the lease until hold returns. The sweep
// stops at the lease's deadline even when a renew hangs.
func (m *Maintainer) hold(ctx context.Context) {
	work, cancel := m.lease.Context(ctx)
	defer cancel()
	renewed := make(chan struct{})
	go func() {
		defer close(renewed)
		defer cancel()
		m.renew(work)
	}()

	for work.Err() == nil {
		m.sweep(work)
		m.collect(work)
		select {
		case <-work.Done():
		case <-time.After(m.sweepEvery):
		}
	}
	<-renewed
}

// collect runs GC when it last started GCEvery ago or more, or never.
func (m *Maintainer) collect(ctx context.Context) {
	now := m.cfg.Now()
	if ctx.Err() != nil || now.Sub(m.lastGC) < GCEvery {
		return
	}
	m.lastGC = now
	if err := m.cfg.GC.Run(ctx); err != nil && ctx.Err() == nil {
		m.cfg.Log.ErrorContext(ctx, "gc", "error", err)
	}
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

// sweep compacts each repository that needs it.
func (m *Maintainer) sweep(ctx context.Context) {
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
		org, repo := path.Split(strings.TrimPrefix(e.Key, "names/"))
		name := strings.TrimSuffix(org, "/") + "/" + repo
		id, ok := m.ids[name]
		if !ok {
			c, err := names.Read(ctx, m.cfg.Store, strings.TrimSuffix(org, "/"), repo)
			if err != nil {
				m.cfg.Log.ErrorContext(ctx, "read name claim", "repo", name, "error", err)
				continue
			}
			id = c.GetRepoId()
			m.ids[name] = id
		}
		m.maintain(ctx, name, id)
	}
}

// maintain records the manifest's seq and compacts the repository when it
// lists RepackAt packs or more, or FoldAt entries or more that are old enough
// to fold.
func (m *Maintainer) maintain(ctx context.Context, name, id string) {
	snap, err := manifest.Read(ctx, m.cfg.Store, id)
	if err != nil {
		m.cfg.Log.ErrorContext(ctx, "read manifest", "repo", name, "error", err)
		return
	}
	foldTo := m.observe(id, snap.Manifest.GetSeq())
	if !due(snap.Manifest, foldTo) {
		return
	}
	start := m.cfg.Now()
	_, err = m.cfg.Compactor.Compact(ctx, id, foldTo)
	switch {
	case err == nil:
		m.cfg.CompactSeconds.Observe(m.cfg.Now().Sub(start).Seconds())
		m.cfg.Log.InfoContext(ctx, "compacted", "repo", name)
	case errors.Is(err, compact.ErrConflict):
		m.cfg.Log.InfoContext(ctx, "compaction lost to another write", "repo", name, "error", err)
	case ctx.Err() == nil:
		m.cfg.Log.ErrorContext(ctx, "compact", "repo", name, "error", err)
	}
}

// observe records that id's manifest was at seq now, and returns the highest
// seq it saw at least FoldAge ago, or 0.
func (m *Maintainer) observe(id string, seq uint64) uint64 {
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

// due reports whether m needs compaction with entries up to foldTo foldable.
// Entries run without a gap up to m's seq, so those at or below foldTo are
// the first len(entries) - (seq - foldTo).
func due(m *margitv1.Manifest, foldTo uint64) bool {
	if len(m.GetPacks()) >= compact.RepackAt {
		return true
	}
	if foldTo >= m.GetSeq() {
		return len(m.GetEntries()) >= FoldAt
	}
	return len(m.GetEntries())-int(m.GetSeq()-foldTo) >= FoldAt //nolint:gosec // seq - foldTo is below seq, and entries number at most seq.
}
