package reviewindex

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/KimNorgaard/margit/internal/objectstore"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// ErrMergeRefused means that a rule doesn't allow the merge. The message is safe to
// show the person who merges.
var ErrMergeRefused = errors.New("merge refused")

// MergeReview is what the index says about the approvals of a version. It doesn't
// allow a merge by itself, because the index doesn't know the state of an account.
type MergeReview struct {
	// Excluded holds the account IDs of the opener and of everyone who introduced a
	// proposed commit, sorted and distinct. The merge must be refused if the account
	// directory lacks one of them. A suspended one doesn't block it.
	Excluded []string

	// Approvals holds one approval for each reviewer, sorted by account ID. None is
	// withdrawn or by an account in Excluded.
	Approvals []MergeApproval
}

// MergeApproval counts only if the account directory has the reviewer, who isn't
// suspended, and IssuedAt isn't before the account's not_before.
type MergeApproval struct {
	ReviewerID string

	// IssuedAt is when the credential that approved was issued.
	IssuedAt time.Time
}

// EvaluateMerge returns the approvals in the index of repoID that can count for the
// merge that b names, into a branch that requires approvals. The version must be
// registered with the values in b, and neither of its refs may have moved since.
// Every proposed commit needs a known introducer. See
// docs/adr/0086-approval-attestations.md.
//
// commits and throughSeq are as for CheckEligible, and the caller calls it again for
// each newer manifest. The caller also checks the marker, the operation ID and the
// digest in b, the person's access, the ref policy with its number of approvals, and
// that the merge is a fast-forward.
//
// A rule that doesn't hold gives ErrMergeRefused. Any other error means that nothing
// was decided, and is ErrBinding for an invalid b or one of another repository, or
// as in CheckEligible. g must allow concurrent calls. A node can be read twice.
func EvaluateMerge(ctx context.Context, g objectstore.Getter, repoID string, root *margitv1.ObjectRef, throughSeq uint64, b *margitv1.MergeBinding, commits []string) (MergeReview, error) { //nolint:revive // argument-limit: the arguments of CountIntroducers with the binding for the limit
	c, err := mergeComparison(repoID, b)
	if err != nil {
		return MergeReview{}, err
	}
	f, err := readVersionFacts(ctx, g, repoID, root, throughSeq, ErrMergeRefused, c, commits)
	if err != nil {
		return MergeReview{}, err
	}
	if err := f.checkAttributed(); err != nil {
		return MergeReview{}, err
	}

	// The introducers can include the opener.
	f.introducers[f.opener] = true
	review := MergeReview{Excluded: slices.Sorted(maps.Keys(f.introducers))}
	maps.DeleteFunc(f.approvals, func(reviewerID string, _ approvalFact) bool { return f.introducers[reviewerID] })
	withdrawn, err := readWithdrawals(ctx, g, repoID, root, throughSeq, b, slices.Sorted(maps.Keys(f.approvals)))
	if err != nil {
		return MergeReview{}, err
	}
	for _, reviewerID := range slices.Sorted(maps.Keys(f.approvals)) {
		if a := f.approvals[reviewerID]; a.seq > withdrawn[reviewerID] {
			review.Approvals = append(review.Approvals, MergeApproval{ReviewerID: reviewerID, IssuedAt: a.issuedAt})
		}
	}
	return review, nil
}

// CheckMergeVersion returns nil only if the index of repoID holds the version that b
// names with the values in b, and neither of its refs has moved since. Every merge
// needs that, also into a branch that requires no approvals. It reads at most four
// paths, and no introducers or approvals.
//
// The errors are those of EvaluateMerge, and g must allow concurrent calls.
func CheckMergeVersion(ctx context.Context, g objectstore.Getter, repoID string, root *margitv1.ObjectRef, throughSeq uint64, b *margitv1.MergeBinding) error { //nolint:revive // argument-limit: the arguments of EvaluateMerge without the commits
	c, err := mergeComparison(repoID, b)
	if err != nil {
		return err
	}
	keys, err := newVersionKeys(c)
	if err != nil {
		return err
	}
	exact := keys.exact()
	slices.SortFunc(exact, bytes.Compare)
	f := &versionFacts{refusal: ErrMergeRefused, records: map[string]Record{}}
	if err := visitPrefixes(ctx, g, repoID, root, throughSeq, exact, f.add); err != nil {
		return err
	}
	return f.checkVersion(keys, c)
}

// mergeComparison returns the version that b names, or ErrBinding for an invalid b or
// one of another repository.
func mergeComparison(repoID string, b *margitv1.MergeBinding) (comparison, error) {
	if err := checkMergeBinding(b); err != nil {
		return comparison{}, fmt.Errorf("%w: %w", ErrBinding, err)
	}
	if b.GetRepoId() != repoID {
		return comparison{}, fmt.Errorf("%w: another repository", ErrBinding)
	}
	return comparison{
		pullRequestID: b.GetPullRequestId(), versionID: b.GetVersionId(),
		sourceRef: b.GetSourceRef(), targetRef: b.GetTargetRef(),
		sourceOID: b.GetSourceOid(), targetOID: b.GetTargetOid(), mergeBase: b.GetMergeBase(),
	}, nil
}

// readWithdrawals returns the sequence of the latest withdrawal for each of
// reviewerIDs that has one. It reads by reviewer, because a version can have any
// number of withdrawals without an approval.
func readWithdrawals(ctx context.Context, g objectstore.Getter, repoID string, root *margitv1.ObjectRef, throughSeq uint64, b *margitv1.MergeBinding, reviewerIDs []string) (map[string]uint64, error) { //nolint:revive // argument-limit: the arguments of EvaluateMerge with the reviewers for the commits
	if len(reviewerIDs) == 0 {
		return nil, nil
	}
	keys := make([][]byte, len(reviewerIDs))
	for i, id := range reviewerIDs {
		key, err := WithdrawalKey(b.GetPullRequestId(), b.GetVersionId(), id)
		if err != nil {
			return nil, err
		}
		keys[i] = key
	}
	slices.SortFunc(keys, bytes.Compare)
	seqs := make(map[string]uint64)
	err := visitPrefixes(ctx, g, repoID, root, throughSeq, keys, func(n *Node, keys [][]byte) error {
		for _, key := range keys {
			for _, r := range n.withPrefix(key) {
				// An invalid withdrawal isn't an absent one.
				if _, err := DecodeWithdrawal(r); err != nil {
					return err
				}
				seqs[string(r.Key[len(r.Key)-ulidSize:])] = r.Seq
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return seqs, nil
}
