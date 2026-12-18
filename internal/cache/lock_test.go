package cache

import (
	"context"
	"errors"
	"testing"
	"time"
)

func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// Waiting closes when a Lock starts to wait, and a new channel follows once
// no Lock waits any more.
func TestWaiting(t *testing.T) {
	l := newRWLock()
	if err := l.RLock(t.Context()); err != nil {
		t.Fatal(err)
	}
	first := l.Waiting()
	if closed(first) {
		t.Fatal("Waiting closed with nobody waiting")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := l.Lock(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Lock = %v, want DeadlineExceeded", err)
	}
	if !closed(first) {
		t.Fatal("Waiting didn't close for a Lock that waited")
	}
	if closed(l.Waiting()) {
		t.Fatal("Waiting still closed after the Lock gave up")
	}
	if l.TryLock() {
		t.Fatal("TryLock succeeded under a shared lock")
	}
	l.RUnlock()
	if !l.TryLock() {
		t.Fatal("TryLock failed on a free lock")
	}
	l.Unlock()
}

// A waiting Lock holds back a later RLock, as with sync.RWMutex.
func TestLockOrder(t *testing.T) {
	l := newRWLock()
	if err := l.RLock(t.Context()); err != nil {
		t.Fatal(err)
	}
	locked := make(chan error, 1)
	go func() { locked <- l.Lock(t.Context()) }()
	<-l.Waiting()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	got := make(chan error, 1)
	go func() { got <- l.RLock(ctx) }()
	select {
	case err := <-got:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("RLock behind a waiting Lock = %v, want DeadlineExceeded", err)
		}
	case <-time.After(time.Second):
		t.Fatal("RLock still waits a second after its deadline")
	}
	l.RUnlock()
	if err := <-locked; err != nil {
		t.Fatal(err)
	}
	l.Unlock()
}
