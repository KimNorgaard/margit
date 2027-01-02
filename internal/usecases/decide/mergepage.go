package decide

import (
	"bytes"
	"context"
	"errors"

	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var (
	// ErrOtherMerge means that the digest in the ticket isn't that of the registered
	// version, the marker, the ticket and the person who signed in. The message is safe
	// to show them.
	ErrOtherMerge = errors.New("the merge was requested for another account or with other values")

	// ErrMergeEnded means that the merge in the ticket has a receipt already, of its
	// commit or of its cancellation. The message is safe to show the person.
	ErrMergeEnded = errors.New("this merge has already ended")
)

// BrowserMerge is a merge that a person signed in to confirm. See
// docs/adr/0092-browser-merge.md.
type BrowserMerge struct {
	// Principal holds the subject, token ID and scope of the confirmation.
	Principal authn.Principal

	// Ticket is the one in the confirmation, which token.OpenMergeConfirmation accepted.
	Ticket *margitv1.MergeTicket

	// Covers is forgeclient.Clients.Covers.
	Covers func(clientID, repoID string) bool
}

// MergePage is what a person sees before they confirm a merge in the browser.
type MergePage struct {
	// By is the person's checked account and subject.
	By wal.Actor

	// Binding holds the registered values, the marker, the person, and the operation,
	// forge client and digest of the ticket.
	Binding *margitv1.MergeBinding

	// Patch is nil if a branch has moved or the page can't show the patch. Refusal is
	// then set.
	Patch *ApprovalPatch

	// Refusal is nil if the person may confirm the merge. Otherwise it is ErrOtherMerge,
	// ErrMergeEnded or wal.ErrOperationReused, or wraps reviewindex.ErrMergeRefused,
	// admission.ErrDenied or ErrPatchNotShown. wal.ErrOperationReused means that the
	// receipt under the ticket's operation ID is that of another merge. The message is
	// safe to show them, and can start with "decide: " or "wal: ".
	// ErrOtherMerge comes before every other refusal, and ErrPatchNotShown after them.
	Refusal error
}

// MergePage returns the page for the merge in r. access, which shares the Decider's Guard
// and WAL, the forge client and the deadline are checked before anything about the
// version is read, and again after git and the index have answered. It writes nothing.
//
// A page with a Refusal is still an answer. An error means that there is no page. It is
// one of access.Check, register.ErrNotRegistered, wal.ErrReviewUnavailable, or a failure
// that decided nothing. A forge client that may no longer act on the repository gives
// ErrNoAccess, and a passed deadline authn.ErrUnauthenticated. The page promises nothing,
// because the merge has to make every check again.
func (m Merger) MergePage(ctx context.Context, access BrowserAccess, r BrowserMerge) (MergePage, error) {
	if err := m.ready(); err != nil {
		return MergePage{}, err
	}
	if err := r.check(); err != nil {
		return MergePage{}, err
	}
	var page MergePage
	reads := m.Decider.WAL.ReviewReads()
	authorize := samePerson(&page.By, func(ctx context.Context) (wal.Actor, error) { return r.authorize(ctx, access) })
	_, _, err := m.Decider.prepare(ctx, authorize, r.Ticket.GetRepoId(), func(ctx context.Context, snap manifest.Snapshot) ([]string, error) {
		var err error
		if page.Binding, err = m.Decider.mergeBinding(ctx, snap, page.By, r, reads); err != nil {
			return nil, err
		}
		ended, err := m.checkMerge(ctx, page.By, r, snap, page.Binding, reads)
		if ended {
			page.Refusal = ErrMergeEnded
		}
		if isMergeRefusal(err) {
			page.Refusal, err = err, nil
		}
		if err != nil {
			return nil, err
		}
		page.Patch, err = m.Decider.approvalPatch(ctx, r.Ticket.GetRepoId(), snap, merged(page.Binding), page.Binding.GetMergeBase(), reviewindex.ErrMergeRefused)
		if isMergeRefusal(err) {
			if page.Refusal == nil {
				page.Refusal = err
			}
			err = nil
		}
		return nil, err
	})
	if err != nil {
		return MergePage{}, err
	}
	return page, nil
}

func (r BrowserMerge) check() error {
	if r.Covers == nil {
		return errors.New("decide: nothing authorizes the forge client")
	}
	return nil
}

// authorize checks the forge client, the person and the deadline. The deadline comes
// last, because the other checks take time.
func (r BrowserMerge) authorize(ctx context.Context, access BrowserAccess) (wal.Actor, error) {
	t := r.Ticket
	if !r.Covers(t.GetForgeClientId(), t.GetRepoId()) {
		return wal.Actor{}, ErrNoAccess
	}
	a, _, err := access.Check(ctx, r.Principal, r.version())
	if err != nil {
		return wal.Actor{}, err
	}

	// A ticket without a deadline is past it.
	if !access.Now().Before(t.GetDeadline().AsTime()) {
		return wal.Actor{}, refused(authn.ErrUnauthenticated, r.Principal, "is past the merge deadline")
	}
	return a, nil
}

func (r BrowserMerge) version() BrowserVersion {
	t := r.Ticket
	return BrowserVersion{
		Org: t.GetOrg(), Repo: t.GetRepo(),
		RepositoryID: t.GetRepoId(), PullRequestID: t.GetPullRequestId(), VersionID: t.GetVersionId(),
	}
}

// mergeBinding returns the binding of the merge in r by the person by. The refs, the
// commits and the marker are storage's own, so CheckBinding can tell whether the forge
// asked for this merge.
func (d Decider) mergeBinding(ctx context.Context, snap manifest.Snapshot, by wal.Actor, r BrowserMerge, reads *wal.ReviewReads) (*margitv1.MergeBinding, error) {
	got, err := d.registration(ctx, snap, r.version(), reads)
	if err != nil {
		return nil, err
	}
	t, c := r.Ticket, got.Comparison()
	return &margitv1.MergeBinding{
		OperationId: t.GetOperationId(), RequestDigest: t.GetRequestDigest(), Marker: snap.Manifest.GetReview().GetMarker(),
		ForgeClientId: t.GetForgeClientId(), RepoId: t.GetRepoId(), PullRequestId: t.GetPullRequestId(), VersionId: t.GetVersionId(),
		SourceRef: got.PullRequest.GetSourceRef(), TargetRef: got.PullRequest.GetTargetRef(),
		SourceOid: c.SourceOID, TargetOid: c.TargetOID, MergeBase: c.MergeBase,
		ActorAccountId: by.AccountID, ActorSubject: by.Subject,
	}, nil
}

// checkMerge returns false and nil if the merge b may commit on snap, and true and nil if
// the index has the receipt of b already. A refusal is one that MergePage.Refusal can
// hold, and any other error means that nothing was decided. by is the person that
// r.authorize returned, and reads are the request's.
//
// No error means that b has a receipt, because the checks wrap the errors of admission,
// the ref policy and the accounts, which can match any sentinel.
func (m Merger) checkMerge(ctx context.Context, by wal.Actor, r BrowserMerge, snap manifest.Snapshot, b *margitv1.MergeBinding, reads *wal.ReviewReads) (ended bool, err error) { //nolint:revive // argument-limit: the checked person, their merge, and the snapshot and reads of the attempt.
	t := r.Ticket
	if err := CheckBinding(b, t.GetForgeClientId(), t.GetRepoId()); errors.Is(err, ErrInvalid) {
		return false, ErrOtherMerge
	} else if err != nil {
		return false, err
	}

	// MergeReceipt checks neither the marker nor that the index is complete.
	if err := m.Decider.WAL.CheckReview(t.GetRepoId(), snap.Manifest, b.GetMarker()); err != nil {
		return false, err
	}
	receipt, found, err := reads.MergeReceipt(ctx, t.GetRepoId(), snap.Manifest, b.GetForgeClientId(), b.GetOperationId())
	if err != nil {
		return false, err
	}
	if found {
		if !bytes.Equal(receipt.Operation.GetMerge().GetRequestDigest(), b.GetRequestDigest()) {
			return false, wal.ErrOperationReused
		}
		return true, nil
	}
	if err := m.checkRules(ctx, MergeRequest{
		By: Caller{Actor: by}, Principal: r.Principal, Org: t.GetOrg(), Repo: t.GetRepo(), RepoID: t.GetRepoId(), Binding: b,
	}, snap, reads); err != nil {
		return false, err
	}
	return false, wal.CheckMergeable(ctx, reads, t.GetRepoId(), snap.Manifest, b)
}

// isMergeRefusal reports whether err is a refusal of checkMerge or approvalPatch.
// ErrMergeEnded isn't one, because only a receipt shows that a merge has ended.
func isMergeRefusal(err error) bool {
	for _, refusal := range []error{ErrOtherMerge, wal.ErrOperationReused, reviewindex.ErrMergeRefused, admission.ErrDenied, ErrPatchNotShown} {
		if errors.Is(err, refusal) {
			return true
		}
	}
	return false
}
