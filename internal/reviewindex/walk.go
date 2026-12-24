package reviewindex

import (
	"context"
	"fmt"

	"github.com/KimNorgaard/margit/internal/objectstore"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Walk reads and checks every node in the index of repoID, one at a time, and
// calls visit with the object key of each. A node comes before its children, and
// no key comes twice. The caller has authenticated root and throughSeq, and ctx
// bounds the requests.
//
// Walk stops at the first node it can't read or that is invalid, and at the first
// error of visit, which it returns as is. The other errors are those of Lookup,
// and one about a node below the root names its object.
//
// After an error, the keys passed to visit are only part of the tree. A caller
// that looks for unreferenced nodes must then discard them and delete nothing.
//
// A nil error means that the tree under root is whole. It doesn't mean that root
// is still the current one, or that the values of the records are valid.
func Walk(ctx context.Context, g objectstore.Getter, repoID string, root *margitv1.ObjectRef, throughSeq uint64, visit func(key string) error) error { //nolint:revive // argument-limit: the arguments of Lookup with a callback in place of the key
	n, err := readRoot(ctx, g, repoID, root, throughSeq)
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
			c, err := n.readChild(ctx, g, i, throughSeq)
			if err != nil {
				return fmt.Errorf("node %s: %w", key, err)
			}
			if err := walk(key, c); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(root.GetKey(), n)
}
