package reviewindex

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/KimNorgaard/margit/internal/objectstore"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// errCounted ends a count that has passed its limit.
var errCounted = errors.New("reviewindex: over the limit")

// CountIntroducers returns how many introducer records the commits oids have
// together in the index of repoID, for any account or Unattributed. It stops soon
// after it has counted more than limit, and then returns some number over limit.
// An OID can occur twice and counts once. Without oids, it reads nothing.
//
// It reads each node that can hold one of the records once, up to maxRequests at a
// time, so g must allow concurrent calls. The caller has authenticated root and
// throughSeq, and ctx bounds the requests. The errors are those of
// RecordedCommits.
func CountIntroducers(ctx context.Context, g objectstore.Getter, repoID string, root *margitv1.ObjectRef, throughSeq uint64, oids []string, limit int) (int, error) { //nolint:revive // argument-limit: the arguments of RecordedCommits with a limit
	if len(oids) == 0 {
		return 0, nil
	}
	prefixes, err := introducerPrefixes(oids)
	if err != nil {
		return 0, err
	}
	total := 0
	err = visitPrefixes(ctx, g, repoID, root, throughSeq, prefixes, func(n *Node, prefixes [][]byte) error {
		if total += n.countPrefixes(prefixes); total > limit {
			return errCounted
		}
		return nil
	})
	if err != nil && !errors.Is(err, errCounted) {
		return 0, err
	}
	return total, nil
}

// visitPrefixes calls visitLeaf with each leaf that can hold a key with one of
// prefixes, which are sorted, and with those of prefixes that apply to it. It calls
// it for one leaf at a time, in any order, and starts no request after an error. It
// returns the first error, of visitLeaf or of a read as in RecordedCommits.
func visitPrefixes(ctx context.Context, g objectstore.Getter, repoID string, root *margitv1.ObjectRef, throughSeq uint64, prefixes [][]byte, visitLeaf func(n *Node, prefixes [][]byte) error) error { //nolint:revive // argument-limit: the arguments of Lookup with prefixes and what to do with them
	prefixes = slices.CompactFunc(prefixes, bytes.Equal)
	n, err := readRoot(ctx, g, repoID, root, throughSeq)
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

	// visit hands children to workers while there is room for one, and does the
	// others itself. Nothing waits for room, and only the caller waits for
	// workers, so they can't deadlock.
	var visit func(n *Node, prefixes [][]byte)
	visit = func(n *Node, prefixes [][]byte) {
		if n.Level == 0 {
			mu.Lock()
			defer mu.Unlock()
			if err := visitLeaf(n, prefixes); err != nil {
				cancel(err)
			}
			return
		}
		for i := range n.Children {
			own := n.prefixesInChild(i, prefixes)
			if len(own) == 0 {
				continue
			}
			if ctx.Err() != nil {
				return
			}
			visitChild := func() {
				c, err := n.readChild(ctx, g, i, throughSeq)
				if err != nil {
					cancel(err)
					return
				}
				visit(c, own)
			}
			select {
			case workers <- struct{}{}:
				wg.Go(func() {
					defer func() { <-workers }()
					visitChild()
				})
			default:
				visitChild()
			}
		}
	}
	visit(n, prefixes)
	wg.Wait()

	// The first error, because later calls of cancel change nothing.
	return context.Cause(ctx)
}

// countPrefixes returns how many keys in the leaf n start with one of prefixes,
// which are sorted and distinct.
func (n *Node) countPrefixes(prefixes [][]byte) int {
	count := 0
	for _, p := range prefixes {
		count += len(n.withPrefix(p))
	}
	return count
}

// withPrefix returns the records in the leaf n whose key starts with p.
func (n *Node) withPrefix(p []byte) []Record {
	from, _ := slices.BinarySearchFunc(n.Records, p, func(r Record, p []byte) int { return bytes.Compare(r.Key, p) })
	to := from
	for to < len(n.Records) && bytes.HasPrefix(n.Records[to].Key, p) {
		to++
	}
	return n.Records[from:to]
}

// prefixesInChild returns those of prefixes, which are sorted, that a key in child
// i of n can start with. Keys with one prefix can be in several children.
func (n *Node) prefixesInChild(i int, prefixes [][]byte) [][]byte {
	first := n.Children[i].GetFirstKey()
	from, _ := slices.BinarySearchFunc(prefixes, first, func(p, first []byte) int {
		return bytes.Compare(p, first[:min(len(p), len(first))])
	})
	to := len(prefixes)
	if i+1 < len(n.Children) {
		to, _ = slices.BinarySearchFunc(prefixes, n.Children[i+1].GetFirstKey(), bytes.Compare)
	}
	return prefixes[from:max(from, to)]
}
