package reviewindex_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Every way to cut the records into leaves gives the same count, also when the
// records of one commit are in several leaves.
func TestCountIntroducersBoundaries(t *testing.T) {
	records := []*margitv1.ReviewRecord{
		introducer(t, 2, idA),
		introducer(t, 4, idA),
		introducer(t, 4, idB),
		introducer(t, 4, reviewindex.Unattributed),
		introducer(t, 6, reviewindex.Unattributed),
		introducer(t, 7, idA),
		refRecord(refKey1),
	}
	want := map[string]int{commit(2): 1, commit(4): 3, commit(6): 1, commit(7): 1}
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
		if n, err := reviewindex.CountIntroducers(t.Context(), l, tree(root, 1), input, 6); err != nil || n != 6 {
			t.Errorf("cuts %b: got %d, %v, want 6", cuts, n, err)
		}
		if !slices.Equal(input, all) {
			t.Errorf("cuts %b: the caller's OIDs changed", cuts)
		}
		checkReads(t, l)
		if n, err := reviewindex.CountIntroducers(t.Context(), s, tree(root, 1), all, 5); err != nil || n <= 5 {
			t.Errorf("cuts %b: got %d, %v, want more than the limit of 5", cuts, n, err)
		}
		for _, oid := range all {
			if n, err := reviewindex.CountIntroducers(t.Context(), s, tree(root, 1), []string{oid}, 6); err != nil || n != want[oid] {
				t.Errorf("cuts %b, commit %s: got %d, %v, want %d", cuts, oid, n, err, want[oid])
			}
		}
	}
}

// The records of one commit can be in leaves of two branches.
func TestCountIntroducersTree(t *testing.T) {
	s := fake.New(nil)
	root, _, _ := putCommits(t, s)
	l := &keyLog{Getter: s}
	if n, err := reviewindex.CountIntroducers(t.Context(), l, tree(root, 1), manyCommits(), 60); err != nil || n != 60 {
		t.Errorf("all commits: got %d, %v, want 60", n, err)
	}
	if n := checkReads(t, l); n != 63 {
		t.Errorf("all commits: %d requests, want the 63 nodes", n)
	}
	shared := []string{commit(leafCommit(sharedFirst))}
	if n, err := reviewindex.CountIntroducers(t.Context(), s, tree(root, 1), shared, 60); err != nil || n != sharedLast-sharedFirst+1 {
		t.Errorf("shared commit: got %d, %v, want %d", n, err, sharedLast-sharedFirst+1)
	}

	// Without commits, not even the root is read.
	if n, err := reviewindex.CountIntroducers(t.Context(), nil, tree(root, 1), nil, 0); err != nil || n != 0 {
		t.Errorf("no commits: got %d, %v", n, err)
	}
	if n, err := reviewindex.CountIntroducers(t.Context(), s, tree(root, 1), []string{"main"}, 60); n != 0 || !errors.Is(err, reviewindex.ErrKey) {
		t.Errorf("malformed OID: got %d, %v, want 0 and ErrKey", n, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if n, err := reviewindex.CountIntroducers(ctx, s, tree(root, 1), shared, 60); n != 0 || !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: got %d, %v, want 0 and context.Canceled", n, err)
	}
}

// The tree of a version 5 manifest can have automatic versions, which change no count.
func TestCountIntroducersManifestVersion(t *testing.T) {
	introducer := made(reviewindex.IntroducerKey(oid, idA)).key
	automatic := automaticVersionRecord(marshal(t, automaticVersion()))
	s := fake.New(nil)
	tr := tree(putNode(t, s, leaf(refRecord(introducer), record(automatic.Key, automatic.Seq, string(automatic.UncheckedValue)))), 7)
	for version, want := range map[uint32]error{3: reviewindex.ErrNode, 4: reviewindex.ErrNode, 5: nil, 6: reviewindex.ErrNode} {
		tr.ManifestVersion = version
		n, err := reviewindex.CountIntroducers(t.Context(), s, tr, []string{oid}, 60)
		if !errors.Is(err, want) || (n == 1) != (want == nil) {
			t.Errorf("version %d: got %d, %v, want %v", version, n, err, want)
		}
	}
}

// A leaf that can't be read leaves no partial count. The 33rd leaf is read only
// after one of the first 32, and the gate lets all of those be counted before it.
func TestCountIntroducersDamagedLeaf(t *testing.T) {
	errStore := errors.New("store is down")
	for name, tt := range map[string]struct {
		fault fake.Fault
		want  error
	}{
		"missing":     {fake.Fail(objectstore.ErrNotFound), objectstore.ErrNotFound},
		"unavailable": {fake.Fail(errStore), errStore},
		"flipped":     {fake.Corrupt(), reviewindex.ErrNode},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := fake.New(nil)
				top := &margitv1.ReviewNode{SchemaVersion: 1, RepoId: idA, Level: 1}
				for i := range 33 {
					r := introducer(t, i+1, idA)
					top.Children = append(top.Children, &margitv1.ReviewChild{FirstKey: r.GetKey(), Node: putNode(t, s, leaf(r))})
				}
				root := putNode(t, s, top)
				s.Add(fake.Rule{Op: fake.OpGet, Key: top.GetChildren()[32].GetNode().GetKey(), Fault: tt.fault})

				g := &gate{Getter: s}
				done := make(chan struct{})
				go func() {
					defer close(done)
					n, err := reviewindex.CountIntroducers(t.Context(), g, tree(root, 1), manyCommits(), 60)
					if n != 0 || !errors.Is(err, tt.want) {
						t.Errorf("got %d, %v, want 0 and %v", n, err, tt.want)
					}
				}()

				// The root, the first 32 leaves, then the damaged one.
				for _, want := range []int{1, 32, 1} {
					synctest.Wait()
					if waiting, _ := g.held(); waiting != want {
						t.Errorf("%d requests in progress, want %d", waiting, want)
					}
					g.open()
				}
				<-done
			})
		})
	}
}

// The 60 leaves need more requests than may run at a time. The caller hands both
// branches to workers and waits, so 31 of the 32 allowed requests run. A count over
// its limit starts no request after the ones in progress.
func TestCountIntroducersConcurrency(t *testing.T) {
	for limit, want := range map[int]int{
		60: 63,

		// The root, the two branches and the first 31 leaves.
		0: 34,
	} {
		synctest.Test(t, func(t *testing.T) {
			s := fake.New(nil)
			root, _, _ := putCommits(t, s)
			g := &gate{Getter: s}
			done := make(chan error, 1)
			go func() {
				n, err := reviewindex.CountIntroducers(t.Context(), g, tree(root, 1), manyCommits(), limit)
				if (n > limit) != (limit == 0) {
					t.Errorf("limit %d: got %d", limit, n)
				}
				done <- err
			}()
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
			if _, total := g.held(); total != want || peak != 31 {
				t.Errorf("limit %d: %d requests with a peak of %d, want %d with a peak of 31", limit, total, peak, want)
			}
		})
	}
}
