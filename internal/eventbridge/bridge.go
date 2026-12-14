package eventbridge

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"path"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/KimNorgaard/margit/internal/checkpoint"
	"github.com/KimNorgaard/margit/internal/lease"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	// LeaseKey is the lease that picks the pod that sweeps.
	LeaseKey = "events/lease"

	// SweepEvery is how often the lease holder sweeps every repository.
	SweepEvery = 10 * time.Second

	// A webhook first seen on a repository starts after the newest entry at
	// least this old, so adding a webhook replays at most this much.
	startAge = time.Hour

	// nudgeQueue bounds the nudges waiting for delivery.
	nudgeQueue = 64

	minBackoff = time.Second
	maxBackoff = 5 * time.Minute
)

type store interface {
	objectstore.Getter
	objectstore.Putter
	objectstore.Lister
}

// Config wires a Bridge.
type Config struct {
	Store    store
	Verifier wal.Verifier
	Webhooks []Webhook
	Sender   *Sender

	// PublicURL is margit's external URL, without a trailing slash.
	PublicURL string
	Log       *slog.Logger
	Now       func() time.Time

	// Backlog, if set, is the number of entries each webhook lacks, labeled
	// by webhook, as of the last full sweep. Only the lease holder has it.
	Backlog *metrics.Gauge

	// SweepSeconds, if set, records the duration of each full sweep.
	SweepSeconds *metrics.Histogram

	// Workers is the number of repositories a sweep handles at once. Below 1
	// means 1.
	Workers int
}

// errStopped means a pass stopped because the pod no longer holds the lease
// or is shutting down. It is no delivery failure.
var errStopped = errors.New("eventbridge: lease lost or shutting down")

type retryKey struct{ repoID, webhook string }

type retry struct {
	next  time.Time
	delay time.Duration
}

// Bridge delivers push events from the WAL to the configured webhooks. Only
// Run and Nudge are safe for concurrent use.
type Bridge struct {
	cfg Config

	// leaseMu serializes keep, because a sweep's workers call it at once and
	// Lease isn't safe for concurrent use.
	leaseMu   sync.Mutex
	lease     *lease.Lease
	lastRenew time.Time

	// mu guards ids and retries. It is never held across store I/O.
	mu sync.Mutex

	// A name claim's repository ID never changes, so it is read once.
	ids map[string]string

	retries map[retryKey]retry

	nudges chan target

	// writeTimeout bounds each cursor write. Tests shorten it.
	writeTimeout time.Duration

	// sendEvent is the sender's Send. Tests replace it to make one webhook
	// panic.
	sendEvent func(ctx context.Context, w Webhook, id string, body []byte) error
}

// New returns a Bridge for cfg.
func New(cfg Config) *Bridge {
	holder := make([]byte, 16)
	_, _ = rand.Read(holder)
	b := &Bridge{
		cfg:     cfg,
		lease:   lease.New(cfg.Store, LeaseKey, holder, cfg.Now),
		ids:     map[string]string{},
		retries: map[retryKey]retry{},
	}
	b.sendEvent = cfg.Sender.Send
	b.writeTimeout = lease.Validity
	b.nudges = make(chan target, nudgeQueue)
	return b
}

// writeContext bounds one cursor write, so a store that refuses it can't hold
// the sweep past the lease deadline. Cursor writes are safe without the
// lease, so the write outlives shutdown and records what receivers accepted
// before it.
func (b *Bridge) writeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), b.writeTimeout)
}

// Run tries to take the lease every SweepEvery and sweeps while it holds it.
// When ctx ends, it releases the lease and returns.
func (b *Bridge) Run(ctx context.Context) {
	t := time.NewTicker(SweepEvery)
	defer t.Stop()

	// An idle holder renews only when it sweeps, which leaves one renew
	// before its deadline. This tick renews between sweeps, and retries a
	// failed renew several times before the deadline.
	r := time.NewTicker(lease.RenewEvery / 4)
	defer r.Stop()
	due := true
	for ctx.Err() == nil {
		if due && b.hold(ctx) {
			// A send or read that hangs stops at the lease's deadline.
			sctx, cancel := b.lease.Context(ctx)
			b.sweep(sctx)
			cancel()
		}

		// Only the holder reports the backlog, so a pod drops it as soon as
		// it finds the lease gone, in a sweep, a nudge or a failed take.
		if !b.lease.Held() {
			b.cfg.Backlog.Reset()
		}
		select {
		case <-ctx.Done():
		case <-t.C:
			due = true
		case <-r.C:
			due = false
			if b.lease.Held() {
				b.keep(ctx)
			}
		case n := <-b.nudges:
			due = false
			b.nudged(ctx, n)
		}
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := b.lease.Release(rctx); err != nil {
		b.cfg.Log.WarnContext(rctx, "release event lease", "error", err)
	}
	b.cfg.Backlog.Reset()
}

// hold reports whether this pod may start a sweep, taking the lease if it
// doesn't hold it.
func (b *Bridge) hold(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	if b.lease.Held() {
		return b.keep(ctx)
	}
	now := b.cfg.Now()
	ok, err := b.lease.TryAcquire(ctx)
	if err != nil {
		b.cfg.Log.WarnContext(ctx, "take event lease", "error", err)
	}
	if ok {
		b.lastRenew = now
	}
	return ok
}

// keep reports whether a sweep may go on, renewing the lease when it is due.
// It never takes the lease, because a sweep that lost it works from a stale
// snapshot. It is called before every repository and every event, so a renew
// is never more than one delivery late.
func (b *Bridge) keep(ctx context.Context) bool {
	b.leaseMu.Lock()
	defer b.leaseMu.Unlock()
	if ctx.Err() != nil || !b.lease.Held() {
		return false
	}
	if now := b.cfg.Now(); now.Sub(b.lastRenew) >= lease.RenewEvery/2 {
		err := b.lease.Renew(ctx)
		switch {
		case err == nil:
			b.lastRenew = now
		case !errors.Is(err, lease.ErrLost):
			b.cfg.Log.WarnContext(ctx, "renew event lease", "error", err)
		}
	}
	return b.lease.Held()
}

// sweep lists every repository and delivers what its webhooks haven't got,
// on cfg.Workers goroutines. One worker runs a repository's whole pass, so
// each webhook still gets each repository's events in order. A sweep that
// reaches the end sets the backlog and records its duration.
func (b *Bridge) sweep(ctx context.Context) {
	start := b.cfg.Now()
	backlog := &tally{m: map[string]uint64{}}
	var stopped atomic.Bool
	jobs := make(chan target)
	var wg sync.WaitGroup
	for range max(b.cfg.Workers, 1) {
		wg.Go(func() {
			for t := range jobs {
				if !stopped.Load() && !b.sweepRepo(ctx, t) {
					stopped.Store(true)
				}
			}
		})
	}
	listed := b.list(ctx, jobs, backlog, &stopped)
	close(jobs)
	wg.Wait()

	// A failed listing, a read that shutdown cut short, or a delivery that
	// outlasted the lease leaves the counts incomplete.
	if !listed || stopped.Load() || ctx.Err() != nil || !b.keepHeld() {
		return
	}
	for _, w := range b.cfg.Webhooks {
		b.cfg.Backlog.Set(float64(backlog.m[w.Name]), w.Name)
	}
	b.cfg.SweepSeconds.Observe(b.cfg.Now().Sub(start).Seconds())
}

// list hands each repository that a webhook matches to jobs, until the
// listing ends or a worker stops. It reports whether the listing succeeded.
func (b *Bridge) list(ctx context.Context, jobs chan<- target, backlog *tally, stopped *atomic.Bool) bool {
	for e, err := range b.cfg.Store.List(ctx, "names/", "") {
		if err != nil {
			b.cfg.Log.ErrorContext(ctx, "list repositories", "error", err)
			return false
		}
		if stopped.Load() || !b.keep(ctx) {
			stopped.Store(true)
			return true
		}
		org, repo := path.Split(strings.TrimPrefix(e.Key, "names/"))
		org = strings.TrimSuffix(org, "/")
		if hooks := b.matching(org, repo); len(hooks) > 0 {
			jobs <- target{org: org, repo: repo, hooks: hooks, backlog: backlog}
		}
	}
	return true
}

// sweepRepo resolves t's repository ID and delivers to it. It returns false
// when the sweep must stop.
func (b *Bridge) sweepRepo(ctx context.Context, t target) bool {
	if !b.keep(ctx) {
		return false
	}
	name := t.org + "/" + t.repo
	b.mu.Lock()
	id, ok := b.ids[name]
	b.mu.Unlock()
	if !ok {
		c, err := names.Read(ctx, b.cfg.Store, t.org, t.repo)
		if err != nil {
			b.cfg.Log.ErrorContext(ctx, "read name claim", "repo", name, "error", err)
			return true
		}
		id = c.GetRepoId()
		b.mu.Lock()
		b.ids[name] = id
		b.mu.Unlock()
	}
	t.id = id
	return b.deliver(ctx, t, func() bool { return b.keep(ctx) })
}

// keepHeld reports whether the lease is held, under leaseMu.
func (b *Bridge) keepHeld() bool {
	b.leaseMu.Lock()
	defer b.leaseMu.Unlock()
	return b.lease.Held()
}

// tally counts the entries each webhook lacks, from several workers.
type tally struct {
	mu sync.Mutex
	m  map[string]uint64
}

func (t *tally) add(webhook string, n uint64) {
	t.mu.Lock()
	t.m[webhook] += n
	t.mu.Unlock()
}

func (b *Bridge) matching(org, repo string) []Webhook {
	var hooks []Webhook
	for _, w := range b.cfg.Webhooks {
		if w.Matches(org, repo) {
			hooks = append(hooks, w)
		}
	}
	return hooks
}

// Nudge tells the bridge that a push to the repository just committed. It
// never blocks. When the queue is full it drops the nudge, and the next sweep
// delivers the push.
func (b *Bridge) Nudge(repoID, org, repo string) {
	select {
	case b.nudges <- target{id: repoID, org: org, repo: repo, next: true}:
	default:
	}
}

// nudged delivers a nudged repository's newest entry when it is the only one
// any matching webhook lacks. This pod may not hold the lease, so the pass
// renews the lease only if held, and anything else waits for the sweep.
func (b *Bridge) nudged(ctx context.Context, t target) {
	if t.hooks = b.matching(t.org, t.repo); len(t.hooks) == 0 {
		return
	}
	b.deliver(ctx, t, func() bool {
		if b.lease.Held() {
			b.keep(ctx)
		}
		return ctx.Err() == nil
	})
}

// target is a repository and the webhooks that match it.
type target struct {
	id, org, repo string
	hooks         []Webhook

	// next limits delivery to a nudge's case, where the newest entry is the
	// only one any matching webhook lacks.
	next bool

	// backlog, if set, gains the entries each webhook still lacks after the
	// pass. A repository whose state can't be read adds nothing.
	backlog *tally
}

// count adds the entries up to seq that a webhook lacks after done to the
// backlog.
func (t target) count(webhook string, seq, done uint64) {
	if t.backlog != nil && seq > done {
		t.backlog.add(webhook, seq-done)
	}
}

// writeCursor raises webhook's cursor value on repoID to last and logs a
// failure.
func (b *Bridge) writeCursor(ctx context.Context, log *slog.Logger, repoID, webhook string, last uint64) error {
	wctx, cancel := b.writeContext(ctx)
	defer cancel()
	_, err := advance(wctx, b.cfg.Store, repoID, map[string]uint64{webhook: last})
	if err != nil {
		log.ErrorContext(ctx, "write cursor", "webhook", webhook, "error", err)
	}
	return err
}

// deliver sends each webhook the events of t above its cursor value, in
// sequence order, from one manifest snapshot. A webhook whose delivery fails
// waits for its backoff, and delays no other webhook. keep reports whether to
// go on, and is called before every delivery. deliver returns false when keep
// did.
func (b *Bridge) deliver(ctx context.Context, t target, keep func() bool) bool {
	log := b.cfg.Log.With("repo", t.org+"/"+t.repo)
	snap, err := manifest.Read(ctx, b.cfg.Store, t.id)
	if err != nil {
		log.ErrorContext(ctx, "read manifest", "error", err)
		return true
	}
	c, _, err := readCursor(ctx, b.cfg.Store, t.id)
	switch {
	case errors.Is(err, objectstore.ErrNotFound):
		c = &margitv1.Cursor{}
	case err != nil:
		log.ErrorContext(ctx, "read cursor", "error", err)
		return true
	}
	if t.next {
		for _, w := range t.hooks {
			if v, ok := c.GetDelivered()[w.Name]; !ok || v+1 != snap.Manifest.GetSeq() {
				return true
			}
		}
	}
	entries, err := sortedEntries(t.id, snap.Manifest.GetEntries(), snap.Manifest.GetSeq())
	if err != nil {
		log.ErrorContext(ctx, "manifest entries", "error", err)
		return true
	}
	p := &pass{
		b: b,
		repo: Repo{
			ID: t.id, Org: t.org, Name: t.repo,
			DefaultBranch: snap.Manifest.GetDefaultBranch(),
			Private:       !manifest.Public(snap.Manifest.GetVisibility()),
			PublicURL:     b.cfg.PublicURL,
		},
		seq:     snap.Manifest.GetSeq(),
		entries: entries,
		older:   snap.Manifest.GetCheckpoint(),
		read:    map[uint64]*margitv1.Entry{},
		keep:    keep,
	}

	c, hooks, ok := p.startNew(ctx, c, t.hooks)
	if !ok {
		return false
	}

	now := b.cfg.Now()
	for _, w := range hooks {
		rk := retryKey{t.id, w.Name}
		from := c.GetDelivered()[w.Name]
		if rt, ok := b.retry(rk); ok && now.Before(rt.next) {
			t.count(w.Name, p.seq, from)
			continue
		}
		last, err := p.safeSend(ctx, w, from)
		done := from
		if last > from {
			b.clearRetry(rk)
			switch werr := b.writeCursor(ctx, log, t.id, w.Name, last); {
			case errors.Is(werr, ErrCursorSchemaVersion):
				return true
			case werr == nil:
				done = last
			}
		}
		t.count(w.Name, p.seq, done)
		switch {
		case errors.Is(err, errStopped) || ctx.Err() != nil:
			// A send cut short by shutdown is no failure of the receiver.
			return false
		case err != nil:
			rt := b.backOff(rk)
			log.WarnContext(ctx, "deliver", "webhook", w.Name, "url", w.URL, "retry_in", rt.delay, "error", err)
		default:
			b.clearRetry(rk)
		}
	}
	return true
}

func (b *Bridge) retry(rk retryKey) (retry, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rt, ok := b.retries[rk]
	return rt, ok
}

// backOff doubles rk's retry delay, within its bounds, and returns it.
func (b *Bridge) backOff(rk retryKey) retry {
	b.mu.Lock()
	defer b.mu.Unlock()
	rt := b.retries[rk]
	rt.delay = min(max(2*rt.delay, minBackoff), maxBackoff)
	rt.next = b.cfg.Now().Add(rt.delay)
	b.retries[rk] = rt
	return rt
}

func (b *Bridge) clearRetry(rk retryKey) {
	b.mu.Lock()
	delete(b.retries, rk)
	b.mu.Unlock()
}

// startNew records a start value for each webhook of hooks that c doesn't
// hold, before any delivery, so a failed first delivery is retried and never
// skipped. It returns the cursor and the webhooks that have a value. If no
// start can be found, only the webhooks that had one go on. A cursor of an
// unknown schema version lets none go on. ok is false when keep was, or the
// pod is shutting down.
func (p *pass) startNew(ctx context.Context, c *margitv1.Cursor, hooks []Webhook) (_ *margitv1.Cursor, _ []Webhook, ok bool) {
	missing := map[string]uint64{}
	for _, w := range hooks {
		if _, ok := c.GetDelivered()[w.Name]; !ok {
			missing[w.Name] = 0
		}
	}
	if len(missing) == 0 {
		return c, hooks, true
	}
	s, err := p.startSeq(ctx)
	if errors.Is(err, errStopped) || ctx.Err() != nil {
		return c, nil, false
	}
	if err == nil {
		for name := range missing {
			missing[name] = s
		}
		wctx, cancel := p.b.writeContext(ctx)
		next, err := start(wctx, p.b.cfg.Store, p.repo.ID, missing)
		cancel()
		if err == nil {
			return next, hooks, true
		}
		p.b.cfg.Log.ErrorContext(ctx, "start new webhooks", "repo", p.repo.Org+"/"+p.repo.Name, "error", err)
		if errors.Is(err, ErrCursorSchemaVersion) {
			return c, nil, true
		}
	} else {
		p.b.cfg.Log.ErrorContext(ctx, "start new webhooks", "repo", p.repo.Org+"/"+p.repo.Name, "error", err)
	}
	return c, slices.DeleteFunc(slices.Clone(hooks), func(w Webhook) bool {
		_, ok := missing[w.Name]
		return ok
	}), true
}

// pass is one delivery pass over one repository's manifest snapshot. It reads
// each entry once, however many webhooks need it.
type pass struct {
	b    *Bridge
	repo Repo
	seq  uint64

	// entries starts as the manifest's entries. Older ones are added from the
	// checkpoint chain, starting at older, only when a webhook needs them.
	entries []seqRef
	older   *margitv1.ObjectRef

	read map[uint64]*margitv1.Entry
	keep func() bool
}

// extend adds entries from the checkpoint chain until entries starts at or
// below seq, or the chain ends. The chain hangs off the pass's one manifest
// snapshot, so every entry it adds belongs to that snapshot. Each checkpoint
// must end just below the entries after it, so entries stays contiguous up to
// the manifest's seq.
func (p *pass) extend(ctx context.Context, seq uint64) error {
	for p.older != nil && (len(p.entries) == 0 || p.entries[0].seq > seq) {
		// A long chain must not outlast the lease.
		if !p.keep() {
			return errStopped
		}
		c, err := checkpoint.Read(ctx, p.b.cfg.Store, p.repo.ID, p.older)
		if err != nil {
			return err
		}
		end := p.seq
		if len(p.entries) > 0 {
			end = p.entries[0].seq - 1
		}
		older, err := sortedEntries(p.repo.ID, c.GetEntries(), end)
		if err != nil {
			return fmt.Errorf("checkpoint %s: %w", p.older.GetKey(), err)
		}
		p.entries = append(older, p.entries...)
		p.older = c.GetPrevious()
	}
	return nil
}

func (p *pass) entry(ctx context.Context, sr seqRef) (*margitv1.Entry, error) {
	if e, ok := p.read[sr.seq]; ok {
		return e, nil
	}
	_, e, err := wal.Read(ctx, p.b.cfg.Store, p.b.cfg.Verifier, p.repo.ID, sr.ref)
	if err != nil {
		return nil, err
	}
	p.read[sr.seq] = e
	return e, nil
}

// safeSend is send, with a panic turned into an error. Delivery runs in the
// process that serves Git, so a payload that panics must not crash every pod
// that takes the lease. The panic value and stack are logged, never the body
// or the secret.
func (p *pass) safeSend(ctx context.Context, w Webhook, from uint64) (last uint64, err error) {
	last = from
	defer func() {
		if v := recover(); v != nil {
			p.b.cfg.Log.ErrorContext(ctx, "delivery panicked", "webhook", w.Name, "panic", fmt.Sprint(v), "stack", string(debug.Stack()))
			err = fmt.Errorf("eventbridge: delivery to %s panicked", w.Name)
		}
	}()
	return p.send(ctx, w, from)
}

// send delivers the entries above from to w and returns the last sequence
// number it delivered in full.
func (p *pass) send(ctx context.Context, w Webhook, from uint64) (uint64, error) {
	last := from
	if from < p.seq && (len(p.entries) == 0 || p.entries[0].seq > from+1) {
		if err := p.extend(ctx, from+1); err != nil {
			return last, err
		}

		// Every committed entry stays on the chain (ADR 0029), so one the
		// chain lacks is damage, and skipping it would lose events.
		if len(p.entries) == 0 || p.entries[0].seq > from+1 {
			return last, fmt.Errorf("eventbridge: entry %d is missing", from+1)
		}
	}
	for _, sr := range p.entries {
		if sr.seq <= from {
			continue
		}
		e, err := p.entry(ctx, sr)
		if err != nil {
			return last, err
		}
		for _, u := range e.GetPush().GetUpdates() {
			body, err := Payload(p.repo, u)
			if err != nil {
				return last, err
			}
			if !p.keep() {
				return last, errStopped
			}
			if err := p.b.sendEvent(ctx, w, EventID(p.repo.ID, sr.seq, u.GetRef()), body); err != nil {
				return last, err
			}
		}
		last = sr.seq
	}
	return last, nil
}

// startSeq returns the newest entry at least startAge old by its signed time,
// or 0. It reads further down the checkpoint chain only while every entry it
// has is younger.
func (p *pass) startSeq(ctx context.Context) (uint64, error) {
	now := p.b.cfg.Now()
	for i := len(p.entries) - 1; ; i-- {
		if i < 0 {
			if p.older == nil {
				// The chain reaches entry 1, so a shorter one is damage, and a
				// start of 0 would replay what it lost once it is repaired.
				if p.seq > 0 && (len(p.entries) == 0 || p.entries[0].seq != 1) {
					return 0, errors.New("eventbridge: the chain doesn't reach entry 1")
				}
				return 0, nil
			}
			// With no entries yet, any checkpoint that has some will do.
			n := len(p.entries)
			below := uint64(math.MaxUint64)
			if n > 0 {
				below = p.entries[0].seq - 1
			}
			if err := p.extend(ctx, below); err != nil {
				return 0, err
			}
			// The loop's i-- moves i to the newest entry extend added.
			i = len(p.entries) - n
			continue
		}
		e, err := p.entry(ctx, p.entries[i])
		if err != nil {
			return 0, err
		}
		if now.Sub(e.GetTime().AsTime()) >= startAge {
			return p.entries[i].seq, nil
		}
	}
}

// contiguous checks that entries run up to end, one per sequence number, and
// hold no sequence number 0.
func contiguous(entries []seqRef, end uint64) error {
	want := end
	for _, sr := range slices.Backward(entries) {
		if want == 0 || sr.seq != want {
			return fmt.Errorf("eventbridge: entry %d where %d belongs", sr.seq, want)
		}
		want--
	}
	return nil
}

type seqRef struct {
	seq uint64
	ref *margitv1.ObjectRef
}

// sortedEntries returns entry descriptors in sequence order, taking each
// sequence number from its key, repos/<id>/wal/<seq>-<ulid>. wal.Read checks
// it against the signed entry. The entries must run up to end without a gap.
func sortedEntries(repoID string, refs []*margitv1.ObjectRef, end uint64) ([]seqRef, error) {
	prefix := "repos/" + repoID + "/wal/"
	out := make([]seqRef, 0, len(refs))
	for _, ref := range refs {
		digits, _, ok := strings.Cut(strings.TrimPrefix(ref.GetKey(), prefix), "-")
		seq, err := strconv.ParseUint(digits, 10, 64)
		if !ok || !strings.HasPrefix(ref.GetKey(), prefix) || err != nil {
			return nil, errors.New("entry key " + strconv.Quote(ref.GetKey()) + " has no sequence number")
		}
		out = append(out, seqRef{seq, ref})
	}
	slices.SortFunc(out, func(a, b seqRef) int { return cmp.Compare(a.seq, b.seq) })
	return out, contiguous(out, end)
}
