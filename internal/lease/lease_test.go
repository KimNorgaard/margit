package lease

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const key = "events/lease"

// clock is a fake monotonic clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Unix(1_000_000, 0)} }

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

var holderA, holderB = bytes.Repeat([]byte{'a'}, 16), bytes.Repeat([]byte{'b'}, 16)

func stored(t *testing.T, s objectstore.Getter) (*margitv1.Lease, objectstore.Version) {
	t.Helper()
	o, err := s.Get(t.Context(), key, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(o.Body)
	if err != nil {
		t.Fatal(err)
	}
	l, err := Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	return l, o.Version
}

func acquire(t *testing.T, l *Lease) bool {
	t.Helper()
	ok, err := l.TryAcquire(t.Context())
	if err != nil {
		t.Fatalf("TryAcquire: %v", err)
	}
	return ok
}

func TestAcquireMissing(t *testing.T) {
	s, c := fake.New(nil), newClock()
	a, b := New(s, key, holderA, c.now), New(s, key, holderB, c.now)
	if !acquire(t, a) || !a.Held() {
		t.Fatal("A didn't acquire a missing lease")
	}
	if got, _ := stored(t, s); !bytes.Equal(got.GetHolder(), holderA) {
		t.Fatalf("holder = %x, want A", got.GetHolder())
	}
	if acquire(t, b) {
		t.Fatal("B acquired a lease A holds")
	}
}

// TestTiming pins the durations ADR 0024 sets. Validity below TTL is what stops
// a holder before another pod can take over.
func TestTiming(t *testing.T) {
	if TTL != 30*time.Second {
		t.Errorf("TTL = %v, want 30s", TTL)
	}
	if Validity != 20*time.Second {
		t.Errorf("Validity = %v, want 20s", Validity)
	}
}

// TestNoExpiryField checks that the lease format has no field a pod could
// read an expiry time from, because pod clocks disagree.
func TestNoExpiryField(t *testing.T) {
	fields := (&margitv1.Lease{}).ProtoReflect().Descriptor().Fields()
	got := make([]string, 0, fields.Len())
	for i := range fields.Len() {
		got = append(got, string(fields.Get(i).Name()))
	}
	if want := []string{"schema_version", "writer_token", "holder"}; !slices.Equal(got, want) {
		t.Fatalf("Lease fields = %v, want %v", got, want)
	}
}

func TestTakeOverAfterTTL(t *testing.T) {
	s, ca, cb := fake.New(nil), newClock(), newClock()
	a, b := New(s, key, holderA, ca.now), New(s, key, holderB, cb.now)
	acquire(t, a)
	if acquire(t, b) {
		t.Fatal("B acquired at first sight")
	}
	cb.add(TTL - time.Second)
	if acquire(t, b) {
		t.Fatal("B acquired before TTL")
	}
	cb.add(time.Second)
	if !acquire(t, b) {
		t.Fatal("B didn't acquire after TTL")
	}

	// A's clock ran slow, so it still thinks it holds the lease. The renew
	// reads B back.
	if !a.Held() {
		t.Fatal("A gave up before its deadline")
	}
	if err := a.Renew(t.Context()); !errors.Is(err, ErrLost) {
		t.Fatalf("Renew = %v, want ErrLost", err)
	}
	if a.Held() {
		t.Fatal("A still holds after ErrLost")
	}
}

func TestRenewKeepsLease(t *testing.T) {
	s, c := fake.New(nil), newClock()
	a, b := New(s, key, holderA, c.now), New(s, key, holderB, c.now)
	acquire(t, a)
	for range 10 {
		if acquire(t, b) {
			t.Fatal("B took over a renewed lease")
		}
		c.add(RenewEvery)
		if err := a.Renew(t.Context()); err != nil {
			t.Fatalf("Renew: %v", err)
		}
	}
}

func TestDeadline(t *testing.T) {
	s, c := fake.New(nil), newClock()
	a := New(s, key, holderA, c.now)
	acquire(t, a)
	_, v := stored(t, s)
	c.add(Validity - time.Nanosecond)
	if !a.Held() {
		t.Fatal("A gave up before its deadline")
	}
	c.add(time.Nanosecond)
	if a.Held() {
		t.Fatal("A holds after its deadline")
	}
	if err := a.Renew(t.Context()); !errors.Is(err, ErrLost) {
		t.Fatalf("Renew = %v, want ErrLost", err)
	}
	if _, v2 := stored(t, s); v2 != v {
		t.Fatal("Renew after the deadline wrote the lease")
	}
}

func TestRelease(t *testing.T) {
	s, c := fake.New(nil), newClock()
	a, b := New(s, key, holderA, c.now), New(s, key, holderB, c.now)
	acquire(t, a)
	acquire(t, b)
	if err := a.Release(t.Context()); err != nil {
		t.Fatal(err)
	}
	if a.Held() {
		t.Fatal("A holds after Release")
	}
	if got, _ := stored(t, s); len(got.GetHolder()) != 0 {
		t.Fatalf("holder = %x after Release, want free", got.GetHolder())
	}
	if !acquire(t, b) {
		t.Fatal("B didn't acquire a free lease at once")
	}
	if err := a.Release(t.Context()); err != nil {
		t.Fatalf("second Release: %v", err)
	}
	if got, _ := stored(t, s); !bytes.Equal(got.GetHolder(), holderB) {
		t.Fatal("A's second Release freed B's lease")
	}
}

func TestReleaseAfterLostRenew(t *testing.T) {
	s, c := fake.New(nil), newClock()
	a := New(s, key, holderA, c.now)
	acquire(t, a)

	// The renew lands, but neither its reply nor the read-back arrives, so A
	// still has the version before it.
	s.Add(fake.Rule{Op: fake.OpPut, Times: 1, Fault: fake.DropResponse()})
	s.Add(fake.Rule{Op: fake.OpGet, Times: 1, Fault: fake.Fail(errors.New("read failed"))})
	if err := a.Renew(t.Context()); err == nil || errors.Is(err, ErrLost) {
		t.Fatalf("Renew = %v, want a retryable error", err)
	}
	if err := a.Release(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, _ := stored(t, s); len(got.GetHolder()) != 0 {
		t.Fatalf("holder = %x after Release, want free", got.GetHolder())
	}
}

func TestReleaseNotLanded(t *testing.T) {
	s, c := fake.New(nil), newClock()
	a := New(s, key, holderA, c.now)
	acquire(t, a)
	s.Add(fake.Rule{Op: fake.OpPut, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
	if err := a.Release(t.Context()); err == nil {
		t.Fatal("Release = nil, want an error when the lease stays held")
	}
}

func TestDroppedReplies(t *testing.T) {
	s, c := fake.New(nil), newClock()
	s.Add(fake.Rule{Op: fake.OpPut, Fault: fake.DropResponse()})
	a := New(s, key, holderA, c.now)
	if !acquire(t, a) {
		t.Fatal("a dropped create reply lost the lease")
	}
	if err := a.Renew(t.Context()); err != nil || !a.Held() {
		t.Fatalf("a dropped renew reply: %v, held %v", err, a.Held())
	}
	b := New(s, key, holderB, c.now)
	acquire(t, b)
	c.add(TTL)
	if err := a.Renew(t.Context()); !errors.Is(err, ErrLost) {
		t.Fatalf("Renew after the deadline = %v", err)
	}
	if !acquire(t, b) {
		t.Fatal("a dropped takeover reply lost the lease")
	}
}

func TestPreconditionFailedOwnWrite(t *testing.T) {
	s, c := fake.New(nil), newClock()
	// A proxy that retries a write that landed reports a 412.
	s.Add(fake.Rule{Op: fake.OpPut, Fault: fake.FailAfter(objectstore.ErrPreconditionFailed)})
	a := New(s, key, holderA, c.now)
	if !acquire(t, a) {
		t.Fatal("a 412 from the own write lost the lease")
	}
	if err := a.Renew(t.Context()); err != nil {
		t.Fatalf("Renew: %v", err)
	}
}

func TestRenewNotLanded(t *testing.T) {
	s, c := fake.New(nil), newClock()
	a := New(s, key, holderA, c.now)
	acquire(t, a)
	s.Add(fake.Rule{Op: fake.OpPut, Times: 2, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
	err := a.Renew(t.Context())
	if err == nil || errors.Is(err, ErrLost) {
		t.Fatalf("Renew = %v, want a retryable error", err)
	}
	if !a.Held() {
		t.Fatal("A gave up before its deadline")
	}
	if err := a.Renew(t.Context()); err != nil {
		t.Fatalf("second Renew: %v", err)
	}
}

func TestRenewAfterOwnLaterWrite(t *testing.T) {
	s, c := fake.New(nil), newClock()
	a := New(s, key, holderA, c.now)
	acquire(t, a)

	// The renew lands, but neither its reply nor the read-back arrives, so A
	// still has the version before it.
	s.Add(fake.Rule{Op: fake.OpPut, Times: 1, Fault: fake.DropResponse()})
	s.Add(fake.Rule{Op: fake.OpGet, Times: 1, Fault: fake.Fail(errors.New("read failed"))})
	if err := a.Renew(t.Context()); err == nil || errors.Is(err, ErrLost) {
		t.Fatalf("Renew = %v, want a retryable error", err)
	}
	_, landed := stored(t, s)

	// The next renew gets a 412 from that write, and renews from its version.
	c.add(RenewEvery)
	if err := a.Renew(t.Context()); err != nil {
		t.Fatalf("Renew after a 412 from the own write = %v, want nil", err)
	}
	if _, v := stored(t, s); v == landed {
		t.Fatal("the renew after a 412 didn't write the lease")
	}
	c.add(Validity - time.Nanosecond)
	if !a.Held() {
		t.Fatal("the deadline didn't move with the renew")
	}
}

// TestContext checks that the work context ends at the deadline, which a
// renew moves.
func TestContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := New(fake.New(nil), key, holderA, time.Now)
		acquire(t, a)
		ctx, cancel := a.Context(t.Context())
		defer cancel()
		time.Sleep(RenewEvery)
		if err := a.Renew(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(Validity - time.Nanosecond)
		synctest.Wait()
		if ctx.Err() != nil {
			t.Fatal("the context ended before the deadline of the renew")
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if ctx.Err() == nil {
			t.Fatal("the context outlived the deadline")
		}
	})
}

// TestContextEndsWhenLost checks that the work context ends as soon as a
// renew reads back another holder, and that a context taken after the
// deadline has already ended.
func TestContextEndsWhenLost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := fake.New(nil)
		a := New(s, key, holderA, time.Now)
		acquire(t, a)
		ctx, cancel := a.Context(t.Context())
		defer cancel()
		synctest.Wait()

		// B writes itself in, as after a pause of A longer than TTL.
		_, v := stored(t, s)
		raw, err := proto.Marshal(&margitv1.Lease{SchemaVersion: SchemaVersion, WriterToken: holderB, Holder: holderB})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Put(t.Context(), key, bytes.NewReader(raw), int64(len(raw)), objectstore.IfMatch(v)); err != nil {
			t.Fatal(err)
		}
		if err := a.Renew(t.Context()); !errors.Is(err, ErrLost) {
			t.Fatalf("Renew = %v, want ErrLost", err)
		}
		synctest.Wait()
		if ctx.Err() == nil {
			t.Fatal("the context outlived ErrLost")
		}

		late, cancel := a.Context(t.Context())
		defer cancel()
		if late.Err() == nil {
			t.Fatal("a context taken without the lease hasn't ended")
		}
	})
}

// TestRenewAfterHang checks that a renew whose write hangs leaves time for
// another one, whether the first landed or not.
func TestRenewAfterHang(t *testing.T) {
	for name, hang := range map[string]fake.Fault{
		"never lands": fake.Delay(time.Hour),
		"lands":       fake.DelayReply(time.Hour),
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := fake.New(nil)
				a := New(s, key, holderA, time.Now)
				acquire(t, a)
				work, cancel := a.Context(t.Context())
				defer cancel()

				time.Sleep(RenewEvery / 2)
				s.Add(fake.Rule{Op: fake.OpPut, Times: 1, Fault: hang})
				if err := a.Renew(t.Context()); err == nil || errors.Is(err, ErrLost) {
					t.Fatalf("Renew = %v, want a retryable error", err)
				}
				if err := a.Renew(t.Context()); err != nil {
					t.Fatalf("second Renew: %v", err)
				}
				time.Sleep(Validity - time.Second)
				if work.Err() != nil {
					t.Error("the work ended although the second renew landed")
				}
			})
		})
	}
}

// TestRenewHangStopsAtDeadline checks that a renew whose write hangs returns
// ErrLost at the deadline.
func TestRenewHangStopsAtDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := fake.New(nil)
		a := New(s, key, holderA, time.Now)
		acquire(t, a)
		s.Add(fake.Rule{Op: fake.OpPut, Fault: fake.Delay(time.Hour)})
		start := time.Now()
		time.Sleep(Validity - renewTimeout/2)
		if err := a.Renew(t.Context()); !errors.Is(err, ErrLost) {
			t.Fatalf("Renew = %v, want ErrLost", err)
		}
		if d := time.Since(start); d > Validity {
			t.Fatalf("Renew returned after %v, past the deadline", d)
		}
	})
}

// slowStore runs a function before each Get, to move a clock while a
// read-back is in flight.
type slowStore struct {
	*fake.Store
	beforeGet func()
}

func (s *slowStore) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	s.beforeGet()
	return s.Store.Get(ctx, key, ifNoneMatch)
}

func TestDeadlineCountsFromSend(t *testing.T) {
	c := newClock()
	s := &slowStore{Store: fake.New(nil), beforeGet: func() {}}
	a := New(s, key, holderA, c.now)
	acquire(t, a)
	s.Add(fake.Rule{Op: fake.OpPut, Times: 1, Fault: fake.DropResponse()})
	s.beforeGet = func() { c.add(Validity + time.Second) }
	if err := a.Renew(t.Context()); !errors.Is(err, ErrLost) {
		t.Fatalf("Renew = %v, want ErrLost, because the deadline counts from the send", err)
	}
	if a.Held() {
		t.Fatal("A holds past the deadline of its last send")
	}
}

// slowPut moves a clock while a Put is in flight, after the write landed.
type slowPut struct {
	*fake.Store
	afterPut func()
}

func (s *slowPut) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	v, err := s.Store.Put(ctx, key, body, size, cond)
	s.afterPut()
	return v, err
}

func TestSlowReplyPastDeadline(t *testing.T) {
	c := newClock()
	s := &slowPut{Store: fake.New(nil), afterPut: func() { c.add(Validity) }}
	a := New(s, key, holderA, c.now)
	if ok, err := a.TryAcquire(t.Context()); ok || err != nil {
		t.Fatalf("TryAcquire = %v, %v, want false after a reply slower than Validity", ok, err)
	}
	s.afterPut = func() {}
	acquire(t, a)
	c.add(TTL)
	if !acquire(t, a) {
		t.Fatal("A didn't take its own expired lease after TTL")
	}
	s.afterPut = func() { c.add(Validity) }
	if err := a.Renew(t.Context()); !errors.Is(err, ErrLost) {
		t.Fatalf("Renew = %v, want ErrLost after a reply slower than Validity", err)
	}
}

// raceGet runs a function once, after the next Get, to let another process
// act between a TryAcquire's read and its write.
type raceGet struct {
	*fake.Store
	afterGet func()
}

func (s *raceGet) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	o, err := s.Store.Get(ctx, key, ifNoneMatch)
	f := s.afterGet
	s.afterGet = func() {}
	f()
	return o, err
}

// TestAcquireRace checks that a TryAcquire whose read is overtaken by another
// process's acquire doesn't also take the lease, so its write is conditional
// on the version that read returned.
func TestAcquireRace(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, s *fake.Store, c *clock, a, b *Lease)
	}{
		{name: "missing", setup: func(*testing.T, *fake.Store, *clock, *Lease, *Lease) {}},
		{name: "free", setup: func(t *testing.T, s *fake.Store, c *clock, _, _ *Lease) {
			t.Helper()
			x := New(s, key, bytes.Repeat([]byte{'x'}, 16), c.now)
			acquire(t, x)
			if err := x.Release(t.Context()); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "expired", setup: func(t *testing.T, s *fake.Store, c *clock, a, b *Lease) {
			t.Helper()
			acquire(t, New(s, key, bytes.Repeat([]byte{'x'}, 16), c.now))
			acquire(t, a)
			acquire(t, b)
			c.add(TTL)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newClock()
			s := &raceGet{Store: fake.New(nil), afterGet: func() {}}
			a, b := New(s, key, holderA, c.now), New(s.Store, key, holderB, c.now)
			tc.setup(t, s.Store, c, a, b)
			s.afterGet = func() {
				if !acquire(t, b) {
					t.Fatal("B didn't acquire")
				}
			}
			if acquire(t, a) {
				t.Fatal("A acquired a lease B took between A's read and A's write")
			}
			if got, _ := stored(t, s); !bytes.Equal(got.GetHolder(), holderB) {
				t.Fatalf("holder = %x, want B", got.GetHolder())
			}
		})
	}
}

func TestNewHolderLength(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("New accepted an empty holder")
		}
	}()
	New(fake.New(nil), key, nil, time.Now)
}

func TestSchemaVersion(t *testing.T) {
	s, c := fake.New(nil), newClock()
	b, err := proto.Marshal(&margitv1.Lease{SchemaVersion: 2})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(t.Context(), key, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	a := New(s, key, holderA, c.now)
	for range 2 {
		if _, err := a.TryAcquire(t.Context()); !errors.Is(err, ErrSchemaVersion) {
			t.Fatalf("TryAcquire = %v, want ErrSchemaVersion", err)
		}
		c.add(TTL)
	}
}

func unknownField() []byte {
	return protowire.AppendString(protowire.AppendTag(nil, 99, protowire.BytesType), "future")
}

func TestKeepsUnknownFields(t *testing.T) {
	s, c := fake.New(nil), newClock()
	b, err := proto.Marshal(&margitv1.Lease{SchemaVersion: SchemaVersion})
	if err != nil {
		t.Fatal(err)
	}
	b = append(b, unknownField()...)
	if _, err := s.Put(t.Context(), key, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	a := New(s, key, holderA, c.now)
	acquire(t, a)
	if err := a.Renew(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := a.Release(t.Context()); err != nil {
		t.Fatal(err)
	}
	got, _ := stored(t, s)
	out, err := proto.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(out, unknownField()) {
		t.Fatal("a rewrite dropped an unknown field")
	}
}

func FuzzDecode(f *testing.F) {
	b, err := proto.Marshal(&margitv1.Lease{SchemaVersion: SchemaVersion, WriterToken: holderA, Holder: holderB})
	if err != nil {
		f.Fatal(err)
	}
	f.Add(b)
	f.Add(append(b, unknownField()...))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, b []byte) {
		l, err := Decode(b)
		if err != nil {
			return
		}
		if l.GetSchemaVersion() != SchemaVersion {
			t.Fatalf("Decode accepted schema version %d", l.GetSchemaVersion())
		}
	})
}

// A holder answers TryAcquire without a request, so a store outage doesn't
// make it think it lost the lease.
func TestAcquireWhileHeld(t *testing.T) {
	s, c := fake.New(nil), newClock()
	a := New(s, key, holderA, c.now)
	acquire(t, a)
	s.Add(fake.Rule{Fault: fake.Fail(errors.New("store down"))})
	if !acquire(t, a) {
		t.Fatal("TryAcquire = false for the holder")
	}
}

// Store errors are returned, and a write that failed outright holds nothing.
func TestAcquireErrors(t *testing.T) {
	errStore := errors.New("store down")
	for name, setup := range map[string]func(*fake.Store){
		"read":  func(s *fake.Store) { s.Add(fake.Rule{Op: fake.OpGet, Fault: fake.Fail(errStore)}) },
		"write": func(s *fake.Store) { s.Add(fake.Rule{Op: fake.OpPut, Fault: fake.Fail(errStore)}) },
	} {
		t.Run(name, func(t *testing.T) {
			s, c := fake.New(nil), newClock()
			a := New(s, key, holderA, c.now)
			setup(s)
			if ok, err := a.TryAcquire(t.Context()); ok || !errors.Is(err, errStore) || a.Held() {
				t.Fatalf("TryAcquire = %v, %v, held %v, want the store error", ok, err, a.Held())
			}
		})
	}
}

func TestAcquireUndecodable(t *testing.T) {
	s, c := fake.New(nil), newClock()
	if _, err := s.Put(t.Context(), key, strings.NewReader("\xff"), 1, objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	if ok, err := New(s, key, holderA, c.now).TryAcquire(t.Context()); ok || err == nil {
		t.Fatalf("TryAcquire = %v, %v, want an error", ok, err)
	}
}

// A renew that fails outright keeps the lease until its deadline, so the next
// renew can try again.
func TestRenewFails(t *testing.T) {
	s, c := fake.New(nil), newClock()
	a := New(s, key, holderA, c.now)
	acquire(t, a)
	errStore := errors.New("store down")
	s.Add(fake.Rule{Op: fake.OpPut, Times: 1, Fault: fake.Fail(errStore)})
	if err := a.Renew(t.Context()); !errors.Is(err, errStore) || errors.Is(err, ErrLost) || !a.Held() {
		t.Fatalf("Renew = %v, held %v, want the store error with the lease held", err, a.Held())
	}
	if err := a.Renew(t.Context()); err != nil {
		t.Fatalf("second Renew: %v", err)
	}
}

// A holder whose clock ran slow releases a lease another process took. The
// release must leave that holder's lease alone.
func TestReleaseAfterTakeOver(t *testing.T) {
	s, ca, cb := fake.New(nil), newClock(), newClock()
	a, b := New(s, key, holderA, ca.now), New(s, key, holderB, cb.now)
	acquire(t, a)
	acquire(t, b)
	cb.add(TTL)
	if !acquire(t, b) || !a.Held() {
		t.Fatal("setup: B didn't take over, or A gave up")
	}
	if err := a.Release(t.Context()); err != nil {
		t.Fatalf("Release = %v, want nil for a lost lease", err)
	}
	if got, _ := stored(t, s); !bytes.Equal(got.GetHolder(), holderB) {
		t.Fatalf("holder = %x after A's Release, want B", got.GetHolder())
	}
}
