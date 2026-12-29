package reviewindex

import (
	"context"
	"fmt"
	"sync"

	"github.com/KimNorgaard/margit/internal/objectstore"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Tree is the index of one repository. The caller has authenticated Review.
type Tree struct {
	RepoID string

	// ManifestVersion is the schema version of the manifest that Review comes
	// from. It decides which kinds of records the nodes can have, as in
	// DecodeRootFor.
	ManifestVersion uint32

	Review *margitv1.ReviewState

	// rootErr is why CheckRoot failed, or nil.
	rootErr error
}

// Walk reads and checks every node in t, one at a time, and calls visit with the
// object key of each. A node comes before its children, and no key comes twice.
// ctx bounds the requests.
//
// Walk stops at the first node it can't read or that is invalid, and at the first
// error of visit, which it returns as is. The other errors are those of Lookup,
// and one about a node below the root names its object.
//
// After an error, the keys passed to visit are only part of the tree. A caller
// that looks for unreferenced nodes must then discard them and delete nothing.
//
// A nil error means that the tree is whole. It doesn't mean that its root is
// still the current one, or that the values of the records are valid.
func Walk(ctx context.Context, g objectstore.Getter, t Tree, visit func(key string) error) error {
	n, err := readTree(ctx, g, t)
	if err != nil {
		return err
	}

	// DecodeChild refuses a level that isn't one lower, so at most maxLevel+1
	// nodes are in memory. Siblings have different first keys, so no two
	// references can lead to the same object.
	var walk func(key string, n *Node) error
	walk = func(key string, n *Node) error {
		if err := visit(key); err != nil {
			return err
		}
		for i, child := range n.Children {
			key := child.GetNode().GetKey()
			c, err := n.readChild(ctx, g, i, t.Review.GetThroughSeq())
			if err != nil {
				return fmt.Errorf("node %s: %w", key, err)
			}
			if err := walk(key, c); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(t.Review.GetRoot().GetKey(), n)
}

// WalkParallel is Walk with up to maxRequests reads at a time, so g must allow
// concurrent calls. It makes the same checks, and the warning in Walk about the
// keys passed to visit before an error applies here too.
//
// Calls of visit never overlap, but they come from several goroutines and in any
// order that puts a node before its children. No call starts after one has
// failed. A slow visit holds up the reads.
//
// WalkParallel returns the first error, after every read it started has ended. A
// ctx that is canceled before then always gives an error, which can be its cause.
//
// At most maxRequests*(maxLevel+1) nodes are in memory, however large the tree is.
func WalkParallel(ctx context.Context, g objectstore.Getter, t Tree, visit func(key string) error) error {
	n, err := readTree(ctx, g, t)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var (
		wg sync.WaitGroup
		mu sync.Mutex

		// Holds one value for each running worker. Each worker and the caller
		// send one request at a time, so there is room for maxRequests-1.
		workers = make(chan struct{}, maxRequests-1)
	)
	visitOne := func(key string) {
		mu.Lock()
		defer mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		if err := visit(key); err != nil {
			cancel(err)
		}
	}

	// walk hands children to workers while there is room for one, and does the
	// others itself. Going down before it reads the next sibling is what bounds
	// the memory. Nothing waits for room, and only the caller waits for workers,
	// so they can't deadlock.
	var walk func(key string, n *Node)
	walk = func(key string, n *Node) {
		visitOne(key)
		for i, child := range n.Children {
			if ctx.Err() != nil {
				return
			}
			walkChild := func() {
				// The walk can fail before a new worker runs.
				if ctx.Err() != nil {
					return
				}
				key := child.GetNode().GetKey()
				c, err := n.readChild(ctx, g, i, t.Review.GetThroughSeq())
				if err != nil {
					cancel(fmt.Errorf("node %s: %w", key, err))
					return
				}
				walk(key, c)
			}
			if i == len(n.Children)-1 {
				// This goroutine has nothing else to do.
				walkChild()
				return
			}
			select {
			case workers <- struct{}{}:
				wg.Go(func() {
					defer func() { <-workers }()
					walkChild()
				})
			default:
				walkChild()
			}
		}
	}
	walk(t.Review.GetRoot().GetKey(), n)
	wg.Wait()

	// The first error, because later calls of cancel change nothing.
	return context.Cause(ctx)
}
