package wal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"github.com/KimNorgaard/margit/pkg/api/reviewdigest"
)

// ErrOperationReused means that the account, or the forge client of a merge, already
// used the operation ID for a request with other values. The call committed nothing.
var ErrOperationReused = errors.New("wal: operation ID used for another request")

// ErrNotRegistered means that the index lacks the version that a withdrawal names. The
// call committed nothing.
var ErrNotRegistered = errors.New("wal: pull request version not registered")

// ReviewReceipt is what the review index holds about a committed approval, withdrawal,
// merge or merge cancellation. It says what happened then, not that an approval still
// counts.
type ReviewReceipt struct {
	// Seq is the sequence of the commit.
	Seq       uint64
	Operation *margitv1.ReviewOperation

	// Replayed is set if an earlier call committed the operation.
	Replayed bool
}

// Approve commits r, the approval of a registered version by a, on top of snap.
// It writes the entry, the approval record and the receipt with one CAS. It sets
// the digest and the approval of r's copy itself, from a, marker and the other
// values, so those in r don't matter. marker is the one that the request names.
//
// If the index of snap already has a receipt for the operation ID and account,
// Approve writes nothing. It returns that receipt for the same request, also when
// the version is stale or the approval withdrawn by now, and ErrOperationReused
// for any other.
//
// The caller has checked that a is an active human account with Write, and that
// the request names repoID. commits are those that reviewindex.CheckEligible
// takes, whose refusal is reviewindex.ErrApprovalRefused. An approval that the rules
// allow and that would grow the manifest past MaxManifestSize gives
// ErrManifestTooLarge. That says nothing about another call for the same request.
//
// It never retries. ErrConflict means that this call committed nothing and never
// will, so the caller checks a again and calls it on a newer snapshot. After
// ErrUnknownOutcome the approval can exist or still appear, and only the same
// request on a newer snapshot can find its receipt. Any other error means that
// this call committed nothing.
func (w *Writer) Approve(ctx context.Context, a Actor, repoID string, snap manifest.Snapshot, marker string, r *margitv1.Approve, commits []string) (ReviewReceipt, error) { //nolint:revive // argument-limit: as RegisterPullRequest, with the marker for the digest and the commits.
	return w.ApproveWithReads(ctx, a, repoID, snap, marker, r, commits, w.ReviewReads())
}

// ApproveWithReads is Approve for a caller that looks up the receipt itself or calls
// it again after ErrConflict. reads are those of all its lookups and calls for this
// request, so that a kept node is not read again.
func (w *Writer) ApproveWithReads(ctx context.Context, a Actor, repoID string, snap manifest.Snapshot, marker string, r *margitv1.Approve, commits []string, reads *ReviewReads) (ReviewReceipt, error) { //nolint:revive // argument-limit: as Approve.
	r = proto.CloneOf(r)
	r.RequestDigest = reviewdigest.Approve(reviewdigest.Approval{
		OperationID: r.GetOperationId(), Marker: marker, RepoID: repoID,
		PullRequestID: r.GetPullRequestId(), VersionID: r.GetVersionId(),
		AccountID: a.AccountID, Subject: a.Subject,
		SourceRef: r.GetSourceRef(), TargetRef: r.GetTargetRef(),
		SourceOID: r.GetSourceOid(), TargetOID: r.GetTargetOid(), MergeBase: r.GetMergeBase(),
		WithdrawalSeq: r.GetLatestWithdrawalSeq(),
	})
	r.Approval = &margitv1.ReviewApproval{ReviewerSubject: a.Subject, TokenId: a.TokenID}
	if ulid.Valid(a.TokenID) {
		r.Approval.CredentialIssuedAt = timestamppb.New(ulid.Time(a.TokenID))
	}

	eligible := func(ctx context.Context) error {
		// CheckEligible keeps no node past maxReviewReads, so this keeps the path that
		// the update changes. The receipt's is kept already.
		key, err := reviewindex.ApprovalKey(r.GetPullRequestId(), r.GetVersionId(), a.AccountID)
		if err != nil {
			return err
		}
		if _, _, err := reads.Lookup(ctx, repoID, snap.Manifest, key); err != nil {
			return fmt.Errorf("wal: look up the approval: %w", err)
		}
		return reviewindex.CheckEligible(ctx, reads, reviewTree(repoID, snap.Manifest), a.AccountID, r, commits)
	}
	return w.decide(ctx, a, repoID, snap, marker, &margitv1.Entry{Body: &margitv1.Entry_Approve{Approve: r}}, eligible, reads)
}

// Withdraw is Approve for the withdrawal r of a reviewer's approval. The caller has
// checked that a is an active human account, and either the reviewer with Write or
// an admin of the repository.
//
// It refuses no withdrawal for a limit, a stale version or a missing approval. A
// version that isn't registered gives ErrNotRegistered, because a withdrawal of it
// would refuse the reviewer's first approval once it is. A version without its pull
// request, or one that the pull request names as its first and that is missing or
// automatic, gives reviewindex.ErrRecord.
func (w *Writer) Withdraw(ctx context.Context, a Actor, repoID string, snap manifest.Snapshot, marker string, r *margitv1.Withdraw) (ReviewReceipt, error) { //nolint:revive // argument-limit: as Approve.
	return w.WithdrawWithReads(ctx, a, repoID, snap, marker, r, w.ReviewReads())
}

// WithdrawWithReads is Withdraw with reads as in ApproveWithReads.
func (w *Writer) WithdrawWithReads(ctx context.Context, a Actor, repoID string, snap manifest.Snapshot, marker string, r *margitv1.Withdraw, reads *ReviewReads) (ReviewReceipt, error) { //nolint:revive // argument-limit: as Approve.
	r = proto.CloneOf(r)
	r.RequestDigest = reviewdigest.Withdraw(reviewdigest.Withdrawal{
		OperationID: r.GetOperationId(), Marker: marker, RepoID: repoID,
		PullRequestID: r.GetPullRequestId(), VersionID: r.GetVersionId(),
		AccountID: a.AccountID, Subject: a.Subject,
		ReviewerAccountID: r.GetReviewerAccountId(),
	})
	r.Withdrawal = &margitv1.ReviewWithdrawal{WithdrawerAccountId: a.AccountID, WithdrawerSubject: a.Subject}
	registered := func(ctx context.Context) error {
		return checkRegistered(ctx, reads, repoID, snap.Manifest, r.GetPullRequestId(), r.GetVersionId())
	}
	return w.decide(ctx, a, repoID, snap, marker, &margitv1.Entry{Body: &margitv1.Entry_Withdraw{Withdraw: r}}, registered, reads)
}

// CancelMerge cancels the merge that b describes on top of snap, for the forge client
// clientID. It writes the entry and the receipt with one CAS, and a merge with the same
// operation ID can't commit after that. requestID is the ULID of the HTTP request, the
// same for each of its calls.
//
// If the index of snap already has a receipt for the client and operation ID,
// CancelMerge writes nothing. For the same binding it returns that receipt, whose
// outcome says whether the merge was canceled or had committed first, and for any
// other ErrOperationReused.
//
// The caller has checked the forge credential of clientID for repoID. A b that is
// invalid, names another client or repository, or has another digest than its values
// gives reviewindex.ErrBinding. The version need not be registered or current, because
// the forge must be able to cancel a merge that storage refused or never received.
//
// A cancellation that would grow the manifest past MaxManifestSize gives
// ErrManifestTooLarge and uploads nothing. See docs/adr/0107-merge-manifest-cap.md.
// That says nothing about another call for the same merge, so the forge keeps the
// merge pending. The other errors are as for Approve, and it never retries either.
func (w *Writer) CancelMerge(ctx context.Context, clientID, requestID, repoID string, snap manifest.Snapshot, b *margitv1.MergeBinding) (ReviewReceipt, error) { //nolint:revive // argument-limit: as Approve, with the client and request in place of the actor.
	return w.CancelMergeWithReads(ctx, clientID, requestID, repoID, snap, b, w.ReviewReads())
}

// CancelMergeWithReads is CancelMerge with reads as in ApproveWithReads.
func (w *Writer) CancelMergeWithReads(ctx context.Context, clientID, requestID, repoID string, snap manifest.Snapshot, b *margitv1.MergeBinding, reads *ReviewReads) (ReviewReceipt, error) { //nolint:revive // argument-limit: as CancelMerge.
	if err := checkOwner(b, clientID, repoID); err != nil {
		return ReviewReceipt{}, err
	}

	a := Actor{Subject: forgePrefix + clientID, RequestID: requestID}
	e := &margitv1.Entry{Body: &margitv1.Entry_CancelMerge{CancelMerge: &margitv1.CancelMerge{Merge: proto.CloneOf(b)}}}
	allow := func(context.Context) error { return nil }
	return w.decide(ctx, a, repoID, snap, b.GetMarker(), e, allow, reads)
}

// Merge commits the fast-forward merge that b describes on top of snap, for the person a
// and the forge client clientID. One CAS moves the target branch to the source commit
// and writes the entry and the receipt. It uploads no pack, because the source branch
// already holds every commit.
//
// If the index of snap already has a receipt for the client and operation ID, Merge
// writes nothing. For the same binding it returns that receipt, also when a branch has
// moved since. Its outcome says whether the merge committed or was canceled, so the
// caller must look at it. Any other binding gives ErrOperationReused.
//
// It gives reviewindex.ErrBinding for a b that is invalid, names another client,
// repository or person, or has another digest than its values. It gives
// reviewindex.ErrMergeRefused unless both branches are at the commits in b, the version
// is registered with the values in b and isn't stale, and the merge is a fast-forward.
//
// It decides nothing else. For the same snap, and before each call, the caller checks
// the access of a and the credential of clientID, admission, and the ref policy with
// the approvals and checks that it requires. A receipt needs only the first two, so a
// caller that would refuse a new merge looks for one first, with reads.
//
// A merge that would grow the manifest past MaxManifestSize gives ErrManifestTooLarge
// and uploads nothing, as for CancelMerge. A refusal leaves no receipt, and another send
// of the same merge can still commit, so only a receipt ends the merge for the forge.
// The other errors are as for Approve, and it never retries either.
//
// reads are those of the caller's checks and of its other calls for this request, or
// nil.
func (w *Writer) Merge(ctx context.Context, a Actor, clientID, repoID string, snap manifest.Snapshot, b *margitv1.MergeBinding, reads *ReviewReads) (ReviewReceipt, error) { //nolint:revive // argument-limit: as CancelMergeWithReads, with the person who merges.
	if err := checkOwner(b, clientID, repoID); err != nil {
		return ReviewReceipt{}, err
	}
	if b.GetActorAccountId() != a.AccountID || b.GetActorSubject() != a.Subject {
		return ReviewReceipt{}, fmt.Errorf("%w: another person", reviewindex.ErrBinding)
	}
	if reads == nil {
		reads = w.ReviewReads()
	}

	b = proto.CloneOf(b)
	e := &margitv1.Entry{Body: &margitv1.Entry_Push{Push: &margitv1.Push{
		Updates: []*margitv1.RefUpdate{{Ref: b.GetTargetRef(), OldOid: b.GetTargetOid(), NewOid: b.GetSourceOid()}},
		Merge:   b,
	}}}
	mergeable := func(ctx context.Context) error { return CheckMergeable(ctx, reads, repoID, snap.Manifest, b) }
	return w.decide(ctx, a, repoID, snap, b.GetMarker(), e, mergeable, reads)
}

// checkOwner returns reviewindex.ErrBinding unless b is a valid binding of clientID for
// repoID.
func checkOwner(b *margitv1.MergeBinding, clientID, repoID string) error {
	if _, err := reviewindex.EncodeMergeBinding(b); err != nil {
		return err
	}
	if b.GetForgeClientId() != clientID {
		return fmt.Errorf("%w: another forge client", reviewindex.ErrBinding)
	}
	if b.GetRepoId() != repoID {
		return fmt.Errorf("%w: another repository", reviewindex.ErrBinding)
	}
	return nil
}

// CheckMergeable returns reviewindex.ErrMergeRefused unless b is a fast-forward of the
// branches in m to a registered version that isn't stale. Merge checks this itself, so
// only a caller that wants the answer without a commit needs it. It has checked the
// index of m with CheckReview.
func CheckMergeable(ctx context.Context, reads *ReviewReads, repoID string, m *margitv1.Manifest, b *margitv1.MergeBinding) error {
	// Storage computed the registered merge base with git, and CheckMergeVersion compares
	// it with the one in b. If it is the target, the source descends from the target.
	if b.GetMergeBase() != b.GetTargetOid() || b.GetSourceOid() == b.GetTargetOid() {
		return fmt.Errorf("%w: it isn't a fast-forward", reviewindex.ErrMergeRefused)
	}

	// The merge introduces no commit only because the source branch reaches them all in m.
	for _, tip := range []struct {
		ref []byte
		oid string
	}{{b.GetSourceRef(), b.GetSourceOid()}, {b.GetTargetRef(), b.GetTargetOid()}} {
		if !slices.ContainsFunc(m.GetRefs(), func(r *margitv1.Ref) bool {
			return bytes.Equal(r.GetName(), tip.ref) && r.GetOid() == tip.oid
		}) {
			return fmt.Errorf("%w: a branch isn't at the commit of the version", reviewindex.ErrMergeRefused)
		}
	}

	// As in ApproveWithReads, this keeps the other path that the update changes.
	key, err := reviewindex.RefKey(b.GetTargetRef())
	if err != nil {
		return err
	}
	if _, _, err := reads.Lookup(ctx, repoID, m, key); err != nil {
		return fmt.Errorf("wal: look up the target branch: %w", err)
	}
	return reviewindex.CheckMergeVersion(ctx, reads, reviewTree(repoID, m), b)
}

// mergeBinding returns the binding in e if e is a merge or its cancellation, or nil.
func mergeBinding(e *margitv1.Entry) *margitv1.MergeBinding {
	if b := e.GetPush().GetMerge(); b != nil {
		return b
	}
	return e.GetCancelMerge().GetMerge()
}

// checkRegistered returns nil only if the index of m holds a valid registration of
// both IDs, and ErrNotRegistered if it lacks the version. A forge client can have
// registered a later version. One commit writes a pull request and its first version,
// which a person registers, and a later version needs the pull request. An index that
// holds a version without its pull request, or versionID as a first version that is
// missing or automatic, is therefore damaged and gives reviewindex.ErrRecord.
func checkRegistered(ctx context.Context, reads *ReviewReads, repoID string, m *margitv1.Manifest, pullRequestID, versionID string) error { //nolint:revive // argument-limit: the arguments of Lookup with the IDs for the key.
	pullRequestKey, err := reviewindex.PullRequestKey(pullRequestID)
	if err != nil {
		return err
	}
	pullRequest, foundPullRequest, err := reads.Lookup(ctx, repoID, m, pullRequestKey)
	if err != nil {
		return fmt.Errorf("wal: look up the pull request: %w", err)
	}
	version, foundVersion, err := reads.LookupVersion(ctx, repoID, m, pullRequestID, versionID)
	if err != nil {
		return fmt.Errorf("wal: look up the version: %w", err)
	}
	if !foundPullRequest {
		if foundVersion {
			return fmt.Errorf("%w: version without its pull request", reviewindex.ErrRecord)
		}
		return ErrNotRegistered
	}

	// An invalid registration isn't a registration.
	p, err := reviewindex.DecodePullRequest(pullRequest)
	if err != nil {
		return err
	}
	first := p.GetFirstVersionId() == versionID
	if !foundVersion {
		if first {
			return fmt.Errorf("%w: pull request without its first version", reviewindex.ErrRecord)
		}
		return ErrNotRegistered
	}
	if first {
		versionKey, err := reviewindex.VersionKey(pullRequestID, versionID)
		if err != nil {
			return err
		}
		if !bytes.Equal(version.Key, versionKey) {
			return fmt.Errorf("%w: first version is an automatic one", reviewindex.ErrRecord)
		}
	}
	return nil
}

// decide returns the receipt of the request in e, an approval, a withdrawal, a merge or
// a merge cancellation, or commits e if there is none and check allows it. check uses reads too.
func (w *Writer) decide(ctx context.Context, a Actor, repoID string, snap manifest.Snapshot, marker string, e *margitv1.Entry, check func(context.Context) error, reads *ReviewReads) (ReviewReceipt, error) { //nolint:revive // argument-limit: as Approve.
	if err := checkVersion(repoID, snap); err != nil {
		return ReviewReceipt{}, err
	}

	// As in register, the entry could otherwise commit without its records.
	if err := w.CheckReview(repoID, snap.Manifest, marker); err != nil {
		return ReviewReceipt{}, fmt.Errorf("wal: decide in %s: %w", repoID, err)
	}

	// The forge computed this digest, and a receipt must not hold a wrong one.
	if b := mergeBinding(e); b != nil && !bytes.Equal(b.GetRequestDigest(), reviewdigest.Merge(b)) {
		return ReviewReceipt{}, fmt.Errorf("%w: the digest isn't that of the values", reviewindex.ErrBinding)
	}

	key, want, err := operation(e, a.AccountID, "")
	if err != nil {
		return ReviewReceipt{}, err
	}
	pctx, cancel := context.WithTimeout(ctx, CommitTimeout)
	defer cancel()
	rec, found, err := reads.Lookup(pctx, repoID, snap.Manifest, key)
	if err != nil {
		return ReviewReceipt{}, fmt.Errorf("wal: look up the receipt: %w", err)
	}
	if found {
		// An invalid receipt isn't an absent one.
		got, err := reviewindex.DecodeOperation(repoID, rec)
		if err != nil {
			return ReviewReceipt{}, fmt.Errorf("wal: look up the receipt: %w", err)
		}

		// The digest covers the kind, and the other kinds have none here.
		if !bytes.Equal(got.GetMerge().GetRequestDigest(), want.GetMerge().GetRequestDigest()) ||
			!bytes.Equal(got.GetApprove().GetRequestDigest(), want.GetApprove().GetRequestDigest()) ||
			!bytes.Equal(got.GetWithdraw().GetRequestDigest(), want.GetWithdraw().GetRequestDigest()) {
			return ReviewReceipt{}, ErrOperationReused
		}
		return ReviewReceipt{Seq: rec.Seq, Operation: got, Replayed: true}, nil
	}
	if err := check(pctx); err != nil {
		return ReviewReceipt{}, err
	}

	var next *margitv1.Manifest
	if p := e.GetPush(); p != nil {
		next, err = apply(snap.Manifest, p.GetUpdates())
	} else {
		next, err = nextManifest(snap.Manifest)
	}
	if err != nil {
		return ReviewReceipt{}, err
	}
	start := w.now()
	entryKey := newEntryKey(repoID, next.GetSeq(), start)
	if _, err := w.commitEntryAt(ctx, a, repoID, snap, next, start, e, entryKey, &reads.reviewReads); err != nil {
		return ReviewReceipt{}, err
	}
	_, op, err := operation(e, a.AccountID, entryKey)
	if err != nil {
		return ReviewReceipt{}, err
	}
	return ReviewReceipt{Seq: e.GetSeq(), Operation: op}, nil
}

// operation returns the key and the value of the receipt of e, an approval or a
// withdrawal by accountID, a merge or a merge cancellation. entryKey is the key of e.
func operation(e *margitv1.Entry, accountID, entryKey string) ([]byte, *margitv1.ReviewOperation, error) {
	op := &margitv1.ReviewOperation{Outcome: margitv1.ReviewOutcome_REVIEW_OUTCOME_COMMITTED, EntryKey: entryKey}
	if b := mergeBinding(e); b != nil {
		op.Merge = b
		if e.GetCancelMerge() != nil {
			op.Outcome = margitv1.ReviewOutcome_REVIEW_OUTCOME_CANCELLED //nolint:misspell // the spelling of ADR 0087
		}

		// Both have the same key, so whichever commits first stops the other.
		key, err := reviewindex.ForgeOperationKey(b.GetForgeClientId(), b.GetOperationId())
		return key, op, err
	}
	var id string
	if a := e.GetApprove(); a != nil {
		id = a.GetOperationId()
		op.Approve = &margitv1.ApproveOperation{
			RequestDigest: a.GetRequestDigest(), PullRequestId: a.GetPullRequestId(), VersionId: a.GetVersionId(),
			Approval: a.GetApproval(),
		}
	} else {
		r := e.GetWithdraw()
		id = r.GetOperationId()
		op.Withdraw = &margitv1.WithdrawOperation{
			RequestDigest: r.GetRequestDigest(), PullRequestId: r.GetPullRequestId(), VersionId: r.GetVersionId(),
			ReviewerAccountId: r.GetReviewerAccountId(), Withdrawal: r.GetWithdrawal(),
		}
	}
	key, err := reviewindex.AccountOperationKey(accountID, id)
	return key, op, err
}

// decisionRecords returns the record of the approval or withdrawal in e, or of the
// branch that the merge in e moves, and its receipt. A merge cancellation has only a
// receipt. entryKey is the key that e will have.
func decisionRecords(e *margitv1.Entry, entryKey string) ([]reviewindex.Record, error) {
	key, op, err := operation(e, e.GetActorAccountId(), entryKey)
	if err != nil {
		return nil, err
	}
	receipt, err := reviewindex.OperationRecord(e.GetRepoId(), key, e.GetSeq(), op)
	if err != nil {
		return nil, err
	}

	var decision reviewindex.Record
	switch {
	case e.GetCancelMerge() != nil:
		return []reviewindex.Record{receipt}, nil
	case e.GetPush() != nil:
		decision.Seq = e.GetSeq()
		decision.Key, err = reviewindex.RefKey(e.GetPush().GetMerge().GetTargetRef())
	case e.GetApprove() != nil:
		a := e.GetApprove()
		decision, err = reviewindex.ApprovalRecord(a.GetPullRequestId(), a.GetVersionId(), e.GetActorAccountId(), e.GetSeq(), a.GetApproval())
	default:
		r := e.GetWithdraw()
		decision, err = reviewindex.WithdrawalRecord(r.GetPullRequestId(), r.GetVersionId(), r.GetReviewerAccountId(), e.GetSeq(), r.GetWithdrawal())
	}
	if err != nil {
		return nil, err
	}
	return []reviewindex.Record{decision, receipt}, nil
}
