package gc_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/gc"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	obsMarker   = "initial-01JF000000000000000000000M"
	otherMarker = "initial-01JF000000000000000000000N"
)

// observed is a named repository whose review state GC records. m stands for a
// manifest that wal.Guard accepted, because no pod reads a manifest with review
// state yet.
type observed struct {
	*env
	id  string
	m   *margitv1.Manifest
	key token.Key
	o   gc.Observations
}

func tokenKey(t *testing.T, b byte) token.Key {
	t.Helper()
	k, err := token.NewKey(bytes.Repeat([]byte{b}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func newObserved(t *testing.T) *observed {
	t.Helper()
	e := newEnv(t)
	o := &observed{env: e, id: e.id(), key: tokenKey(t, 1)}
	root := &margitv1.ObjectRef{Key: "repos/" + o.id + "/review/" + e.id(), Size: 300, Sha384: make([]byte, 48)}
	o.m = &margitv1.Manifest{SchemaVersion: manifest.SchemaVersion, Seq: 7, Review: &margitv1.ReviewState{Marker: obsMarker, ThroughSeq: 7, Root: root}}
	e.manifest(o.id, &margitv1.Manifest{Seq: 7})
	e.claim("observed", o.id)
	keys := token.Keys{o.key.ID: o.key}
	o.o = gc.Observations{
		Markers: map[string]string{o.id: obsMarker},
		Read: func(context.Context, string) (manifest.Snapshot, error) {
			return manifest.Snapshot{Manifest: o.m}, nil
		},
		Seal: func(repoID, id, marker string, review *margitv1.ReviewState) ([]byte, error) {
			return token.SealObservation(o.key, repoID, id, marker, review)
		},
		Open: func(repoID, id, marker string, record []byte) (*margitv1.ReviewState, error) {
			return token.OpenObservation(keys, repoID, id, marker, record)
		},
	}
	return o
}

func (o *observed) run() error {
	return gc.New(o.s, o.clock.now, slog.New(slog.DiscardHandler)).WithObservations(o.o).Run(o.t.Context())
}

func (o *observed) prefix() string { return "repos/" + o.id + "/review-observations/" }

// written runs GC, which must succeed, and returns the IDs of the observations
// it wrote.
func (o *observed) written() []string {
	o.t.Helper()
	before := o.keys()
	if err := o.run(); err != nil {
		o.t.Fatalf("Run: %v", err)
	}
	var ids []string
	for k := range o.keys() {
		if id, ok := strings.CutPrefix(k, o.prefix()); ok && !before[k] {
			ids = append(ids, id)
		}
	}
	return ids
}

// TestObservationDaily checks what GC records, that the time in the ID is from
// before the manifest read, and both sides of the 1-day limit.
func TestObservationDaily(t *testing.T) {
	o := newObserved(t)
	read, first := o.o.Read, true
	o.o.Read = func(ctx context.Context, id string) (manifest.Snapshot, error) {
		// Only the read for the observation takes time, not the one of the pass.
		if first {
			o.clock.add(time.Minute)
		}
		first = false
		return read(ctx, id)
	}
	start := o.clock.now()
	ids := o.written()
	if len(ids) != 1 || !ulid.Time(ids[0]).Equal(start.Truncate(time.Millisecond)) {
		t.Fatalf("wrote %q, want one with the time before the read", ids)
	}
	got, err := token.OpenObservation(token.Keys{o.key.ID: o.key}, o.id, ids[0], obsMarker, o.content(o.prefix()+ids[0]))
	if err != nil || !proto.Equal(got, o.m.GetReview()) {
		t.Errorf("observation = %v, %v, want %v", got, err, o.m.GetReview())
	}

	o.o.Read = read
	o.clock.add(24*time.Hour - time.Nanosecond)
	if ids := o.written(); len(ids) != 0 {
		t.Errorf("wrote %q with an observation younger than 1 day", ids)
	}
	o.clock.add(time.Nanosecond)
	if ids := o.written(); len(ids) != 1 {
		t.Errorf("wrote %q with an observation 1 day old, want one", ids)
	}
}

func TestObservationNotUsable(t *testing.T) {
	for name, change := range map[string]func(o *observed){
		"no review state":   func(o *observed) { o.m.Review = nil },
		"a gap":             func(o *observed) { o.m.Seq++ },
		"another marker":    func(o *observed) { o.o.Markers[o.id] = otherMarker },
		"a restored marker": func(o *observed) { o.o.Markers[o.id] = "restored-01JF000000000000000000000M" },
		"no marker":         func(o *observed) { delete(o.o.Markers, o.id) },
		"a malformed marker": func(o *observed) {
			o.o.Markers[o.id] = "initial-invalid"
			o.m.Review.Marker = "initial-invalid"
		},
		"no issue key": func(o *observed) { o.o.Seal = nil },
	} {
		t.Run(name, func(t *testing.T) {
			o := newObserved(t)
			change(o)
			if ids := o.written(); len(ids) != 0 {
				t.Errorf("wrote %q, want none", ids)
			}
		})
	}
}

// TestObservationInvalidIgnored checks that an observation that isn't valid
// doesn't delay a new one.
func TestObservationInvalidIgnored(t *testing.T) {
	seal := func(k token.Key, repo, id, marker string) []byte {
		b, err := token.SealObservation(k, repo, id, marker, &margitv1.ReviewState{
			Marker: marker, ThroughSeq: 7,
			Root: &margitv1.ObjectRef{Key: "repos/" + repo + "/review/" + id, Size: 300, Sha384: make([]byte, 48)},
		})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for name, tc := range map[string]struct {
		record func(o *observed, id string) []byte
		want   int
	}{
		"valid":              {func(o *observed, id string) []byte { return seal(o.key, o.id, id, obsMarker) }, 0},
		"unknown key":        {func(o *observed, id string) []byte { return seal(tokenKey(t, 2), o.id, id, obsMarker) }, 1},
		"another repository": {func(o *observed, id string) []byte { return seal(o.key, o.env.id(), id, obsMarker) }, 1},
		"another ID":         {func(o *observed, _ string) []byte { return seal(o.key, o.id, o.env.id(), obsMarker) }, 1},
		"another marker":     {func(o *observed, id string) []byte { return seal(o.key, o.id, id, otherMarker) }, 1},
		"not a record":       {func(*observed, string) []byte { return []byte("x") }, 1},
	} {
		t.Run(name, func(t *testing.T) {
			o := newObserved(t)
			id := o.env.id()
			o.put(o.prefix()+id, tc.record(o, id))
			if ids := o.written(); len(ids) != tc.want {
				t.Errorf("wrote %q, want %d", ids, tc.want)
			}
		})
	}

	t.Run("not read", func(t *testing.T) {
		o := newObserved(t)
		o.put(o.prefix()+o.env.id(), make([]byte, 1025))
		o.put(o.prefix()+"not-a-ulid", []byte("x"))
		o.s.onGet = func(key string) {
			if strings.HasPrefix(key, o.prefix()) {
				t.Errorf("GC read %s", key)
			}
		}
		if ids := o.written(); len(ids) != 1 {
			t.Errorf("wrote %q, want one", ids)
		}
	})
}

// endless is a body that never ends. It counts the bytes read from it.
type endless struct{ n int }

func (e *endless) Read(p []byte) (int, error) {
	e.n += len(p)
	if e.n > 1<<20 {
		return 0, errors.New("read past 1 MiB")
	}
	return len(p), nil
}

func (*endless) Close() error { return nil }

// swapped is a store whose observations grew after GC listed them.
type swapped struct {
	*hidden
	prefix string
	body   *endless
}

func (s *swapped) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	o, err := s.hidden.Get(ctx, key, ifNoneMatch)
	if err == nil && strings.HasPrefix(key, s.prefix) {
		_ = o.Body.Close()
		o.Body = s.body
	}
	return o, err
}

// TestObservationReplaced checks that GC reads no more than a valid observation
// can hold of an object that was small when listed, and ignores it.
func TestObservationReplaced(t *testing.T) {
	o := newObserved(t)
	o.put(o.prefix()+o.env.id(), []byte("x"))
	before := len(o.keys())
	s := &swapped{hidden: o.s, prefix: o.prefix(), body: &endless{}}
	if err := gc.New(s, o.clock.now, slog.New(slog.DiscardHandler)).WithObservations(o.o).Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if s.body.n == 0 || s.body.n > 4096 {
		t.Errorf("GC read %d bytes, want some and at most 4096", s.body.n)
	}
	if got := len(o.keys()) - before; got != 1 {
		t.Errorf("GC wrote %d observations, want 1", got)
	}
}

// TestObservationFails checks that a failure is reported, writes nothing and
// doesn't stop the rest of the run.
func TestObservationFails(t *testing.T) {
	boom := errors.New("boom")
	for name, fail := range map[string]func(o *observed){
		"manifest": func(o *observed) {
			o.o.Read = func(context.Context, string) (manifest.Snapshot, error) { return manifest.Snapshot{}, boom }
		},
		"unsigned manifest": func(o *observed) {
			o.o.Read = wal.NewGuard(o.s, signingtest.Verifier(o.t, fake.New(time.Now))).Read
		},
		"invalid root": func(o *observed) { o.m.Review.Root.Size = 0 },
		"listing":      func(o *observed) { o.s.Add(fake.Rule{Op: fake.OpList, Key: o.prefix(), Fault: fake.Fail(boom)}) },
		"observation": func(o *observed) {
			key := o.prefix() + o.env.id()
			o.put(key, []byte("x"))
			o.s.Add(fake.Rule{Op: fake.OpGet, Key: key, Fault: fake.Fail(boom)})
		},
		"listed observation not found": func(o *observed) {
			key := o.prefix() + o.env.id()
			o.put(key, []byte("x"))
			o.s.Add(fake.Rule{Op: fake.OpGet, Key: key, Fault: fake.Fail(objectstore.ErrNotFound)})
		},
	} {
		t.Run(name, func(t *testing.T) {
			o := newObserved(t)
			orphan := o.pack(o.id)
			o.clock.add(gc.Retention + time.Second)
			fail(o)
			before := o.keys()
			if err := o.run(); err == nil {
				t.Error("Run succeeded")
			}
			after := o.keys()
			for k := range after {
				if !before[k] {
					t.Errorf("GC wrote %s", k)
				}
			}
			if after[orphan.GetData().GetKey()] {
				t.Error("GC kept the orphan pack")
			}
		})
	}
}

// TestObservationLostReply checks that a write whose reply was lost is reported,
// and that the next run finds it.
func TestObservationLostReply(t *testing.T) {
	o := newObserved(t)
	o.s.onPut = func(key string) {
		if strings.HasPrefix(key, o.prefix()) {
			o.s.onPut = nil
			o.s.Add(fake.Rule{Op: fake.OpPut, Key: key, Cond: fake.CondCreateOnly, Fault: fake.DropResponse()})
		}
	}
	if err := o.run(); !errors.Is(err, objectstore.ErrUnknownOutcome) {
		t.Fatalf("Run = %v, want ErrUnknownOutcome", err)
	}
	if ids := o.written(); len(ids) != 0 {
		t.Errorf("wrote %q after the first one landed", ids)
	}
}

// TestReviewObjectsKept checks that GC deletes no observation and no review node
// of an unnamed repository, however old. In the named one it keeps a node that
// isn't older than the observation by the window.
func TestReviewObjectsKept(t *testing.T) {
	o := newObserved(t)
	unnamed := o.env.id()
	o.manifest(unnamed, &margitv1.Manifest{Seq: 1})
	keys := []string{
		"repos/" + o.id + "/review/" + o.env.id(),
		"repos/" + unnamed + "/review/" + o.env.id(),
		"repos/" + unnamed + "/review-observations/" + o.env.id(),
	}
	for _, k := range keys {
		o.put(k, []byte("x"))
	}
	ids := o.written()
	if len(ids) != 1 {
		t.Fatalf("wrote %q, want one", ids)
	}
	o.clock.add(3 * gc.Retention)
	o.written()
	o.kept(keys...)
	if o.keys()[o.prefix()+ids[0]] {
		t.Error("GC kept the old observation of the named repository")
	}
	if o.keys()[manifest.Key(unnamed)] {
		t.Error("GC kept the manifest of the unnamed repository")
	}
}
