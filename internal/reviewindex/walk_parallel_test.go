package reviewindex_test

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// The root of putWideTree, its branches and the leaves of each branch. There are
// more branches than requests that may run at a time.
const (
	wideBranches = 40
	wideLeaves   = 30
	wideNodes    = 1 + wideBranches + wideBranches*wideLeaves
)

// walkParallel returns the keys that WalkParallel passes on, and fails the test
// if two calls of visit overlap. visit has no lock, so that the race detector
// also finds calls that aren't ordered.
func walkParallel(tb testing.TB, g objectstore.Getter, repoID string, root *margitv1.ObjectRef, through uint64) ([]string, error) {
	tb.Helper()
	var keys []string
	var busy atomic.Bool
	err := reviewindex.WalkParallel(tb.Context(), g, repoID, root, through, func(key string) error {
		if !busy.CompareAndSwap(false, true) {
			tb.Error("two calls of visit at a time")
		}
		runtime.Gosched()
		keys = append(keys, key)
		busy.Store(false)
		return nil
	})
	return keys, err
}

// putWideTree stores a root of level 2 over wideBranches branches of wideLeaves
// leaves with one record each. parents maps the key of each node below the root
// to that of its parent.
func putWideTree(tb testing.TB, s *fake.Store) (root *margitv1.ObjectRef, parents map[string]string) {
	tb.Helper()
	parents = make(map[string]string)
	top := &margitv1.ReviewNode{SchemaVersion: 1, RepoId: idA, Level: 2}
	for i := range wideBranches {
		b := &margitv1.ReviewNode{SchemaVersion: 1, RepoId: idA, Level: 1}
		for j := range wideLeaves {
			key := numberedKey(i*wideLeaves + j)
			b.Children = append(b.Children, &margitv1.ReviewChild{FirstKey: key, Node: putNode(tb, s, leaf(refRecord(key)))})
		}
		ref := putNode(tb, s, b)
		for _, c := range b.GetChildren() {
			parents[c.GetNode().GetKey()] = ref.GetKey()
		}
		top.Children = append(top.Children, &margitv1.ReviewChild{FirstKey: b.GetChildren()[0].GetFirstKey(), Node: ref})
	}
	root = putNode(tb, s, top)
	for _, c := range top.GetChildren() {
		parents[c.GetNode().GetKey()] = root.GetKey()
	}
	return root, parents
}

func TestWalkParallel(t *testing.T) {
	s := fake.New(nil)
	root, parents := putWideTree(t, s)
	// Nothing names this node.
	putNode(t, s, leaf(refRecord(refKey1)))

	l := &keyLog{Getter: s}
	keys, err := walkParallel(t, l, idA, root, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != wideNodes || len(l.keys) != wideNodes {
		t.Errorf("%d nodes and %d requests, want %d of each", len(keys), len(l.keys), wideNodes)
	}
	seen := make(map[string]bool)
	for i, key := range keys {
		parent, ok := parents[key]
		if i == 0 && key != root.GetKey() || i > 0 && (!ok || !seen[parent]) {
			t.Errorf("node %d is outside the tree or comes before its parent", i)
		}
		if seen[key] {
			t.Errorf("node %d comes twice", i)
		}
		seen[key] = true
	}

	empty := putNode(t, s, leaf())
	if keys, err := walkParallel(t, s, idA, empty, 1); err != nil || !slices.Equal(keys, []string{empty.GetKey()}) {
		t.Errorf("root leaf: got %v, %v", keys, err)
	}
}

// Each request is held until no goroutine can go on, so the peak is exact. A walk
// that reads siblings before it goes down holds all the branches at once.
func TestWalkParallelBounds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := fake.New(nil)
		root, parents := putWideTree(t, s)
		g := &gate{Getter: s}

		// How many leaves of each visited branch are left. No branch is empty.
		left := make(map[string]int)
		openBranches := 0
		done := make(chan error, 1)
		go func() {
			done <- reviewindex.WalkParallel(t.Context(), g, idA, root, 1, func(key string) error {
				switch parent := parents[key]; parent {
				case "":
				case root.GetKey():
					left[key] = wideLeaves
				default:
					if left[parent]--; left[parent] == 0 {
						delete(left, parent)
					}
				}
				openBranches = max(openBranches, len(left))
				return nil
			})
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
		if _, total := g.held(); total != wideNodes || peak != 32 {
			t.Errorf("%d requests with a peak of %d, want %d with a peak of 32", total, peak, wideNodes)
		}
		if openBranches > 32 {
			t.Errorf("%d branches in progress at a time, want at most 32", openBranches)
		}
	})
}

// failKey fails the request for one key once fail is closed.
type failKey struct {
	objectstore.Getter
	key  string
	fail chan struct{}
	err  error
}

func (f *failKey) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	if key == f.key {
		<-f.fail
		return nil, f.err
	}
	return f.Getter.Get(ctx, key, v)
}

// After a cancellation or a failed read, no request or visit starts, and the walk
// returns only when the requests in progress have ended.
func TestWalkParallelEndsReads(t *testing.T) {
	errStore, errCause := errors.New("store is down"), errors.New("run is over")
	for name, want := range map[string]error{"canceled": errCause, "failed read": errStore} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := fake.New(nil)
				path := putTree(t, s)
				held := &gate{Getter: s}
				g := &failKey{Getter: held, fail: make(chan struct{}), err: errStore}
				if want == errStore { //nolint:errorlint // It selects the case.
					g.key = path[2].GetKey()
				}
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)

				visits := 0
				done := make(chan error, 1)
				go func() {
					done <- reviewindex.WalkParallel(ctx, g, idA, path[0], treeThrough, func(string) error {
						visits++
						return nil
					})
				}()

				// The root, then the two branches.
				for range 2 {
					synctest.Wait()
					held.open()
				}
				synctest.Wait()
				if g.key == "" {
					cancel(errCause)
				} else {
					close(g.fail)
				}
				synctest.Wait()
				waiting, before := held.held()
				if waiting == 0 {
					t.Error("no requests in progress")
				}
				select {
				case err := <-done:
					t.Fatalf("returned %v with %d requests in progress", err, waiting)
				default:
				}

				for left := waiting; left > 0; left, _ = held.held() {
					held.open()
					synctest.Wait()
				}
				if err := <-done; !errors.Is(err, want) {
					t.Errorf("got %v, want %v", err, want)
				}
				if _, total := held.held(); total != before || visits != 3 {
					t.Errorf("%d more requests and %d nodes, want none and 3", total-before, visits)
				}
			})
		})
	}
}

// lateReads counts the requests that start after their context is canceled.
type lateReads struct {
	objectstore.Getter
	n atomic.Int64
}

func (l *lateReads) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	if ctx.Err() != nil {
		l.n.Add(1)
	}
	return l.Getter.Get(ctx, key, v)
}

// A worker that first runs after the walk has failed starts no request. With one
// P, the caller reads the last leaf before the worker for the first one runs.
func TestWalkParallelLateWorker(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))

	s := fake.New(nil)
	top := branch(1, refKey1, refKey2)
	for i, key := range [][]byte{refKey1, refKey2} {
		top.GetChildren()[i].Node = putNode(t, s, leaf(refRecord(key)))
	}
	root, last := putNode(t, s, top), top.GetChildren()[1].GetNode().GetKey()

	errStore, errVisit := errors.New("store is down"), errors.New("visit failed")
	for name, want := range map[string]error{"failed read": errStore, "failed visit": errVisit} {
		t.Run(name, func(t *testing.T) {
			f := &failKey{Getter: s, fail: make(chan struct{}), err: errStore}
			close(f.fail)
			if want == errStore { //nolint:errorlint // It selects the case.
				f.key = last
			}
			g := &lateReads{Getter: f}
			err := reviewindex.WalkParallel(t.Context(), g, idA, root, 1, func(key string) error {
				if key == last {
					return errVisit
				}
				return nil
			})
			if n := g.n.Load(); !errors.Is(err, want) || n != 0 {
				t.Errorf("got %v and %d requests after the failure, want %v and none", err, n, want)
			}
		})
	}
}

func TestWalkParallelStops(t *testing.T) {
	s := fake.New(nil)
	root := putTree(t, s)[0]
	errVisit := errors.New("visit failed")
	for _, stop := range []int{1, 2, 3, 40, treeNodes} {
		visits := 0
		err := reviewindex.WalkParallel(t.Context(), s, idA, root, treeThrough, func(string) error {
			if visits++; visits >= stop {
				return errVisit
			}
			return nil
		})
		if err != errVisit || visits != stop { //nolint:errorlint // WalkParallel returns the error as is.
			t.Errorf("stop at %d: got %v after %d nodes", stop, err, visits)
		}
	}
}

// slow delays each request.
type slow struct{ objectstore.Getter }

func (s slow) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	time.Sleep(time.Millisecond)
	return s.Getter.Get(ctx, key, v)
}

func BenchmarkWalk(b *testing.B) {
	s := fake.New(nil)
	root, _ := putWideTree(b, s)
	visit := func(string) error { return nil }
	for name, walk := range map[string]func() error{
		"serial":   func() error { return reviewindex.Walk(b.Context(), slow{s}, idA, root, 1, visit) },
		"parallel": func() error { return reviewindex.WalkParallel(b.Context(), slow{s}, idA, root, 1, visit) },
	} {
		b.Run(fmt.Sprintf("%s/nodes=%d", name, wideNodes), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if err := walk(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
