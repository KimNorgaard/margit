package wal

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// reviewPrefix separates review hashes from other SHA-384 digests.
const reviewPrefix = "margit.v1.Review\x00"

// maxReviewUploads is how many review nodes one commit attempt uploads at a
// time. See docs/adr/0089-review-index.md.
const maxReviewUploads = 32

const (
	// maxReviewReads bounds the node bytes that one push keeps for its retries.
	// A large push can read more than this. Each attempt then reads the nodes
	// that weren't kept from the store again.
	maxReviewReads = 16 << 20

	// maxReviewNode is the largest object worth keeping, the size limit of a node.
	maxReviewNode = 16 << 10
)

// ErrReviewState means a manifest's review state is missing or invalid, so it
// has no hash.
var ErrReviewState = errors.New("wal: invalid review state")

// errReviewBatch means a commit attempt may not advance the review index with
// the entry and the batch it got.
var errReviewBatch = errors.New("wal: review index can't advance")

// reviewBatch is what the caller of one commit attempt knows about its review
// records. Each attempt needs its own, because introducers depend on the
// manifest it replaces. Only reads is the same for all attempts of a push.
type reviewBatch struct {
	// marker is the pod's marker for the repository. It must equal the one in
	// the manifest.
	marker string

	// introducers are the introducer records of a push, with its seq. The index
	// keeps the earlier seq of one that it already holds. Nothing here can tell whether one is missing, so the caller answers for that. Ref
	// records don't belong here, because the attempt derives them from its entry.
	introducers []reviewindex.Record

	// reads keeps the nodes that earlier attempts of the same push read. Nil
	// reads every node from the store.
	reads *reviewReads
}

// reviewReads is a Getter for review nodes that keeps those it reads from g, up
// to maxReviewReads. One push creates it and passes it to all its attempts, and
// nothing else shares it. Node keys are never reused, so kept bytes can't be
// stale.
//
// It checks only that a body has the size the store reports. reviewindex checks
// the bytes of every Get against the reference and key range that led to them,
// kept or not.
type reviewReads struct {
	g objectstore.Getter

	mu    sync.Mutex
	nodes map[string][]byte
	size  int
}

// Get implements objectstore.Getter for a caller that passes no version and
// needs none back.
func (r *reviewReads) Get(ctx context.Context, key string, _ objectstore.Version) (*objectstore.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	b, ok := r.nodes[key]
	r.mu.Unlock()
	if !ok {
		o, err := r.g.Get(ctx, key, "")
		if err != nil || o.Size > maxReviewNode {
			return o, err
		}
		if o.Size < 0 {
			_ = o.Body.Close()
			return nil, fmt.Errorf("wal: review node %s: store reports size %d", key, o.Size)
		}

		// SizedBody refuses any other length, and one byte past the size is
		// enough for it to tell that the body is too long.
		b, err = io.ReadAll(io.LimitReader(objectstore.SizedBody(o.Body, o.Size), o.Size+1))
		_ = o.Body.Close()
		if err != nil {
			return nil, err
		}
		r.keep(key, b)
	}
	return &objectstore.Object{Body: io.NopCloser(bytes.NewReader(b)), Size: int64(len(b))}, nil
}

func (r *reviewReads) keep(key string, b []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.nodes[key]; ok || r.size+len(b) > maxReviewReads {
		return
	}
	if r.nodes == nil {
		r.nodes = map[string][]byte{}
	}
	r.nodes[key] = b
	r.size += len(b)
}

// drop forgets every node.
func (r *reviewReads) drop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nodes, r.size = nil, 0
}

// ReviewHash returns the SHA-384 of the review state in m, the manifest of
// repoID, or ErrReviewState. See docs/adr/0089-review-index.md.
func ReviewHash(repoID string, m *margitv1.Manifest) ([]byte, error) {
	if err := manifest.CheckReview(repoID, m); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrReviewState, err)
	}

	r := m.GetReview()
	root := r.GetRoot()
	h := sha512.New384()
	h.Write([]byte(reviewPrefix))
	if err := writeField(h, []byte(r.GetMarker()), math.MaxUint32); err != nil {
		return nil, fmt.Errorf("marker: %w", err)
	}
	h.Write(binary.BigEndian.AppendUint64(nil, r.GetThroughSeq()))
	if err := writeField(h, []byte(root.GetKey()), math.MaxUint32); err != nil {
		return nil, fmt.Errorf("root key: %w", err)
	}
	h.Write(binary.BigEndian.AppendUint64(nil, root.GetSize()))
	h.Write(root.GetSha384())
	return h.Sum(nil), nil
}

// CheckReviewHash returns an error unless e, the entry at m's seq, signs the
// review state in m, or signs none and m has none. The error completes a
// sentence that starts with the entry.
func CheckReviewHash(repoID string, m *margitv1.Manifest, e *margitv1.Entry) error {
	signed := e.GetReviewSha384()
	if m.GetReview() == nil {
		if len(signed) > 0 {
			return errors.New("signs review state, and the manifest has none")
		}
		return nil
	}
	if len(signed) == 0 {
		return errors.New("signs no review state, and the manifest has some")
	}
	want, err := ReviewHash(repoID, m)
	if err != nil {
		return fmt.Errorf("signs review state, and the manifest's has no hash: %w", err)
	}
	if !bytes.Equal(signed, want) {
		return errors.New("signs other review state")
	}
	return nil
}

// prepareReview builds the review index of next, the manifest to commit on cur
// with e, from the index of cur, e and b. It sets next's review state and
// returns the nodes to upload before the entry. It uploads nothing, and changes
// next only if it succeeds. The caller got cur from the guard, which
// authenticates the root, and has set e's seq and repository.
//
// It refuses an index with a gap, a marker other than the one in cur, and a next
// that doesn't follow cur. A commit that must leave the index as it is, such as
// one under a restored marker, passes no batch to attempt instead. See
// docs/adr/0087-review-storage.md.
func (w *Writer) prepareReview(ctx context.Context, cur, next *margitv1.Manifest, e *margitv1.Entry, b *reviewBatch) ([]reviewindex.NewNode, error) {
	if err := manifest.CheckReview(e.GetRepoId(), cur); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrReviewState, err)
	}
	r := cur.GetReview()
	switch {
	case r.GetThroughSeq() != cur.GetSeq():
		return nil, fmt.Errorf("%w: it ends at seq %d and the manifest is at %d", errReviewBatch, r.GetThroughSeq(), cur.GetSeq())
	case cur.GetSeq() == math.MaxUint64 || next.GetSeq() != cur.GetSeq()+1:
		return nil, fmt.Errorf("%w: seq %d doesn't follow %d", errReviewBatch, next.GetSeq(), cur.GetSeq())
	case b.marker != r.GetMarker():
		return nil, fmt.Errorf("%w: the pod's marker isn't the manifest's", errReviewBatch)
	}
	records, err := reviewRecords(e, b.introducers)
	if err != nil {
		return nil, err
	}

	g := w.guard.g
	if b.reads != nil {
		g = b.reads
	}

	// Without records, Update returns the same root and sends no request.
	root, nodes, err := reviewindex.Update(ctx, g, e.GetRepoId(), r.GetRoot(), r.GetThroughSeq(), records)
	if err != nil {
		// The error can come from damaged bytes that reads kept.
		if b.reads != nil {
			b.reads.drop()
		}
		return nil, err
	}
	next.Review = &margitv1.ReviewState{Marker: r.GetMarker(), ThroughSeq: next.GetSeq(), Root: root}
	return nodes, nil
}

// reviewRecords returns every review record of e, with e's seq. A push has one
// for each ref it updates or deletes, and introducers. A settings change has
// none. Any other body is refused, because its records would be lost.
func reviewRecords(e *margitv1.Entry, introducers []reviewindex.Record) ([]reviewindex.Record, error) {
	switch e.GetBody().(type) {
	case *margitv1.Entry_Push:
	case *margitv1.Entry_SetDefaultBranch, *margitv1.Entry_SetVisibility:
		if len(introducers) > 0 {
			return nil, fmt.Errorf("%w: introducers without a push", errReviewBatch)
		}
		return nil, nil
	default:
		return nil, fmt.Errorf("%w: unsupported entry body %T", errReviewBatch, e.GetBody())
	}

	updates := e.GetPush().GetUpdates()
	if len(updates) == 0 {
		return nil, fmt.Errorf("%w: push without ref updates", errReviewBatch)
	}
	records := make([]reviewindex.Record, 0, len(updates)+len(introducers))
	for _, r := range introducers {
		if !reviewindex.IsIntroducerKey(r.Key) {
			return nil, fmt.Errorf("%w: a supplied record isn't an introducer", errReviewBatch)
		}
		records = append(records, r)
	}
	for _, u := range updates {
		key, err := reviewindex.RefKey(u.GetRef())
		if err != nil {
			return nil, err
		}
		records = append(records, reviewindex.Record{Key: key, Seq: e.GetSeq()})
	}
	return records, nil
}

// uploadReviewNodes writes the new nodes of one commit attempt create-only. It
// returns nil only when every node is stored, and the attempt must not upload
// its entry otherwise. The order doesn't matter, because no reader finds a node
// before the manifest names the root.
//
// The first failure stops the rest, and no upload is sent twice. Nodes that
// landed stay for GC. The caller's ctx bounds the attempt, and its start time
// for MaxCommitDelay must be from before this call.
func (w *Writer) uploadReviewNodes(ctx context.Context, nodes []reviewindex.NewNode) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	slots := make(chan struct{}, maxReviewUploads)
	var wg sync.WaitGroup
	for _, n := range nodes {
		slots <- struct{}{}

		// A failed upload cancels ctx before it frees its slot.
		if ctx.Err() != nil {
			break
		}
		wg.Go(func() {
			defer func() { <-slots }()
			rctx, rcancel := context.WithTimeout(ctx, requestTimeout)
			defer rcancel()
			if _, err := w.upload(rctx, n.Ref.GetKey(), bytes.NewReader(n.Bytes)); err != nil {
				cancel(err)
			}
		})
	}
	wg.Wait()

	// The first error, because later calls of cancel change nothing.
	return context.Cause(ctx)
}
