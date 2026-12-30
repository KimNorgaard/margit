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
// or a version, which never changes, or that a source move would not advance.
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

// Update prepares the commit after t's through_seq, which adds records to t or
// replaces those with the same keys. An introducer that t already holds keeps its
// sequence, which is that of the first push, and a pull request or version that it
// already holds is refused. Update returns the new root and every new node,
// children before their parents. It uploads nothing, and the nodes of t stay as
// they are. Without records, it returns t's root itself and reads nothing.
//
// The new nodes belong in a manifest of t's version. In version 5, they keep the
// automatic versions and source moves of the nodes they replace. Update refuses
// such a record in records in every version. Only AddAutomaticVersion adds them.
//
// Update reads each node on the paths to the records once, up to maxRequests at
// a time, so g must allow concurrent calls. ctx bounds the requests.
//
// Any error means no nodes. ErrKey is for an invalid key or one given twice, and
// ErrNode for an invalid record, a sequence other than through_seq+1, a through_seq
// that no sequence can follow, or an index that would need a level over maxLevel.
// ErrRegistered is for a pull request or a version that t already holds.
// A node that can't be read gives the same errors as in Lookup, and a canceled
// ctx can give its cause.
func Update(ctx context.Context, g objectstore.Getter, t Tree, records []Record) (*margitv1.ObjectRef, []NewNode, error) {
	if len(records) == 0 {
		return t.Review.GetRoot(), nil, nil
	}
	throughSeq := t.Review.GetThroughSeq()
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

	n, err := readTree(ctx, g, t)
	if err != nil {
		return nil, nil, err
	}
	return n.update(ctx, g, throughSeq, n.lastKind, records)
}

// Create prepares the first index of repoID, which holds records. It returns what
// Update returns, and uploads nothing. Without records, the root is an empty leaf.
//
// Any error means no nodes. ErrNode is for an invalid record, one without a
// sequence, two with the same key, or an index that would need a level over
// maxLevel.
func Create(repoID string, records []Record) (*margitv1.ObjectRef, []NewNode, error) {
	n := NewRoot(repoID)
	n.Records = slices.SortedFunc(slices.Values(records), compareRecords)
	parts, nodes, err := n.packNew()
	if err != nil {
		return nil, nil, err
	}
	return n.addRoot(parts, nodes)
}

// addRoot returns the root above parts, which n, the old root, was split into, and
// nodes with the new nodes for it at the end. A single part is the root itself.
func (n *Node) addRoot(parts []*margitv1.ReviewChild, nodes []NewNode) (*margitv1.ObjectRef, []NewNode, error) {
	// A new root can be too large itself.
	for level := n.Level + 1; len(parts) > 1; level++ {
		top := &Node{Level: level, Children: parts, repoID: n.repoID, lastKind: n.lastKind}
		var added []NewNode
		var err error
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

	// The highest record kind that the new nodes can have. apply sets it in a node
	// only after reading the children, which it checks against the old one.
	lastKind byte

	// Holds one value for each running worker. Each worker and the caller of
	// update sends one request at a time, so there is room for maxRequests-1.
	workers chan struct{}
}

// update puts records, which are sorted, in the tree under n, its root. New nodes can
// have kinds up to lastKind. It returns what Update returns.
func (n *Node) update(ctx context.Context, g objectstore.Getter, throughSeq uint64, lastKind byte, records []Record) (*margitv1.ObjectRef, []NewNode, error) {
	u := &updater{g: g, throughSeq: throughSeq, lastKind: lastKind, workers: make(chan struct{}, maxRequests-1)}
	parts, nodes, err := u.apply(ctx, n, records)
	if err != nil {
		return nil, nil, err
	}
	return n.addRoot(parts, nodes)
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
		return u.applyLeaf(n, records)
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
	n.lastKind = u.lastKind
	parts, added, err := n.packNew()
	if err != nil {
		return nil, nil, err
	}
	return parts, append(slices.Concat(nodes...), added...), nil
}

// applyLeaf is apply for n, a leaf.
func (u *updater) applyLeaf(n *Node, records []Record) ([]*margitv1.ReviewChild, []NewNode, error) {
	// Only the sequence comes from the old record, so that Pack still checks
	// the new one. records belongs to this package, not to a caller of it.
	for i, r := range records {
		j, found := slices.BinarySearchFunc(n.Records, r, compareRecords)
		if !found {
			continue
		}
		switch r.Key[0] {
		case kindPullRequest, kindVersion, kindAutomaticVersion:
			return nil, nil, ErrRegistered
		case kindSourceMove:
			if err := checkAdvance(n.Records[j], r); err != nil {
				return nil, nil, err
			}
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
	n.lastKind = u.lastKind
	return n.packNew()
}

// packNew packs n and gives each part a fresh object key. The children name the
// parts in the same order. It allows every kind up to n.lastKind, because its
// callers have already refused the new records that Pack would.
func (n *Node) packNew() ([]*margitv1.ReviewChild, []NewNode, error) {
	parts, err := n.packKinds(n.lastKind)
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
