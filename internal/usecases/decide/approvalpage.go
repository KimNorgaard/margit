package decide

import (
	"context"
	"errors"
	"fmt"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/usecases/register"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// ErrAlreadyApproved means that the person's approval of the version counts already.
// The message is safe to show them.
var ErrAlreadyApproved = errors.New("your approval of this version already counts")

// ApprovalPage is what a person sees before they approve a version in the browser. See
// docs/adr/0091-browser-approval.md.
type ApprovalPage struct {
	// Reviewer is the person's checked account and subject.
	Reviewer wal.Actor

	// Marker is the one that the approval has to name.
	Marker string

	// Approval holds the registered values and the withdrawal from the confirmation.
	// The caller adds the operation ID.
	Approval *margitv1.Approve

	// Patch is nil if a branch has moved or the page can't show the patch. Refusal is
	// then set.
	Patch *ApprovalPatch

	// Refusal is nil if the person may approve the version. Otherwise it is
	// ErrAlreadyApproved or wraps reviewindex.ErrApprovalRefused or ErrPatchNotShown,
	// and its message is safe to show them. A rule that refuses the person comes before
	// ErrPatchNotShown.
	Refusal error
}

// ApprovalPage returns the page for v and the person p. access, which shares d's Guard
// and WAL, checks p before anything about the version is read, and again after git and
// the index have answered. latestWithdrawal is the sequence in the confirmation.
//
// A page with a Refusal is still an answer. An error means that there is no page. It is
// one of access.Check, register.ErrNotRegistered, wal.ErrReviewUnavailable, or a failure
// that decided nothing. The page promises nothing, because Approve makes the checks
// again, except the one for ErrAlreadyApproved, and the one for ErrPatchNotShown unless
// d.RequirePatch is set. It accepts another approval under a new operation ID.
func (d Decider) ApprovalPage(ctx context.Context, access BrowserAccess, p authn.Principal, v BrowserVersion, latestWithdrawal uint64) (ApprovalPage, error) {
	var page ApprovalPage
	authorize := samePerson(&page.Reviewer, func(ctx context.Context) (wal.Actor, error) {
		a, _, err := access.Check(ctx, p, v)
		return a, err
	})
	_, _, err := d.prepare(ctx, authorize, v.RepositoryID, func(ctx context.Context, snap manifest.Snapshot) ([]string, error) {
		page.Marker = snap.Manifest.GetReview().GetMarker()
		var err error
		if page.Approval, err = d.pageApproval(ctx, snap, v, latestWithdrawal); err != nil {
			return nil, err
		}
		err = d.checkApproval(ctx, access, page.Reviewer, v.RepositoryID, snap, page.Approval)
		if errors.Is(err, reviewindex.ErrApprovalRefused) || errors.Is(err, ErrAlreadyApproved) {
			page.Refusal, err = err, nil
		}
		if err != nil {
			return nil, err
		}
		page.Patch, err = d.approvalPatch(ctx, v.RepositoryID, snap, approved(page.Approval), page.Approval.GetMergeBase(), reviewindex.ErrApprovalRefused)
		if errors.Is(err, reviewindex.ErrApprovalRefused) || errors.Is(err, ErrPatchNotShown) {
			if page.Refusal == nil {
				page.Refusal = err
			}
			err = nil
		}
		return nil, err
	})
	if err != nil {
		return ApprovalPage{}, err
	}
	return page, nil
}

// samePerson returns an authorize for prepare. It stores in by whom check finds first,
// and gives ErrOtherCaller if a later call finds someone else.
func samePerson(by *wal.Actor, check func(context.Context) (wal.Actor, error)) func(context.Context) error {
	return func(ctx context.Context) error {
		a, err := check(ctx)
		if err != nil {
			return err
		}
		if *by != (wal.Actor{}) && *by != a {
			return ErrOtherCaller
		}
		*by = a
		return nil
	}
}

// registration returns the registration of v in the index of snap, whose marker must be
// the pod's. A person or a forge client can have registered it. reads are the request's.
func (d Decider) registration(ctx context.Context, snap manifest.Snapshot, v BrowserVersion, reads *wal.ReviewReads) (register.Registration, error) {
	return register.Registrar{WAL: d.WAL}.GetWithReads(ctx, reads, v.RepositoryID, snap.Manifest, register.ID{
		RepositoryID: v.RepositoryID, Marker: snap.Manifest.GetReview().GetMarker(), PullRequestID: v.PullRequestID, VersionID: v.VersionID,
	})
}

// pageApproval returns the approval of v, without an operation ID. The refs and the
// commits are storage's own.
func (d Decider) pageApproval(ctx context.Context, snap manifest.Snapshot, v BrowserVersion, latestWithdrawal uint64) (*margitv1.Approve, error) {
	got, err := d.registration(ctx, snap, v, d.WAL.ReviewReads())
	if err != nil {
		return nil, err
	}
	c := got.Comparison()
	return &margitv1.Approve{
		PullRequestId: v.PullRequestID, VersionId: v.VersionID,
		SourceRef: got.PullRequest.GetSourceRef(), TargetRef: got.PullRequest.GetTargetRef(),
		SourceOid: c.SourceOID, TargetOid: c.TargetOID, MergeBase: c.MergeBase,
		LatestWithdrawalSeq: latestWithdrawal,
	}, nil
}

// checkApproval returns nil if by may approve r on snap and has no approval of the
// version that counts. A refusal is one that ApprovalPage.Refusal can hold, and any
// other error means that nothing was decided.
func (d Decider) checkApproval(ctx context.Context, access BrowserAccess, by wal.Actor, repoID string, snap manifest.Snapshot, r *margitv1.Approve) error { //nolint:revive // argument-limit: the reviewer, the snapshot and the approval, with who checks the account.
	commits, err := d.listApproved(ctx, repoID, snap, r)
	if err != nil {
		return err
	}
	reads := d.WAL.ReviewReads()
	tree := reviewindex.Tree{RepoID: repoID, ManifestVersion: snap.Manifest.GetSchemaVersion(), Review: snap.Manifest.GetReview()}
	if err := reviewindex.CheckEligible(ctx, reads, tree, by.AccountID, r, commits); err != nil {
		return err
	}
	key, err := reviewindex.ApprovalKey(r.GetPullRequestId(), r.GetVersionId(), by.AccountID)
	if err != nil {
		return err
	}
	rec, found, err := reads.Lookup(ctx, repoID, snap.Manifest, key)
	if err != nil {
		return fmt.Errorf("decide: look up the approval: %w", err)
	}

	// CheckEligible has shown that r names the latest withdrawal.
	if !found || rec.Seq <= r.GetLatestWithdrawalSeq() {
		return nil
	}
	a, err := reviewindex.DecodeApproval(rec)
	if err != nil {
		return err
	}

	// A suspension ends an approval for good, also after reactivation. The person's
	// subject leads to the account that approved, whichever login they used then.
	_, counts, err := access.Accepts(ctx, by.Subject, a.GetCredentialIssuedAt().AsTime())
	if err != nil {
		return fmt.Errorf("decide: check account: %w", err)
	}
	if counts {
		return ErrAlreadyApproved
	}
	return nil
}
