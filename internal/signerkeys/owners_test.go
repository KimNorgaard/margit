package signerkeys_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signerkeys"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func TestOwners(t *testing.T) {
	writer, st := newKeys(t)
	add(t, writer, alice, 1)
	now := time.Now()
	o := options(t, st)
	o.Now = func() time.Time { return now }
	r := signerkeys.New(o)
	check := func(what string, want signerkeys.Owners) {
		t.Helper()
		got, err := r.Owners(t.Context())
		if err != nil || len(got) != len(want) {
			t.Fatalf("%s: got %v, %v, want %v", what, got, err, want)
		}
		for f, account := range want {
			if got[f] != account {
				t.Errorf("%s: %s belongs to %q, want %q", what, f, got[f], account)
			}
		}
	}
	one := signerkeys.Owners{key(1).Fingerprint: alice}
	check("first read", one)

	// The copy is used for 10 seconds.
	add(t, writer, bob, 2)
	if _, _, err := writer.Remove(t.Context(), actor, key(1).Fingerprint, owner); err != nil {
		t.Fatal(err)
	}
	now = now.Add(10*time.Second - 1)
	check("fresh copy", one)
	now = now.Add(1)
	two := signerkeys.Owners{key(2).Fingerprint: bob}
	check("stale copy", two)

	// An unchanged object is confirmed, and an unreadable one fails once the copy is
	// stale.
	now = now.Add(10 * time.Second)
	check("confirmed copy", two)
	st.Add(fake.Rule{Op: fake.OpGet, Key: signerkeys.Key, Times: 1, Fault: fake.Fail(objectstore.ErrNotFound)})
	now = now.Add(9 * time.Second)
	check("copy during an outage", two)
	now = now.Add(time.Second)
	if got, err := r.Owners(t.Context()); !errors.Is(err, signerkeys.ErrUnavailable) || got != nil {
		t.Errorf("stale copy during an outage: got %v, %v, want ErrUnavailable", got, err)
	}
	check("after the outage", two)

	// This pod sees its own change at once.
	add(t, r, alice, 3)
	check("own change", signerkeys.Owners{key(2).Fingerprint: bob, key(3).Fingerprint: alice})

	// An older object that somebody put back isn't used.
	older := parse(t, object(t, st))
	older.Generation--
	overwrite(t, st, sign(t, older))
	now = now.Add(10 * time.Second)
	if got, err := r.Owners(t.Context()); !errors.Is(err, signerkeys.ErrUnavailable) {
		t.Errorf("older generation: got %v, %v, want ErrUnavailable", got, err)
	}
}

// blockedStore holds back every read until free closes, and counts them.
type blockedStore struct {
	*fake.Store
	free  chan struct{}
	mu    sync.Mutex
	reads int
}

func (s *blockedStore) Get(ctx context.Context, k string, known objectstore.Version) (*objectstore.Object, error) {
	s.mu.Lock()
	s.reads++
	s.mu.Unlock()
	<-s.free
	return s.Store.Get(ctx, k, known)
}

func TestOwnersShareOneRead(t *testing.T) {
	writer, st := newKeys(t)
	add(t, writer, alice, 1)
	o := options(t, st)
	blocked := &blockedStore{Store: st, free: make(chan struct{})}
	o.Store = blocked
	r := signerkeys.New(o)

	// The caller that starts the read leaves, and the read goes on for the others.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if _, err := r.Owners(ctx); !errors.Is(err, signerkeys.ErrUnavailable) || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("caller that left: %v", err)
	}
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if got, err := r.Owners(t.Context()); err != nil || got[key(1).Fingerprint] != alice {
				t.Errorf("got %v, %v", got, err)
			}
		})
	}
	close(blocked.free)
	wg.Wait()
	if blocked.reads != 1 {
		t.Errorf("%d reads, want 1", blocked.reads)
	}
}

// lateStore holds back the answer to its first read until free closes.
type lateStore struct {
	*fake.Store
	later      atomic.Bool
	read, free chan struct{}
}

func (s *lateStore) Get(ctx context.Context, k string, known objectstore.Version) (*objectstore.Object, error) {
	o, err := s.Store.Get(ctx, k, known)
	if !s.later.Swap(true) {
		close(s.read)
		<-s.free
	}
	return o, err
}

// A call after a removal by this pod must not get the answer of a read that began
// before it.
func TestOwnersAfterRemove(t *testing.T) {
	writer, st := newKeys(t)
	add(t, writer, alice, 1)
	o := options(t, st)
	late := &lateStore{Store: st, read: make(chan struct{}), free: make(chan struct{})}
	o.Store = late
	r := signerkeys.New(o)
	go func() { _, _ = r.Owners(t.Context()) }()
	<-late.read
	if _, _, err := r.Remove(t.Context(), actor, key(1).Fingerprint, owner); err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(50*time.Millisecond, func() { close(late.free) })
	if got, err := r.Owners(t.Context()); err != nil || len(got) != 0 {
		t.Errorf("got %v, %v, want no owners", got, err)
	}
}

func TestConfirm(t *testing.T) {
	writer, st := newKeys(t)
	add(t, writer, alice, 1)
	reader := signerkeys.New(options(t, st))
	ctx := t.Context()
	aliceOwns := func(keys *margitv1.SignerKeys) bool {
		return len(keys.GetKeys()) == 1 && keys.GetKeys()[0].GetAccountId() == alice
	}
	if !reader.Confirm(ctx, aliceOwns) {
		t.Fatal("did not confirm the registered key")
	}
	if reader.Confirm(ctx, func(keys *margitv1.SignerKeys) bool {
		// Even a re-signature by another pod changes the version.
		if err := writer.Sign(ctx, actor); err != nil {
			t.Fatal(err)
		}
		return aliceOwns(keys)
	}) {
		t.Error("confirmed across different versions")
	}
	st.Add(fake.Rule{Op: fake.OpGet, Key: signerkeys.Key, Skip: 1, Times: 1, Fault: fake.Fail(objectstore.ErrNotFound)})
	if reader.Confirm(ctx, aliceOwns) {
		t.Error("confirmed after a failed version check")
	}
	if !reader.Confirm(ctx, aliceOwns) {
		t.Error("did not confirm on a fresh attempt")
	}
}

func TestReady(t *testing.T) {
	r, st := newKeys(t)
	if _, err := r.Owners(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, fault := range []fake.Fault{fake.Corrupt(), fake.Fail(objectstore.ErrNotFound)} {
		st.Add(fake.Rule{Op: fake.OpGet, Key: signerkeys.Key, Times: 1, Fault: fault})
		if r.Ready(t.Context()) {
			t.Error("ready without a fresh verified registry")
		}
		if !r.Ready(t.Context()) {
			t.Error("not ready after recovery")
		}
	}
}
