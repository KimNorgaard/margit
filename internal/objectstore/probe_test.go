package objectstore_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
)

func TestProbe(t *testing.T) {
	s := fake.New(nil)
	for range 2 {
		if err := objectstore.Probe(t.Context(), s); err != nil {
			t.Fatalf("Probe: %v", err)
		}
	}

	// Each probe leaves its own object, under a fresh key.
	var keys []string
	for e, err := range s.List(t.Context(), "", "") {
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, e.Key)
	}
	key := regexp.MustCompile(`^probe/[0-9a-f]{32}$`)
	if len(keys) != 2 || !key.MatchString(keys[0]) || !key.MatchString(keys[1]) {
		t.Errorf("keys = %q, want two distinct probe/<32 hex> keys", keys)
	}
}

// recording keeps the body of every Put.
type recording struct {
	*fake.Store
	bodies []string
}

func (r *recording) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	b, err := io.ReadAll(body)
	if err != nil {
		return "", err
	}
	r.bodies = append(r.bodies, string(b))
	return r.Store.Put(ctx, key, strings.NewReader(string(b)), size, cond)
}

// The probe's bodies have one length and differ, so a store that derives
// versions from size alone repeats one.
func TestProbeBodies(t *testing.T) {
	r := &recording{Store: fake.New(nil)}
	if err := objectstore.Probe(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, b := range r.bodies {
		if len(b) != len(r.bodies[0]) {
			t.Errorf("bodies %q differ in length", r.bodies)
		}
		seen[b] = true
	}
	if len(seen) != 4 {
		t.Errorf("bodies %q, want four different ones", r.bodies)
	}
}

func TestProbeCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := objectstore.Probe(ctx, fake.New(nil)); !errors.Is(err, context.Canceled) {
		t.Errorf("Probe: got %v, want context.Canceled", err)
	}
}

var errBoom = errors.New("boom")

// TestProbeFaults fails each step in turn with a fault on an otherwise correct
// store.
func TestProbeFaults(t *testing.T) {
	cases := []struct {
		step int
		rule fake.Rule
		err  error // the store error the probe wraps, if any
	}{
		{1, fake.Rule{Op: fake.OpPut, Cond: fake.CondIfMatch, Times: 1, Fault: fake.Fail(errBoom)}, errBoom},
		{2, fake.Rule{Op: fake.OpPut, Cond: fake.CondCreateOnly, Times: 1, Fault: fake.DropResponse()}, objectstore.ErrUnknownOutcome},
		{3, fake.Rule{Op: fake.OpPut, Cond: fake.CondCreateOnly, Skip: 1, Fault: fake.Fail(errBoom)}, errBoom},
		{4, fake.Rule{Op: fake.OpPut, Cond: fake.CondIfMatch, Skip: 1, Times: 1, Fault: fake.FailAfter(errBoom)}, errBoom},
		{5, fake.Rule{Op: fake.OpPut, Cond: fake.CondIfMatch, Skip: 2, Fault: fake.Fail(errBoom)}, errBoom},
		{6, fake.Rule{Op: fake.OpGet, Times: 1, Fault: fake.Corrupt()}, nil},
		{7, fake.Rule{Op: fake.OpGet, Skip: 1, Times: 1, Fault: fake.Fail(errBoom)}, errBoom},
		{8, fake.Rule{Op: fake.OpGet, Skip: 2, Fault: fake.Truncate(5)}, nil},
	}
	for _, c := range cases {
		t.Run(fmt.Sprint("step ", c.step), func(t *testing.T) {
			s := fake.New(nil)
			s.Add(c.rule)
			err := objectstore.Probe(t.Context(), s)
			wantStep(t, err, c.step)
			if c.err != nil && !errors.Is(err, c.err) {
				t.Errorf("Probe: got %v, want it to wrap %v", err, c.err)
			}
		})
	}
}

// TestProbeBrokenStores runs the probe against stores that get one part of the
// conditional semantics wrong.
func TestProbeBrokenStores(t *testing.T) {
	cases := []struct {
		name  string
		store broken
		step  int
	}{
		{"creates on If-Match with a missing key", broken{ignoreIfMatchMissing: true}, 1},
		{"returns no version", broken{emptyVersion: true}, 2},
		{"returns no version for If-Match", broken{emptyIfMatchVersion: true}, 4},
		{"ignores If-None-Match on Put", broken{ignoreCreateOnly: true}, 3},
		{"derives versions from size", broken{sizeVersion: true}, 4},
		{"ignores a stale If-Match", broken{ignoreIfMatch: true}, 5},
		{"quotes versions on Get only", broken{quoteGet: true}, 6},
		{"appends to the body on Get", broken{longGet: true}, 6},
		{"ignores If-None-Match on Get", broken{ignoreIfNoneMatch: true}, 7},
		{"answers every conditional Get with 304", broken{alwaysNotModified: true}, 8},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.store.Store = fake.New(nil)
			wantStep(t, objectstore.Probe(t.Context(), &c.store), c.step)
		})
	}
}

func wantStep(t *testing.T, err error, step int) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf(": step %d: ", step)) {
		t.Errorf("Probe: got %v, want a failure at step %d", err, step)
	}
}

// broken wraps the fake to behave like a store with faulty conditional
// semantics. It checks and then acts, which is fine for one sequential caller.
type broken struct {
	*fake.Store
	ignoreIfMatchMissing, ignoreIfMatch, ignoreCreateOnly, ignoreIfNoneMatch, emptyVersion, emptyIfMatchVersion, sizeVersion, quoteGet, longGet, alwaysNotModified bool
}

func sizeVersion(size int64) objectstore.Version {
	return objectstore.Version(fmt.Sprint("size-", size))
}

func (b *broken) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	cur, err := b.Store.Get(ctx, key, "")
	exists := err == nil
	if exists {
		_ = cur.Body.Close()
	}
	switch {
	case b.ignoreIfMatchMissing && !cond.IsCreateOnly() && !exists:
		cond = objectstore.CreateOnly()
	case b.ignoreIfMatch && !cond.IsCreateOnly() && exists, b.ignoreCreateOnly && cond.IsCreateOnly() && exists:
		cond = objectstore.IfMatch(cur.Version)
	case b.sizeVersion && !cond.IsCreateOnly():
		matches := exists && sizeVersion(cur.Size) == cond.MatchVersion()
		cond = objectstore.IfMatch("stale")
		if matches {
			cond = objectstore.IfMatch(cur.Version)
		}
	}
	v, err := b.Store.Put(ctx, key, body, size, cond)
	switch {
	case err != nil:
		return "", err
	case b.emptyVersion, b.emptyIfMatchVersion && !cond.IsCreateOnly():
		return "", nil
	case b.sizeVersion:
		return sizeVersion(size), nil
	}
	return v, nil
}

func (b *broken) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	if b.alwaysNotModified && ifNoneMatch != "" {
		return nil, objectstore.ErrNotModified
	}
	if b.ignoreIfNoneMatch {
		ifNoneMatch = ""
	}
	if !b.sizeVersion {
		o, err := b.Store.Get(ctx, key, ifNoneMatch)
		if err == nil && b.quoteGet {
			o.Version = `"` + o.Version + `"`
		}
		if err == nil && b.longGet {
			o.Body = io.NopCloser(io.MultiReader(o.Body, strings.NewReader("x")))
		}
		return o, err
	}
	o, err := b.Store.Get(ctx, key, "")
	if err != nil {
		return nil, err
	}
	o.Version = sizeVersion(o.Size)
	if o.Version == ifNoneMatch {
		_ = o.Body.Close()
		return nil, objectstore.ErrNotModified
	}
	return o, nil
}

// recorder records the deadline of every call and the keys of the writes
// that succeed.
type recorder struct {
	*fake.Store
	deadlines []time.Time
	writes    []string
}

func (r *recorder) record(ctx context.Context) {
	d, _ := ctx.Deadline()
	r.deadlines = append(r.deadlines, d)
}

func (r *recorder) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	r.record(ctx)
	v, err := r.Store.Put(ctx, key, body, size, cond)
	if err == nil {
		r.writes = append(r.writes, key)
	}
	return v, err
}

func (r *recorder) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	r.record(ctx)
	return r.Store.Get(ctx, key, ifNoneMatch)
}

// Every step runs under one deadline, 30 seconds from the start.
func TestProbeDeadline(t *testing.T) {
	r := &recorder{Store: fake.New(nil)}
	start := time.Now()
	if err := objectstore.Probe(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	end := time.Now()
	if len(r.deadlines) != 8 {
		t.Fatalf("%d calls, want 8", len(r.deadlines))
	}
	d := r.deadlines[0]
	if d.Before(start.Add(30*time.Second)) || d.After(end.Add(30*time.Second)) {
		t.Errorf("deadline %v after the start, want 30s", d.Sub(start))
	}
	for i, got := range r.deadlines {
		if !got.Equal(d) {
			t.Errorf("step %d: deadline %v, want %v", i+1, got, d)
		}
	}
}

// The probe creates its object and rewrites it once.
func TestProbeWritesTwice(t *testing.T) {
	r := &recorder{Store: fake.New(nil)}
	if err := objectstore.Probe(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	if len(r.writes) != 2 || r.writes[0] != r.writes[1] {
		t.Errorf("writes %q, want one key written twice", r.writes)
	}
}
