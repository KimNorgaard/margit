package reviewindex_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// The root, two branches and the leaves of putTree.
const treeNodes = 3 + treeLeaves

// tree returns the index of idA under root in a version 3 manifest.
func tree(root *margitv1.ObjectRef, through uint64) reviewindex.Tree {
	return reviewindex.Tree{RepoID: idA, ManifestVersion: 3, Review: &margitv1.ReviewState{Root: root, ThroughSeq: through}}
}

// walk returns the keys that Walk passes on, and fails the test unless each one
// comes right after the request for its node.
func walk(t *testing.T, s objectstore.Getter, root *margitv1.ObjectRef, through uint64) ([]string, *getter, error) {
	t.Helper()
	return walkTree(t, s, tree(root, through))
}

func walkTree(t *testing.T, s objectstore.Getter, tr reviewindex.Tree) ([]string, *getter, error) {
	t.Helper()
	g := &getter{Getter: s}
	var keys []string
	err := reviewindex.Walk(t.Context(), g, tr, func(key string) error {
		keys = append(keys, key)
		if g.gets != len(keys) {
			t.Errorf("node %d comes after %d requests", len(keys), g.gets)
		}
		return nil
	})
	return keys, g, err
}

func TestWalk(t *testing.T) {
	s := fake.New(nil)
	path := putTree(t, s)
	// Nothing names this node.
	orphan := putNode(t, s, leaf(refRecord(refKey1)))

	keys, g, err := walk(t, s, path[0], treeThrough)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != treeNodes || g.gets != treeNodes {
		t.Errorf("%d nodes and %d requests, want %d of each", len(keys), g.gets, treeNodes)
	}
	for i, ref := range path {
		if keys[i] != ref.GetKey() {
			t.Errorf("node %d is %s, want %s", i, keys[i], ref.GetKey())
		}
	}
	if slices.Contains(keys, orphan.GetKey()) {
		t.Error("got a node outside the tree")
	}
	slices.Sort(keys)
	if n := len(slices.Compact(keys)); n != treeNodes {
		t.Errorf("%d different nodes, want %d", n, treeNodes)
	}
}

func TestWalkRootLeaf(t *testing.T) {
	s := fake.New(nil)
	root := putNode(t, s, leaf())
	keys, _, err := walk(t, s, root, 1)
	if err != nil || !slices.Equal(keys, []string{root.GetKey()}) {
		t.Errorf("got %v, %v", keys, err)
	}
}

func TestWalkInvalidInput(t *testing.T) {
	s := fake.New(nil)
	good := putNode(t, s, leaf(refRecord(refKey1)))
	for name, tt := range map[string]struct {
		repo    string
		root    *margitv1.ObjectRef
		through uint64
	}{
		"no root":            {idA, nil, 1},
		"other repository":   {idB, good, 1},
		"invalid repository": {"r", good, 1},
		"no through_seq":     {idA, good, 0},
	} {
		g := &getter{Getter: s}
		tr := tree(tt.root, tt.through)
		tr.RepoID = tt.repo
		err := reviewindex.Walk(t.Context(), g, tr, func(string) error {
			t.Errorf("%s: visited a node", name)
			return nil
		})
		if !errors.Is(err, reviewindex.ErrNode) || g.gets != 0 {
			t.Errorf("%s: got %v after %d requests, want ErrNode and none", name, err, g.gets)
		}

		l := &keyLog{Getter: s}
		got, err := walkParallel(t, l, tr)
		if !errors.Is(err, reviewindex.ErrNode) || len(got)+len(l.keys) != 0 {
			t.Errorf("%s, parallel: got %v after %d nodes and %d requests, want ErrNode and none", name, err, len(got), len(l.keys))
		}
	}
}

// A walk never passes over a node that it can't read, wherever the node is.
func TestWalkUnreadableNode(t *testing.T) {
	errStore := errors.New("store is down")
	s := fake.New(nil)
	root := putTree(t, s)[0]
	keys, _, err := walk(t, s, root, treeThrough)
	if err != nil {
		t.Fatal(err)
	}

	for name, tt := range map[string]struct {
		fault fake.Fault
		want  error
	}{
		"missing":     {fake.Fail(objectstore.ErrNotFound), objectstore.ErrNotFound},
		"unavailable": {fake.Fail(errStore), errStore},
		"cut short":   {fake.Truncate(10), reviewindex.ErrNode},
		"flipped":     {fake.Corrupt(), reviewindex.ErrNode},
	} {
		// The root, the first branch and leaf, the second branch and the last leaf.
		for _, i := range []int{0, 1, 2, 2 + treeLeaves/2, treeNodes - 1} {
			s.Add(fake.Rule{Op: fake.OpGet, Key: keys[i], Times: 1, Fault: tt.fault})
			got, g, err := walk(t, s, root, treeThrough)
			if !errors.Is(err, tt.want) {
				t.Errorf("%s node %d: got %v, want %v", name, i, err, tt.want)
				continue
			}
			if !errors.Is(tt.want, reviewindex.ErrNode) && errors.Is(err, reviewindex.ErrNode) {
				t.Errorf("%s node %d: %v is also ErrNode", name, i, err)
			}
			if i > 0 && !strings.Contains(err.Error(), keys[i]) {
				t.Errorf("%s node %d: error doesn't name the object: %v", name, i, err)
			}
			if !slices.Equal(got, keys[:i]) || g.gets != i+1 {
				t.Errorf("%s node %d: %d nodes and %d requests, want %d and %d", name, i, len(got), g.gets, i, i+1)
			}

			s.Add(fake.Rule{Op: fake.OpGet, Key: keys[i], Times: 1, Fault: tt.fault})
			got, err = walkParallel(t, s, tree(root, treeThrough))
			if !errors.Is(err, tt.want) || errors.Is(err, reviewindex.ErrNode) != errors.Is(tt.want, reviewindex.ErrNode) {
				t.Errorf("%s node %d, parallel: got %v, want %v", name, i, err, tt.want)
				continue
			}
			if i > 0 && !strings.Contains(err.Error(), keys[i]) {
				t.Errorf("%s node %d, parallel: error doesn't name the object: %v", name, i, err)
			}
			if slices.Contains(got, keys[i]) {
				t.Errorf("%s node %d, parallel: visited the bad node", name, i)
			}
		}
	}
}

// These objects match the digests in their references.
func TestWalkMalformedNode(t *testing.T) {
	s := fake.New(nil)
	foreign := leaf(refRecord(refKey2))
	foreign.RepoId = idB
	// Each root has a good first child, which a lookup of its key would accept.
	second := func(child *margitv1.ReviewNode) *margitv1.ObjectRef {
		root := branch(1, refKey1, refKey2)
		root.GetChildren()[0].Node = putNode(t, s, leaf(refRecord(refKey1)))
		root.GetChildren()[1].Node = putNode(t, s, child)
		return putNode(t, s, root)
	}

	for name, child := range map[string]*margitv1.ReviewNode{
		"other repository":     foreign,
		"wrong level":          branch(1, refKeys(refKey2, 30)...),
		"other first key":      leaf(refRecord(refKey3)),
		"empty leaf":           leaf(),
		"seq past the end":     leaf(record(refKey2, 6, "")),
		"later seq is too big": leaf(record(refKey2, 5, ""), record(refKey3, 6, "")),
	} {
		root := second(child)
		keys, _, err := walk(t, s, root, 5)
		if !errors.Is(err, reviewindex.ErrNode) || len(keys) != 2 {
			t.Errorf("%s: got %v after %d nodes, want ErrNode after 2", name, err, len(keys))
		}
		// The good child can come before or after the error.
		if keys, err := walkParallel(t, s, tree(root, 5)); !errors.Is(err, reviewindex.ErrNode) || len(keys) > 2 {
			t.Errorf("%s, parallel: got %v after %d nodes, want ErrNode after at most 2", name, err, len(keys))
		}
	}

	root := putNode(t, s, leaf(record(refKey1, 6, "")))
	if keys, _, err := walk(t, s, root, 5); !errors.Is(err, reviewindex.ErrNode) || len(keys) != 0 {
		t.Errorf("root with a seq past the end: got %v after %d nodes, want ErrNode after none", err, len(keys))
	}
	if keys, err := walkParallel(t, s, tree(root, 5)); !errors.Is(err, reviewindex.ErrNode) || len(keys) != 0 {
		t.Errorf("root with a seq past the end, parallel: got %v after %d nodes, want ErrNode after none", err, len(keys))
	}
}

func TestWalkStops(t *testing.T) {
	s := fake.New(nil)
	root := putTree(t, s)[0]
	errVisit := errors.New("visit failed")

	for _, stop := range []int{1, 2, 3, treeNodes} {
		g := &getter{Getter: s}
		visits := 0
		err := reviewindex.Walk(t.Context(), g, tree(root, treeThrough), func(string) error {
			if visits++; visits == stop {
				return errVisit
			}
			return nil
		})
		if err != errVisit || visits != stop || g.gets != stop { //nolint:errorlint // Walk returns the error as is.
			t.Errorf("stop at %d: got %v after %d nodes and %d requests", stop, err, visits, g.gets)
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	visits := 0
	err := reviewindex.Walk(ctx, s, tree(root, treeThrough), func(string) error {
		visits++
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) || visits != 1 {
		t.Errorf("canceled: got %v after %d nodes", err, visits)
	}
}

// Both walks refuse the records of an automatic version unless the tree comes from
// a version 5 manifest, in the root and in the nodes below it.
func TestWalkManifestVersion(t *testing.T) {
	s := fake.New(nil)
	ver, move := record(automaticVersionRecord(nil).Key, 7, "x"), record(sourceMoveRecord(nil).Key, 7, "x")
	above := func(children ...*margitv1.ReviewNode) (root *margitv1.ObjectRef, keys []string) {
		n := branch(1)
		for _, c := range children {
			ref := putNode(t, s, c)
			keys = append(keys, ref.GetKey())
			n.Children = append(n.Children, &margitv1.ReviewChild{FirstKey: c.GetRecords()[0].GetKey(), Node: ref})
		}
		root = putNode(t, s, n)
		return root, append([]string{root.GetKey()}, keys...)
	}
	rootLeaf := putNode(t, s, leaf(refRecord(refKey1), ver, move))
	inFirstKey, inFirstKeyNodes := above(leaf(refRecord(refKey1)), leaf(ver), leaf(move))
	inLeaf, inLeafNodes := above(leaf(refRecord(refKey1)), leaf(refRecord(refKey2), ver))
	older, olderNodes := above(leaf(refRecord(refKey1)), leaf(refRecord(refKey2)))

	for name, tt := range map[string]struct {
		root  *margitv1.ObjectRef
		nodes []string

		// How many nodes a walk visits before it refuses the tree in versions 3
		// and 4, or -1 if it accepts the tree.
		before int
	}{
		"root leaf":      {rootLeaf, []string{rootLeaf.GetKey()}, 0},
		"first key":      {inFirstKey, inFirstKeyNodes, 0},
		"leaf below":     {inLeaf, inLeafNodes, 2},
		"no new records": {older, olderNodes, -1},
	} {
		for _, version := range []uint32{0, 1, 2, 3, 4, 5, 6} {
			tr := tree(tt.root, 7)
			tr.ManifestVersion = version
			before := tt.before
			switch version {
			case 5:
				before = -1
			case 0, 1, 2, 6:
				before = 0
			}

			keys, _, err := walkTree(t, s, tr)
			parallel, perr := walkParallel(t, s, tr)
			if before < 0 {
				if err != nil || !slices.Equal(keys, tt.nodes) {
					t.Errorf("%s in version %d: got %q, %v, want %q", name, version, keys, err, tt.nodes)
				}
				slices.Sort(parallel)
				if perr != nil || !slices.Equal(parallel, slices.Sorted(slices.Values(tt.nodes))) {
					t.Errorf("%s in version %d, parallel: got %q, %v, want %q", name, version, parallel, perr, tt.nodes)
				}
				continue
			}
			if !errors.Is(err, reviewindex.ErrNode) || len(keys) != before {
				t.Errorf("%s in version %d: got %v after %d nodes, want ErrNode after %d", name, version, err, len(keys), before)
			}
			// The good leaf can come before or after the error.
			if !errors.Is(perr, reviewindex.ErrNode) || len(parallel) > before {
				t.Errorf("%s in version %d, parallel: got %v after %d nodes, want ErrNode after at most %d", name, version, perr, len(parallel), before)
			}
		}

		if tt.before < 0 {
			continue
		}
		// The new records follow the sequence rule too.
		tr := tree(tt.root, 6)
		tr.ManifestVersion = 5
		if _, _, err := walkTree(t, s, tr); !errors.Is(err, reviewindex.ErrNode) {
			t.Errorf("%s with a seq past the end: got %v, want ErrNode", name, err)
		}
		if _, err := walkParallel(t, s, tr); !errors.Is(err, reviewindex.ErrNode) {
			t.Errorf("%s with a seq past the end, parallel: got %v, want ErrNode", name, err)
		}
	}
}
