package gc_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/gc"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// indexed is a repository with a review index of several leaves.
type indexed struct {
	*observed
	batch int

	// start is the range that a pass starts at, or -1 for a random one.
	start int

	// before is the manifest at seq 6, with an intact empty index.
	before *margitv1.Manifest
}

// newIndexed returns a repository whose tree at seq 7 has replaced an empty
// root, which it returns too. The clock has whole milliseconds, like a ULID.
func newIndexed(t *testing.T) (x *indexed, empty string) {
	t.Helper()
	x = &indexed{observed: newObserved(t), batch: 1000}
	x.clock.t = x.clock.t.Truncate(time.Millisecond)
	parts, err := reviewindex.NewRoot(x.id).Pack()
	if err != nil {
		t.Fatal(err)
	}
	root := x.put(x.node(), parts[0].Bytes)
	x.m = &margitv1.Manifest{Seq: 6, Review: &margitv1.ReviewState{Marker: obsMarker, ThroughSeq: 6, Root: root}}
	x.before = x.m
	if nodes := x.commit(1000); len(nodes) < 4 {
		t.Fatalf("the tree has %d nodes, want a root and several leaves", len(nodes))
	}
	return x, root.GetKey()
}

func (x *indexed) node() string { return "repos/" + x.id + "/review/" + x.env.id() }

// orphan stores a node that no tree names.
func (x *indexed) orphan() string { return x.put(x.node(), []byte("x")).GetKey() }

// commit records the first n refs at the next seq, and returns the new nodes.
func (x *indexed) commit(n int) []string {
	x.t.Helper()
	old, seq := x.m.GetReview(), x.m.GetSeq()+1
	records := make([]reviewindex.Record, n)
	for i := range records {
		key, err := reviewindex.RefKey(fmt.Appendf(nil, "refs/heads/%d", i))
		if err != nil {
			x.t.Fatal(err)
		}
		records[i] = reviewindex.Record{Key: key, Seq: seq}
	}
	root, nodes, err := reviewindex.Update(x.t.Context(), x.s, x.id, old.GetRoot(), old.GetThroughSeq(), records)
	if err != nil {
		x.t.Fatal(err)
	}
	keys := make([]string, len(nodes))
	for i, n := range nodes {
		keys[i] = x.put(n.Ref.GetKey(), n.Bytes).GetKey()
	}
	x.m = &margitv1.Manifest{Seq: seq, Review: &margitv1.ReviewState{Marker: obsMarker, ThroughSeq: seq, Root: root}}
	return keys
}

// tree returns the nodes of the current tree.
func (x *indexed) tree() []string {
	x.t.Helper()
	var keys []string
	r := x.m.GetReview()
	err := reviewindex.Walk(x.t.Context(), x.s.Store, x.id, r.GetRoot(), r.GetThroughSeq(), func(key string) error {
		keys = append(keys, key)
		return nil
	})
	if err != nil {
		x.t.Fatal(err)
	}
	return keys
}

// judge runs GC, which must delete nothing. It returns the nodes that GC logged
// as unreferenced, and how many there were in each batch that it finished.
func (x *indexed) judge() (nodes []string, batches []int, err error) {
	x.t.Helper()
	before := x.keys()
	var out bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug}))
	g := gc.New(x.s, x.clock.now, log).WithObservations(x.o).WithReviewBatch(x.batch)
	if x.start >= 0 {
		g.WithFirstRange(x.start)
	}
	err = g.Run(x.t.Context())
	after := x.keys()
	for k := range before {
		if !after[k] {
			x.t.Errorf("GC deleted %s", k)
		}
	}
	for d := json.NewDecoder(&out); d.More(); {
		var line struct {
			Msg, Key     string
			Unreferenced int
		}
		if err := d.Decode(&line); err != nil {
			x.t.Fatal(err)
		}
		switch line.Msg {
		case "gc: review node is unreferenced":
			nodes = append(nodes, line.Key)
		case "gc: checked review nodes":
			batches = append(batches, line.Unreferenced)
		}
	}
	slices.Sort(nodes)
	return nodes, batches, err
}

// wantDead runs GC and compares the unreferenced nodes with want.
func (x *indexed) wantDead(want ...string) {
	x.t.Helper()
	got, _, err := x.judge()
	if err != nil {
		x.t.Fatalf("Run: %v", err)
	}
	want = slices.Sorted(slices.Values(want))
	if !slices.Equal(got, want) {
		x.t.Errorf("unreferenced %q\nwant %q", got, want)
	}
}

// except returns the keys in a that aren't in b.
func except(a, b []string) []string {
	return slices.DeleteFunc(slices.Clone(a), func(k string) bool { return slices.Contains(b, k) })
}

// TestReviewNodesUnreferenced checks both sides of the two age limits, and that
// GC keeps the nodes of the current and the observed tree.
func TestReviewNodesUnreferenced(t *testing.T) {
	x, empty := newIndexed(t)
	old := x.orphan()
	x.put("repos/"+x.id+"/review/not-a-ulid", []byte("x"))
	x.clock.add(time.Millisecond)
	young := x.orphan()

	// The observation is exactly the window younger than the second orphan.
	x.clock.add(gc.Retention)
	first := x.tree()
	x.wantDead()
	x.clock.add(time.Hour)
	x.commit(1)
	replaced := except(first, x.tree())
	if len(replaced) == 0 || len(replaced) == len(first) {
		t.Fatalf("the commit replaced %d of %d nodes, want some", len(replaced), len(first))
	}

	x.clock.add(gc.Retention - time.Hour)
	x.wantDead()
	x.clock.add(time.Nanosecond)
	x.wantDead(empty, old)

	// The run a nanosecond earlier observed the second tree. Once that observation
	// is old enough, it is the newest one, and the replaced nodes are no longer
	// in use.
	x.clock.add(gc.Retention - time.Nanosecond)
	x.wantDead(empty, old)
	x.clock.add(time.Nanosecond)
	x.wantDead(append(replaced, empty, old, young)...)
}

// TestReviewNodesInvalidObservation checks that GC judges by the newest valid
// observation when a later one is invalid.
func TestReviewNodesInvalidObservation(t *testing.T) {
	for name, record := range map[string]func(x *indexed, id string) []byte{
		"not a record": func(*indexed, string) []byte { return []byte("x") },
		"too large":    func(*indexed, string) []byte { return make([]byte, 1025) },
		"unknown key": func(x *indexed, id string) []byte {
			b, err := token.SealObservation(tokenKey(x.t, 2), x.id, id, obsMarker, x.m.GetReview())
			if err != nil {
				x.t.Fatal(err)
			}
			return b
		},
	} {
		t.Run(name, func(t *testing.T) {
			x, empty := newIndexed(t)
			x.clock.add(gc.Retention + time.Second)
			x.wantDead()
			x.clock.add(time.Hour)
			id := x.env.id()
			x.put(x.prefix()+id, record(x, id))
			x.clock.add(gc.Retention + time.Second)
			x.wantDead(empty)
		})
	}
}

// TestReviewNodesOff checks that an old observation is no use without an issue
// key or under a marker other than its own.
func TestReviewNodesOff(t *testing.T) {
	for name, change := range map[string]func(x *indexed){
		"no issue key":      func(x *indexed) { x.o.Seal = nil },
		"no marker":         func(x *indexed) { delete(x.o.Markers, x.id) },
		"a restored marker": func(x *indexed) { x.o.Markers[x.id] = "restored-01JF000000000000000000000M" },
		"another marker":    func(x *indexed) { x.o.Markers[x.id] = otherMarker },
	} {
		t.Run(name, func(t *testing.T) {
			x, _ := newIndexed(t)
			x.clock.add(gc.Retention + time.Second)
			x.wantDead()
			x.clock.add(gc.Retention + time.Second)
			change(x)
			if nodes, batches, err := x.judge(); err != nil || len(nodes)+len(batches) != 0 {
				t.Errorf("judged %q in batches %v, %v, want nothing", nodes, batches, err)
			}
		})
	}
}

// newBatched returns a repository with an old observation of the tree observed,
// which a commit has replaced, and batches of two candidates. The two orphans in
// first are the first batch.
func newBatched(t *testing.T) (x *indexed, empty string, first, observed []string) {
	t.Helper()
	x, empty = newIndexed(t)
	x.batch = 2
	for i := range 2 {
		id := ulid.New(x.clock.now().Add(time.Duration(i-10) * time.Hour))
		first = append(first, x.put("repos/"+x.id+"/review/"+id, []byte("x")).GetKey())
	}
	x.clock.add(gc.Retention + time.Second)
	x.wantDead()
	observed = x.tree()
	x.commit(1)
	x.clock.add(gc.Retention + time.Second)
	return x, empty, first, observed
}

// onBatch calls f before GC reads the manifest for the given batch, from 0. The
// first read of a run is for its own observation.
func (x *indexed) onBatch(batch int, f func() error) {
	read, n := x.o.Read, -1
	x.o.Read = func(ctx context.Context, id string) (manifest.Snapshot, error) {
		if n++; n == batch+1 {
			if err := f(); err != nil {
				return manifest.Snapshot{}, err
			}
		}
		return read(ctx, id)
	}
}

// TestReviewNodesBatches checks that the batches cover every candidate once, and
// that a batch whose nodes are gone doesn't move the next one.
func TestReviewNodesBatches(t *testing.T) {
	x, empty, first, _ := newBatched(t)
	last := x.put("repos/"+x.id+"/review/7"+strings.Repeat("Z", 25), []byte("x")).GetKey()
	candidates := 0
	for e, err := range x.s.Store.List(t.Context(), "repos/"+x.id+"/review/", "") {
		if err != nil {
			t.Fatal(err)
		}
		if e.LastModified.Before(x.clock.now().Add(-2 * gc.Retention)) {
			candidates++
		}
	}
	x.onBatch(1, func() error {
		for _, k := range first {
			x.s.hide[k] = true
		}
		return nil
	})
	nodes, batches, err := x.judge()
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if want := append(slices.Clone(first), empty); !slices.Equal(nodes, want) {
		t.Errorf("unreferenced %q\nwant %q, without the young %s", nodes, want, last)
	}
	if want := (candidates + 1) / 2; len(batches) != want || batches[0] != 2 {
		t.Errorf("batches %v, want %d for %d candidates, with 2 nodes in the first", batches, want, candidates)
	}
}

// TestReviewNodesWrapAround checks that a pass covers every range, whichever it
// starts at.
func TestReviewNodesWrapAround(t *testing.T) {
	x, _, _, _ := newBatched(t)
	want, inOrder, err := x.judge()
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(inOrder) < 3 {
		t.Fatalf("batches %v, want at least 3", inOrder)
	}
	for start := range inOrder {
		x.start = start
		nodes, batches, err := x.judge()
		if err != nil {
			t.Fatalf("Run from range %d: %v", start, err)
		}
		if rotated := slices.Concat(inOrder[start:], inOrder[:start]); !slices.Equal(nodes, want) || !slices.Equal(batches, rotated) {
			t.Errorf("from range %d: unreferenced %q in batches %v\nwant %q in %v", start, nodes, batches, want, rotated)
		}
	}
}

// TestReviewNodesRandomStart checks that runs that all stop after one batch
// still reach the garbage in different ranges.
func TestReviewNodesRandomStart(t *testing.T) {
	x, empty, first, _ := newBatched(t)
	x.start = -1
	read := x.o.Read
	found := map[string]bool{}

	// Each of the few ranges is missed by all 200 runs with negligible chance.
	for range 200 {
		x.o.Read = read
		x.onBatch(1, func() error { return errors.New("boom") })
		nodes, batches, err := x.judge()
		if err == nil || len(batches) != 1 {
			t.Fatalf("batches %v, %v, want an error after one", batches, err)
		}
		for _, k := range nodes {
			found[k] = true
		}
	}
	for _, k := range append(first, empty) {
		if !found[k] {
			t.Errorf("no run reached %s", k)
		}
	}
}

// TestReviewNodesObservationsStream checks that GC opens an observation before
// it has the rest of the listing, so that memory doesn't grow with their number.
func TestReviewNodesObservationsStream(t *testing.T) {
	x, _, _, _ := newBatched(t)
	x.s.cut = x.prefix()
	opened := 0
	x.s.onGet = func(key string) {
		if strings.HasPrefix(key, x.prefix()) {
			opened++
		}
	}
	nodes, batches, err := x.judge()
	if err == nil || len(nodes)+len(batches) != 0 {
		t.Errorf("judged %q in batches %v, %v, want only an error", nodes, batches, err)
	}
	if opened != 1 {
		t.Errorf("opened %d observations before the listing failed, want 1", opened)
	}
}

// TestReviewNodesOrder checks that GC reads the manifest of a batch before it
// lists the nodes. A commit between the two then can't hide a live node.
func TestReviewNodesOrder(t *testing.T) {
	x, _, _, _ := newBatched(t)
	x.batch = 1000
	var steps []string
	x.onBatch(0, func() error { steps = append(steps, "manifest"); return nil })
	x.s.onList = func(prefix string) {
		if prefix == "repos/"+x.id+"/review/" {
			steps = append(steps, "list")
		}
	}
	if _, _, err := x.judge(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if want := []string{"list", "manifest", "list"}; !slices.Equal(steps, want) {
		t.Errorf("steps %q, want %q", steps, want)
	}
}

// TestReviewNodesParallelReads checks that GC reads the whole current tree and
// then the whole observed one, each with 32 reads at a time. The clock of the
// bubble moves only when every read is asleep, so the peaks are exact.
func TestReviewNodesParallelReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x, empty := newIndexed(t)
		first := x.tree()
		x.commit(12_000)
		observed := x.tree()
		x.clock.add(gc.Retention + time.Second)
		x.wantDead()
		x.commit(1)
		current := x.tree()
		x.clock.add(gc.Retention + time.Second)
		if n := min(len(observed), len(current)); n <= 33 {
			t.Fatalf("a tree has %d nodes, want a root and more than 32 leaves", n)
		}

		// The trees share leaves but not their roots, so a root starts a walk.
		type walk struct {
			keys []string
			peak int
		}
		var (
			mu     sync.Mutex
			walks  []walk
			active int
		)
		x.s.onGet = func(key string) {
			if !strings.HasPrefix(key, "repos/"+x.id+"/review/") {
				return
			}
			mu.Lock()
			if len(walks) == 0 || key == current[0] || key == observed[0] {
				if active != 0 {
					t.Errorf("read of %s started a walk during %d other reads", key, active)
				}
				walks = append(walks, walk{})
			}
			active++
			w := &walks[len(walks)-1]
			w.keys = append(w.keys, key)
			w.peak = max(w.peak, active)
			mu.Unlock()

			time.Sleep(time.Millisecond)

			mu.Lock()
			active--
			mu.Unlock()
		}
		x.wantDead(append(except(first, observed), empty)...)

		if len(walks) != 2 {
			t.Fatalf("%d walks, want one of each tree", len(walks))
		}
		for i, tree := range [][]string{current, observed} {
			name := []string{"current", "observed"}[i]
			if got, want := slices.Sorted(slices.Values(walks[i].keys)), slices.Sorted(slices.Values(tree)); !slices.Equal(got, want) {
				t.Errorf("walk %d read %q\nwant the %s tree %q", i, got, name, want)
			}
			if n := walks[i].peak; n != 32 {
				t.Errorf("%d reads of the %s tree at a time, want 32", n, name)
			}
		}
	})
}

// TestReviewNodesFails checks that a failed check, listing or read is reported
// and ends the pass, so that neither its batch nor a later one has a result.
func TestReviewNodesFails(t *testing.T) {
	boom := errors.New("boom")
	for name, fail := range map[string]func(x *indexed, observed []string) error{
		"manifest":        func(*indexed, []string) error { return boom },
		"no review state": func(x *indexed, _ []string) error { x.m.Review = nil; return nil },
		"a gap":           func(x *indexed, _ []string) error { x.m.Seq++; return nil },
		"another marker":  func(x *indexed, _ []string) error { x.m.Review.Marker = otherMarker; return nil },
		"older than the observation": func(x *indexed, _ []string) error {
			x.m = x.before
			return nil
		},
		"listing": func(x *indexed, _ []string) error {
			x.s.Add(fake.Rule{Op: fake.OpList, Key: "repos/" + x.id + "/review/", Fault: fake.Fail(boom)})
			return nil
		},
		"current root": func(x *indexed, _ []string) error {
			x.s.Add(fake.Rule{Op: fake.OpGet, Key: x.m.GetReview().GetRoot().GetKey(), Fault: fake.Corrupt()})
			return nil
		},
		"current leaf": func(x *indexed, observed []string) error {
			leaf := except(x.tree(), append(observed, x.m.GetReview().GetRoot().GetKey()))[0]
			x.s.Add(fake.Rule{Op: fake.OpGet, Key: leaf, Fault: fake.Fail(objectstore.ErrNotFound)})
			return nil
		},
		"observed root": func(x *indexed, observed []string) error {
			x.s.Add(fake.Rule{Op: fake.OpGet, Key: observed[0], Fault: fake.Corrupt()})
			return nil
		},
		"observed leaf": func(x *indexed, observed []string) error {
			leaf := except(observed[1:], x.tree())[0]
			x.s.Add(fake.Rule{Op: fake.OpGet, Key: leaf, Fault: fake.Fail(objectstore.ErrNotFound)})
			return nil
		},
	} {
		for batch := range 2 {
			t.Run(fmt.Sprintf("%s in batch %d", name, batch), func(t *testing.T) {
				x, _, first, observed := newBatched(t)
				x.onBatch(batch, func() error { return fail(x, observed) })
				nodes, batches, err := x.judge()
				if err == nil {
					t.Error("Run succeeded")
				}
				if want := first[:2*batch]; !slices.Equal(nodes, want) || len(batches) != batch {
					t.Errorf("unreferenced %q in batches %v, want %q in %d", nodes, batches, want, batch)
				}
			})
		}
	}
}

// TestReviewNodesNoStart checks that GC judges nothing if it can't find the
// observation or the ranges.
func TestReviewNodesNoStart(t *testing.T) {
	boom := errors.New("boom")
	for name, rule := range map[string]func(x *indexed) fake.Rule{
		// The first listing is for the daily observation.
		"list observations": func(x *indexed) fake.Rule { return fake.Rule{Op: fake.OpList, Key: x.prefix(), Skip: 1} },
		"read observation":  func(x *indexed) fake.Rule { return fake.Rule{Op: fake.OpGet, Key: x.prefix() + "*"} },
		"list nodes":        func(x *indexed) fake.Rule { return fake.Rule{Op: fake.OpList, Key: "repos/" + x.id + "/review/"} },
	} {
		t.Run(name, func(t *testing.T) {
			x, _, _, _ := newBatched(t)
			r := rule(x)
			r.Fault = fake.Fail(boom)
			x.s.Add(r)
			if nodes, batches, err := x.judge(); !errors.Is(err, boom) || len(nodes)+len(batches) != 0 {
				t.Errorf("judged %q in batches %v, %v, want only the store's error", nodes, batches, err)
			}
		})
	}
}
