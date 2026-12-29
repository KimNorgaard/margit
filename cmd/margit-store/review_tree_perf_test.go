//go:build e2e && perf

package main

import (
	"bytes"
	"crypto/sha512"
	"errors"
	"fmt"
	"maps"
	"math/bits"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	// Pushes of random commits leave about this many introducers in each leaf, as
	// TestPerfReviewFullLeaves notes. A leaf has room for about 220.
	treeLeafRecords = 160

	// The most children that the builder gives a branch, which fill about three
	// quarters of it.
	treeFanout = 64
)

// treeBuilder builds a review index with an exact number of nodes. It adds
// introducer records to seed until the index has that size. It holds seed, one leaf
// and at most treeFanout children for each level in memory, so the size of the index
// doesn't matter.
type treeBuilder struct {
	repoID string

	// seed holds the records of the old index by key, as reviewRecords returns them.
	// The new index keeps them as they are.
	seed map[string]*margitv1.ReviewRecord

	// The account and the sequence of the added introducers.
	account string
	seq     uint64

	// store gets the bytes of each node, children before their parents and the root
	// last, and returns the object key it chose. The builder doesn't use the bytes
	// again, so store can upload them later and then reuse the buffer.
	store func(b []byte) (key string, err error)

	// levels holds how many nodes each level has so far, from the leaves up, and
	// added how many introducers the builder has added.
	levels []int
	added  int

	// plan holds how many nodes each level gets, and pending the children of the
	// next node of each level.
	plan    []int
	pending [][]*margitv1.ReviewChild
	root    *margitv1.ObjectRef
}

// planTree returns how many nodes each level of an index with n nodes has, from the
// leaves up to the root. Every branch below the root gets from 30 to treeFanout
// children.
func planTree(n int) ([]int, error) {
	if n < 3 {
		return nil, fmt.Errorf("an index of %d nodes, want at least a root and two leaves", n)
	}
	levels := []int{n}
	for width := n; width > 1; {
		// The first division is by one more, because n counts the branches too. The
		// leaves are what is left of n, so the total is exact.
		per := treeFanout
		if len(levels) == 1 {
			per++
		}
		width = (width + per - 1) / per
		levels = append(levels, width)
		levels[0] -= width
	}
	return levels, nil
}

// childrenEnd returns how many of the children go to the parents up to and including
// the i-th, counted from 0. The children are divided evenly among the parents.
func childrenEnd(i, children, parents int) int {
	// At 1.1 million nodes the product doesn't fit in 32 bits.
	return int((int64(i) + 1) * int64(children) / int64(parents))
}

// build stores an index with n nodes and returns the reference to its root. After an
// error, what it stored is no index.
func (b *treeBuilder) build(n int) (*margitv1.ObjectRef, error) {
	var err error
	if b.plan, err = planTree(n); err != nil {
		return nil, err
	}
	b.levels, b.pending, b.added, b.root = make([]int, len(b.plan)), make([][]*margitv1.ReviewChild, len(b.plan)), 0, nil

	// Introducers sort before all other kinds, so those of seed go among the added
	// ones and the other records into leaves of their own at the end.
	var introducers, others []reviewindex.Record
	for _, key := range slices.Sorted(maps.Keys(b.seed)) {
		r := b.seed[key]
		rec := reviewindex.Record{Key: r.GetKey(), Seq: r.GetSeq(), UncheckedValue: r.GetValue()}
		if reviewindex.IsIntroducerKey(rec.Key) {
			introducers = append(introducers, rec)
		} else {
			others = append(others, rec)
		}
	}
	var last []reviewindex.PackedNode
	if len(others) > 0 {
		leaf := reviewindex.NewRoot(b.repoID)
		leaf.Records = others
		if last, err = leaf.Pack(); err != nil {
			return nil, err
		}
	}
	leaves := b.plan[0] - len(last)
	if leaves < 1 {
		return nil, fmt.Errorf("%d leaves have no room for introducers next to %d leaves of the seed", b.plan[0], len(last))
	}

	if err := b.addIntroducers(leaves, introducers); err != nil {
		return nil, err
	}
	for _, p := range last {
		if err := b.add(0, p); err != nil {
			return nil, err
		}
	}
	if !slices.Equal(b.levels, b.plan) {
		return nil, fmt.Errorf("stored %v nodes by level, want %v", b.levels, b.plan)
	}
	return b.root, nil
}

// addIntroducers stores the given number of leaves with treeLeafRecords new
// introducers each. Those of seed, which are sorted, go into the leaves whose range
// they are in.
func (b *treeBuilder) addIntroducers(leaves int, seed []reviewindex.Record) error {
	total := leaves * treeLeafRecords
	next, err := b.introducer(0, total)
	if err != nil {
		return err
	}
	for range leaves {
		leaf := reviewindex.NewRoot(b.repoID)
		for range treeLeafRecords {
			leaf.Records = append(leaf.Records, next)
			if b.added++; b.added == total {
				break
			}
			if next, err = b.introducer(b.added, total); err != nil {
				return err
			}
		}
		n := len(seed)
		if b.added < total {
			n, _ = slices.BinarySearchFunc(seed, next, compareKeys)
		}
		leaf.Records = append(leaf.Records, seed[:n]...)
		seed = seed[n:]
		slices.SortFunc(leaf.Records, compareKeys)
		if err := b.pack(0, leaf); err != nil {
			return err
		}
	}
	return nil
}

func compareKeys(a, b reviewindex.Record) int { return bytes.Compare(a.Key, b.Key) }

// introducer returns the i-th of total new introducers. Their commit IDs are in
// order and spread evenly over all IDs, so the commits of later pushes, whose IDs are
// random, go into leaves all over the index.
func (b *treeBuilder) introducer(i, total int) (reviewindex.Record, error) {
	// An ID of only zeros is invalid, so the first of total+1 steps is left out.
	prefix, _ := bits.Div64(uint64(i)+1, 0, uint64(total)+1)
	key, err := reviewindex.IntroducerKey(fmt.Sprintf("%016x%024d", prefix, 0), b.account)
	return reviewindex.Record{Key: key, Seq: b.seq}, err
}

// pack adds n, which must fit in one node.
func (b *treeBuilder) pack(level int, n *reviewindex.Node) error {
	parts, err := n.Pack()
	if err != nil {
		return err
	}
	if len(parts) != 1 {
		return fmt.Errorf("node %d of level %d needs %d nodes, want 1", b.levels[level], level, len(parts))
	}
	return b.add(level, parts[0])
}

// add stores p as the next node of a level, and then its parent if p is the last
// child of it.
func (b *treeBuilder) add(level int, p reviewindex.PackedNode) error {
	// The bytes belong to store once it is called.
	sum := sha512.Sum384(p.Bytes)
	key, err := b.store(p.Bytes)
	if err != nil {
		return err
	}
	ref := &margitv1.ObjectRef{Key: key, Size: uint64(len(p.Bytes)), Sha384: sum[:]}
	if err := reviewindex.CheckRef(ref, b.repoID); err != nil {
		return err
	}
	b.levels[level]++
	up := level + 1
	if up == len(b.plan) {
		b.root = ref
		return nil
	}

	b.pending[up] = append(b.pending[up], &margitv1.ReviewChild{FirstKey: p.FirstKey, Node: ref})
	if b.levels[level] < childrenEnd(b.levels[up], b.plan[level], b.plan[up]) {
		return nil
	}
	parent := reviewindex.NewRoot(b.repoID)
	parent.Level, parent.Children = uint64(up), b.pending[up]
	b.pending[up] = nil
	return b.pack(up, parent)
}

// The plan is exact for every size, up to that of the GC run in ADR 0094.
func TestPlanTree(t *testing.T) {
	check := func(n int) {
		t.Helper()
		levels, err := planTree(n)
		if err != nil {
			t.Fatal(err)
		}
		sum := 0
		for i, width := range levels {
			sum += width
			if i == 0 {
				continue
			}
			least, most := levels[i-1]/width, (levels[i-1]+width-1)/width
			if most > treeFanout || width > 1 && least < 30 {
				t.Fatalf("%d nodes: %v by level has branches with %d to %d children", n, levels, least, most)
			}
		}
		if sum != n || levels[len(levels)-1] != 1 {
			t.Fatalf("%d nodes: %v by level has %d nodes", n, levels, sum)
		}
	}
	for n := 3; n <= 300_000; n++ {
		check(n)
	}
	check(1_100_000)
	if levels, _ := planTree(1_100_000); len(levels) != 5 {
		t.Errorf("1.1 million nodes have %d levels, want 5", len(levels))
	}
	for _, n := range []int{-1, 0, 1, 2} {
		if levels, err := planTree(n); err == nil {
			t.Errorf("%d nodes: got %v, want an error", n, levels)
		}
	}
}

// Every branch gets its share of the children at the size of the GC run in ADR 0094.
func TestChildrenEnd(t *testing.T) {
	plan, err := planTree(1_100_000)
	if err != nil {
		t.Fatal(err)
	}
	for up := 1; up < len(plan); up++ {
		children, parents, end := plan[up-1], plan[up], 0
		for i := range parents {
			next := childrenEnd(i, children, parents)
			if n := next - end; n != children/parents && n != (children+parents-1)/parents {
				t.Fatalf("branch %d of level %d gets %d of %d children for %d branches", i, up, n, children, parents)
			}
			end = next
		}
		if end != children {
			t.Errorf("the branches of level %d get %d children, want %d", up, end, children)
		}
	}
}

// treeSeed returns the records of an index with the given number of refs, a pull
// request and introducers before, among and after the added ones.
func treeSeed(t *testing.T, refs int) map[string]*margitv1.ReviewRecord {
	t.Helper()
	seed := map[string]*margitv1.ReviewRecord{}
	add := func(key []byte, seq uint64, value string) {
		seed[string(key)] = &margitv1.ReviewRecord{Key: key, Seq: seq, Value: []byte(value)}
	}
	for _, oid := range []string{strings.Repeat("0", 39) + "1", strings.Repeat("7", 40), strings.Repeat("f", 40)} {
		key, err := reviewindex.IntroducerKey(oid, reviewindex.Unattributed)
		if err != nil {
			t.Fatal(err)
		}
		add(key, 3, "")
	}
	for i := range refs {
		key, err := reviewindex.RefKey(fmt.Appendf(nil, "refs/heads/%04d", i))
		if err != nil {
			t.Fatal(err)
		}
		add(key, uint64(i+1), "")
	}
	key, err := reviewindex.PullRequestKey(perfID(0))
	if err != nil {
		t.Fatal(err)
	}
	add(key, 0, "opaque")
	return seed
}

// treeStore returns a builder that stores its nodes in s under keys that count up. It
// clears the bytes of each node afterwards, like an uploader that reuses its buffers.
func treeStore(t *testing.T, s *fake.Store, seed map[string]*margitv1.ReviewRecord, seq uint64) *treeBuilder {
	t.Helper()
	n := 0
	return &treeBuilder{repoID: markerRepo, seed: seed, account: perfID(1), seq: seq, store: func(b []byte) (string, error) {
		key := "repos/" + markerRepo + "/review/" + perfID(n)
		n++
		_, err := s.Put(t.Context(), key, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly())
		clear(b)
		return key, err
	}}
}

// 4,161 nodes are the fewest with four levels.
func TestTreeBuilder(t *testing.T) {
	const seq = 2000
	for _, tc := range []struct{ nodes, refs, levels int }{{3, 1, 2}, {65, 1, 2}, {66, 1, 3}, {500, 1000, 3}, {4160, 1, 3}, {4161, 1000, 4}} {
		t.Run(fmt.Sprint(tc.nodes), func(t *testing.T) {
			s, seed := fake.New(nil), treeSeed(t, tc.refs)
			b := treeStore(t, s, seed, seq)
			root, err := b.build(tc.nodes)
			if err != nil {
				t.Fatal(err)
			}
			if len(b.levels) != tc.levels {
				t.Fatalf("the index has %d levels, want %d", len(b.levels), tc.levels)
			}
			m := &margitv1.Manifest{SchemaVersion: manifest.ReviewSchemaVersion, Review: &margitv1.ReviewState{Root: root, ThroughSeq: seq}}

			// walkReview uses the production walk, which checks every node.
			levels := make([]int, tc.levels)
			introducers, size := 0, 0
			left := maps.Clone(seed)
			walkReview(t, &readOnce{Getter: s}, markerRepo, m, func(n *margitv1.ReviewNode) {
				levels[n.GetLevel()]++
				if n.GetLevel() == 0 {
					size += proto.Size(n)
				}
				for _, r := range n.GetRecords() {
					if want, ok := left[string(r.GetKey())]; ok {
						if !proto.Equal(r, want) {
							t.Errorf("seed record is %v, want %v", r, want)
						}
						delete(left, string(r.GetKey()))
						continue
					}
					if !reviewindex.IsIntroducerKey(r.GetKey()) || r.GetSeq() != seq {
						t.Errorf("record %v is neither from the seed nor an added introducer", r)
					}
					introducers++
				}
			})
			total := 0
			for _, n := range levels {
				total += n
			}
			if total != tc.nodes || !slices.Equal(levels, b.levels) {
				t.Errorf("the index has %v nodes by level, %d in all, and the builder counted %v, want %d", levels, total, b.levels, tc.nodes)
			}
			if introducers != b.added || introducers%treeLeafRecords != 0 {
				t.Errorf("the index has %d added introducers, and the builder counted %d", introducers, b.added)
			}
			if len(left) > 0 {
				t.Errorf("%d seed records are missing", len(left))
			}
			if fill := float64(size) / float64(levels[0]*reviewNodeSize); tc.nodes > 100 && (fill < 0.6 || fill > 0.8) {
				t.Errorf("leaves are %.0f%% full", 100*fill)
			}
		})
	}
}

// The same input gives the same index, and a push into it works like one into an
// index that pushes built.
func TestTreeBuilderUpdate(t *testing.T) {
	const nodes, seq = 4161, 2000
	s, seed := fake.New(nil), treeSeed(t, 1000)
	b := treeStore(t, s, seed, seq)
	root, err := b.build(nodes)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := treeStore(t, fake.New(nil), seed, seq).build(nodes); err != nil || !proto.Equal(again, root) {
		t.Errorf("the second build has root %v, %v, want %v", again, err, root)
	}

	tree := reviewindex.Tree{RepoID: markerRepo, ManifestVersion: manifest.ReviewSchemaVersion, Review: &margitv1.ReviewState{Root: root, ThroughSeq: seq}}
	lookup := func(key []byte, want uint64) {
		t.Helper()
		if r, found, err := reviewindex.Lookup(t.Context(), s, tree, key); err != nil || found != (want > 0) || r.Seq != want {
			t.Errorf("key %q: got seq %d, %t, %v, want seq %d", key, r.Seq, found, err, want)
		}
	}
	added, err := b.introducer(b.added/2, b.added)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := reviewindex.RefKey([]byte("refs/heads/0007"))
	if err != nil {
		t.Fatal(err)
	}
	pushed, err := reviewindex.IntroducerKey(strings.Repeat("3", 40), perfID(2))
	if err != nil {
		t.Fatal(err)
	}
	lookup(added.Key, seq)
	lookup(ref, 8)
	lookup(pushed, 0)

	newRoot, changed, err := reviewindex.Update(t.Context(), s, tree, []reviewindex.Record{{Key: pushed, Seq: seq + 1}, {Key: ref, Seq: seq + 1}})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range changed {
		if _, err := s.Put(t.Context(), n.Ref.GetKey(), bytes.NewReader(n.Bytes), int64(len(n.Bytes)), objectstore.CreateOnly()); err != nil {
			t.Fatal(err)
		}
	}

	// Two paths of four levels that share the root. Nothing splits.
	if len(changed) != 7 {
		t.Errorf("the push wrote %d nodes, want 7", len(changed))
	}
	tree.Review = &margitv1.ReviewState{Root: newRoot, ThroughSeq: seq + 1}
	lookup(added.Key, seq)
	lookup(ref, seq+1)
	lookup(pushed, seq+1)
	walked := 0
	if err := reviewindex.Walk(t.Context(), s, tree, func(string) error { walked++; return nil }); err != nil || walked != nodes {
		t.Errorf("walked %d nodes after the push, %v, want %d", walked, err, nodes)
	}
}

func TestTreeBuilderFailures(t *testing.T) {
	const nodes = 66
	errStore := errors.New("store is down")

	// The leaf, branch and root whose upload fails are the first, the 32nd, after 31
	// leaves, and the last.
	for _, fail := range []int{1, 32, nodes} {
		b, calls := treeStore(t, fake.New(nil), treeSeed(t, 1), 5), 0
		store := b.store
		b.store = func(p []byte) (string, error) {
			if calls++; calls == fail {
				return "", errStore
			}
			return store(p)
		}
		if root, err := b.build(nodes); root != nil || !errors.Is(err, errStore) || calls != fail {
			t.Errorf("upload %d fails: got %v, %v after %d uploads, want the error of the store", fail, root, err, calls)
		}
	}

	dense := map[string]*margitv1.ReviewRecord{}
	for i := range 100 {
		key, err := reviewindex.IntroducerKey(fmt.Sprintf("%040x", i+1), perfID(0))
		if err != nil {
			t.Fatal(err)
		}
		dense[string(key)] = &margitv1.ReviewRecord{Key: key, Seq: 1}
	}
	for name, tc := range map[string]struct {
		nodes  int
		change func(b *treeBuilder)
	}{
		"too few nodes":       {2, func(*treeBuilder) {}},
		"seed fills the tree": {3, func(b *treeBuilder) { b.seed = treeSeed(t, 1000) }},
		"seed splits a leaf":  {nodes, func(b *treeBuilder) { b.seed = dense }},
		"invalid account":     {nodes, func(b *treeBuilder) { b.account = "alice" }},
		"no sequence":         {nodes, func(b *treeBuilder) { b.seq = 0 }},
		"key of another repository": {nodes, func(b *treeBuilder) {
			b.store = func([]byte) (string, error) { return "repos/" + perfID(9) + "/review/" + perfID(0), nil }
		}},
	} {
		b := treeStore(t, fake.New(nil), treeSeed(t, 1), 5)
		tc.change(b)
		if root, err := b.build(tc.nodes); root != nil || err == nil {
			t.Errorf("%s: got %v, %v, want an error", name, root, err)
		}
	}
}
