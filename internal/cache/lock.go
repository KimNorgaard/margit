package cache

import (
	"context"
	"math"
	"sync"

	"golang.org/x/sync/semaphore"
)

// rwLock is a readers-writer lock whose waits end with their context. A
// waiting Lock holds back later RLock calls, as with sync.RWMutex, because the
// semaphore serves waiters in order. See docs/adr/0065-cache-lock-waits.md.
type rwLock struct {
	sem *semaphore.Weighted

	mu      sync.Mutex
	waiters int
	next    chan struct{}
}

// lockUnits is what Lock takes, and RLock takes one.
const lockUnits = math.MaxInt64

func newRWLock() *rwLock {
	return &rwLock{sem: semaphore.NewWeighted(lockUnits), next: make(chan struct{})}
}

func (l *rwLock) Lock(ctx context.Context) error {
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

func (l *rwLock) RLock(ctx context.Context) error { return l.sem.Acquire(ctx, 1) }
func (l *rwLock) TryLock() bool                   { return l.sem.TryAcquire(lockUnits) }
func (l *rwLock) Unlock()                         { l.sem.Release(lockUnits) }
func (l *rwLock) RUnlock()                        { l.sem.Release(1) }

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
