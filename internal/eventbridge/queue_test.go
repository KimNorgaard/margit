package eventbridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/lease"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// sends records the events a bridge sends, and runs on, if set, before each.
type sends struct {
	mu  sync.Mutex
	ids []string
	on  func(n int) error
}

func (s *sends) send(_ context.Context, _ Webhook, id string, _ []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.on != nil {
		if err := s.on(len(s.ids)); err != nil {
			return err
		}
	}
	s.ids = append(s.ids, id)
	return nil
}

// refs returns n creates and the IDs of their events in entry 2 of repoID, its
// first push.
func refs(repoID string, n int) (updates []*margitv1.RefUpdate, ids []string) {
	for i := range n {
		ref := fmt.Sprintf("refs/heads/b%03d", i)
		updates = append(updates, create(ref, oidA))
		ids = append(ids, EventID(repoID, 2, []byte(ref)))
	}
	return updates, ids
}

// TestSlowWebhookDelaysNoOther checks that a receiver that never answers, with
// a backlog on more repositories than there are workers, delays neither
// another webhook's events nor the next sweep.
func TestSlowWebhookDelaysNoOther(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t)
		for i := range 4 {
			e.pushTo(e.addRepo("slow", fmt.Sprint("r", i)), create("refs/heads/main", oidA))
		}
		b := e.bridge(Webhook{Name: "slow", Repos: []string{"slow/*"}}, Webhook{Name: "fast", Repos: []string{"acme/app"}})
		b.cfg.Workers = 2
		b.cfg.Now = time.Now
		sent := make(chan struct{}, 10)
		b.sendEvent = func(ctx context.Context, w Webhook, _ string, _ []byte) error {
			if w.Name == "slow" {
				<-ctx.Done()
				return ctx.Err()
			}
			sent <- struct{}{}
			return nil
		}
		runBridge(t, b)

		// The second push has no nudge, so only a second sweep delivers it.
		for i := range 2 {
			e.push(create(fmt.Sprint("refs/heads/b", i), oidA))
			time.Sleep(SweepEvery + time.Second)
			synctest.Wait()
			if len(sent) != 1 {
				t.Fatalf("%d events within a sweep interval, want 1", len(sent))
			}
			<-sent
		}
	})
}

// TestTurns checks that a repository with a long backlog on a slow receiver
// lets another repository's event through after one turn, with one worker.
func TestTurns(t *testing.T) {
	e := newEnv(t)
	other := e.addRepo("zeta", "app")
	for i := range 20 {
		e.push(create(fmt.Sprint("refs/heads/b", i), oidA))
	}
	seq := e.pushTo(other, create("refs/heads/main", oidA))
	b := e.bridge(Webhook{Name: "slow", Repos: []string{"acme/*", "zeta/*"}})
	// The first send waits until the sweep has queued both repositories, or
	// under load acme's first turn can end before zeta is queued. The delay
	// slows the sweep's read of zeta, so the test fails without the wait.
	e.s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/" + other + "/*", Fault: fake.Delay(100 * time.Millisecond)})
	queued := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(queued) }) }
	defer release()
	s := &sends{on: func(n int) error {
		if n == 0 {
			<-queued
		}
		e.clock.add(time.Second)
		return nil
	}}
	b.sendEvent = s.send
	if !b.hold(t.Context()) {
		t.Fatal("the bridge doesn't hold the lease")
	}
	b.startSenders(t.Context())
	b.sweep(t.Context())
	release()
	b.senders.Wait()

	if len(s.ids) != 21 {
		t.Fatalf("%d events, want 21", len(s.ids))
	}
	if i := slices.Index(s.ids, EventID(other, seq, []byte("refs/heads/main"))); i != int(turnTime/time.Second) {
		t.Fatalf("the other repository's event was number %d, want it right after the first turn", i)
	}
}

// TestEntrySpansTurns checks that an entry too big for one turn is sent once
// and in order, and that the cursor passes it only at the end.
func TestEntrySpansTurns(t *testing.T) {
	e := newEnv(t)
	updates, want := refs(e.repoID, 12)
	seq := e.push(updates...)
	b := e.bridge(Webhook{Name: "slow", Repos: []string{"acme/app"}})
	s := &sends{on: func(n int) error {
		e.clock.add(time.Second)
		if d := e.delivered()["slow"]; d >= seq {
			t.Errorf("cursor at %d before event %d was sent", d, n)
		}
		return nil
	}}
	b.sendEvent = s.send
	e.sweep(b)
	if !slices.Equal(s.ids, want) {
		t.Fatalf("events = %q, want %q", s.ids, want)
	}
	if d := e.delivered()["slow"]; d != seq {
		t.Fatalf("cursor at %d, want %d", d, seq)
	}
	if len(b.retries) != 0 {
		t.Fatalf("retries = %v after everything was delivered, want none", b.retries)
	}
}

// TestRetryInsideEntry checks that a retry continues after the events of an
// entry that the receiver accepted, and that a new pod starts the entry over.
func TestRetryInsideEntry(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprint("restart=", restart), func(t *testing.T) {
			e := newEnv(t)
			updates, want := refs(e.repoID, 3)
			e.push(updates...)
			w := Webhook{Name: "w", Repos: []string{"acme/app"}}
			b := e.bridge(w)
			fail := true
			s := &sends{on: func(n int) error {
				if n == 2 && fail {
					fail = false
					return errors.New("down")
				}
				return nil
			}}
			b.sendEvent = s.send
			e.sweep(b)
			if restart {
				if err := b.lease.Release(t.Context()); err != nil {
					t.Fatal(err)
				}
				b = e.bridge(w)
				b.sendEvent = s.send
				want = append(want[:2:2], want...)
			}
			e.clock.add(minBackoff)
			e.sweep(b)
			if !slices.Equal(s.ids, want) {
				t.Fatalf("events = %q, want %q", s.ids, want)
			}
		})
	}
}

// TestNudgeWhileRunning checks that a push committed during its repository's
// turn is delivered without another sweep.
func TestNudgeWhileRunning(t *testing.T) {
	e := newEnv(t)
	e.push(create("refs/heads/a", oidA))
	b := e.bridge(Webhook{Name: "w", Repos: []string{"acme/app"}})
	var last uint64
	s := &sends{on: func(n int) error {
		if n == 0 {
			last = e.push(create("refs/heads/b", oidA))
			b.Nudge(e.repoID, "acme", "app")
		}
		return nil
	}}
	b.sendEvent = s.send
	e.sweep(b)
	if len(s.ids) != 2 || e.delivered()["w"] != last {
		t.Fatalf("%d events, cursor %v, want 2 and %d", len(s.ids), e.delivered(), last)
	}
}

// TestNudgeSendsNothing checks the nudges that leave a webhook to the sweep,
// on the lease holder.
func TestNudgeSendsNothing(t *testing.T) {
	w := Webhook{Name: "w", Repos: []string{"acme/app"}}
	t.Run("backoff", func(t *testing.T) {
		e := newEnv(t)
		e.push(create("refs/heads/a", oidA))
		b := e.bridge(w)
		calls := 0
		b.sendEvent = func(context.Context, Webhook, string, []byte) error {
			calls++
			return errors.New("down")
		}
		e.sweep(b)
		e.nudge(b)
		if rt := b.retries[retryKey{e.repoID, "w"}]; calls != 1 || rt.delay != minBackoff {
			t.Fatalf("%d calls and a delay of %v, want 1 and %v", calls, rt.delay, minBackoff)
		}
	})
	t.Run("no start value", func(t *testing.T) {
		e := newEnv(t)
		e.clock.add(-2 * startAge)
		e.push(create("refs/heads/old", oidA))
		e.clock.add(2 * startAge)
		seq := e.push(create("refs/heads/new", oidA))
		b := e.bridge(w)
		s := &sends{}
		b.sendEvent = s.send
		b.hold(t.Context())
		e.nudge(b)
		if len(s.ids) != 0 {
			t.Fatalf("a nudge sent %d events to a webhook without a start value", len(s.ids))
		}
		e.sweep(b)
		if want := []string{EventID(e.repoID, seq, []byte("refs/heads/new"))}; !slices.Equal(s.ids, want) {
			t.Fatalf("events = %q, want only the push younger than an hour", s.ids)
		}
	})
}

// TestNudgeWithoutLease checks that a pod without the lease gives a push one
// turn, however many events it has.
func TestNudgeWithoutLease(t *testing.T) {
	e := newEnv(t)
	if !e.bridge().hold(t.Context()) {
		t.Fatal("the holder didn't take the lease")
	}
	if _, err := advance(t.Context(), e.s, e.repoID, map[string]uint64{"w": 1}); err != nil {
		t.Fatal(err)
	}
	updates, want := refs(e.repoID, 12)
	e.push(updates...)
	b := e.bridge(Webhook{Name: "w", Repos: []string{"acme/app"}})
	s := &sends{on: func(int) error {
		e.clock.add(time.Second)
		return nil
	}}
	b.sendEvent = s.send
	e.nudge(b)
	if want := want[:turnTime/time.Second]; !slices.Equal(s.ids, want) {
		t.Fatalf("%d events, want the first %d", len(s.ids), len(want))
	}
}

// TestLeaseLostEmptiesQueues checks that a pod that loses the lease sends
// nothing more of what its sweep queued.
func TestLeaseLostEmptiesQueues(t *testing.T) {
	e := newEnv(t)
	for i := range 5 {
		// Each lacks only its newest entry, which a pod may send without the
		// lease after a nudge.
		id := e.addRepo("acme", fmt.Sprint("r", i))
		if _, err := advance(t.Context(), e.s, id, map[string]uint64{"w": 1}); err != nil {
			t.Fatal(err)
		}
		e.pushTo(id, create("refs/heads/main", oidA))
	}
	b := e.bridge(Webhook{Name: "w", Repos: []string{"acme/*"}})
	swept := make(chan struct{})
	s := &sends{on: func(int) error {
		<-swept
		e.clock.add(lease.Validity)
		return nil
	}}
	b.sendEvent = s.send
	b.hold(t.Context())
	b.startSenders(t.Context())
	b.sweep(t.Context())
	close(swept)
	b.senders.Wait()
	if len(s.ids) != 1 {
		t.Fatalf("%d events, want only the one in flight", len(s.ids))
	}
	if len(b.jobs) != 0 {
		t.Fatalf("%d jobs left, want none", len(b.jobs))
	}
}

// TestRunReleasesAfterSenders checks that Run frees the lease only after every
// send has ended.
func TestRunReleasesAfterSenders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t)
		e.push(create("refs/heads/main", oidA))
		b := e.bridge(Webhook{Name: "w", Repos: []string{"acme/app"}})
		b.cfg.Now = time.Now
		holder := func() []byte {
			o, err := e.s.Get(t.Context(), LeaseKey, "")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = o.Body.Close() }()
			var raw bytes.Buffer
			_, _ = raw.ReadFrom(o.Body)
			l, err := lease.Decode(raw.Bytes())
			if err != nil {
				t.Fatal(err)
			}
			return l.GetHolder()
		}
		b.sendEvent = func(ctx context.Context, _ Webhook, _ string, _ []byte) error {
			<-ctx.Done()
			time.Sleep(3 * time.Second)
			if len(holder()) == 0 {
				t.Error("the lease was free during a send")
			}
			return ctx.Err()
		}
		stop := runBridge(t, b)
		time.Sleep(time.Second)
		stop()
		if len(holder()) != 0 {
			t.Error("Run kept the lease")
		}
	})
}

// hangOnce hangs the first Get of a key that contains part until its context
// ends.
type hangOnce struct {
	*fake.Store
	part string
	once sync.Once
}

func (s *hangOnce) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	var err error
	if strings.Contains(key, s.part) {
		s.once.Do(func() {
			<-ctx.Done()
			err = ctx.Err()
		})
	}
	if err != nil {
		return nil, err
	}
	return s.Store.Get(ctx, key, ifNoneMatch)
}

// TestHangingRead checks that a store read that hangs while the lease is
// renewed ends, and that the event is delivered later.
func TestHangingRead(t *testing.T) {
	for _, part := range []string{"names/", "/manifest", "events/cursors/", "/wal/"} {
		t.Run(part, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t)
				if _, err := advance(t.Context(), e.s, e.repoID, map[string]uint64{"w": 1}); err != nil {
					t.Fatal(err)
				}
				e.push(create("refs/heads/main", oidA))
				b := e.bridge(Webhook{Name: "w", Repos: []string{"acme/app"}})
				b.cfg.Now = time.Now
				b.cfg.Store = &hangOnce{Store: e.s, part: part}
				s := &sends{}
				b.sendEvent = s.send
				runBridge(t, b)
				time.Sleep(lease.Validity + lease.TTL + 2*SweepEvery)
				synctest.Wait()
				s.mu.Lock()
				defer s.mu.Unlock()
				if len(s.ids) != 1 {
					t.Fatalf("%d events, want 1", len(s.ids))
				}
			})
		})
	}
}

// hangingList is a store whose listing hangs after first results.
type hangingList struct {
	*fake.Store
	first int
}

func (s hangingList) List(ctx context.Context, _, _ string) iter.Seq2[objectstore.Entry, error] {
	return func(yield func(objectstore.Entry, error) bool) {
		for range s.first {
			if !yield(objectstore.Entry{Key: "names/acme/app"}, nil) {
				return
			}
		}
		<-ctx.Done()
		yield(objectstore.Entry{}, ctx.Err())
	}
}

// TestHangingList checks that a listing that hangs ends without help from the
// lease's deadline.
func TestHangingList(t *testing.T) {
	for _, first := range []int{0, 1} {
		synctest.Test(t, func(t *testing.T) {
			e := newEnv(t)
			b := e.bridge()
			b.hold(t.Context())
			b.cfg.Store = hangingList{e.s, first}
			start := time.Now()
			var stopped atomic.Bool
			if b.list(t.Context(), nil, nil, &stopped) || stopped.Load() {
				t.Fatalf("a listing that hung after %d results didn't fail", first)
			}
			if d := time.Since(start); d != lease.Validity {
				t.Fatalf("the listing ended after %v, want %v", d, lease.Validity)
			}
		})
	}
}

// TestHangingAcquire checks that taking the lease gives up on a store that
// hangs, because turns wait for it.
func TestHangingAcquire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t)
		b := e.bridge()
		b.lease = lease.New(&hangOnce{Store: e.s, part: LeaseKey}, LeaseKey, bytes.Repeat([]byte{1}, 16), time.Now)
		start := time.Now()
		if b.hold(t.Context()) {
			t.Fatal("took the lease from a store that hangs")
		}
		if d := time.Since(start); d != lease.Validity {
			t.Fatalf("gave up after %v, want %v", d, lease.Validity)
		}
	})
}

// TestNudgesKeepOrder checks that nudges during a turn start no second send
// for the same repository, with senders to spare.
func TestNudgesKeepOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t)
		updates, want := refs(e.repoID, 10)
		e.push(updates...)
		b := e.bridge(Webhook{Name: "w", Repos: []string{"acme/app"}})
		b.cfg.Now = time.Now
		b.cfg.Workers = 4
		var mu sync.Mutex
		var got []string
		var busy atomic.Int32
		b.sendEvent = func(_ context.Context, _ Webhook, id string, _ []byte) error {
			if busy.Add(1) > 1 {
				t.Error("two sends for one repository at once")
			}
			defer busy.Add(-1)
			b.Nudge(e.repoID, "acme", "app")
			time.Sleep(time.Second)
			mu.Lock()
			defer mu.Unlock()
			got = append(got, id)
			return nil
		}
		e.sweep(b)
		if !slices.Equal(got, want) {
			t.Fatalf("events = %q, want %q", got, want)
		}
	})
}

// TestLeaseLostDropsRunning checks that a running job that was to go back to
// the queue doesn't once the lease is lost.
func TestLeaseLostDropsRunning(t *testing.T) {
	e := newEnv(t)
	if _, err := advance(t.Context(), e.s, e.repoID, map[string]uint64{"w": 1}); err != nil {
		t.Fatal(err)
	}
	e.push(create("refs/heads/a", oidA), create("refs/heads/b", oidA))
	b := e.bridge(Webhook{Name: "w", Repos: []string{"acme/app"}})
	s := &sends{on: func(int) error {
		b.Nudge(e.repoID, "acme", "app")
		e.clock.add(lease.Validity)
		return nil
	}}
	b.sendEvent = s.send
	e.sweep(b)
	if len(s.ids) != 1 {
		t.Fatalf("%d events, want only the one in flight", len(s.ids))
	}
	if b.enqueueHeld(job{target: target{id: e.repoID}, hook: Webhook{Name: "w"}}) || len(b.jobs) != 0 {
		t.Fatal("a sweep queued a job without the lease")
	}
}

// slowStore answers each Get and Put after 25 ms.
type slowStore struct{ *fake.Store }

func (s slowStore) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	time.Sleep(25 * time.Millisecond)
	return s.Store.Get(ctx, key, ifNoneMatch)
}

func (s slowStore) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	time.Sleep(25 * time.Millisecond)
	return s.Store.Put(ctx, key, body, size, cond)
}

// TestWebhooksShareCursor checks that many webhooks of one repository record a
// push one after another, and don't fail each other's cursor writes.
func TestWebhooksShareCursor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t)
		hooks := make([]Webhook, 0, 20)
		values := map[string]uint64{}
		for i := range 20 {
			name := fmt.Sprint("w", i)
			hooks = append(hooks, Webhook{Name: name, Repos: []string{"acme/app"}})
			values[name] = 1
		}
		if _, err := advance(t.Context(), e.s, e.repoID, values); err != nil {
			t.Fatal(err)
		}
		seq := e.push(create("refs/heads/main", oidA))
		b := e.bridge(hooks...)
		b.cfg.Store = slowStore{e.s}
		b.sendEvent = (&sends{}).send
		start := time.Now()
		e.nudge(b)
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("20 webhooks took %v", d)
		}
		for name, v := range e.delivered() {
			if v != seq {
				t.Errorf("cursor of %s at %d, want %d", name, v, seq)
			}
		}
	})
}
