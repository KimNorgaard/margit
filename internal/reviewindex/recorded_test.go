package reviewindex_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// commit returns an OID that sorts by i, which starts at 1.
func commit(i int) string { return fmt.Sprintf("%040x", i) }

func introducer(tb testing.TB, i int, account string) *margitv1.ReviewRecord {
	tb.Helper()
	key, err := reviewindex.IntroducerKey(commit(i), account)
	if err != nil {
		tb.Fatal(err)
	}
	return record(key, 1, "")
}

// checkReads fails the test if a node was read twice, and returns the number of
// requests.
func checkReads(tb testing.TB, l *keyLog) int {
	tb.Helper()
	slices.Sort(l.keys)
	if unique := len(slices.Compact(slices.Clone(l.keys))); unique != len(l.keys) {
		tb.Errorf("%d requests for %d nodes", len(l.keys), unique)
	}
	return len(l.keys)
}

// Every way to cut the records into leaves gives the same answer, wherever the
// records of a commit start and end.
func TestRecordedCommitsBoundaries(t *testing.T) {
	records := []*margitv1.ReviewRecord{
		introducer(t, 2, idA),
		introducer(t, 4, idA),
		introducer(t, 4, idB),
		introducer(t, 4, reviewindex.Unattributed),
		introducer(t, 6, reviewindex.Unattributed),
		introducer(t, 7, idA),
		refRecord(refKey1),
	}
	want := map[string]bool{commit(2): true, commit(4): true, commit(6): true, commit(7): true}
	all := []string{commit(8), commit(4), commit(1), commit(2), commit(6), commit(3), commit(7), commit(5), commit(4)}

	for cuts := range 1 << (len(records) - 1) {
		s := fake.New(nil)
		top := &margitv1.ReviewNode{SchemaVersion: 1, RepoId: idA, Level: 1}
		start := 0
		for i := range records {
			if i == len(records)-1 || cuts>>i&1 == 1 {
				part := records[start : i+1]
				top.Children = append(top.Children, &margitv1.ReviewChild{FirstKey: part[0].GetKey(), Node: putNode(t, s, leaf(part...))})
				start = i + 1
			}
		}
		root := putNode(t, s, top)

		l := &keyLog{Getter: s}
		input := slices.Clone(all)
		got, err := reviewindex.RecordedCommits(t.Context(), l, tree(root, 1), input)
		if err != nil || !maps.Equal(got, want) {
			t.Errorf("cuts %b: got %v, %v", cuts, got, err)
		}
		if !slices.Equal(input, all) {
			t.Errorf("cuts %b: the caller's OIDs changed", cuts)
		}
		checkReads(t, l)

		for _, oid := range all {
			l := &keyLog{Getter: s}
			got, err := reviewindex.RecordedCommits(t.Context(), l, tree(root, 1), []string{oid})
			if err != nil || got[oid] != want[oid] || len(got) > 1 {
				t.Errorf("cuts %b, commit %s: got %v, %v", cuts, oid, got, err)
			}

			// The root alone shows that a commit before its first key is absent.
			gets := 2
			if oid == commit(1) {
				gets = 1
			}
			if n := checkReads(t, l); n != gets {
				t.Errorf("cuts %b, commit %s: %d requests, want %d", cuts, oid, n, gets)
			}
		}
	}
}

// Leaves sharedFirst to sharedLast of putCommits, which are in both branches, hold
// records of one commit.
const (
	sharedFirst = 25
	sharedLast  = 34
)

// leafCommit returns the number of the commit in leaf i of putCommits.
func leafCommit(i int) int {
	if i >= sharedFirst && i <= sharedLast {
		i = sharedFirst
	}
	return 2*i + 2
}

// putCommits stores a root of level 2 over two branches of 30 leaves with one
// introducer record each, and returns the references to all of them.
func putCommits(tb testing.TB, s *fake.Store) (root *margitv1.ObjectRef, branches, leaves []*margitv1.ObjectRef) {
	tb.Helper()
	top := &margitv1.ReviewNode{SchemaVersion: 1, RepoId: idA, Level: 2}
	for b := range 2 {
		n := &margitv1.ReviewNode{SchemaVersion: 1, RepoId: idA, Level: 1}
		for j := range 30 {
			i := b*30 + j
			r := introducer(tb, leafCommit(i), fmt.Sprintf("%026d", i))
			ref := putNode(tb, s, leaf(r))
			n.Children = append(n.Children, &margitv1.ReviewChild{FirstKey: r.GetKey(), Node: ref})
			leaves = append(leaves, ref)
		}
		ref := putNode(tb, s, n)
		top.Children = append(top.Children, &margitv1.ReviewChild{FirstKey: n.GetChildren()[0].GetFirstKey(), Node: ref})
		branches = append(branches, ref)
	}
	return putNode(tb, s, top), branches, leaves
}

// manyCommits returns commits 1 to 130, which include every one of putCommits.
func manyCommits() []string {
	oids := make([]string, 130)
	for i := range oids {
		oids[i] = commit(i + 1)
	}
	return oids
}

func TestRecordedCommitsSharedPaths(t *testing.T) {
	s := fake.New(nil)
	root, _, _ := putCommits(t, s)
	want := map[string]bool{}
	for i := range 60 {
		want[commit(leafCommit(i))] = true
	}

	l := &keyLog{Getter: s}
	got, err := reviewindex.RecordedCommits(t.Context(), l, tree(root, 1), manyCommits())
	if err != nil || !maps.Equal(got, want) {
		t.Errorf("got %v, %v, want %v", got, err, want)
	}

	// The root, both branches, one leaf for each recorded commit, and the last
	// leaf of the shared commit, which could hold the absent commit after it.
	if n := checkReads(t, l); n != 3+len(want)+1 {
		t.Errorf("%d requests, want %d", n, 3+len(want)+1)
	}

	// Ten leaves have a record of this commit, and one is enough.
	l = &keyLog{Getter: s}
	shared := commit(leafCommit(sharedFirst))
	got, err = reviewindex.RecordedCommits(t.Context(), l, tree(root, 1), []string{shared})
	if err != nil || !got[shared] || checkReads(t, l) != 3 {
		t.Errorf("shared commit: got %v, %v after %d requests, want 3", got, err, len(l.keys))
	}
}

// A tree that Update built from full nodes.
func TestRecordedCommitsAfterUpdate(t *testing.T) {
	s := fake.New(nil)
	var records []reviewindex.Record
	want := map[string]bool{}
	var oids []string
	add := func(i int, account string) {
		records = append(records, reviewindex.Record{Key: introducer(t, i, account).GetKey(), Seq: 2})
		want[commit(i)] = true
	}
	for i := 1; i <= 2000; i++ {
		oids = append(oids, commit(i))
		if i%2 == 0 {
			add(i, reviewindex.Unattributed)
		}
	}
	for i := range 1000 {
		add(1001, fmt.Sprintf("%026d", i))
	}
	root, nodes, err := reviewindex.Update(t.Context(), s, tree(putNode(t, s, leaf()), 1), records)
	if err != nil {
		t.Fatal(err)
	}
	upload(t, s, nodes)

	l := &keyLog{Getter: s}
	got, err := reviewindex.RecordedCommits(t.Context(), l, tree(root, 2), oids)
	if err != nil || !maps.Equal(got, want) {
		t.Errorf("got %d commits, %v, want %d", len(got), err, len(want))
	}
	if n := checkReads(t, l); n >= len(nodes) {
		t.Errorf("%d requests for a tree of %d nodes, want fewer", n, len(nodes))
	}
}

func TestRecordedCommitsRootLeaf(t *testing.T) {
	s := fake.New(nil)
	oids := []string{commit(1), commit(2), commit(3)}
	for name, tt := range map[string]struct {
		root *margitv1.ReviewNode
		want map[string]bool
	}{
		"empty":       {leaf(), nil},
		"other kind":  {leaf(refRecord(refKey1)), nil},
		"one of each": {leaf(introducer(t, 2, idA), refRecord(refKey1)), map[string]bool{commit(2): true}},
	} {
		got, err := reviewindex.RecordedCommits(t.Context(), s, tree(putNode(t, s, tt.root), 1), oids)
		if err != nil || !maps.Equal(got, tt.want) {
			t.Errorf("%s: got %v, %v, want %v", name, got, err, tt.want)
		}
	}
}

func TestRecordedCommitsInvalidInput(t *testing.T) {
	s := fake.New(nil)
	good := putNode(t, s, leaf(introducer(t, 1, idA)))
	one := []string{commit(1)}
	for name, tt := range map[string]struct {
		repo    string
		root    *margitv1.ObjectRef
		through uint64
		oids    []string
		want    error
	}{
		"no commits":       {idA, good, 1, nil, nil},
		"no root":          {idA, nil, 1, one, reviewindex.ErrNode},
		"other repository": {idB, good, 1, one, reviewindex.ErrNode},
		"no through_seq":   {idA, good, 0, one, reviewindex.ErrNode},
		"empty OID":        {idA, good, 1, []string{commit(1), ""}, reviewindex.ErrKey},
		"short OID":        {idA, good, 1, []string{commit(1)[:39]}, reviewindex.ErrKey},
		"long OID":         {idA, good, 1, []string{commit(1) + "0"}, reviewindex.ErrKey},
		"uppercase OID":    {idA, good, 1, []string{strings.Repeat("A", 40)}, reviewindex.ErrKey},
		"zero OID":         {idA, good, 1, []string{commit(0)}, reviewindex.ErrKey},
	} {
		l := &keyLog{Getter: s}
		tr := tree(tt.root, tt.through)
		tr.RepoID = tt.repo
		got, err := reviewindex.RecordedCommits(t.Context(), l, tr, tt.oids)
		if got != nil || !errors.Is(err, tt.want) || len(l.keys) != 0 {
			t.Errorf("%s: got %v, %v after %d requests, want %v and none", name, got, err, len(l.keys), tt.want)
		}
	}
}

// One damaged node on any path fails the whole batch, so it never makes a commit
// look like one without a record.
func TestRecordedCommitsDamagedNode(t *testing.T) {
	errStore := errors.New("store is down")
	for name, tt := range map[string]struct {
		fault fake.Fault
		want  error
	}{
		"missing":     {fake.Fail(objectstore.ErrNotFound), objectstore.ErrNotFound},
		"unavailable": {fake.Fail(errStore), errStore},
		"cut short":   {fake.Truncate(10), reviewindex.ErrNode},
		"flipped":     {fake.Corrupt(), reviewindex.ErrNode},
	} {
		s := fake.New(nil)
		root, branches, leaves := putCommits(t, s)
		for _, ref := range []*margitv1.ObjectRef{root, branches[1], leaves[0], leaves[59]} {
			s.Add(fake.Rule{Op: fake.OpGet, Key: ref.GetKey(), Times: 1, Fault: tt.fault})
			got, err := reviewindex.RecordedCommits(t.Context(), s, tree(root, 1), manyCommits())
			if got != nil || !errors.Is(err, tt.want) {
				t.Errorf("%s: got %v, %v, want %v", name, got, err, tt.want)
			}
		}
	}

	// These objects match the digests in their references. The root says that the
	// child starts with a record of commit 2.
	s := fake.New(nil)
	first := introducer(t, 2, idA)
	over := func(child *margitv1.ReviewNode) *margitv1.ObjectRef {
		top := branch(1, first.GetKey())
		top.GetChildren()[0].Node = putNode(t, s, child)
		return putNode(t, s, top)
	}
	late := introducer(t, 3, idA)
	late.Seq = 2
	for name, root := range map[string]*margitv1.ObjectRef{
		"child without the record": over(leaf(introducer(t, 3, idA))),
		"empty child":              over(leaf()),
		"child of wrong level":     over(branch(1, first.GetKey())),
		"seq too high":             over(leaf(first, late)),
		"seq too high in root":     putNode(t, s, leaf(first, late)),
	} {
		got, err := reviewindex.RecordedCommits(t.Context(), s, tree(root, 1), []string{commit(2)})
		if got != nil || !errors.Is(err, reviewindex.ErrNode) {
			t.Errorf("%s: got %v, %v, want ErrNode", name, got, err)
		}
	}
}

// startRecorded looks up commits in more than 32 leaves behind a gate. The error
// arrives in the returned channel.
func startRecorded(ctx context.Context, t *testing.T) (*gate, <-chan error) {
	t.Helper()
	s := fake.New(nil)
	root, _, _ := putCommits(t, s)
	g := &gate{Getter: s}
	done := make(chan error, 1)
	go func() {
		got, err := reviewindex.RecordedCommits(ctx, g, tree(root, 1), manyCommits())
		if err != nil && got != nil {
			t.Errorf("got %v with error %v", got, err)
		}
		done <- err
	}()
	return g, done
}

// Each request is held until no goroutine can go on, so the peak is exact.
func TestRecordedCommitsConcurrency(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g, done := startRecorded(t.Context(), t)
		var peak int
		for {
			synctest.Wait()
			waiting, _ := g.held()
			if waiting == 0 {
				break
			}
			peak = max(peak, waiting)
			g.open()
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if peak != 32 {
			t.Errorf("peak of %d requests, want 32", peak)
		}
	})
}

// After a cancellation, the requests in progress end and no other starts.
func TestRecordedCommitsCanceled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		g, done := startRecorded(ctx, t)

		// The root, then the two branches.
		for range 2 {
			synctest.Wait()
			g.open()
		}
		synctest.Wait()
		waiting, before := g.held()
		cancel()
		g.open()
		synctest.Wait()
		left, total := g.held()
		if waiting != 32 || left != 0 || total != before {
			t.Errorf("%d requests at the cancellation, then %d more", waiting, total-before)
		}

		// Lets a lookup that did go on end.
		for left > 0 {
			g.open()
			synctest.Wait()
			left, _ = g.held()
		}
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("got %v, want context.Canceled", err)
		}
	})
}

// The manifest's version decides whether a commit can be looked up in nodes that
// also hold automatic versions.
func TestRecordedCommitsManifestVersion(t *testing.T) {
	s := fake.New(nil)
	ver, move := record(automaticVersionRecord(nil).Key, 7, "x"), record(sourceMoveRecord(nil).Key, 7, "x")
	above := func(leaves ...*margitv1.ReviewNode) *margitv1.ObjectRef {
		n := branch(1)
		for _, l := range leaves {
			n.Children = append(n.Children, &margitv1.ReviewChild{FirstKey: l.GetRecords()[0].GetKey(), Node: putNode(t, s, l)})
		}
		return putNode(t, s, n)
	}
	two, four := introducer(t, 2, idA), introducer(t, 4, idB)
	want := map[string]bool{commit(2): true, commit(4): true}

	for name, tt := range map[string]struct {
		root *margitv1.ObjectRef
		gets int

		// Whether versions 3 and 4 allow the tree.
		older bool
	}{
		"root leaf":      {putNode(t, s, leaf(two, four, ver, move)), 1, false},
		"first key":      {above(leaf(two, four), leaf(ver), leaf(move)), 2, false},
		"leaf below":     {above(leaf(two), leaf(four, ver, move)), 3, false},
		"no new records": {above(leaf(two), leaf(four, refRecord(refKey1))), 3, true},
	} {
		for _, version := range []uint32{0, 1, 2, 3, 4, 5, 6} {
			tr := tree(tt.root, 7)
			tr.ManifestVersion = version
			l := &keyLog{Getter: s}
			got, err := reviewindex.RecordedCommits(t.Context(), l, tr, []string{commit(4), commit(3), commit(2), commit(5)})
			if version != 5 && (!tt.older || version != 3 && version != 4) {
				if got != nil || !errors.Is(err, reviewindex.ErrNode) {
					t.Errorf("%s in version %d: got %v, %v, want ErrNode", name, version, got, err)
				}
				continue
			}
			if err != nil || !maps.Equal(got, want) {
				t.Errorf("%s in version %d: got %v, %v, want %v", name, version, got, err, want)
			}
			if n := checkReads(t, l); n != tt.gets {
				t.Errorf("%s in version %d: %d requests, want %d", name, version, n, tt.gets)
			}
		}
	}

	// The new records follow the sequence rule too.
	tr := tree(putNode(t, s, leaf(two, ver)), 6)
	tr.ManifestVersion = 5
	if got, err := reviewindex.RecordedCommits(t.Context(), s, tr, []string{commit(2)}); got != nil || !errors.Is(err, reviewindex.ErrNode) {
		t.Errorf("seq past the end: got %v, %v, want ErrNode", got, err)
	}
}
