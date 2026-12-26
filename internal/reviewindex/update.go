package reviewindex

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// ErrRegistered means a record would replace the registration of a pull request
// or a version, which never changes.
var ErrRegistered = errors.New("reviewindex: already registered")

// maxRequests is how many nodes Update, RecordedCommits, CountIntroducers or
// WalkParallel reads at a time.
const maxRequests = 32

// NewNode is a node that isn't in the store yet. The caller uploads Bytes to the
// key in Ref before it commits a root above the node.
type NewNode struct {
	Ref   *margitv1.ObjectRef
	Bytes []byte
}

// Update prepares the commit after throughSeq, which adds records to the index
// of repoID or replaces those with the same keys. An introducer that the index
// already holds keeps its sequence, which is that of the first push, and a pull
// request or version that it already holds is refused. Update returns the new root
// and every new node, children before their parents. It uploads nothing, and the
// nodes under root stay as they are. Without records, it returns root itself and
// reads nothing.
//
// Update reads each node on the paths to the records once, up to maxRequests at
// a time, so g must allow concurrent calls. The caller has authenticated root
// and throughSeq, and ctx bounds the requests.
//
// Any error means no nodes. ErrKey is for an invalid key or one given twice, and
// ErrNode for an invalid record, a sequence other than throughSeq+1, a throughSeq
// that no sequence can follow, or an index that would need a level over maxLevel.
// ErrRegistered is for a pull request or a version that the index already holds.
// A node that can't be read gives the same errors as in Lookup, and a canceled
// ctx can give its cause.
func Update(ctx context.Context, g objectstore.Getter, repoID string, root *margitv1.ObjectRef, throughSeq uint64, records []Record) (*margitv1.ObjectRef, []NewNode, error) { //nolint:revive // argument-limit: the arguments of Lookup, with records for the key
	if len(records) == 0 {
		return root, nil, nil
	}
	if throughSeq == math.MaxUint64 {
		return nil, nil, fmt.Errorf("%w: no sequence left for another commit", ErrNode)
	}
	records = slices.Clone(records)
	slices.SortFunc(records, compareRecords)
	for i, r := range records {
		if err := CheckKey(r.Key); err != nil {
			return nil, nil, err
		}
		if i > 0 && bytes.Equal(r.Key, records[i-1].Key) {
			return nil, nil, fmt.Errorf("%w: given twice", ErrKey)
		}
		// Pack refuses a missing sequence, except in a pull request.
		if r.Seq != 0 && r.Seq != throughSeq+1 {
			return nil, nil, fmt.Errorf("%w: new record with the sequence of another commit", ErrNode)
		}
	}

	n, err := readRoot(ctx, g, repoID, root, throughSeq)
	if err != nil {
		return nil, nil, err
	}
	u := &updater{g: g, throughSeq: throughSeq, workers: make(chan struct{}, maxRequests-1)}
	parts, nodes, err := u.apply(ctx, n, records)
	if err != nil {
		return nil, nil, err
	}

	// A split root needs a new one above it, which can be too large itself.
	for level := n.Level + 1; len(parts) > 1; level++ {
		top := NewRoot(repoID)
		top.Level, top.Children = level, parts
		var added []NewNode
		if parts, added, err = top.packNew(); err != nil {
			return nil, nil, err
		}
		nodes = append(nodes, added...)
	}
	return parts[0].GetNode(), nodes, nil
}

type updater struct {
	g          objectstore.Getter
	throughSeq uint64

	// Holds one value for each running worker. Each worker and the caller of
	// Update sends one request at a time, so there is room for maxRequests-1.
	workers chan struct{}
}

// apply puts records, which are sorted and in the range of n, in the leaves
// under n. It returns the children that replace n in its parent, and the new
// nodes from the leaves up to these children.
//
// It hands children to workers while there is room for one, and does the others
// itself. Nothing waits for room, so workers that wait for their own workers
// can't deadlock.
func (u *updater) apply(ctx context.Context, n *Node, records []Record) ([]*margitv1.ReviewChild, []NewNode, error) {
	if n.Level == 0 {
		// Only the sequence comes from the old record, so that Pack still checks
		// the new one. records belongs to Update, not to its caller.
		for i, r := range records {
			j, found := slices.BinarySearchFunc(n.Records, r, compareRecords)
			if !found {
				continue
			}
			switch r.Key[0] {
			case kindPullRequest, kindVersion:
				return nil, nil, ErrRegistered
			case kindIntroducer:
				if r.Seq != 0 {
					records[i].Seq = n.Records[j].Seq
				}
			}
		}

		// CompactFunc keeps the first of two equal keys, which is the new record.
		n.Records = slices.Concat(records, n.Records)
		slices.SortStableFunc(n.Records, compareRecords)
		n.Records = slices.CompactFunc(n.Records, func(a, b Record) bool { return bytes.Equal(a.Key, b.Key) })
		return n.packNew()
	}

	children := make([][]*margitv1.ReviewChild, len(n.Children))
	nodes := make([][]NewNode, len(n.Children))
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	for i, c := range n.Children {
		if ctx.Err() != nil {
			break
		}
		// The first child also takes the records before its first key.
		end := len(records)
		if i+1 < len(n.Children) {
			end, _ = slices.BinarySearchFunc(records, Record{Key: n.Children[i+1].GetFirstKey()}, compareRecords)
		}
		var own []Record
		own, records = records[:end], records[end:]
		if len(own) == 0 {
			children[i] = []*margitv1.ReviewChild{c}
			continue
		}
		visit := func() {
			child, err := n.readChild(ctx, u.g, i, u.throughSeq)
			if err == nil {
				children[i], nodes[i], err = u.apply(ctx, child, own)
			}
			if err != nil {
				cancel(err)
			}
		}
		if len(records) == 0 {
			// This goroutine would only wait for the last child.
			visit()
			continue
		}
		select {
		case u.workers <- struct{}{}:
			wg.Go(func() {
				defer func() { <-u.workers }()
				visit()
			})
		default:
			visit()
		}
	}
	wg.Wait()

	// The first error, because later calls of cancel change nothing.
	if err := context.Cause(ctx); err != nil {
		return nil, nil, err
	}

	n.Children = slices.Concat(children...)
	parts, added, err := n.packNew()
	if err != nil {
		return nil, nil, err
	}
	return parts, append(slices.Concat(nodes...), added...), nil
}

// packNew packs n and gives each part a fresh object key. The children name the
// parts in the same order.
func (n *Node) packNew() ([]*margitv1.ReviewChild, []NewNode, error) {
	parts, err := n.Pack()
	if err != nil {
		return nil, nil, err
	}
	children := make([]*margitv1.ReviewChild, len(parts))
	nodes := make([]NewNode, len(parts))
	for i, p := range parts {
		sum := sha512.Sum384(p.Bytes)
		ref := &margitv1.ObjectRef{
			Key:    "repos/" + n.repoID + "/review/" + ulid.New(time.Now()),
			Size:   uint64(len(p.Bytes)),
			Sha384: sum[:],
		}
		children[i] = &margitv1.ReviewChild{FirstKey: p.FirstKey, Node: ref}
		nodes[i] = NewNode{Ref: ref, Bytes: p.Bytes}
	}
	return children, nodes, nil
}

func compareRecords(a, b Record) int { return bytes.Compare(a.Key, b.Key) }
