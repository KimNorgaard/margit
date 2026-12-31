package signerkeys

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/sshsig"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// maxStale is how old the copy behind Owners may get before a call revalidates
// it, so a removed key counts for at most this long.
const maxStale = 10 * time.Second

// Owners maps the fingerprint of each key that is registered and not removed to
// the ID of its account. It is shared, so callers don't change it.
type Owners map[sshsig.Fingerprint]string

// ownersCache is a pod's copy of the owners.
type ownersCache struct {
	mu         sync.Mutex
	inflight   *refresh
	version    objectstore.Version
	fetched    time.Time
	generation uint64
	owners     Owners
}

// refresh is one revalidation. Calls that need it wait for done, and owners and
// err are set before done closes.
type refresh struct {
	done    chan struct{}
	highest uint64 // the highest generation that this pod had seen at the start
	owners  Owners
	err     error
}

// Owners returns the owners as of at most 10 seconds ago, with every change that
// this pod made before the call. It fails with ErrUnavailable when the copy is
// older and can't be revalidated. Calls share one revalidation, which doesn't end
// with the call that started it.
func (r *Repository) Owners(ctx context.Context) (Owners, error) {
	c := &r.owners
	highest := r.highest.Load()
	for {
		c.mu.Lock()
		now := r.o.Now()
		if c.owners != nil && now.Sub(c.fetched) < maxStale && c.generation >= highest {
			owners := c.owners
			c.mu.Unlock()
			return owners, nil
		}
		f := c.inflight
		if f == nil {
			f = &refresh{done: make(chan struct{}), highest: r.highest.Load()}
			c.inflight = f
			go r.revalidate(context.WithoutCancel(ctx), f, now)
		}
		c.mu.Unlock()
		select {
		case <-f.done:
			// One that began before a change by this pod may have missed it.
			if f.highest >= highest {
				return f.owners, f.err
			}
		case <-ctx.Done():
			return nil, fmt.Errorf("%w: %w", ErrUnavailable, ctx.Err())
		}
	}
}

// revalidate reads the keys if they changed since the copy, and ends f. Only one
// runs at a time, so nothing else writes to the copy.
func (r *Repository) revalidate(ctx context.Context, f *refresh, now time.Time) {
	c := &r.owners
	c.mu.Lock()
	known := c.version

	// The store calls the version of an older generation current again after
	// somebody put the older object back.
	if c.generation < r.highest.Load() {
		known = ""
	}
	c.mu.Unlock()

	keys, version, err := r.load(ctx, known)
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case err == nil:
		c.owners = make(Owners, len(keys.GetKeys()))
		for _, k := range keys.GetKeys() {
			if k.GetRemovedAt() == nil {
				c.owners[sshsig.Fingerprint(k.GetFingerprint())] = k.GetAccountId()
			}
		}
		c.version, c.generation, c.fetched = version, keys.GetGeneration(), now
	case errors.Is(err, objectstore.ErrNotModified):
		c.fetched = now
	default:
		f.err = err
	}
	if f.err == nil {
		f.owners = c.owners
	}
	c.inflight = nil
	close(f.done)
}

// Confirm reads the verified keys afresh and accepts check's result only if
// the same version was live across its directory read. A cached Owners result
// could pair a removed key with an account that became active later.
func (r *Repository) Confirm(ctx context.Context, check func(*margitv1.SignerKeys) bool) bool {
	keys, version, err := r.load(ctx, "")
	if err != nil || version == "" || !check(keys) || keys.GetGeneration() < r.highest.Load() {
		return false
	}
	o, err := r.o.Store.Get(ctx, Key, version)
	if err == nil {
		_ = o.Body.Close()
		return false
	}
	return errors.Is(err, objectstore.ErrNotModified) && ctx.Err() == nil
}
