package gc_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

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

	// skew is how far the pod's clock runs ahead of the store's.
	skew time.Duration

	// firsts are the first node IDs of the batches that the last run finished.
	firsts []string

	// retired are the observations that the last run deleted, sorted.
	retired []string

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

	// ULIDs from the same millisecond have no order, and newBatched needs this
	// node before those of the tree.
	root := x.put("repos/"+x.id+"/review/"+ulid.New(x.clock.now().Add(-time.Hour)), parts[0].Bytes)
	x.m = &margitv1.Manifest{SchemaVersion: manifest.ReviewSchemaVersion, Seq: 6, Review: &margitv1.ReviewState{Marker: obsMarker, ThroughSeq: 6, Root: root}}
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
	root, nodes, err := reviewindex.Update(x.t.Context(), x.s, reviewindex.Tree{RepoID: x.id, ManifestVersion: manifest.ReviewSchemaVersion, Review: old}, records)
	if err != nil {
		x.t.Fatal(err)
	}
	keys := make([]string, len(nodes))
	for i, n := range nodes {
		keys[i] = x.put(n.Ref.GetKey(), n.Bytes).GetKey()
	}
	x.m = &margitv1.Manifest{SchemaVersion: manifest.ReviewSchemaVersion, Seq: seq, Review: &margitv1.ReviewState{Marker: obsMarker, ThroughSeq: seq, Root: root}}
	return keys
}

// tree returns the nodes of the current tree.
func (x *indexed) tree() []string {
	x.t.Helper()
	var keys []string
	err := reviewindex.Walk(x.t.Context(), x.s.Store, reviewindex.Tree{RepoID: x.id, ManifestVersion: x.m.GetSchemaVersion(), Review: x.m.GetReview()}, func(key string) error {
		keys = append(keys, key)
		return nil
	})
	if err != nil {
		x.t.Fatal(err)
	}
	return keys
}

// gc returns a new GC, as after a restart, that logs to out.
func (x *indexed) gc(out io.Writer) *gc.GC {
	now := func() time.Time { return x.clock.now().Add(x.skew) }
	g := gc.New(x.s, now, slog.New(slog.NewJSONHandler(out, nil))).WithObservations(x.o).WithReviewBatch(x.batch)
	if x.start >= 0 {
		g.WithFirstRange(x.start)
	}
	return g
}

// collect runs GC, which must delete nothing but review nodes and, if it
// succeeds, observations. It returns the nodes, and how many GC counted in each
// batch that it finished.
func (x *indexed) collect() (nodes []string, batches []int, err error) {
	x.t.Helper()
	before := x.keys()
	var out bytes.Buffer
	err = x.gc(&out).Run(x.t.Context())
	after := x.keys()
	x.retired = nil
	for k := range before {
		if after[k] {
			continue
		}
		if err == nil && strings.HasPrefix(k, x.prefix()) {
			x.retired = append(x.retired, k)
			continue
		}
		nodes = append(nodes, k)
		if !strings.HasPrefix(k, "repos/"+x.id+"/review/") {
			x.t.Errorf("GC deleted %s", k)
		}
	}
	x.firsts = nil
	for d := json.NewDecoder(&out); d.More(); {
		var line struct {
			Msg, First string
			Deleted    int
		}
		if err := d.Decode(&line); err != nil {
			x.t.Fatal(err)
		}
		if line.Msg == "gc: finished batch of review nodes" {
			batches = append(batches, line.Deleted)
			x.firsts = append(x.firsts, line.First)
		}
	}
	slices.Sort(nodes)
	slices.Sort(x.retired)
	return nodes, batches, err
}

// wantDeleted runs GC and compares the nodes it deleted with want.
func (x *indexed) wantDeleted(want ...string) {
	x.t.Helper()
	got, _, err := x.collect()
	if err != nil {
		x.t.Fatalf("Run: %v", err)
	}
	want = slices.Sorted(slices.Values(want))
	if !slices.Equal(got, want) {
		x.t.Errorf("deleted %q\nwant %q", got, want)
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
	x.wantDeleted()
	x.clock.add(time.Hour)
	x.commit(1)
	replaced := except(first, x.tree())
	if len(replaced) == 0 || len(replaced) == len(first) {
		t.Fatalf("the commit replaced %d of %d nodes, want some", len(replaced), len(first))
	}

	x.clock.add(gc.Retention - time.Hour)
	x.wantDeleted()
	x.clock.add(time.Nanosecond)
	x.wantDeleted(empty, old)

	// The run a nanosecond earlier observed the second tree. Once that observation
	// is old enough, it is the newest one, and the replaced nodes are no longer
	// in use.
	x.clock.add(gc.Retention - time.Nanosecond)
	x.wantDeleted()
	x.clock.add(time.Nanosecond)
	x.wantDeleted(append(replaced, young)...)
	if got, want := x.tree(), first; len(got) != len(want) {
		t.Errorf("the current tree has %d nodes, want %d", len(got), len(want))
	}
}

// commitAutomatic commits a version 5 manifest whose tree is the current one with
// a leaf for the source move of a pull request at its end, in place of any earlier
// such leaf. It returns the new leaf. No writer makes such a tree yet, and the
// manifest package refuses the version, so only the tests' Read can return it.
func (x *indexed) commitAutomatic() string {
	x.t.Helper()
	seq := x.m.GetSeq() + 1
	move, err := reviewindex.SourceMoveRecord("01JF000000000000000000000Q", seq, &margitv1.ReviewSourceMove{SourceSeq: 2})
	if err != nil {
		x.t.Fatal(err)
	}
	put := func(n *margitv1.ReviewNode) *margitv1.ObjectRef {
		b, err := proto.Marshal(n)
		if err != nil {
			x.t.Fatal(err)
		}
		return x.put(x.node(), b)
	}
	leaf := put(&margitv1.ReviewNode{SchemaVersion: 1, RepoId: x.id, Records: []*margitv1.ReviewRecord{{Key: move.Key, Seq: move.Seq, Value: move.UncheckedValue}}})

	o, err := x.s.Store.Get(x.t.Context(), x.m.GetReview().GetRoot().GetKey(), "")
	if err != nil {
		x.t.Fatal(err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(o.Body)
	if err != nil {
		x.t.Fatal(err)
	}
	root := &margitv1.ReviewNode{}
	if err := proto.Unmarshal(b, root); err != nil {
		x.t.Fatal(err)
	}
	if n := len(root.GetChildren()); bytes.Equal(root.GetChildren()[n-1].GetFirstKey(), move.Key) {
		root.Children = root.GetChildren()[:n-1]
	}
	root.Children = append(root.Children, &margitv1.ReviewChild{FirstKey: move.Key, Node: leaf})
	x.m = &margitv1.Manifest{SchemaVersion: 5, Seq: seq, Review: &margitv1.ReviewState{Marker: obsMarker, ThroughSeq: seq, Root: put(root)}}
	return leaf.GetKey()
}

// TestReviewNodesAutomatic checks that GC keeps the nodes of both trees when only
// the current one, and when both, come from a version 5 manifest.
func TestReviewNodesAutomatic(t *testing.T) {
	x, empty := newIndexed(t)
	x.clock.add(gc.Retention + time.Second)
	x.wantDeleted()

	// The observed tree is of version 3. Only it names its root.
	oldRoot := x.m.GetReview().GetRoot().GetKey()
	x.clock.add(time.Hour)
	first := x.commitAutomatic()

	// The run observes the tree more than the window after its upload, so age alone
	// doesn't keep these nodes when GC judges by that observation.
	x.clock.add(gc.Retention + time.Second)
	x.wantDeleted(empty)

	// Only the observed tree names the first leaf, until a newer one is old enough.
	firstRoot := x.m.GetReview().GetRoot().GetKey()
	x.clock.add(time.Hour)
	second := x.commitAutomatic()
	x.clock.add(gc.Retention + time.Second)
	x.wantDeleted(oldRoot)
	x.clock.add(gc.Retention + time.Second)
	x.wantDeleted(first, firstRoot)
	if !slices.Contains(x.tree(), second) {
		t.Error("the current tree doesn't have the last leaf")
	}
}

// TestReviewNodesAutomaticRefused checks that GC deletes nothing if a manifest
// below version 5 has the new records in the current or the observed tree, or if
// its version is unknown.
func TestReviewNodesAutomaticRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		version uint32
		current bool // Whether the current tree has the records.
	}{
		"version 3, current tree":  {3, true},
		"version 4, current tree":  {4, true},
		"version 3, observed tree": {3, false},
		"version 4, observed tree": {4, false},
		"unknown version":          {6, true},
	} {
		t.Run(name, func(t *testing.T) {
			x, empty := newIndexed(t)
			older := x.m
			if !tc.current {
				x.commitAutomatic()
			}
			x.clock.add(gc.Retention + time.Second)
			x.wantDeleted()
			if tc.current {
				x.commitAutomatic()
			} else {
				seq := x.m.GetSeq() + 1
				x.m = proto.CloneOf(older)
				x.m.Seq, x.m.Review.ThroughSeq = seq, seq
			}
			x.m.SchemaVersion = tc.version
			x.clock.add(gc.Retention + time.Second)
			nodes, _, err := x.collect()
			if !errors.Is(err, reviewindex.ErrNode) || len(nodes)+len(x.retired) != 0 {
				t.Errorf("deleted %q and %q, %v, want nothing and ErrNode", nodes, x.retired, err)
			}
			if !x.keys()[empty] {
				t.Error("the unreferenced node is gone")
			}
		})
	}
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
			x.wantDeleted()
			observed := x.tree()

			// Only the valid observation names the nodes that this commit replaces,
			// so GC would delete them if it judged by the invalid one.
			x.clock.add(time.Hour)
			x.commit(1)
			if len(except(observed, x.tree())) == 0 {
				t.Fatal("the commit replaced no node")
			}
			id := x.env.id()
			x.put(x.prefix()+id, record(x, id))
			x.clock.add(gc.Retention + time.Second)
			x.wantDeleted(empty)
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
			x.wantDeleted()
			x.clock.add(gc.Retention + time.Second)
			change(x)
			if nodes, batches, err := x.collect(); err != nil || len(nodes)+len(batches)+len(x.retired) != 0 {
				t.Errorf("deleted %q and %q in batches %v, %v, want nothing", nodes, x.retired, batches, err)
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
	x.wantDeleted()
	observed = x.tree()
	x.commit(1)
	x.clock.add(gc.Retention + time.Second)
	return x, empty, first, observed
}

// onBatch calls f before GC reads the manifest for the given batch, from 0. A
// run reads it twice before, for its own observation and to start the pass.
func (x *indexed) onBatch(batch int, f func() error) {
	read, n := x.o.Read, -2
	x.o.Read = func(ctx context.Context, id string) (manifest.Snapshot, error) {
		if n++; n == batch+1 {
			if err := f(); err != nil {
				return manifest.Snapshot{}, err
			}
		}
		return read(ctx, id)
	}
}

// onSecondList calls f at the start of the second listing of the nodes from now.
// Counted from the manifest read of a batch, that is the one before its deletes.
func (x *indexed) onSecondList(f func(prefix string)) {
	n := 0
	x.s.onList = func(prefix string) {
		if prefix != "repos/"+x.id+"/review/" {
			return
		}
		if n++; n == 2 {
			f(prefix)
		}
	}
}

// TestReviewNodesBatches checks that the batches cover every candidate once, and
// that the deletes of one batch don't move the next one.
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
	nodes, batches, err := x.collect()
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if want := append(slices.Clone(first), empty); !slices.Equal(nodes, want) {
		t.Errorf("deleted %q\nwant %q, without the young %s", nodes, want, last)
	}
	if want := (candidates + 1) / 2; len(batches) != want || batches[0] != 2 {
		t.Errorf("batches %v, want %d for %d candidates, with 2 nodes in the first", batches, want, candidates)
	}
}

// TestReviewNodesWrapAround checks that a pass covers every range once, whichever
// it starts at.
func TestReviewNodesWrapAround(t *testing.T) {
	for start, ranges := 0, 3; start < ranges; start++ {
		x, empty, first, _ := newBatched(t)
		x.start = start
		x.wantDeleted(append(first, empty)...)
		if ranges = len(x.firsts); ranges < 3 {
			t.Fatalf("%d batches, want at least 3", ranges)
		}
		wrap := ranges - start
		inOrder := slices.Concat(x.firsts[wrap:], x.firsts[:wrap])
		if inOrder[0] != ulidOf(first[0]) || !slices.IsSorted(inOrder) || len(slices.Compact(inOrder)) != ranges {
			t.Errorf("from range %d: batches start at %q, want each range once", start, x.firsts)
		}
	}
}

func ulidOf(key string) string { return key[strings.LastIndex(key, "/")+1:] }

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
		nodes, batches, err := x.collect()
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
	nodes, batches, err := x.collect()
	if err == nil || len(nodes)+len(batches) != 0 {
		t.Errorf("deleted %q in batches %v, %v, want only an error", nodes, batches, err)
	}
	if opened != 1 {
		t.Errorf("opened %d observations before the listing failed, want 1", opened)
	}
}

// TestReviewNodesOrder checks that GC reads the manifest of a batch before it
// lists the nodes, so that a commit between the two can't hide a live node, and
// that it lists them again between the last read of a tree and the first delete.
func TestReviewNodesOrder(t *testing.T) {
	x, _, _, _ := newBatched(t)
	x.batch = 1000
	var (
		mu    sync.Mutex
		steps []string
	)
	step := func(s string) {
		mu.Lock()
		defer mu.Unlock()

		// The number of reads and deletes doesn't matter.
		if s == "list" || len(steps) == 0 || steps[len(steps)-1] != s {
			steps = append(steps, s)
		}
	}
	x.onBatch(0, func() error { step("manifest"); return nil })
	x.s.onList = func(prefix string) {
		if prefix == "repos/"+x.id+"/review/" {
			step("list")
		}
	}
	x.s.onGet = func(key string) {
		if strings.HasPrefix(key, "repos/"+x.id+"/review/") {
			step("read")
		}
	}
	x.s.onDelete = func(string) { step("delete") }
	if _, _, err := x.collect(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if want := []string{"list", "manifest", "list", "read", "list", "delete"}; !slices.Equal(steps, want) {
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
		x.wantDeleted()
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
		x.wantDeleted(append(except(first, observed), empty)...)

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
// and ends the pass, so that GC deletes nothing in that batch or a later one. The
// deletes of an earlier batch stand, and so does the observation.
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
		"second listing": func(x *indexed, _ []string) error {
			x.s.Add(fake.Rule{Op: fake.OpList, Key: "repos/" + x.id + "/review/", Skip: 1, Fault: fake.Fail(boom)})
			return nil
		},
		"second listing after an entry": func(x *indexed, _ []string) error {
			x.onSecondList(func(prefix string) { x.s.cut = prefix })
			return nil
		},
		"second listing after every entry": func(x *indexed, _ []string) error {
			x.onSecondList(func(prefix string) { x.s.cutEnd = prefix })
			return nil
		},
		"node without LastModified": func(x *indexed, _ []string) error {
			x.s.undated[x.m.GetReview().GetRoot().GetKey()] = true
			return nil
		},
		"node without LastModified in the second listing": func(x *indexed, _ []string) error {
			x.onSecondList(func(string) { x.s.undated[x.m.GetReview().GetRoot().GetKey()] = true })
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
				nodes, batches, err := x.collect()
				if err == nil {
					t.Error("Run succeeded")
				}
				if want := first[:2*batch]; !slices.Equal(nodes, want) || len(batches) != batch {
					t.Errorf("deleted %q in batches %v, want %q in %d", nodes, batches, want, batch)
				}
			})
		}
	}
}

// TestReviewNodesNoStart checks that GC deletes nothing if it can't find the
// observation or the ranges.
func TestReviewNodesNoStart(t *testing.T) {
	boom := errors.New("boom")
	for name, rule := range map[string]func(x *indexed) fake.Rule{
		// The first listing is for the daily observation.
		"list observations": func(x *indexed) fake.Rule { return fake.Rule{Op: fake.OpList, Key: x.prefix(), Skip: 1} },
		"undated observation": func(x *indexed) fake.Rule {
			for k := range x.keys() {
				if strings.HasPrefix(k, x.prefix()) {
					x.s.undated[k] = true
				}
			}
			return fake.Rule{Op: fake.OpList, Key: "unused"}
		},
		"undated node": func(x *indexed) fake.Rule {
			x.s.undated[x.m.GetReview().GetRoot().GetKey()] = true
			return fake.Rule{Op: fake.OpList, Key: "unused"}
		},
		"read observation": func(x *indexed) fake.Rule { return fake.Rule{Op: fake.OpGet, Key: x.prefix() + "*"} },
		"list nodes":       func(x *indexed) fake.Rule { return fake.Rule{Op: fake.OpList, Key: "repos/" + x.id + "/review/"} },
	} {
		t.Run(name, func(t *testing.T) {
			x, _, _, _ := newBatched(t)
			r := rule(x)
			r.Fault = fake.Fail(boom)
			x.s.Add(r)
			if nodes, batches, err := x.collect(); err == nil || len(nodes)+len(batches) != 0 {
				t.Errorf("deleted %q in batches %v, %v, want only an error", nodes, batches, err)
			}
		})
	}
}

// TestReviewNodesUnreadableRepository checks that GC deletes no review node, even
// one that a valid observation shows as unreferenced, in a run that can't read
// the manifest, the listing or the checkpoint chain of the repository. No other
// object is up for deletion, and the next run that can read them deletes the
// nodes.
func TestReviewNodesUnreadableRepository(t *testing.T) {
	boom := errors.New("boom")
	for name, tc := range map[string]struct {
		rule func(x *indexed, newest, oldest string) fake.Rule

		// reported is whether Run returns the error. It logs the others.
		reported bool
	}{
		"manifest": {rule: func(x *indexed, _, _ string) fake.Rule {
			return fake.Rule{Op: fake.OpGet, Key: manifest.Key(x.id), Fault: fake.Corrupt()}
		}},
		"listing": {reported: true, rule: func(x *indexed, _, _ string) fake.Rule {
			return fake.Rule{Op: fake.OpList, Key: "repos/" + x.id + "/", Fault: fake.Fail(boom)}
		}},
		"newest checkpoint damaged": {rule: func(_ *indexed, newest, _ string) fake.Rule {
			return fake.Rule{Op: fake.OpGet, Key: newest, Fault: fake.Corrupt()}
		}},
		"oldest checkpoint missing": {rule: func(_ *indexed, _, oldest string) fake.Rule {
			return fake.Rule{Op: fake.OpGet, Key: oldest, Fault: fake.Fail(objectstore.ErrNotFound)}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			x, empty, first, _ := newBatched(t)
			oldest := x.checkpoint(x.id, nil, nil, nil)
			newest := x.checkpoint(x.id, nil, nil, oldest)
			if err := x.s.Store.Delete(t.Context(), manifest.Key(x.id)); err != nil {
				t.Fatal(err)
			}
			x.manifest(x.id, &margitv1.Manifest{Seq: 7, Checkpoint: newest})
			r := tc.rule(x, newest.GetKey(), oldest.GetKey())
			r.Times = 1
			x.s.Add(r)

			nodes, batches, err := x.collect()
			if len(nodes)+len(batches)+len(x.retired) != 0 {
				t.Errorf("deleted %q and %q in batches %v, want nothing", nodes, x.retired, batches)
			}
			if (err != nil) != tc.reported {
				t.Errorf("Run = %v, want an error: %t", err, tc.reported)
			}
			x.wantDeleted(append(first, empty)...)
		})
	}
}

// TestReviewNodesUncheckedManifest checks that GC deletes no review node in a
// repository whose stored manifest has no checksum.
func TestReviewNodesUncheckedManifest(t *testing.T) {
	x, empty, first, _ := newBatched(t)
	checked := x.content(manifest.Key(x.id))
	b, err := proto.Marshal(&margitv1.Manifest{Seq: 7, SchemaVersion: 1, DefaultBranch: []byte("refs/heads/main")})
	if err != nil {
		t.Fatal(err)
	}
	x.overwrite(manifest.Key(x.id), b)
	x.wantDeleted()
	x.overwrite(manifest.Key(x.id), checked)
	x.wantDeleted(append(first, empty)...)
}

// TestReviewNodesIndependent checks that GC deletes other garbage of the
// repository when it judges no review node, and that a failed delete of other
// garbage doesn't stop the review nodes.
func TestReviewNodesIndependent(t *testing.T) {
	boom := errors.New("boom")
	for name, tc := range map[string]struct {
		change                func(x *indexed, pack string)
		nodes, keepPack, fail bool
	}{
		"both":          {change: func(*indexed, string) {}, nodes: true},
		"no issue key":  {change: func(x *indexed, _ string) { x.o.Seal = nil }},
		"review GC off": {change: func(x *indexed, _ string) { x.o = gc.Observations{} }},
		"invalid observation": {change: func(x *indexed, _ string) {
			x.o.Open = func(string, string, string, []byte) (*margitv1.ReviewState, error) { return nil, boom }
		}},
		"unread observation": {fail: true, change: func(x *indexed, _ string) {
			x.s.Add(fake.Rule{Op: fake.OpGet, Key: x.prefix() + "*", Fault: fake.Fail(boom)})
		}},
		"failed delete of a pack": {nodes: true, keepPack: true, fail: true, change: func(x *indexed, pack string) {
			x.s.Add(fake.Rule{Op: fake.OpDelete, Key: pack, Fault: fake.Fail(boom)})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			x, empty, first, _ := newBatched(t)
			pack := x.pack(x.id).GetData().GetKey()
			x.clock.add(gc.Retention + time.Second)
			tc.change(x, pack)
			if err := x.gc(io.Discard).Run(t.Context()); (err != nil) != tc.fail {
				t.Errorf("Run = %v, want an error: %t", err, tc.fail)
			}
			keys := x.keys()
			if keys[pack] != tc.keepPack {
				t.Errorf("GC kept the orphan pack: %t, want %t", keys[pack], tc.keepPack)
			}
			for _, k := range append(first, empty) {
				if keys[k] == tc.nodes {
					t.Errorf("GC kept %s: %t, want %t", k, keys[k], !tc.nodes)
				}
			}
		})
	}
}

// TestReviewNodesNothingDead checks that GC lists the nodes again after the walks
// also when the trees name every candidate, and that a failure there ends the
// pass.
func TestReviewNodesNothingDead(t *testing.T) {
	x, empty, first, observed := newBatched(t)
	x.wantDeleted(append(first, empty)...)
	x.clock.add(gc.Retention + time.Second)
	x.wantDeleted(except(observed, x.tree())...)
	x.clock.add(gc.Retention + time.Second)
	boom := errors.New("boom")
	read := x.o.Read
	x.onBatch(0, func() error {
		x.s.Add(fake.Rule{Op: fake.OpList, Key: "repos/" + x.id + "/review/", Skip: 1, Times: 1, Fault: fake.Fail(boom)})
		return nil
	})
	if nodes, batches, err := x.collect(); !errors.Is(err, boom) || len(nodes)+len(batches) != 0 {
		t.Errorf("deleted %q in batches %v, %v, want only the failed listing", nodes, batches, err)
	}
	x.o.Read = read
	if nodes, batches, err := x.collect(); err != nil || len(nodes) != 0 || len(batches) < 2 {
		t.Errorf("deleted %q in batches %v, %v, want none in several", nodes, batches, err)
	}
}

// TestReviewNodesRestored checks that GC keeps a node that was overwritten after
// it was listed, and deletes the others of its batch.
func TestReviewNodesRestored(t *testing.T) {
	x, _, first, observed := newBatched(t)
	x.batch = 1000
	x.onBatch(0, func() error {
		x.onSecondList(func(string) {
			if err := x.s.Store.Delete(t.Context(), first[0]); err != nil {
				t.Error(err)
			}
			x.put(first[0], []byte("x"))
		})
		return nil
	})
	nodes, _, err := x.collect()
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !x.keys()[first[0]] || !slices.Contains(nodes, first[1]) {
		t.Errorf("deleted %q, want %s without the restored %s", nodes, first[1], first[0])
	}

	// The next observation shows the restored node as unreferenced too, but not
	// yet for the whole window.
	x.s.onList = nil
	x.clock.add(gc.Retention + time.Second)
	x.wantDeleted(except(observed, x.tree())...)
}

// TestReviewNodesRestoredWhileStopped checks that GC keeps a node that was
// restored while no pod ran, until an observation shows it as unreferenced for
// the whole window again.
func TestReviewNodesRestoredWhileStopped(t *testing.T) {
	x, empty, first, observed := newBatched(t)
	if err := x.s.Store.Delete(t.Context(), first[0]); err != nil {
		t.Fatal(err)
	}
	x.put(first[0], []byte("x"))
	x.wantDeleted(first[1], empty)
	x.clock.add(gc.Retention + time.Second)
	x.wantDeleted(except(observed, x.tree())...)
	if !x.keys()[first[0]] {
		t.Errorf("GC deleted the restored %s within the window", first[0])
	}
}

// TestReviewNodesMissing checks that GC sends no delete for a node that the
// second listing doesn't name.
func TestReviewNodesMissing(t *testing.T) {
	x, empty, first, _ := newBatched(t)
	x.batch = 1000
	x.onBatch(0, func() error {
		x.onSecondList(func(string) { x.s.hide[first[0]] = true })
		return nil
	})
	x.wantDeleted(first[1], empty)
}

// TestReviewNodesDeleteFails checks that a failed delete is reported, that the
// rest of its batch goes, that no other batch starts, and that the next run
// deletes what is left.
func TestReviewNodesDeleteFails(t *testing.T) {
	for name, tc := range map[string]struct {
		fault fake.Fault
		kept  bool
	}{
		"not applied": {fake.Fail(errors.New("boom")), true},
		"lost reply":  {fake.DropResponse(), false},
	} {
		t.Run(name, func(t *testing.T) {
			x, empty, first, _ := newBatched(t)
			x.s.Add(fake.Rule{Op: fake.OpDelete, Key: first[0], Times: 1, Fault: tc.fault})
			nodes, batches, err := x.collect()
			if err == nil || len(batches) != 0 {
				t.Errorf("finished batches %v, %v, want none and an error", batches, err)
			}
			want, left := first, []string{empty}
			if tc.kept {
				want, left = first[1:], []string{first[0], empty}
			}
			if !slices.Equal(nodes, want) {
				t.Errorf("deleted %q, want %q", nodes, want)
			}
			x.wantDeleted(left...)
		})
	}
}

// TestReviewNodesStopped checks that GC sends no more deletes once ctx has ended,
// and that a new pod finishes the work.
func TestReviewNodesStopped(t *testing.T) {
	x, empty, first, _ := newBatched(t)
	x.batch = 1000
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	deletes := 0
	x.s.onDelete = func(string) {
		deletes++
		cancel()
	}
	if err := x.gc(io.Discard).Run(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Run = %v, want context.Canceled", err)
	}
	if deletes != 1 {
		t.Errorf("%d deletes, want 1", deletes)
	}
	x.s.onDelete = nil
	x.wantDeleted(append(first, empty)...)
}

// TestReviewNodesStoppedAfterFailure checks that the end of ctx doesn't hide the
// deletes that failed before it, and that the log has each of them.
func TestReviewNodesStoppedAfterFailure(t *testing.T) {
	x, empty, first, _ := newBatched(t)
	x.batch = 1000
	boom := errors.New("boom")
	x.s.Add(fake.Rule{Op: fake.OpDelete, Key: "repos/" + x.id + "/review/*", Times: 1, Fault: fake.Fail(boom)})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	deletes := 0
	x.s.onDelete = func(string) {
		if deletes++; deletes == 2 {
			cancel()
		}
	}
	var out bytes.Buffer
	err := x.gc(&out).Run(ctx)
	if !errors.Is(err, boom) {
		t.Errorf("Run = %v, want the failed delete", err)
	}

	// The rest of the run reports the end of ctx too, so look for this pass's.
	for _, want := range []string{"gc: review nodes of " + x.id + ": 2 deletes failed", "\ndelete: " + context.Canceled.Error()} {
		if !strings.Contains(fmt.Sprint(err), want) {
			t.Errorf("Run = %v, want %q in it", err, want)
		}
	}
	if n := strings.Count(out.String(), "gc: review node not deleted"); n != 2 || deletes != 2 {
		t.Errorf("%d deletes and %d logged failures, want 2 of each", deletes, n)
	}
	x.s.onDelete = nil
	x.wantDeleted(append(first, empty)...)
}

// TestReviewNodesPushesAndRestarts checks that commits between batches make GC
// skip no candidate in a full pass, and that restarts after each batch don't
// keep it from any.
func TestReviewNodesPushesAndRestarts(t *testing.T) {
	x, empty, first, _ := newBatched(t)
	want := slices.Concat(first, []string{empty})
	read, n := x.o.Read, 0
	x.o.Read = func(ctx context.Context, id string) (manifest.Snapshot, error) {
		n++
		x.commit(1)
		return read(ctx, id)
	}
	x.wantDeleted(want...)
	if n < 5 {
		t.Errorf("%d reads of the manifest, want one for the observation, one for the pass and one for each of 3 batches", n)
	}

	x, empty, first, _ = newBatched(t)
	read = x.o.Read
	deleted := map[string]bool{}
	random := rand.New(rand.NewPCG(1, 2)) // #nosec G404 -- The seed makes the test repeatable.
	for range 100 {
		x.o.Read = read
		x.start = random.IntN(3)
		x.onBatch(1, func() error { return errors.New("restart") })
		nodes, _, err := x.collect()
		if err == nil {
			t.Fatal("Run succeeded, want it to stop after a batch")
		}
		for _, k := range nodes {
			deleted[k] = true
		}
		x.commit(1)
	}
	want = slices.Concat(first, []string{empty})
	slices.Sort(want)
	if got := slices.Sorted(maps.Keys(deleted)); !slices.Equal(got, want) {
		t.Errorf("deleted %q over all runs, want %q", got, want)
	}
}

// runEvery runs GC n times, with the clock moving by d after each run. Every run
// must succeed and leave the current tree whole.
func (x *indexed) runEvery(d time.Duration, n int) {
	x.t.Helper()
	for range n {
		if _, _, err := x.collect(); err != nil {
			x.t.Fatalf("Run: %v", err)
		}
		x.tree()
		x.clock.add(d)
	}
}

// TestReviewNodesBackup checks that a backup that copies the manifest just before
// a commit replaces an old root has 6 days to copy the nodes, also when the pod's
// clock is off by almost a day, and that GC leaves the restored nodes alone.
func TestReviewNodesBackup(t *testing.T) {
	const almostDay = 24*time.Hour - time.Second
	for name, skew := range map[string]time.Duration{"same clock": 0, "pod ahead": almostDay, "pod behind": -almostDay} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			x, _ := newIndexed(t)
			x.skew = skew
			x.runEvery(time.Hour, 8*24)
			saved, tree := x.m, x.tree()
			x.commit(1)
			replaced := except(tree, x.tree())
			x.runEvery(time.Hour, 6*24)

			// The restored bucket has a store and a marker of its own.
			y, _ := newIndexed(t)
			delete(y.o.Markers, y.id)
			y.id, y.m = x.id, saved
			y.claim("restored", x.id)
			y.manifest(x.id, &margitv1.Manifest{Seq: saved.GetSeq()})
			y.o.Markers[x.id] = "restored-01JF000000000000000000000M"
			for k := range x.keys() {
				if strings.HasPrefix(k, "repos/"+x.id+"/review/") {
					y.put(k, x.content(k))
				}
			}
			restored := y.tree()
			slices.Sort(restored)
			if want := slices.Sorted(slices.Values(tree)); !slices.Equal(restored, want) {
				t.Fatalf("the restored tree has nodes %q, want %q", restored, want)
			}
			y.clock.add(3 * gc.Retention)
			y.wantDeleted()

			// Without this, the test would pass if GC never deleted anything.
			x.runEvery(6*time.Hour, 4*4)
			for _, k := range replaced {
				if x.keys()[k] {
					t.Errorf("GC kept %s for 10 days after its replacement", k)
				}
			}
		})
	}
}

// TestReviewNodesLateCommit checks that GC keeps nodes that a writer uploaded
// almost a day before the commit that names them.
func TestReviewNodesLateCommit(t *testing.T) {
	t.Parallel()
	x, _ := newIndexed(t)
	x.runEvery(6*time.Hour, 9*4)
	for range 2 {
		before := x.m
		x.commit(1)
		late := x.m
		x.m = before
		x.runEvery(time.Hour, 23)
		x.m = late
		x.runEvery(6*time.Hour, 8*4)
	}
}

// TestReviewNodesConcurrent races commits with two GC runs that observe and
// delete, and checks that every node that a manifest named in the last 7 days
// exists.
func TestReviewNodesConcurrent(t *testing.T) {
	t.Parallel()
	x, _ := newIndexed(t)
	x.batch, x.start = 3, -1
	var mu sync.Mutex
	current := x.m
	x.o.Read = func(context.Context, string) (manifest.Snapshot, error) {
		mu.Lock()
		defer mu.Unlock()
		return manifest.Snapshot{Manifest: current}, nil
	}

	done := make(chan struct{})
	var wg sync.WaitGroup
	for range 2 {
		g := x.gc(io.Discard)
		wg.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}

				// The other run can have a newer observation, and then deletes nodes
				// that only the older one names.
				if err := g.Run(t.Context()); err != nil && !errors.Is(err, objectstore.ErrNotFound) {
					t.Errorf("Run: %v", err)
					return
				}
			}
		})
	}

	named := map[string]time.Time{}
	deleted := map[string]bool{}
	for i := range 120 {
		for _, k := range x.tree() {
			named[k] = x.clock.now()
		}
		x.commit(1 + i%500)
		mu.Lock()
		current = x.m
		mu.Unlock()
		x.clock.add(6 * time.Hour)
		time.Sleep(time.Millisecond)

		now, keys := x.clock.now(), x.keys()
		for k, last := range named {
			if keys[k] {
				continue
			}
			deleted[k] = true
			if age := now.Sub(last); age <= gc.Retention {
				t.Errorf("GC deleted %s, which a manifest named %v ago", k, age)
			}
		}
	}
	close(done)
	wg.Wait()
	x.tree()
	if len(deleted) == 0 {
		t.Error("GC deleted no replaced node")
	}
}
