package objectstore_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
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

	// Each probe leaves one object for steps 1 to 8 and one for each race, all
	// under fresh keys.
	var keys []string
	for e, err := range s.List(t.Context(), "", "") {
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, e.Key)
	}
	key := regexp.MustCompile(`^probe/[0-9a-f]{32}$`)
	if len(keys) != 8 {
		t.Errorf("%d keys, want 8: %q", len(keys), keys)
	}
	for _, k := range keys {
		if !key.MatchString(k) {
			t.Errorf("key %q, want probe/<32 hex>", k)
		}
	}
}

// recording keeps the body of every Put, by key.
type recording struct {
	*fake.Store
	mu     sync.Mutex
	bodies map[string][]string
}

func (r *recording) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	b, err := io.ReadAll(body)
	if err != nil {
		return "", err
	}
	r.mu.Lock()
	r.bodies[key] = append(r.bodies[key], string(b))
	r.mu.Unlock()
	return r.Store.Put(ctx, key, strings.NewReader(string(b)), size, cond)
}

// The bodies for one key have one length and differ, so a store that derives
// versions from size alone repeats one. In a race, a writer that repeated the
// created body would let a second writer win on a store that derives versions
// from content.
func TestProbeBodies(t *testing.T) {
	r := &recording{Store: fake.New(nil), bodies: map[string][]string{}}
	if err := objectstore.Probe(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	distinct := make([]int, 0, len(r.bodies))
	for key, bodies := range r.bodies {
		seen := map[string]bool{}
		for _, b := range bodies {
			if len(b) != len(bodies[0]) {
				t.Errorf("%s: bodies %q differ in length", key, bodies)
			}
			seen[b] = true
		}
		distinct = append(distinct, len(seen))
	}
	slices.Sort(distinct)
	if want := []int{1, 4, 5, 5, 5}; !slices.Equal(distinct, want) {
		t.Errorf("distinct bodies per key %v, want %v: %q", distinct, want, r.bodies)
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
		got  string
	}{
		{1, fake.Rule{Op: fake.OpPut, Cond: fake.CondIfMatch, Times: 1, Fault: fake.Fail(errBoom)}, errBoom, "a store error"},
		{2, fake.Rule{Op: fake.OpPut, Cond: fake.CondCreateOnly, Times: 1, Fault: fake.DropResponse()}, objectstore.ErrUnknownOutcome, "a store error"},
		{3, fake.Rule{Op: fake.OpPut, Cond: fake.CondCreateOnly, Skip: 1, Fault: fake.Fail(errBoom)}, errBoom, "a store error"},
		{4, fake.Rule{Op: fake.OpPut, Cond: fake.CondIfMatch, Skip: 1, Times: 1, Fault: fake.FailAfter(errBoom)}, errBoom, "a store error"},
		{5, fake.Rule{Op: fake.OpPut, Cond: fake.CondIfMatch, Skip: 2, Fault: fake.Fail(errBoom)}, errBoom, "a store error"},
		{6, fake.Rule{Op: fake.OpGet, Times: 1, Fault: fake.Corrupt()}, nil, "the wrong body"},
		{7, fake.Rule{Op: fake.OpGet, Skip: 1, Times: 1, Fault: fake.Fail(errBoom)}, errBoom, "a store error"},
		{8, fake.Rule{Op: fake.OpGet, Skip: 2, Fault: fake.Truncate(5)}, nil, "the wrong body"},
		{9, fake.Rule{Op: fake.OpGet, Skip: 3, Times: 1, Fault: fake.Fail(errBoom)}, errBoom, "a store error on reading the winner's write"},
		{10, fake.Rule{Op: fake.OpPut, Cond: fake.CondIfMatch, Skip: 15, Fault: fake.Fail(errBoom)}, errBoom, "a store error"},
		{11, fake.Rule{Op: fake.OpGet, Skip: 6, Fault: fake.Fail(errBoom)}, errBoom, "a store error"},
	}
	for _, c := range cases {
		t.Run(fmt.Sprint("step ", c.step), func(t *testing.T) {
			s := fake.New(nil)
			s.Add(c.rule)
			err := objectstore.Probe(t.Context(), s)
			wantFailure(t, err, c.step, c.got)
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
		got   string
	}{
		{"creates on If-Match with a missing key", broken{ignoreIfMatchMissing: true}, 1, "success"},
		{"returns no version", broken{emptyVersion: true}, 2, "an empty version"},
		{"returns no version for If-Match", broken{emptyIfMatchVersion: true}, 4, "an empty version"},
		{"ignores If-None-Match on Put", broken{ignoreCreateOnly: true}, 3, "success"},
		{"derives versions from size", broken{sizeVersion: true}, 4, "the previous version again"},
		{"ignores a stale If-Match", broken{ignoreIfMatch: true}, 5, "success"},
		{"quotes versions on Get only", broken{quoteGet: true}, 6, "the wrong version"},
		{"appends to the body on Get", broken{longGet: true}, 6, "the wrong body"},
		{"fails while sending the body", broken{failGetBody: true}, 6, "an unreadable body"},
		{"ignores If-None-Match on Get", broken{ignoreIfNoneMatch: true}, 7, "success"},
		{"answers every conditional Get with 304", broken{alwaysNotModified: true}, 8, "a store error"},
		{"creates on a real version with a missing key", broken{createOnRealVersion: true}, 10, "success"},
		{"refuses a write and creates the object", broken{createAndRefuse: true}, 11, "success"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.store.Store = fake.New(nil)
			wantFailure(t, objectstore.Probe(t.Context(), &c.store), c.step, c.got)
		})
	}
}

// wantFailure checks the step in the error and the whole description. The
// pattern for what the step wanted has no digits, quotes or slashes, so a key or
// a version can't match it.
func wantFailure(t *testing.T, err error, step int, got string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf(": step %d: ", step)) {
		t.Errorf("Probe: got %v, want a failure at step %d", err, step)
	}
	want := regexp.MustCompile(fmt.Sprintf(`^step %d: want [A-Za-z -]+, got %s$`, step, regexp.QuoteMeta(got)))
	if d := objectstore.DescribeProbeFailure(err); !want.MatchString(d) {
		t.Errorf("DescribeProbeFailure: got %q, want a match for %s", d, want)
	}
}

// The description must not change what callers see of the error itself.
func TestDescribeProbeFailure(t *testing.T) {
	for _, err := range []error{nil, errBoom} {
		if d := objectstore.DescribeProbeFailure(err); d != "" {
			t.Errorf("DescribeProbeFailure(%v) = %q, want none", err, d)
		}
	}

	failing := fake.New(nil)
	failing.Add(fake.Rule{Op: fake.OpPut, Cond: fake.CondIfMatch, Times: 1, Fault: fake.Fail(errBoom)})
	cases := []struct {
		name  string
		store interface {
			objectstore.Getter
			objectstore.Putter
		}
		text  string // the error's text after the key
		cause error
		got   string
	}{
		{"store error", failing, ": boom", errBoom, "a store error"},
		{"unexpected success", &broken{Store: fake.New(nil), ignoreIfMatchMissing: true}, ", got success", nil, "success"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := objectstore.Probe(t.Context(), c.store)
			if err == nil {
				t.Fatal("Probe succeeded")
			}
			text := regexp.MustCompile(`^objectstore: cas probe probe/[0-9a-f]{32}: step 1: want If-Match on a missing key to fail` + c.text + `$`)
			if !text.MatchString(err.Error()) {
				t.Errorf("Probe: got %q, want a match for %s", err, text)
			}
			if cause := errors.Unwrap(err); cause != c.cause { //nolint:errorlint // the direct cause, not the chain
				t.Errorf("Unwrap: got %v, want %v", cause, c.cause)
			}
			want := "step 1: want If-Match on a missing key to fail, got " + c.got
			if d := objectstore.DescribeProbeFailure(fmt.Errorf("start: %w", err)); d != want {
				t.Errorf("DescribeProbeFailure: got %q, want %q", d, want)
			}
		})
	}
}

// broken wraps the fake to behave like a store with faulty conditional
// semantics. It checks and then acts, which is fine for one sequential caller.
type broken struct {
	*fake.Store
	ignoreIfMatchMissing, ignoreIfMatch, ignoreCreateOnly, ignoreIfNoneMatch, emptyVersion, emptyIfMatchVersion, sizeVersion, quoteGet, longGet, failGetBody, alwaysNotModified, createOnRealVersion, createAndRefuse bool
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
	realVersion := !cond.IsCreateOnly() && !strings.Contains(string(cond.MatchVersion()), "probe-missing")
	switch {
	case b.createAndRefuse && realVersion && !exists:
		if _, err := b.Store.Put(ctx, key, body, size, objectstore.CreateOnly()); err != nil {
			return "", err
		}
		return "", objectstore.ErrPreconditionFailed
	case b.createOnRealVersion && realVersion && !exists:
		cond = objectstore.CreateOnly()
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
		if err == nil && b.failGetBody {
			o.Body = io.NopCloser(iotest.ErrReader(errBoom))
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
	mu        sync.Mutex
	deadlines []time.Time
	writes    []string
}

func (r *recorder) record(ctx context.Context) {
	d, _ := ctx.Deadline()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deadlines = append(r.deadlines, d)
}

func (r *recorder) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	r.record(ctx)
	v, err := r.Store.Put(ctx, key, body, size, cond)
	if err == nil {
		r.mu.Lock()
		r.writes = append(r.writes, key)
		r.mu.Unlock()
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
	if len(r.deadlines) != 28 {
		t.Fatalf("%d calls, want 28", len(r.deadlines))
	}
	d := r.deadlines[0]
	if d.Before(start.Add(30*time.Second)) || d.After(end.Add(30*time.Second)) {
		t.Errorf("deadline %v after the start, want 30s", d.Sub(start))
	}
	for i, got := range r.deadlines {
		if !got.Equal(d) {
			t.Errorf("call %d: deadline %v, want %v", i+1, got, d)
		}
	}
}

// The probe creates each of its objects and rewrites it once.
func TestProbeWritesTwice(t *testing.T) {
	r := &recorder{Store: fake.New(nil)}
	if err := objectstore.Probe(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	writes := map[string]int{}
	for _, key := range r.writes {
		writes[key]++
	}
	if len(writes) != 4 {
		t.Errorf("%d keys written, want 4: %q", len(writes), r.writes)
	}
	for key, n := range writes {
		if n != 2 {
			t.Errorf("%s written %d times, want 2", key, n)
		}
	}
}

// racy answers the writers of one race together, after all of them arrived.
// outcome decides what the i-th of them gets, and the first winner's write goes
// to the fake unless drop is set. Every other call goes to the fake.
type racy struct {
	*fake.Store
	outcome func(i int) error
	drop    bool

	mu      sync.Mutex
	arrived map[string]int
	full    map[string]chan struct{}
}

const raceWriters = 4

func newRacy(outcome func(i int) error) *racy {
	return &racy{Store: fake.New(nil), outcome: outcome, arrived: map[string]int{}, full: map[string]chan struct{}{}}
}

func (r *racy) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	// Steps 1 to 8 send their writes one at a time and end with a Get, which
	// marks their key.
	r.mu.Lock()
	race := r.full[key] != nil
	if cond.IsCreateOnly() && len(r.full) > 0 {
		r.full[key] = make(chan struct{})
	}
	i := r.arrived[key]
	if race {
		r.arrived[key]++
		if i == raceWriters-1 {
			close(r.full[key])
		}
	}
	full := r.full[key]
	r.mu.Unlock()
	if !race {
		return r.Store.Put(ctx, key, body, size, cond)
	}
	<-full
	if err := r.outcome(i); err != nil {
		return "", err
	}
	if !r.drop {
		// The race was decided before any cancellation.
		v, err := r.Store.Put(context.WithoutCancel(ctx), key, body, size, cond)
		if !errors.Is(err, objectstore.ErrPreconditionFailed) {
			return v, err
		}
	}
	return objectstore.Version(fmt.Sprint("won-", i)), nil
}

func (r *racy) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	r.mu.Lock()
	r.full[""] = make(chan struct{})
	r.mu.Unlock()
	// A reply can arrive just before the context ends.
	return r.Store.Get(context.WithoutCancel(ctx), key, ifNoneMatch)
}

// TestProbeRaces gives the concurrent writers of step 9 fixed outcomes.
func TestProbeRaces(t *testing.T) {
	lost, unknown := objectstore.ErrPreconditionFailed, objectstore.ErrUnknownOutcome
	cases := []struct {
		name     string
		outcomes [raceWriters]error
		err      string // a part of the error, or "" if the probe passes
		got      string
	}{
		{"one winner", [...]error{nil, lost, lost, lost}, "", ""},
		{"one winner and throttled losers", [...]error{unknown, nil, lost, unknown}, "", ""},
		{"two winners", [...]error{lost, nil, lost, nil}, "let 2 of 4 concurrent writers win", "several winners"},
		{"every writer wins", [raceWriters]error{}, "let 4 of 4 concurrent writers win", "several winners"},
		{"no winner", [...]error{lost, lost, lost, lost}, "0 of 4 concurrent writers won", "no winner"},
		{"no refused writer", [...]error{nil, unknown, unknown, unknown}, "0 failed the precondition", "one winner but no failed precondition"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := objectstore.Probe(t.Context(), newRacy(func(i int) error { return c.outcomes[i] }))
			if c.err == "" {
				if err != nil {
					t.Errorf("Probe: %v", err)
				}
				return
			}
			wantFailure(t, err, 9, c.got)
			if err != nil && !strings.Contains(err.Error(), c.err) {
				t.Errorf("Probe: got %v, want it to contain %q", err, c.err)
			}
		})
	}
}

// A store error in one race must not hide that the store let several writers win
// in another.
func TestProbeRacesFailDifferently(t *testing.T) {
	r := newRacy(func(int) error { return nil })
	r.Add(fake.Rule{Op: fake.OpPut, Cond: fake.CondCreateOnly, Skip: 2, Times: 1, Fault: fake.Fail(errBoom)})
	d := objectstore.DescribeProbeFailure(objectstore.Probe(t.Context(), r))
	_, got, _ := strings.Cut(d, ", got ")
	outcomes := strings.Split(got, "; ")
	slices.Sort(outcomes) // any of the races can be the one whose create fails
	if want := []string{"a store error while creating the object", "several winners"}; !slices.Equal(outcomes, want) {
		t.Errorf("DescribeProbeFailure: got %q, want the outcomes %q", d, want)
	}
}

// A store may tell one writer that it won and lose its write.
func TestProbeRaceDropsWinner(t *testing.T) {
	r := newRacy(func(i int) error {
		if i == 0 {
			return nil
		}
		return objectstore.ErrPreconditionFailed
	})
	r.drop = true
	err := objectstore.Probe(t.Context(), r)
	wantFailure(t, err, 9, "the wrong body and version on reading the winner's write")
	if err != nil && !strings.Contains(err.Error(), "read the winner's write") {
		t.Errorf("Probe: got %v, want a failed read of the winner's write", err)
	}
}

// A race whose create fails has no version to race on.
func TestProbeRaceCreateFails(t *testing.T) {
	s := fake.New(nil)
	s.Add(fake.Rule{Op: fake.OpPut, Cond: fake.CondCreateOnly, Skip: 2, Times: 1, Fault: fake.Fail(errBoom)})
	err := objectstore.Probe(t.Context(), s)
	wantFailure(t, err, 9, "a store error while creating the object")
	if !errors.Is(err, errBoom) {
		t.Errorf("Probe: got %v, want it to wrap %v", err, errBoom)
	}
}

// Every race looks won, but the context cut off some of its writers, and those
// prove nothing.
func TestProbeCanceledDuringRaces(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var all sync.WaitGroup // the writers of all three races
	all.Add(3 * raceWriters)
	err := objectstore.Probe(ctx, newRacy(func(i int) error {
		all.Done()
		all.Wait()
		switch i {
		case 0:
			return nil
		case 1:
			return objectstore.ErrPreconditionFailed
		}
		cancel()
		return fmt.Errorf("%w: %w", objectstore.ErrUnknownOutcome, context.Canceled)
	}))
	wantFailure(t, err, 9, "a timeout or cancellation during the races")
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Probe: got %v, want context.Canceled", err)
	}
}
