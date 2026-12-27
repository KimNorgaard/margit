package wal

import (
	"context"
	"fmt"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// MaxMergeReceipts is how many receipts one call of MergeReceipts returns at most, the
// largest page of a list in the Storage API.
const MaxMergeReceipts = 100

// MergeReceipt returns the receipt of the merge that the forge client clientID sent
// under operationID, or of its cancellation, and whether the index of m has one. The
// outcome in the receipt says which of the two it is.
//
// m is the manifest of repoID from the guard. The caller has checked the forge
// credential of clientID for repoID, and that the request names repoID.
//
// Unlike every other review operation, it compares no marker and ignores a gap in the
// index, so it also works after a restore. The caller compares the whole binding in the
// receipt, with its marker, with the merge that it sent. See
// docs/adr/0087-review-storage.md.
//
// A missing receipt proves nothing about the merge, which can still commit, or can have
// committed before a restore that dropped it or behind a gap. A repository without a
// review index gives ErrReviewUnavailable, invalid review state ErrReviewState, and an
// invalid ID reviewindex.ErrKey. An invalid receipt gives reviewindex.ErrRecord, and a
// node that can't be read the errors of reviewindex.Lookup.
func (r *ReviewReads) MergeReceipt(ctx context.Context, repoID string, m *margitv1.Manifest, clientID, operationID string) (ReviewReceipt, bool, error) {
	key, err := reviewindex.ForgeOperationKey(clientID, operationID)
	if err != nil {
		return ReviewReceipt{}, false, err
	}
	if err := checkReadable(repoID, m); err != nil {
		return ReviewReceipt{}, false, err
	}
	rec, found, err := r.Lookup(ctx, repoID, m, key)
	if err != nil {
		return ReviewReceipt{}, false, fmt.Errorf("wal: look up the receipt: %w", err)
	}
	if !found {
		return ReviewReceipt{}, false, nil
	}
	got, err := mergeReceipt(repoID, rec)
	return got, err == nil, err
}

// MergeReceipts is MergeReceipt for up to limit receipts of clientID, 1 to
// MaxMergeReceipts, in the order of their operation IDs. It also returns whether more
// follow. after is the operation ID of the last receipt of the page before, or empty for
// the first page.
//
// Each page reads the index of its own m. A merge that commits between two pages is
// missing from the list if its operation ID sorts before after. One invalid receipt
// refuses the whole page.
func (r *ReviewReads) MergeReceipts(ctx context.Context, repoID string, m *margitv1.Manifest, clientID, after string, limit int) (_ []ReviewReceipt, more bool, _ error) { //nolint:revive // argument-limit: as MergeReceipt, with a page for the operation ID.
	if limit < 1 || limit > MaxMergeReceipts {
		return nil, false, fmt.Errorf("wal: limit of %d receipts, want 1 to %d", limit, MaxMergeReceipts)
	}
	if err := checkReadable(repoID, m); err != nil {
		return nil, false, err
	}
	review := m.GetReview()
	records, more, err := reviewindex.ForgeOperations(ctx, r, repoID, review.GetRoot(), review.GetThroughSeq(), clientID, after, limit)
	if err != nil {
		return nil, false, fmt.Errorf("wal: list the receipts: %w", err)
	}
	receipts := make([]ReviewReceipt, len(records))
	for i, rec := range records {
		if receipts[i], err = mergeReceipt(repoID, rec); err != nil {
			return nil, false, err
		}
	}
	return receipts, more, nil
}

// checkReadable returns an error unless m, the manifest of repoID, has a review index to
// read receipts from. It asks for less than CheckReview.
func checkReadable(repoID string, m *margitv1.Manifest) error {
	if m.GetReview() == nil {
		return fmt.Errorf("%w: not enabled", ErrReviewUnavailable)
	}
	if err := manifest.CheckReview(repoID, m); err != nil {
		return fmt.Errorf("%w: %w", ErrReviewState, err)
	}
	return nil
}

// mergeReceipt returns the receipt in rec, whose key is one of a forge client.
func mergeReceipt(repoID string, rec reviewindex.Record) (ReviewReceipt, error) {
	// An invalid receipt isn't an absent one.
	op, err := reviewindex.DecodeOperation(repoID, rec)
	if err != nil {
		return ReviewReceipt{}, fmt.Errorf("wal: read the receipt: %w", err)
	}
	return ReviewReceipt{Seq: rec.Seq, Operation: op}, nil
}
