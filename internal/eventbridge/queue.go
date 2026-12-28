package eventbridge

import (
	"context"
	"errors"
	"time"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// job is one repository whose events one webhook may lack.
type job struct {
	target
	hook Webhook
}

func (j job) key() retryKey { return retryKey{j.id, j.hook.Name} }

// queue holds the jobs of one webhook, first in, first out, so a slow receiver
// delays only its own events.
type queue struct {
	jobs    []job
	senders int
}

// jobState says where a job is. A job without a state is idle.
type jobState int

const (
	queued jobState = iota + 1
	running

	// again is a running job that goes back to the queue when its turn ends.
	again
)

// startSenders lets enqueue start senders, which run until ctx ends.
func (b *Bridge) startSenders(ctx context.Context) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sendCtx = ctx
}

// stopSenders refuses new jobs and waits for the senders, whose context must
// have ended.
func (b *Bridge) stopSenders() {
	b.mu.Lock()
	b.sendCtx = nil
	b.mu.Unlock()
	b.senders.Wait()
}

// enqueue queues j unless it is queued already, and starts a sender if the
// webhook has fewer than cfg.Workers. It never blocks on a delivery.
func (b *Bridge) enqueue(j job) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sendCtx == nil {
		return
	}
	switch b.jobs[j.key()] {
	case queued, again:
		return
	case running:
		b.jobs[j.key()] = again
		return
	}
	q := b.queues[j.hook.Name]
	if q == nil {
		q = &queue{}
		b.queues[j.hook.Name] = q
	}
	b.jobs[j.key()] = queued
	q.jobs = append(q.jobs, j)
	if q.senders < max(b.cfg.Workers, 1) {
		q.senders++
		ctx := b.sendCtx
		b.senders.Go(func() { b.drain(ctx, q) })
	}
}

// enqueueHeld queues j if the pod holds the lease, and reports whether it does.
func (b *Bridge) enqueueHeld(j job) bool {
	b.leaseMu.Lock()
	defer b.leaseMu.Unlock()
	if !b.holds() {
		return false
	}
	b.enqueue(j)
	return true
}

// drain gives the jobs of q one turn each until q is empty or ctx ends.
func (b *Bridge) drain(ctx context.Context, q *queue) {
	for {
		// A lost lease empties q before this takes a job the sweep queued.
		b.keepHeld()
		b.mu.Lock()
		if len(q.jobs) == 0 || ctx.Err() != nil {
			q.senders--
			b.mu.Unlock()
			return
		}
		j := q.jobs[0]
		q.jobs[0] = job{}
		q.jobs = q.jobs[1:]
		b.jobs[j.key()] = running
		b.mu.Unlock()

		more := b.turn(ctx, j)

		b.mu.Lock()
		if more || b.jobs[j.key()] == again {
			b.jobs[j.key()] = queued
			q.jobs = append(q.jobs, j)
		} else {
			delete(b.jobs, j.key())
		}
		b.mu.Unlock()
	}
}

// dropQueued empties every queue and lets no running job go back to one.
// Running jobs stop by themselves.
func (b *Bridge) dropQueued() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, q := range b.queues {
		for _, j := range q.jobs {
			delete(b.jobs, j.key())
		}
		q.jobs = nil
	}
	for k, s := range b.jobs {
		if s == again {
			b.jobs[k] = running
		}
	}
}

// turn sends j's webhook the events above its cursor value for up to about
// turnTime, and reports whether some are left for another turn. Without the
// lease it sends only the newest entry, and only if the webhook lacks no
// other.
func (b *Bridge) turn(ctx context.Context, j job) (more bool) {
	rk := j.key()
	if !b.due(rk) {
		return false
	}
	ctx, cancel, held := b.leaseContext(ctx)
	defer cancel()
	log := b.cfg.Log.With("repo", j.org+"/"+j.repo)
	fail := func(err error) {
		// A read or send cut short by shutdown or a lost lease is no failure.
		if errors.Is(err, errStopped) || ctx.Err() != nil {
			return
		}
		rt := b.backOff(rk)
		log.WarnContext(ctx, "deliver", "webhook", j.hook.Name, "retry_in", rt.delay, "error", err)
	}

	p, c, err := b.snapshot(ctx, j.target)
	if err != nil {
		fail(err)
		return false
	}

	// Only a sweep writes start values. Without one, a send would replay the
	// repository's whole history.
	from, ok := c.GetDelivered()[j.hook.Name]
	if !ok || from >= p.seq || !held && from+1 != p.seq {
		return false
	}
	p.keep = func() bool { return ctx.Err() == nil }
	if held {
		p.keep = func() bool { return b.keep(ctx) }
	}
	last, err := p.safeSend(ctx, j.hook, from)
	if last > from {
		b.resetBackoff(rk)
		if b.writeCursor(ctx, log, j.id, j.hook.Name, last) != nil && (err == nil || errors.Is(err, errTurnOver)) {
			// The next sweep sends these events again.
			return false
		}
	}
	switch {
	case errors.Is(err, errTurnOver):
		// Without the lease, the holder's sweep does the rest.
		return held && p.keep()
	case err != nil:
		fail(err)
	default:
		b.forget(rk)
	}
	return false
}

// leaseContext returns a context that ends with the lease, and true, or a plain
// one and false if the pod doesn't hold the lease.
func (b *Bridge) leaseContext(ctx context.Context) (context.Context, context.CancelFunc, bool) {
	b.leaseMu.Lock()
	defer b.leaseMu.Unlock()
	if !b.holds() {
		ctx, cancel := context.WithCancel(ctx)
		return ctx, cancel, false
	}
	ctx, cancel := b.lease.Context(ctx)
	return ctx, cancel, true
}

// retry is what a pod remembers about a job between turns. All of it can be
// lost, which costs an early retry or events sent twice.
type retry struct {
	next  time.Time
	delay time.Duration

	// The webhook accepted the first sent events of the entry at key, which
	// the cursor doesn't cover until the whole entry is accepted. The key, not
	// the sequence number, names the entry, because a manifest that an
	// operator put back gives the number to another entry.
	entry string
	sent  int
}

// due reports whether rk's backoff has passed.
func (b *Bridge) due(rk retryKey) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.cfg.Now().Before(b.retries[rk].next)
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

func (b *Bridge) resetBackoff(rk retryKey) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if rt, ok := b.retries[rk]; ok {
		rt.next, rt.delay = time.Time{}, 0
		b.retries[rk] = rt
	}
}

// accepted returns how many events of the entry at key the webhook has
// accepted.
func (b *Bridge) accepted(rk retryKey, key string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if rt := b.retries[rk]; rt.entry == key {
		return rt.sent
	}
	return 0
}

func (b *Bridge) setAccepted(rk retryKey, key string, sent int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rt := b.retries[rk]
	rt.entry, rt.sent = key, sent
	b.retries[rk] = rt
}

func (b *Bridge) forget(rk retryKey) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.retries, rk)
}

// forgetIdle forgets rk once its backoff has passed, unless a job is using it.
// A sweep calls it for a webhook that lacks nothing, such as one that another
// pod served.
func (b *Bridge) forgetIdle(rk retryKey) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.jobs[rk] == 0 && !b.cfg.Now().Before(b.retries[rk].next) {
		delete(b.retries, rk)
	}
}

// snapshot reads the manifest and the cursor of t. A missing cursor is empty.
func (b *Bridge) snapshot(ctx context.Context, t target) (*pass, *margitv1.Cursor, error) {
	rctx, cancel := b.readContext(ctx)
	defer cancel()
	snap, err := manifest.Read(rctx, b.cfg.Store, t.id)
	if err != nil {
		return nil, nil, err
	}
	cctx, cancel := b.readContext(ctx)
	defer cancel()
	c, _, err := readCursor(cctx, b.cfg.Store, t.id)
	switch {
	case errors.Is(err, objectstore.ErrNotFound):
		c = &margitv1.Cursor{}
	case err != nil:
		return nil, nil, err
	}
	entries, err := sortedEntries(t.id, snap.Manifest.GetEntries(), snap.Manifest.GetSeq())
	if err != nil {
		return nil, nil, err
	}
	return &pass{
		b: b,
		repo: Repo{
			ID: t.id, Org: t.org, Name: t.repo,
			DefaultBranch: snap.Manifest.GetDefaultBranch(),
			Private:       !manifest.Public(snap.Manifest.GetVisibility()),
			PublicURL:     b.cfg.PublicURL,
		},
		seq:      snap.Manifest.GetSeq(),
		manifest: snap.Manifest,
		entries:  entries,
		older:    snap.Manifest.GetCheckpoint(),
	}, c, nil
}
