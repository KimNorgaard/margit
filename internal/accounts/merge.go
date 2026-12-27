package accounts

import (
	"context"
	"errors"
	"fmt"

	"github.com/KimNorgaard/margit/internal/reviewindex"
)

// The most accounts that reviewindex.EvaluateMerge returns. The introducers of a
// version have at most 2,000 records, and the opener can be one more account. See
// docs/adr/0087-review-storage.md.
const (
	maxMergeExcluded  = 2001
	maxMergeApprovals = 100
)

// CountApprovals returns how many approvals in review count for a merge by the
// state of the accounts. An approval counts if its reviewer has an account that
// isn't suspended, and its credential wasn't issued before the account's cutoff.
// Each reviewer counts once, and nobody in review.Excluded does. See
// docs/adr/0086-approval-attestations.md.
//
// review is the result of reviewindex.EvaluateMerge for the manifest that the merge
// replaces. The caller calls both again for each attempt, and compares the number
// with the ref policy.
//
// It returns reviewindex.ErrMergeRefused if an account in review.Excluded doesn't
// exist. A suspended one doesn't block the merge. Any other error means that nothing
// was decided, and the caller must not merge. It is ErrTooManyIDs if review has more
// accounts than EvaluateMerge returns.
//
// All accounts are checked in the same copy of the directory, the one that Accepts
// uses.
func (c *CredentialChecker) CountApprovals(ctx context.Context, review reviewindex.MergeReview) (int, error) {
	if len(review.Excluded) == 0 {
		return 0, errors.New("accounts: merge review without an opener")
	}
	if e, a := len(review.Excluded), len(review.Approvals); e > maxMergeExcluded || a > maxMergeApprovals {
		return 0, fmt.Errorf("%w: %d excluded and %d approvals, over %d or %d", ErrTooManyIDs, e, a, maxMergeExcluded, maxMergeApprovals)
	}
	d, err := c.directory(ctx)
	if err != nil {
		return 0, err
	}

	exists := make(map[string]bool, len(review.Excluded)+len(review.Approvals))
	for _, id := range review.Excluded {
		exists[id] = false
	}
	for _, a := range review.Approvals {
		exists[a.ReviewerID] = false
	}

	// Bindings are sorted by subject, so one pass finds all the accounts.
	for _, b := range d.GetBindings() {
		if _, asked := exists[b.GetAccountId()]; asked {
			exists[b.GetAccountId()] = true
		}
	}

	// spent holds the accounts that can't count, or not once more.
	spent := make(map[string]bool, len(exists))
	for _, id := range review.Excluded {
		if !exists[id] {
			return 0, fmt.Errorf("%w: the opener or someone who introduced a proposed commit has no account", reviewindex.ErrMergeRefused)
		}
		spent[id] = true
	}
	n := 0
	for _, a := range review.Approvals {
		if exists[a.ReviewerID] && !spent[a.ReviewerID] && stateAccepts(d, a.ReviewerID, a.IssuedAt) {
			spent[a.ReviewerID] = true
			n++
		}
	}
	return n, nil
}
