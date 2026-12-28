package reviewindex

import (
	"bytes"
	"context"
	"fmt"
	"slices"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// ForgeOperations returns the first operation records of the forge client clientID in
// t, in the byte order of their operation IDs, and whether more follow. There are at most limit, which must be at least 1. after is the operation ID
// to continue behind, which needs no record, or empty to start at the first.
//
// It reads nodes as readPage does. ctx bounds the requests.
//
// Any error means no result. ErrKey is for an invalid clientID or after, and a node that
// can't be read gives the same errors as in Lookup. The values of the records are
// unchecked, as in Lookup.
func ForgeOperations(ctx context.Context, g objectstore.Getter, t Tree, clientID, after string, limit int) (records []Record, more bool, err error) { //nolint:revive // argument-limit: the arguments of Lookup with a page for the key
	if !ValidClientID(clientID) {
		return nil, false, fmt.Errorf("%w: forge client ID", ErrKey)
	}
	if after != "" && !ulid.Valid(after) {
		return nil, false, fmt.Errorf("%w: operation ID", ErrKey)
	}
	// The zero byte keeps out the clients whose ID starts with clientID. No key equals
	// prefix, so the page starts behind start in both cases.
	prefix := append([]byte{kindForgeOperation}, clientID+"\x00"...)
	return readPage(ctx, g, t, prefix, append(bytes.Clone(prefix), after...), limit)
}

// readPage returns the first records in t whose key starts with prefix and sorts behind
// start, in key order, and whether more follow. There are at most limit, which must be at
// least 1. start is prefix, or a key with that prefix.
//
// It reads one node at a time, and only the path to the first record and the nodes up
// to the one that holds the record after the last. The number of nodes therefore depends
// on limit and not on how many records the index has. Any error means no result.
func readPage(ctx context.Context, g objectstore.Getter, t Tree, prefix, start []byte, limit int) (records []Record, more bool, err error) { //nolint:revive // argument-limit: as ForgeOperations.
	if limit < 1 {
		return nil, false, fmt.Errorf("reviewindex: limit of %d records", limit)
	}
	n, err := readTree(ctx, g, t)
	if err != nil {
		return nil, false, err
	}

	// visit reports whether the page has ended.
	var visit func(n *Node) (bool, error)
	visit = func(n *Node) (bool, error) {
		if n.Level == 0 {
			for _, r := range n.Records {
				switch {
				case bytes.Compare(r.Key, start) <= 0:
				case !bytes.HasPrefix(r.Key, prefix):
					return true, nil
				case len(records) == limit:
					more = true
					return true, nil
				default:
					records = append(records, r)
				}
			}
			return false, nil
		}

		first, found := slices.BinarySearchFunc(n.Children, start, func(c *margitv1.ReviewChild, start []byte) int {
			return bytes.Compare(c.GetFirstKey(), start)
		})
		if !found && first > 0 {
			// The child before can hold keys behind start too.
			first--
		}
		for i := first; i < len(n.Children); i++ {
			if key := n.Children[i].GetFirstKey(); bytes.Compare(key, start) > 0 && !bytes.HasPrefix(key, prefix) {
				return true, nil
			}
			c, err := n.readChild(ctx, g, i, t.Review.GetThroughSeq())
			if err != nil {
				return false, err
			}
			if ended, err := visit(c); ended || err != nil {
				return ended, err
			}
		}
		return false, nil
	}
	if _, err := visit(n); err != nil {
		return nil, false, err
	}
	return records, more, nil
}
