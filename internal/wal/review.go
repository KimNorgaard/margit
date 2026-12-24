package wal

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"

	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// reviewPrefix separates review hashes from other SHA-384 digests.
const reviewPrefix = "margit.v1.Review\x00"

// maxReviewUploads is how many review nodes one commit attempt uploads at a
// time. See docs/adr/0089-review-index.md.
const maxReviewUploads = 32

// ErrReviewState means a manifest's review state is missing or invalid, so it
// has no hash.
var ErrReviewState = errors.New("wal: invalid review state")

// ReviewHash returns the SHA-384 of the review state in m, the manifest of
// repoID, or ErrReviewState. See docs/adr/0089-review-index.md.
func ReviewHash(repoID string, m *margitv1.Manifest) ([]byte, error) {
	r := m.GetReview()
	root := r.GetRoot()
	if r == nil {
		return nil, fmt.Errorf("%w: missing", ErrReviewState)
	}

	// The hash doesn't cover unknown fields.
	if len(r.ProtoReflect().GetUnknown())+len(root.ProtoReflect().GetUnknown()) > 0 {
		return nil, fmt.Errorf("%w: unknown field", ErrReviewState)
	}
	if id, ok := strings.CutPrefix(r.GetMarker(), "initial-"); !ok || !ulid.Valid(id) {
		return nil, fmt.Errorf("%w: marker isn't initial-<ulid>", ErrReviewState)
	}

	// A through_seq below seq is valid. It stays behind after a restore, see
	// docs/adr/0087-review-storage.md.
	if r.GetThroughSeq() == 0 || r.GetThroughSeq() > m.GetSeq() {
		return nil, fmt.Errorf("%w: through_seq isn't 1 to the manifest's seq", ErrReviewState)
	}
	if err := reviewindex.CheckRef(root, repoID); err != nil {
		return nil, fmt.Errorf("%w: root: %w", ErrReviewState, err)
	}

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
