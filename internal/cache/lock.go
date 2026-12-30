package cache

import (
	"context"
	"math"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/tracing"
)

// The values of the mode label.
const (
	shared    = "shared"
	exclusive = "exclusive"
)

// rwLock is a readers-writer lock whose waits end with their context. A
// waiting Lock holds back later RLock calls, as with sync.RWMutex, because the
// semaphore serves waiters in order. See docs/adr/0065-cache-lock-waits.md.
type rwLock struct {
	sem *semaphore.Weighted

	mu      sync.Mutex
	waiters int
	next    chan struct{}

	// wait and hold are LockWait and LockHold of Options.
	wait, hold *metrics.Histogram

	// locked is when the exclusive holder got the lock. Only that holder uses it.
	locked time.Time
}

// lockUnits is what Lock takes, and RLock takes one.
const lockUnits = math.MaxInt64

func newRWLock() *rwLock {
	return &rwLock{sem: semaphore.NewWeighted(lockUnits), next: make(chan struct{})}
}

func (l *rwLock) Lock(ctx context.Context) error {
	defer tracing.FromContext(ctx).Step("cache.wait").End()
	start := time.Now()
	err := l.acquire(ctx)
	l.waited(start, exclusive, err)
	if err == nil {
		l.locked = time.Now()
	}
	return err
}

// waited records a wait since start that ended with err.
func (l *rwLock) waited(start time.Time, mode string, err error) {
	result := metrics.Acquired
	if err != nil {
		result = metrics.Canceled
	}
	l.wait.Observe(time.Since(start).Seconds(), mode, string(result))
}

func (l *rwLock) acquire(ctx context.Context) error {
	if l.sem.TryAcquire(lockUnits) {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	l.mu.Lock()
	if l.waiters++; l.waiters == 1 {
		close(l.next)
	}
	l.mu.Unlock()
	err := l.sem.Acquire(ctx, lockUnits)
	l.mu.Lock()
	if l.waiters--; l.waiters == 0 {
		l.next = make(chan struct{})
	}
	l.mu.Unlock()
	return err
}

func (l *rwLock) RLock(ctx context.Context) error {
	defer tracing.FromContext(ctx).Step("cache.wait").End()
	start := time.Now()
	err := l.sem.Acquire(ctx, 1)
	l.waited(start, shared, err)
	return err
}

func (l *rwLock) RUnlock() { l.sem.Release(1) }

// holdShared is RLock with a release that records how long the lock was held. The
// caller calls it once.
func (l *rwLock) holdShared(ctx context.Context) (release func(), err error) {
	if err := l.RLock(ctx); err != nil {
		return nil, err
	}
	locked := time.Now()
	return func() {
		held := time.Since(locked)
		l.RUnlock()
		l.hold.Observe(held.Seconds(), shared)
	}, nil
}

func (l *rwLock) TryLock() bool {
	if !l.sem.TryAcquire(lockUnits) {
		return false
	}
	l.locked = time.Now()
	return true
}

func (l *rwLock) Unlock() {
	held := time.Since(l.locked)
	l.sem.Release(lockUnits)
	l.hold.Observe(held.Seconds(), exclusive)
}

// Waiting returns a channel that the next Lock call to wait closes, or that
// one already waiting has closed.
func (l *rwLock) Waiting() <-chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.next
}

type waitingKey struct{}

// Waiting returns the channel of the repository whose shared lock the Read
// callback that got ctx holds. It closes when a reconcile, push or cache check
// starts to wait for that lock. It returns nil for any other context.
func Waiting(ctx context.Context) <-chan struct{} {
	if ch, ok := ctx.Value(waitingKey{}).(<-chan struct{}); ok {
		return ch
	}
	return nil
}
