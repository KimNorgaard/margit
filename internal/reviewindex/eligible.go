package reviewindex

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/KimNorgaard/margit/internal/objectstore"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// ErrApprovalRefused means that a rule doesn't allow the approval. The message is
// safe to show the reviewer.
var ErrApprovalRefused = errors.New("approval refused")

// The limits of one version in docs/adr/0087-review-storage.md.
const (
	maxProposed           = 1000
	maxVersionIntroducers = 2000
	maxVersionApprovals   = 100
)

// CheckEligible returns nil only if the index of repoID lets the account
// reviewerID approve what a names. The version must be registered with the values
// in a, neither of its refs may have moved since, and the reviewer may be neither
// the opener nor anyone who introduced a proposed commit. Every proposed commit
// needs a known introducer, and a must name the latest withdrawal. See
// docs/adr/0086-approval-attestations.md.
//
// commits are the commits that a's source OID reaches and its target OID doesn't,
// as git lists them. CheckEligible can tell only that the source is among them, so
// the caller answers for the rest.
//
// It checks neither the operation ID, digest and credential in a, nor the caller's
// account and access, nor whether an earlier request left a receipt. The caller has
// also checked that throughSeq is the sequence of the manifest that the approval
// will replace, and calls it again for each newer manifest.
//
// A rule that doesn't hold gives ErrApprovalRefused. Any other error means that
// nothing was decided, and is ErrKey for an invalid ID or OID in commits,
// ErrRecord for an invalid record, or as in RecordedCommits. It reads as
// CountIntroducers does, so g must allow concurrent calls.
func CheckEligible(ctx context.Context, g objectstore.Getter, repoID string, root *margitv1.ObjectRef, throughSeq uint64, reviewerID string, a *margitv1.Approve, commits []string) error { //nolint:revive // argument-limit: the arguments of CountIntroducers with the approval for the limit
	if err := CheckComparison(a.GetSourceRef(), a.GetTargetRef(), a.GetSourceOid(), a.GetTargetOid(), a.GetMergeBase()); err != nil {
		return refuseApproval(err.Error())
	}
	keys, err := newApprovalKeys(a, reviewerID)
	if err != nil {
		return err
	}
	prefixes, err := introducerPrefixes(commits)
	if err != nil {
		return err
	}
	prefixes = slices.CompactFunc(prefixes, bytes.Equal)
	if len(prefixes) > maxProposed {
		return refuseApproval(fmt.Sprintf("the version has more than %d proposed commits", maxProposed))
	}
	f := &approvalFacts{records: map[string]Record{}, introduced: map[string]bool{}}
	unread := slices.Concat(prefixes, keys.exact(), [][]byte{keys.approvals})
	slices.SortFunc(unread, bytes.Compare)
	err = visitPrefixes(ctx, g, repoID, root, throughSeq, unread, func(n *Node, prefixes [][]byte) error {
		return f.add(n, prefixes, reviewerID)
	})
	if err != nil {
		return err
	}

	opener, err := f.checkVersion(keys, a)
	if err != nil {
		return err
	}
	if !slices.Contains(commits, a.GetSourceOid()) && a.GetSourceOid() != a.GetMergeBase() {
		return errors.New("reviewindex: the proposed commits lack the source")
	}
	if err := f.checkIndependent(opener, reviewerID, len(prefixes)); err != nil {
		return err
	}
	return f.checkDecisions(keys, a)
}

func refuseApproval(reason string) error {
	return fmt.Errorf("%w: %s", ErrApprovalRefused, reason)
}

// approvalKeys are the keys that decide about one approval, besides those of the
// introducers.
type approvalKeys struct {
	pullRequest, version, sourceRef, targetRef, withdrawal []byte

	// approvals is what the keys of all approvals of the version start with.
	approvals []byte
}

func newApprovalKeys(a *margitv1.Approve, reviewerID string) (approvalKeys, error) {
	var k approvalKeys
	var errs [6]error
	k.pullRequest, errs[0] = PullRequestKey(a.GetPullRequestId())
	k.version, errs[1] = VersionKey(a.GetPullRequestId(), a.GetVersionId())
	k.sourceRef, errs[2] = RefKey(a.GetSourceRef())
	k.targetRef, errs[3] = RefKey(a.GetTargetRef())
	k.withdrawal, errs[4] = WithdrawalKey(a.GetPullRequestId(), a.GetVersionId(), reviewerID)
	k.approvals, errs[5] = ulidKey(kindApproval, a.GetPullRequestId(), a.GetVersionId())
	return k, errors.Join(errs[:]...)
}

func (k approvalKeys) exact() [][]byte {
	return [][]byte{k.pullRequest, k.version, k.sourceRef, k.targetRef, k.withdrawal}
}

// approvalFacts is what the index says about one approval.
type approvalFacts struct {
	// records holds those with one of the exact keys.
	records map[string]Record

	// introduced holds the commits with an introducer record.
	introduced map[string]bool

	introducers  int
	unattributed bool

	// byReviewer says that the reviewer introduced a commit.
	byReviewer bool

	// approvals counts those of other reviewers, also withdrawn ones, because
	// their records stay.
	approvals int
}

// add takes the records under prefixes from the leaf n.
func (f *approvalFacts) add(n *Node, prefixes [][]byte, reviewerID string) error {
	for _, p := range prefixes {
		for _, r := range n.withPrefix(p) {
			switch r.Key[0] {
			case kindIntroducer:
				account := string(r.Key[1+oidSize:])
				f.introduced[string(r.Key[1:1+oidSize])] = true
				f.introducers++
				f.unattributed = f.unattributed || account == Unattributed
				f.byReviewer = f.byReviewer || account == reviewerID
			case kindApproval:
				// An invalid approval isn't an absent one.
				if _, err := DecodeApproval(r); err != nil {
					return err
				}
				if !bytes.HasSuffix(r.Key, []byte(reviewerID)) {
					f.approvals++
				}
			default:
				f.records[string(r.Key)] = r
			}
		}
	}
	if f.introducers > maxVersionIntroducers {
		return refuseApproval(fmt.Sprintf("the proposed commits have more than %d introducer records", maxVersionIntroducers))
	}
	return nil
}

// checkVersion refuses an approval of anything but the registered version, or of
// one that is stale. It returns the opener's account ID.
func (f *approvalFacts) checkVersion(keys approvalKeys, a *margitv1.Approve) (opener string, _ error) {
	pr, foundPR := f.records[string(keys.pullRequest)]
	version, foundVersion := f.records[string(keys.version)]
	if !foundPR || !foundVersion {
		return "", refuseApproval("the version isn't registered")
	}
	p, err := DecodePullRequest(pr)
	if err != nil {
		return "", err
	}
	v, err := DecodeVersion(version)
	if err != nil {
		return "", err
	}
	if !bytes.Equal(p.GetSourceRef(), a.GetSourceRef()) || !bytes.Equal(p.GetTargetRef(), a.GetTargetRef()) ||
		v.GetSourceOid() != a.GetSourceOid() || v.GetTargetOid() != a.GetTargetOid() || v.GetMergeBase() != a.GetMergeBase() {
		return "", refuseApproval("the version is registered with other refs or commits")
	}

	// Equal tips wouldn't show that a ref never moved.
	for _, key := range [][]byte{keys.sourceRef, keys.targetRef} {
		ref, found := f.records[string(key)]
		if !found {
			return "", refuseApproval("the index has no record of a branch")
		}
		if ref.Seq > version.Seq {
			return "", refuseApproval("the version is stale")
		}
	}
	return p.GetOpenerAccountId(), nil
}

// checkIndependent refuses the opener and whoever introduced a proposed commit, and
// anyone if the introducer of one is unknown. proposed is the number of proposed
// commits.
func (f *approvalFacts) checkIndependent(opener, reviewerID string, proposed int) error {
	switch {
	case opener == reviewerID:
		return refuseApproval("the reviewer opened the pull request")
	case f.byReviewer:
		return refuseApproval("the reviewer introduced a proposed commit")
	case f.unattributed, len(f.introduced) != proposed:
		return refuseApproval("the introducer of a proposed commit is unknown")
	}
	return nil
}

// checkDecisions refuses an approval that a withdrawal overtook, and one over the
// limit.
func (f *approvalFacts) checkDecisions(keys approvalKeys, a *margitv1.Approve) error {
	var latest uint64
	if r, found := f.records[string(keys.withdrawal)]; found {
		// An invalid withdrawal isn't an absent one.
		if _, err := DecodeWithdrawal(r); err != nil {
			return err
		}
		latest = r.Seq
	}
	if a.GetLatestWithdrawalSeq() != latest {
		return refuseApproval("the request doesn't name the latest withdrawal")
	}
	if f.approvals >= maxVersionApprovals {
		return refuseApproval(fmt.Sprintf("the version already has %d approvals", maxVersionApprovals))
	}
	return nil
}
