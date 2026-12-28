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

	// turnTime is how long after its first send a turn may start another, so
	// one repository's backlog can't hold a webhook's senders.
	turnTime = 5 * time.Second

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

	// Workers is the number of repositories a sweep handles at once, and of
	// repositories each webhook gets events of at once. Below 1 means 1.
	Workers int
}

var (
	// errStopped means work stopped because the pod no longer holds the lease
	// or is shutting down. It is no delivery failure.
	errStopped = errors.New("eventbridge: lease lost or shutting down")

	// errTurnOver means a turn used its time with events left to send.
	errTurnOver = errors.New("eventbridge: turn over")
)

type retryKey struct{ repoID, webhook string }

// Bridge delivers push events from the WAL to the configured webhooks. Only
// Run and Nudge are safe for concurrent use.
type Bridge struct {
	cfg Config

	// leaseMu guards every use of the lease, because the sweep's workers and
	// the senders use it at once and Lease isn't safe for concurrent use. It
	// is taken before mu.
	leaseMu   sync.Mutex
	lease     *lease.Lease
	lastRenew time.Time

	// holding is true from taking the lease until its loss is noticed.
	holding bool

	// mu guards the fields below, up to senders. It is never held across
	// store I/O.
	mu sync.Mutex

	// A name claim's repository ID never changes, so it is read once.
	ids map[string]string

	retries map[retryKey]retry

	// cursorLocks holds a one-slot channel for each repository ID, taken
	// around each cursor write.
	cursorLocks map[string]chan struct{}

	queues map[string]*queue
	jobs   map[retryKey]jobState

	// sendCtx is the senders' context, nil while Run isn't running.
	sendCtx context.Context //nolint:containedctx // enqueue starts senders on other goroutines than Run's

	senders sync.WaitGroup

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
		queues:  map[string]*queue{},

		cursorLocks: map[string]chan struct{}{},

		jobs: map[retryKey]jobState{},
	}
	b.sendEvent = cfg.Sender.Send
	b.writeTimeout = lease.Validity
	return b
}

// writeContext bounds one cursor write, so a store that refuses it can't hold
// the sweep past the lease deadline. Cursor writes are safe without the
// lease, so the write outlives shutdown and records what receivers accepted
// before it.
func (b *Bridge) writeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), b.writeTimeout)
}

// lockCursor keeps this pod's writes of one cursor apart, so the webhooks of a
// repository don't fail each other's conditional writes. It gives up when ctx
// ends.
func (b *Bridge) lockCursor(ctx context.Context, repoID string) (unlock func(), err error) {
	b.mu.Lock()
	l := b.cursorLocks[repoID]
	if l == nil {
		l = make(chan struct{}, 1)
		b.cursorLocks[repoID] = l
	}
	b.mu.Unlock()
	select {
	case l <- struct{}{}:
		return func() { <-l }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("eventbridge: wait to write cursor of %s: %w", repoID, ctx.Err())
	}
}

// readContext bounds one store read. The senders keep the lease renewed, so
// its deadline doesn't end a read that hangs.
func (b *Bridge) readContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, lease.Validity)
}

// Run tries to take the lease every SweepEvery and sweeps while it holds it.
// When ctx ends, it waits for the senders, releases the lease and returns.
func (b *Bridge) Run(ctx context.Context) {
	b.startSenders(ctx)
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
			sctx, cancel, held := b.leaseContext(ctx)
			if held {
				b.sweep(sctx)
			}
			cancel()
		}

		// Only the holder reports the backlog, so a pod drops it as soon as
		// it finds the lease gone, after a sweep, a renew or a failed take.
		if !b.keepHeld() {
			b.cfg.Backlog.Reset()
		}
		select {
		case <-ctx.Done():
		case <-t.C:
			due = true
		case <-r.C:
			due = false
			b.keep(ctx)
		}
	}
	b.stopSenders()
	b.leaseMu.Lock()
	defer b.leaseMu.Unlock()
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
	if b.keepHeld() {
		return b.keep(ctx)
	}
	b.leaseMu.Lock()
	defer b.leaseMu.Unlock()
	now := b.cfg.Now()

	// A turn waits for leaseMu, so a take that hangs must not hold it.
	tctx, cancel := b.readContext(ctx)
	defer cancel()
	ok, err := b.lease.TryAcquire(tctx)
	if err != nil {
		b.cfg.Log.WarnContext(ctx, "take event lease", "error", err)
	}
	if ok {
		b.lastRenew = now
		b.holding = true
	}
	return ok
}

// holds reports whether the pod holds the lease, and empties the queues when
// it finds the lease lost, because the new holder's sweep finds the same work.
// The caller holds leaseMu.
func (b *Bridge) holds() bool {
	if b.lease.Held() {
		return true
	}
	if b.holding {
		b.holding = false
		b.dropQueued()
	}
	return false
}

// keep reports whether work under the lease may go on, renewing the lease when
// it is due. It never takes the lease, because work that lost it uses a stale
// snapshot. It is called before every repository and every event.
func (b *Bridge) keep(ctx context.Context) bool {
	b.leaseMu.Lock()
	defer b.leaseMu.Unlock()
	if ctx.Err() != nil || !b.holds() {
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
	return b.holds()
}

// sweep lists every repository and queues a job for each webhook that lacks
// entries, on cfg.Workers goroutines. It waits for no delivery. A sweep that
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

	// A failed listing, shutdown or a lost lease leaves the counts incomplete.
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
	lctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// The timer runs only while the loop waits for the listing.
	wait := time.AfterFunc(lease.Validity, cancel)
	defer wait.Stop()
	for e, err := range b.cfg.Store.List(lctx, "names/", "") {
		wait.Stop()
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
		wait.Reset(lease.Validity)
	}
	return true
}

// sweepRepo resolves t's repository ID, writes start values for webhooks its
// cursor doesn't hold, and queues a job for each webhook that lacks entries
// and isn't backing off. It returns false when the sweep must stop.
func (b *Bridge) sweepRepo(ctx context.Context, t target) bool {
	if !b.keep(ctx) {
		return false
	}
	name := t.org + "/" + t.repo
	b.mu.Lock()
	id, ok := b.ids[name]
	b.mu.Unlock()
	if !ok {
		rctx, cancel := b.readContext(ctx)
		c, err := names.Read(rctx, b.cfg.Store, t.org, t.repo)
		cancel()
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
	p, c, err := b.snapshot(ctx, t)
	if err != nil {
		b.cfg.Log.ErrorContext(ctx, "read repository state", "repo", name, "error", err)
		return true
	}
	p.keep = func() bool { return b.keep(ctx) }
	c, hooks, ok := p.startNew(ctx, c, t.hooks)
	if !ok {
		return false
	}
	b.warnAhead(ctx, t, p.seq, c, hooks)
	for _, w := range hooks {
		j := job{target: target{id: t.id, org: t.org, repo: t.repo}, hook: w}
		from := c.GetDelivered()[w.Name]
		if from >= p.seq {
			b.forgetIdle(j.key())
			continue
		}
		t.backlog.add(w.Name, p.seq-from)
		if b.due(j.key()) && !b.enqueueHeld(j) {
			return false
		}
	}
	return true
}

// warnAhead logs each webhook of hooks whose value in c is above the
// manifest's seq, because it gets no events until new pushes pass that value.
// Only a manifest that was put back does that. A push between the reads of the
// manifest and the cursor looks the same, so it reads the manifest again.
func (b *Bridge) warnAhead(ctx context.Context, t target, seq uint64, c *margitv1.Cursor, hooks []Webhook) {
	ahead := func(w Webhook) bool { return c.GetDelivered()[w.Name] > seq }
	if !slices.ContainsFunc(hooks, ahead) {
		return
	}
	name := t.org + "/" + t.repo
	rctx, cancel := b.readContext(ctx)
	defer cancel()
	snap, err := manifest.Read(rctx, b.cfg.Store, t.id)
	if err != nil {
		b.cfg.Log.ErrorContext(ctx, "read repository state", "repo", name, "error", err)
		return
	}
	seq = snap.Manifest.GetSeq()
	for _, w := range hooks {
		if ahead(w) {
			b.cfg.Log.WarnContext(ctx, "webhook cursor is ahead of the manifest, so new pushes send no events until they pass it",
				"repo", name, "repo_id", t.id, "webhook", w.Name, "cursor", c.GetDelivered()[w.Name], "seq", seq)
		}
	}
}

// keepHeld reports whether the lease is held, under leaseMu.
func (b *Bridge) keepHeld() bool {
	b.leaseMu.Lock()
	defer b.leaseMu.Unlock()
	return b.holds()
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
// waits for no delivery. Without the lease the pod sends the push only to
// webhooks that lack nothing else, and the holder's sweep does the rest.
func (b *Bridge) Nudge(repoID, org, repo string) {
	for _, w := range b.matching(org, repo) {
		b.enqueue(job{target: target{id: repoID, org: org, repo: repo}, hook: w})
	}
}

// target is a repository. A sweep adds the webhooks that match it and the
// tally of what they lack.
type target struct {
	id, org, repo string
	hooks         []Webhook
	backlog       *tally
}

// writeCursor raises webhook's cursor value on repoID to last and logs a
// failure.
func (b *Bridge) writeCursor(ctx context.Context, log *slog.Logger, repoID, webhook string, last uint64) error {
	wctx, cancel := b.writeContext(ctx)
	defer cancel()
	unlock, err := b.lockCursor(wctx, repoID)
	if err == nil {
		_, err = advance(wctx, b.cfg.Store, repoID, map[string]uint64{webhook: last})
		unlock()
	}
	if err != nil {
		log.ErrorContext(ctx, "write cursor", "webhook", webhook, "error", err)
	}
	return err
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
		var next *margitv1.Cursor
		unlock, err := p.b.lockCursor(wctx, p.repo.ID)
		if err == nil {
			next, err = start(wctx, p.b.cfg.Store, p.repo.ID, missing)
			unlock()
		}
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

// pass is one sweep's or one turn's work on one repository's manifest
// snapshot.
type pass struct {
	b    *Bridge
	repo Repo
	seq  uint64

	// manifest is the snapshot that every entry is read through.
	manifest *margitv1.Manifest

	// entries starts as the manifest's entries. Older ones are added from the
	// checkpoint chain, starting at older, only when a webhook needs them.
	entries []seqRef
	older   *margitv1.ObjectRef

	// keep reports whether to go on, and is called before every delivery.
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
		rctx, cancel := p.b.readContext(ctx)
		c, err := checkpoint.Read(rctx, p.b.cfg.Store, p.repo.ID, p.older)
		cancel()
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

// entry reads the entry of sr. An entry that the log of the manifest can't have is
// damage, so neither a delivery nor the search for a start gets past it.
func (p *pass) entry(ctx context.Context, sr seqRef) (*margitv1.Entry, error) {
	rctx, cancel := p.b.readContext(ctx)
	defer cancel()
	_, e, err := wal.Read(rctx, p.b.cfg.Store, p.b.cfg.Verifier, p.repo.ID, sr.ref)
	if err != nil {
		return nil, err
	}
	if err := wal.CheckAutomaticVersion(p.manifest, e); err != nil {
		return nil, fmt.Errorf("eventbridge: entry %s %w", sr.ref.GetKey(), err)
	}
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
// number it delivered in full. Once turnTime has passed since its first send,
// it stops before the next one with errTurnOver, even inside an entry.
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
	rk := retryKey{p.repo.ID, w.Name}
	var first time.Time
	over := func() bool { return !first.IsZero() && p.b.cfg.Now().Sub(first) >= turnTime }
	for _, sr := range p.entries {
		if sr.seq <= from {
			continue
		}
		if over() {
			return last, errTurnOver
		}
		e, err := p.entry(ctx, sr)
		if err != nil {
			return last, err
		}
		skip := p.b.accepted(rk, sr.ref.GetKey())
		for i, u := range e.GetPush().GetUpdates() {
			if i < skip {
				continue
			}
			if over() {
				return last, errTurnOver
			}
			body, err := Payload(p.repo, u)
			if err != nil {
				return last, err
			}
			if !p.keep() {
				return last, errStopped
			}
			if first.IsZero() {
				first = p.b.cfg.Now()
			}
			if err := p.b.sendEvent(ctx, w, EventID(p.repo.ID, sr.seq, u.GetRef()), body); err != nil {
				return last, err
			}
			p.b.setAccepted(rk, sr.ref.GetKey(), i+1)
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
