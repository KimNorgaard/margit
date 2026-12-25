package reviewindex

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/KimNorgaard/margit/internal/objectstore"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// RecordedCommits returns those of the commits oids that have an introducer
// record in the index of repoID, for any account or Unattributed. The result
// holds only true values. The order of oids doesn't matter, and an OID can occur
// twice. Without oids, it reads nothing.
//
// A commit that isn't in the result has no record. That alone doesn't say
// whether the repository already had the commit.
//
// RecordedCommits reads one path for each commit, and a node on several paths
// once. It sends up to maxRequests at a time, so g must allow concurrent calls.
// The caller has authenticated root and throughSeq, and ctx bounds the requests.
//
// Any error means no result. ErrKey is for an invalid OID. A node that can't be
// read gives the same errors as in Lookup, and a canceled ctx can give its cause.
func RecordedCommits(ctx context.Context, g objectstore.Getter, repoID string, root *margitv1.ObjectRef, throughSeq uint64, oids []string) (map[string]bool, error) { //nolint:revive // argument-limit: the arguments of Lookup, with commits for the key
	if len(oids) == 0 {
		return nil, nil
	}
	prefixes, err := introducerPrefixes(oids)
	if err != nil {
		return nil, err
	}
	n, err := readRoot(ctx, g, repoID, root, throughSeq)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		recorded = make(map[string]bool)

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
			for _, p := range prefixes {
				i, _ := slices.BinarySearchFunc(n.Records, p, func(r Record, p []byte) int { return bytes.Compare(r.Key, p) })
				if i < len(n.Records) && bytes.HasPrefix(n.Records[i].Key, p) {
					recorded[string(p[1:])] = true
				}
			}
			return
		}

		// The prefixes are sorted, so those of one child are adjacent.
		for len(prefixes) > 0 && ctx.Err() == nil {
			i := n.childWithPrefix(prefixes[0])
			end := 1
			for end < len(prefixes) && n.childWithPrefix(prefixes[end]) == i {
				end++
			}
			own := prefixes[:end]
			prefixes = prefixes[end:]
			if i < 0 {
				// They sort before every key in the index.
				continue
			}
			visitChild := func() {
				c, err := n.readChild(ctx, g, i, throughSeq)
				if err != nil {
					cancel(err)
					return
				}
				visit(c, own)
			}
			if len(prefixes) == 0 {
				// This goroutine has nothing else to do.
				visitChild()
				continue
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
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	return recorded, nil
}

// introducerPrefixes returns what the introducer keys of each commit start with,
// in ascending order.
func introducerPrefixes(oids []string) ([][]byte, error) {
	prefixes := make([][]byte, len(oids))
	for i, oid := range oids {
		if !validOID(oid) {
			return nil, fmt.Errorf("%w: OID %d", ErrKey, i)
		}
		prefixes[i] = append([]byte{kindIntroducer}, oid...)
	}
	slices.SortFunc(prefixes, bytes.Compare)
	return prefixes, nil
}

// childWithPrefix returns the one child of n that has a key with prefix p if any
// child does, or -1 if p sorts before every key under n. p is shorter than any
// key with that prefix, so it never equals a first key.
//
// Keys with the prefix can start inside one child and go on in the next ones. The
// next one then starts with such a key, which its leaf must confirm. If no child
// starts with one, only the child whose range holds p can have any.
func (n *Node) childWithPrefix(p []byte) int {
	i, _ := slices.BinarySearchFunc(n.Children, p, func(c *margitv1.ReviewChild, p []byte) int {
		return bytes.Compare(c.GetFirstKey(), p)
	})
	if i < len(n.Children) && bytes.HasPrefix(n.Children[i].GetFirstKey(), p) {
		return i
	}
	return i - 1
}
