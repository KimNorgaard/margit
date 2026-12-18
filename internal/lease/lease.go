// Package lease gives one process at a time a lease on an object store key.
// See docs/adr/0024-webhooks.md.
package lease

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	// SchemaVersion is the only lease schema version this code reads and
	// writes.
	SchemaVersion = 1

	// TTL is how long a pod must see one version of a held lease before it
	// may take the lease over.
	TTL = 30 * time.Second

	// RenewEvery is the longest a holder waits between renews. Both callers
	// renew at about half of it.
	RenewEvery = 10 * time.Second

	// Validity is how long after sending its last write that landed a holder
	// may work. It is shorter than TTL, so a holder stops before any other
	// pod can take over.
	Validity = 20 * time.Second

	// renewTimeout bounds one Renew. When a request hangs, a holder that
	// renews well before RenewEvery can then renew again before its deadline.
	renewTimeout = Validity / 2
)

var (
	// ErrLost means the lease is no longer held. The holder stops the work
	// the lease covers.
	ErrLost = errors.New("lease: lost")

	// ErrSchemaVersion means the lease has a schema version this code doesn't
	// know. Nobody takes it over.
	ErrSchemaVersion = errors.New("lease: unsupported schema version")

	// errNotRenewed means a renew didn't land, and the holder still holds the
	// lease until its deadline.
	errNotRenewed = errors.New("lease: renew didn't land")
)

type store interface {
	objectstore.Getter
	objectstore.Putter
}

// Lease is one process's view of the lease at one key. It isn't safe for
// concurrent use.
type Lease struct {
	s      store
	key    string
	holder []byte
	now    func() time.Time

	ttl, validity time.Duration

	// The version a TryAcquire last saw held by another process, and when it
	// first saw it.
	seen   objectstore.Version
	seenAt time.Time

	// The lease as this process holds it.
	held    bool
	cur     *margitv1.Lease
	version objectstore.Version

	// mu guards deadline and gone, which a Context reads from its own
	// goroutine. gone is closed while the lease isn't held.
	mu       sync.Mutex
	deadline time.Time
	gone     chan struct{}
}

// New returns the lease at key for the process named by holder, 16 random
// bytes chosen once per process. now must carry a monotonic reading, as
// time.Now does, because only differences between its readings are used. It
// panics on a holder of another length, because an empty one would write the
// lease free.
func New(s store, key string, holder []byte, now func() time.Time) *Lease {
	if len(holder) != 16 {
		panic("lease: holder must be 16 bytes")
	}
	gone := make(chan struct{})
	close(gone)
	return &Lease{s: s, key: key, holder: bytes.Clone(holder), now: now, ttl: TTL, validity: Validity, gone: gone}
}

// Held reports whether the holder may work now.
func (l *Lease) Held() bool {
	return l.held && l.left() > 0
}

// drop gives the lease up, which ends every Context at once.
func (l *Lease) drop() {
	l.held = false
	l.mu.Lock()
	defer l.mu.Unlock()
	l.deadline = time.Time{}
	select {
	case <-l.gone:
	default:
		close(l.gone)
	}
}

// left returns the time until the deadline.
func (l *Lease) left() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.deadline.Sub(l.now())
}

// Context returns a copy of ctx that ends at the lease's deadline, or when the
// lease is lost or released, so the work it covers stops there even while a
// request hangs. Each renew that lands moves the deadline, and the context
// with it. Its timers assume that now runs at the rate of time.Now. The caller
// cancels it when the work ends.
func (l *Lease) Context(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	l.mu.Lock()
	gone := l.gone
	l.mu.Unlock()
	if l.left() <= 0 {
		cancel()
		return ctx, cancel
	}
	go func() {
		defer cancel()
		for {
			left := l.left()
			if left <= 0 {
				return
			}
			t := time.NewTimer(left)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-gone:
				t.Stop()
				return
			case <-t.C:
			}
		}
	}()
	return ctx, cancel
}

// TryAcquire takes the lease if it is missing, free, or expired, and reports
// whether this process holds it. A lease held by another process expires once
// TryAcquire has seen the same version for TTL.
func (l *Lease) TryAcquire(ctx context.Context) (bool, error) {
	if l.Held() {
		return true, nil
	}
	l.drop()
	cur, version, err := l.read(ctx)
	cond := objectstore.IfMatch(version)
	switch {
	case errors.Is(err, objectstore.ErrNotFound):
		cur = &margitv1.Lease{SchemaVersion: SchemaVersion}
		cond = objectstore.CreateOnly()
	case err != nil:
		return false, err
	case len(cur.GetHolder()) > 0:
		// A lease this process wrote but lost track of is treated like any
		// other, because the send time of that write is unknown.
		if version != l.seen {
			l.seen, l.seenAt = version, l.now()
			return false, nil
		}
		if l.now().Sub(l.seenAt) < l.ttl {
			return false, nil
		}
	}
	err = l.write(ctx, cur, l.holder, cond)
	switch {
	case err == nil:
		// A reply slower than Validity lands the write with its deadline
		// already past.
		return l.Held(), nil
	case errors.Is(err, errNotRenewed), errors.Is(err, ErrLost):
		return false, nil
	default:
		return false, err
	}
}

// Renew rewrites the lease, which resets every observer's TTL. It returns
// ErrLost when the deadline has passed or another process or a free lease is
// read back. Any other error leaves the lease held until its deadline, and the
// holder renews again.
func (l *Lease) Renew(ctx context.Context) error {
	if !l.Held() {
		l.drop()
		return ErrLost
	}

	// A write that hangs past the deadline can't keep the lease.
	ctx, cancel := context.WithTimeout(ctx, min(l.left(), renewTimeout))
	defer cancel()
	err := l.write(ctx, l.cur, l.holder, objectstore.IfMatch(l.version))
	if errors.Is(err, errNotRenewed) && l.Held() {
		// The read-back gave the version to renew from, so renew at once
		// instead of waiting for the caller's next renew.
		err = l.write(ctx, l.cur, l.holder, objectstore.IfMatch(l.version))
	}
	if !l.Held() {
		l.drop()
		return ErrLost
	}
	return err
}

// Release writes the lease free, so another process can take it at once. It
// is never deleted. If the write fails, the lease expires after TTL.
func (l *Lease) Release(ctx context.Context) error {
	if !l.held {
		return nil
	}
	err := l.write(ctx, l.cur, nil, objectstore.IfMatch(l.version))
	if errors.Is(err, errNotRenewed) {
		// The lease still holds a write of this process, such as a renew
		// whose reply was lost, so free the version read back.
		err = l.write(ctx, l.cur, nil, objectstore.IfMatch(l.version))
	}
	l.drop()
	switch {
	case errors.Is(err, ErrLost):
		return nil
	case errors.Is(err, errNotRenewed):
		return fmt.Errorf("lease: release %s didn't land", l.key)
	default:
		return err
	}
}

// write puts cur with holder and a new writer token under cond. On success it
// holds the lease until Validity after the send. A 412 or an unknown outcome
// is resolved by reading the writer token back.
func (l *Lease) write(ctx context.Context, cur *margitv1.Lease, holder []byte, cond objectstore.Condition) error {
	// The clone keeps fields a newer release added.
	next, ok := proto.Clone(cur).(*margitv1.Lease)
	if !ok {
		return errors.New("lease: clone")
	}
	token := make([]byte, 16)
	_, _ = rand.Read(token)
	next.Holder, next.WriterToken = holder, token
	b, err := proto.Marshal(next)
	if err != nil {
		return fmt.Errorf("lease: encode %s: %w", l.key, err)
	}

	sent := l.now()
	version, err := l.s.Put(ctx, l.key, bytes.NewReader(b), int64(len(b)), cond)
	if err == nil {
		l.hold(next, version, sent)
		return nil
	}
	if !errors.Is(err, objectstore.ErrPreconditionFailed) && !errors.Is(err, objectstore.ErrUnknownOutcome) {
		return fmt.Errorf("lease: write %s: %w", l.key, err)
	}

	got, version, rerr := l.read(ctx)
	switch {
	case rerr != nil:
		return fmt.Errorf("lease: write %s: %w, then %w", l.key, err, rerr)
	case bytes.Equal(got.GetWriterToken(), next.GetWriterToken()):
		l.hold(got, version, sent)
		return nil
	case l.held && bytes.Equal(got.GetHolder(), l.holder):
		// An earlier write of this process, sent after the one the deadline
		// counts from. Its version is the one to renew or release from.
		l.cur, l.version = got, version
		return errNotRenewed
	default:
		l.drop()
		return ErrLost
	}
}

func (l *Lease) hold(cur *margitv1.Lease, version objectstore.Version, sent time.Time) {
	if len(cur.GetHolder()) == 0 {
		l.drop()
		return
	}
	l.held, l.cur, l.version = true, cur, version
	l.mu.Lock()
	defer l.mu.Unlock()
	l.deadline = sent.Add(l.validity)
	select {
	case <-l.gone:
		l.gone = make(chan struct{})
	default:
	}
}

func (l *Lease) read(ctx context.Context) (*margitv1.Lease, objectstore.Version, error) {
	o, err := l.s.Get(ctx, l.key, "")
	if err != nil {
		return nil, "", fmt.Errorf("lease: read %s: %w", l.key, err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(o.Body)
	if err != nil {
		return nil, "", fmt.Errorf("lease: read %s: %w", l.key, err)
	}
	c, err := Decode(b)
	if err != nil {
		return nil, "", fmt.Errorf("lease: read %s: %w", l.key, err)
	}
	return c, o.Version, nil
}

// Decode decodes a lease and checks its schema version.
func Decode(b []byte) (*margitv1.Lease, error) {
	c := &margitv1.Lease{}
	if err := proto.Unmarshal(b, c); err != nil {
		return nil, fmt.Errorf("lease: decode: %w", err)
	}
	if v := c.GetSchemaVersion(); v != SchemaVersion {
		return nil, fmt.Errorf("%w: %d", ErrSchemaVersion, v)
	}
	return c, nil
}
