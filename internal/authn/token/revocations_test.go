package token

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func clock() time.Time { return now }

func stored(t *testing.T, s objectstore.Getter) (*margitv1.Revocations, []byte, objectstore.Version) {
	t.Helper()
	o, err := s.Get(t.Context(), RevocationsKey, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(o.Body)
	if err != nil {
		t.Fatal(err)
	}
	r, err := DecodeRevocations(b)
	if err != nil {
		t.Fatal(err)
	}
	return r, b, o.Version
}

func put(t *testing.T, s objectstore.Putter, r *margitv1.Revocations, extra []byte) {
	t.Helper()
	b, err := proto.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	b = append(b, extra...)
	if _, err := s.Put(t.Context(), RevocationsKey, strings.NewReader(string(b)), int64(len(b)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
}

func TestDecodeRevocationsSchemaVersion(t *testing.T) {
	for _, v := range []uint32{0, 2} {
		b, _ := proto.Marshal(&margitv1.Revocations{SchemaVersion: v})
		if _, err := DecodeRevocations(b); !errors.Is(err, ErrSchemaVersion) {
			t.Errorf("version %d: %v, want ErrSchemaVersion", v, err)
		}
	}
	if _, err := DecodeRevocations([]byte{0xff}); err == nil {
		t.Error("decoded garbage")
	}
}

func TestEnsureRevocations(t *testing.T) {
	s := fake.New(clock)
	s.Add(fake.Rule{Op: fake.OpPut, Cond: fake.CondCreateOnly, Times: 1, Fault: fake.DropResponse()})
	if err := EnsureRevocations(t.Context(), s, now); err != nil {
		t.Fatal(err)
	}
	r, _, before := stored(t, s)
	if len(r.GetTokenIds())+len(r.GetSubjects()) != 0 || len(r.GetWriterToken()) != 16 {
		t.Errorf("created %v", r)
	}
	if err := EnsureRevocations(t.Context(), s, now); err != nil {
		t.Fatal(err)
	}
	if _, _, after := stored(t, s); after != before {
		t.Error("EnsureRevocations rewrote an existing object")
	}
}

func TestRevokeIDFaults(t *testing.T) {
	for name, rule := range map[string]fake.Rule{
		"reply lost": {Op: fake.OpPut, Cond: fake.CondIfMatch, Times: 1, Fault: fake.DropResponse()},
		"412":        {Op: fake.OpPut, Cond: fake.CondIfMatch, Times: 1, Fault: fake.Fail(objectstore.ErrPreconditionFailed)},
		"get fails":  {Op: fake.OpGet, Times: 2, Fault: fake.Fail(errors.New("503"))},
	} {
		t.Run(name, func(t *testing.T) {
			s := fake.New(clock)
			if err := EnsureRevocations(t.Context(), s, now); err != nil {
				t.Fatal(err)
			}
			s.Add(rule)
			id := ulid.New(now)
			for range 2 {
				if err := RevokeID(t.Context(), s, id, now); err != nil {
					t.Fatal(err)
				}

				// Checked after each call, so a lost write can't be repaired by the next one.
				if r, _, _ := stored(t, s); !slices.Equal(r.GetTokenIds(), []string{id}) {
					t.Fatalf("IDs %v, want %s once", r.GetTokenIds(), id)
				}
			}
		})
	}
}

func TestRevokeIDRefused(t *testing.T) {
	s := fake.New(clock)
	for _, id := range []string{"", strings.ToLower(ulid.New(now)), ulid.New(now) + "0"} {
		if err := RevokeID(t.Context(), s, id, now); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q: %v, want ErrInvalid", id, err)
		}
	}
	if err := RevokeSubject(t.Context(), s, "", now, now); !errors.Is(err, ErrInvalid) {
		t.Errorf("empty subject: %v, want ErrInvalid", err)
	}
}

// An expired token's ID writes nothing, so pruning can't hide it from the
// read-back.
func TestRevokeIDExpired(t *testing.T) {
	s := fake.New(clock)
	if err := EnsureRevocations(t.Context(), s, now); err != nil {
		t.Fatal(err)
	}
	_, _, before := stored(t, s)
	if err := RevokeID(t.Context(), s, ulid.New(now.Add(-pruneAge-time.Hour)), now); err != nil {
		t.Fatal(err)
	}
	if err := RevokeSubject(t.Context(), s, "alice", now.Add(-pruneAge-time.Hour), now); err != nil {
		t.Fatal(err)
	}
	if _, _, after := stored(t, s); after != before {
		t.Error("revoking an expired token wrote")
	}
}

// A rewrite keeps unknown fields and drops revocations of expired tokens.
func TestRevokeKeepsUnknownAndPrunes(t *testing.T) {
	s := fake.New(clock)
	old, live := ulid.New(now.Add(-pruneAge-time.Hour)), ulid.New(now.Add(-time.Hour))
	unknown := protowire.AppendTag(nil, 99, protowire.BytesType)
	unknown = protowire.AppendBytes(unknown, []byte("from the future"))
	put(t, s, &margitv1.Revocations{
		SchemaVersion: RevocationsSchemaVersion,
		TokenIds:      []string{old, live, "not a ULID"},
		Subjects: []*margitv1.SubjectRevocation{
			{Subject: "old", Before: timestamppb.New(now.Add(-pruneAge - time.Hour))},
			{Subject: "live", Before: timestamppb.New(now.Add(-time.Hour))},
		},
	}, unknown)
	id := ulid.New(now)
	if err := RevokeID(t.Context(), s, id, now); err != nil {
		t.Fatal(err)
	}
	r, b, _ := stored(t, s)
	if !slices.Equal(r.GetTokenIds(), []string{live, "not a ULID", id}) {
		t.Errorf("IDs %v", r.GetTokenIds())
	}
	if len(r.GetSubjects()) != 1 || r.GetSubjects()[0].GetSubject() != "live" {
		t.Errorf("subjects %v", r.GetSubjects())
	}
	if !strings.Contains(string(b), "from the future") {
		t.Error("unknown field dropped")
	}
}

func TestRevokeSubjectMovesForward(t *testing.T) {
	s := fake.New(clock)
	early, late := now.Add(-time.Minute), now.Add(time.Minute)
	for _, before := range []time.Time{late, early} {
		if err := RevokeSubject(t.Context(), s, "alice", before, now); err != nil {
			t.Fatal(err)
		}
	}
	r, _, _ := stored(t, s)
	if len(r.GetSubjects()) != 1 || !r.GetSubjects()[0].GetBefore().AsTime().Equal(late) {
		t.Errorf("subjects %v, want alice before %v", r.GetSubjects(), late)
	}
}

// Writers racing on one subject end with the latest time, whatever order
// their CASes land in.
func TestRevokeSubjectRace(t *testing.T) {
	s := fake.New(clock)
	if err := EnsureRevocations(t.Context(), s, now); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			if err := RevokeSubject(t.Context(), s, "alice", now.Add(time.Duration(i)*time.Second), now); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	r, _, _ := stored(t, s)
	if len(r.GetSubjects()) != 1 || !r.GetSubjects()[0].GetBefore().AsTime().Equal(now.Add(7*time.Second)) {
		t.Errorf("subjects %v, want alice before now+7s", r.GetSubjects())
	}
}

// counter counts GETs and their conditions, and can fail them.
type counter struct {
	objectstore.Getter
	gets, conditional atomic.Int32
	fail              atomic.Bool
}

func (c *counter) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	c.gets.Add(1)
	if ifNoneMatch != "" {
		c.conditional.Add(1)
	}
	if c.fail.Load() {
		return nil, errors.New("store unreachable")
	}
	return c.Getter.Get(ctx, key, ifNoneMatch)
}

func TestRevocationCache(t *testing.T) {
	s := fake.New(clock)
	if err := EnsureRevocations(t.Context(), s, now); err != nil {
		t.Fatal(err)
	}
	at := now
	g := &counter{Getter: s}
	c := NewRevocationCache(g, func() time.Time { return at })
	tok := claims(now.Add(-time.Hour), 2*time.Hour)
	if revoked, err := c.Revoked(t.Context(), tok); revoked || err != nil {
		t.Fatalf("before revoking: %v, %v", revoked, err)
	}

	// Within MaxStale the copy answers without a GET.
	if err := RevokeID(t.Context(), s, tok.GetId(), now); err != nil {
		t.Fatal(err)
	}
	at = now.Add(MaxStale - time.Millisecond)
	if revoked, _ := c.Revoked(t.Context(), tok); revoked || g.gets.Load() != 1 {
		t.Fatalf("within MaxStale: revoked %v after %d GETs", revoked, g.gets.Load())
	}
	at = now.Add(MaxStale)
	if revoked, err := c.Revoked(t.Context(), tok); !revoked || err != nil || g.conditional.Load() != 1 {
		t.Fatalf("after MaxStale: %v, %v after %d conditional GETs", revoked, err, g.conditional.Load())
	}

	// A stale copy that can't be revalidated fails the request.
	g.fail.Store(true)
	at = now.Add(2 * MaxStale)
	if _, err := c.Revoked(t.Context(), tok); err == nil {
		t.Fatal("a stale copy answered while the store was unreachable")
	}

	// The failed read doesn't make the copy fresh.
	if _, err := c.Revoked(t.Context(), tok); err == nil {
		t.Fatal("a stale copy answered after a failed read")
	}
}

func TestRevocationCacheSubject(t *testing.T) {
	s := fake.New(clock)
	// A ULID keeps milliseconds, so the boundary is a whole millisecond.
	if err := RevokeSubject(t.Context(), s, alice.Subject, now.Truncate(time.Millisecond), now); err != nil {
		t.Fatal(err)
	}
	c := NewRevocationCache(s, clock)
	for name, tc := range map[string]struct {
		at      *margitv1.AccessToken
		revoked bool
	}{
		"issued before": {claims(now.Add(-time.Second), time.Hour), true},
		"issued at":     {claims(now, time.Hour), false},
		"other subject": {func() *margitv1.AccessToken {
			a := claims(now.Add(-time.Second), time.Hour)
			a.Subject = "bob"
			return a
		}(), false},
	} {
		if revoked, err := c.Revoked(t.Context(), tc.at); revoked != tc.revoked || err != nil {
			t.Errorf("%s: %v, %v, want %v", name, revoked, err, tc.revoked)
		}
	}
}

func TestRevocationCacheMissing(t *testing.T) {
	c := NewRevocationCache(fake.New(clock), clock)
	if _, err := c.Revoked(t.Context(), claims(now, time.Hour)); !errors.Is(err, objectstore.ErrNotFound) {
		t.Errorf("missing object: %v, want ErrNotFound", err)
	}
}

func FuzzDecodeRevocations(f *testing.F) {
	b, _ := proto.Marshal(&margitv1.Revocations{SchemaVersion: 1, TokenIds: []string{ulid.New(now)}})
	f.Add(b)
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, b []byte) {
		if r, err := DecodeRevocations(b); err == nil && r.GetSchemaVersion() != RevocationsSchemaVersion {
			t.Fatalf("decoded version %d", r.GetSchemaVersion())
		}
	})
}

// A writer refuses an object from a later schema instead of retrying.
func TestRevokeSchemaVersion(t *testing.T) {
	s := fake.New(clock)
	put(t, s, &margitv1.Revocations{SchemaVersion: 2}, nil)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	err := RevokeID(ctx, s, ulid.New(now), now)
	if !errors.Is(err, ErrSchemaVersion) || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("got %v, want ErrSchemaVersion without retrying", err)
	}
}

// The latest time wins when an object holds a subject twice.
func TestRevocationCacheDuplicateSubject(t *testing.T) {
	s := fake.New(clock)
	put(t, s, &margitv1.Revocations{
		SchemaVersion: RevocationsSchemaVersion,
		Subjects: []*margitv1.SubjectRevocation{
			{Subject: alice.Subject, Before: timestamppb.New(now)},
			{Subject: alice.Subject, Before: timestamppb.New(now.Add(-time.Hour))},
		},
	}, nil)
	c := NewRevocationCache(s, clock)
	if revoked, err := c.Revoked(t.Context(), claims(now.Add(-time.Minute), time.Hour)); !revoked || err != nil {
		t.Errorf("%v, %v, want revoked", revoked, err)
	}
}

func TestSubjectBefore(t *testing.T) {
	s := fake.New(clock)
	if err := RevokeSubject(t.Context(), s, "alice", now, now); err != nil {
		t.Fatal(err)
	}
	c := NewRevocationCache(s, clock)
	if before, ok, err := c.SubjectBefore(t.Context(), "alice"); !ok || err != nil || !before.Equal(now) {
		t.Errorf("alice: %v, %v, %v", before, ok, err)
	}
	if _, ok, err := c.SubjectBefore(t.Context(), "bob"); ok || err != nil {
		t.Errorf("bob: %v, %v", ok, err)
	}
	if _, _, err := NewRevocationCache(fake.New(clock), clock).SubjectBefore(t.Context(), "alice"); err == nil {
		t.Error("a missing object answered")
	}
}

// A pod refuses every token while the object has a schema version it doesn't
// know, whether it starts on that version or a writer moves the object to it.
func TestRevocationCacheSchemaVersion(t *testing.T) {
	tok := claims(now.Add(-time.Hour), 2*time.Hour)

	s := fake.New(clock)
	put(t, s, &margitv1.Revocations{SchemaVersion: 2}, nil)
	if revoked, err := NewRevocationCache(s, clock).Revoked(t.Context(), tok); !errors.Is(err, ErrSchemaVersion) {
		t.Errorf("first read: %v, %v, want ErrSchemaVersion", revoked, err)
	}

	s = fake.New(clock)
	if err := EnsureRevocations(t.Context(), s, now); err != nil {
		t.Fatal(err)
	}
	at := now
	c := NewRevocationCache(s, func() time.Time { return at })
	if _, err := c.Revoked(t.Context(), tok); err != nil {
		t.Fatal(err)
	}
	_, _, v := stored(t, s)
	b, _ := proto.Marshal(&margitv1.Revocations{SchemaVersion: 2})
	if _, err := s.Put(t.Context(), RevocationsKey, strings.NewReader(string(b)), int64(len(b)), objectstore.IfMatch(v)); err != nil {
		t.Fatal(err)
	}
	at = now.Add(MaxStale)
	if revoked, err := c.Revoked(t.Context(), tok); !errors.Is(err, ErrSchemaVersion) {
		t.Errorf("after the upgrade: %v, %v, want ErrSchemaVersion", revoked, err)
	}
}

// A rewrite keeps revocations up to 367 days old, which covers a token issued
// with MaxLifetime that is still valid, and drops older ones.
func TestRevokePruneAge(t *testing.T) {
	s := fake.New(clock)
	const day = 24 * time.Hour
	kept, dropped := now.Add(-(367*day - time.Minute)), now.Add(-(367*day + time.Minute))
	keptID, droppedID := ulid.New(kept), ulid.New(dropped)
	put(t, s, &margitv1.Revocations{
		SchemaVersion: RevocationsSchemaVersion,
		TokenIds:      []string{keptID, droppedID},
		Subjects: []*margitv1.SubjectRevocation{
			{Subject: "kept", Before: timestamppb.New(kept)},
			{Subject: "dropped", Before: timestamppb.New(dropped)},
		},
	}, nil)
	id := ulid.New(now)
	if err := RevokeID(t.Context(), s, id, now); err != nil {
		t.Fatal(err)
	}
	r, _, _ := stored(t, s)
	if !slices.Equal(r.GetTokenIds(), []string{keptID, id}) {
		t.Errorf("IDs %v, want %s and %s", r.GetTokenIds(), keptID, id)
	}
	if len(r.GetSubjects()) != 1 || r.GetSubjects()[0].GetSubject() != "kept" {
		t.Errorf("subjects %v, want kept", r.GetSubjects())
	}
}

// A revocation exactly pruneAge old is still written and kept.
func TestRevokePruneAgeExact(t *testing.T) {
	at := now.Truncate(time.Millisecond)
	edge := at.Add(-pruneAge)
	keptID := ulid.New(edge)
	s := fake.New(clock)
	put(t, s, &margitv1.Revocations{
		SchemaVersion: RevocationsSchemaVersion,
		TokenIds:      []string{keptID},
		Subjects:      []*margitv1.SubjectRevocation{{Subject: "kept", Before: timestamppb.New(edge)}},
	}, nil)
	edgeID := ulid.New(edge)
	if err := RevokeID(t.Context(), s, edgeID, at); err != nil {
		t.Fatal(err)
	}
	if err := RevokeSubject(t.Context(), s, "alice", edge, at); err != nil {
		t.Fatal(err)
	}
	r, _, _ := stored(t, s)
	if !slices.Equal(r.GetTokenIds(), []string{keptID, edgeID}) {
		t.Errorf("IDs %v, want %s and %s", r.GetTokenIds(), keptID, edgeID)
	}
	subjects := make([]string, 0, len(r.GetSubjects()))
	for _, sr := range r.GetSubjects() {
		subjects = append(subjects, sr.GetSubject())
	}
	if !slices.Equal(subjects, []string{"kept", "alice"}) {
		t.Errorf("subjects %v, want kept and alice", subjects)
	}
}

// hungGetter answers no read that starts before until, and slow ones after it.
type hungGetter struct {
	objectstore.Getter
	until time.Time
	gets  atomic.Int32
}

func (g *hungGetter) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	g.gets.Add(1)
	if time.Now().Before(g.until) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	select {
	case <-time.After(30 * time.Millisecond):
		return g.Getter.Get(ctx, key, v)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// TestRevocationCacheHungStore sends a request every 7 ms, so none lands on
// the deadline, while the store hangs and after it answers again. Requests during the hang fail together,
// and later ones must not inherit the queue.
func TestRevocationCacheHungStore(t *testing.T) {
	s := fake.New(clock)
	if err := EnsureRevocations(t.Context(), s, now); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		g := &hungGetter{Getter: s, until: start.Add(refreshTimeout)}
		c := NewRevocationCache(g, time.Now)
		var wg sync.WaitGroup
		for range 1600 {
			at := time.Since(start)
			wg.Go(func() {
				_, err := c.Revoked(t.Context(), &margitv1.AccessToken{})
				if hung := at < refreshTimeout; hung != errors.Is(err, context.DeadlineExceeded) || !hung && err != nil {
					t.Errorf("request at %v: %v", at, err)
				}
				if end := time.Since(start); at < refreshTimeout && end != refreshTimeout {
					t.Errorf("request at %v ended at %v, want %v", at, end, refreshTimeout)
				}
			})
			synctest.Wait()
			time.Sleep(7 * time.Millisecond)
		}
		wg.Wait()
		if n := g.gets.Load(); n != 2 {
			t.Errorf("%d reads, want 2", n)
		}
	})
}

// A request's own end neither waits for the shared read nor ends it.
func TestRevocationCacheCallerEnds(t *testing.T) {
	s := fake.New(clock)
	if err := EnsureRevocations(t.Context(), s, now); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		c := NewRevocationCache(&hungGetter{Getter: s}, time.Now)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
		defer cancel()
		other := make(chan error, 1)
		go func() {
			time.Sleep(5 * time.Millisecond)
			_, _, err := c.SubjectBefore(t.Context(), "s")
			other <- err
		}()
		start := time.Now()
		if _, err := c.Revoked(ctx, &margitv1.AccessToken{}); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 10*time.Millisecond {
			t.Errorf("Revoked = %v after %v, want its own deadline", err, time.Since(start))
		}
		if err := <-other; err != nil {
			t.Errorf("the other request failed: %v", err)
		}
	})
}
