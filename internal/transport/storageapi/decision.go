package storageapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// Error codes of the routes that approve and withdraw, besides those they share with
// the routes that register.
const (
	decisionRefused  = "decision_refused"
	decisionConflict = "decision_conflict"
	operationReused  = "operation_reused"
)

// approve approves a registered version as the caller. See
// docs/adr/0086-approval-attestations.md.
func (h *handler) approve(w http.ResponseWriter, r *http.Request, c *call) {
	var req storageapiv1.ApproveRequest
	if !h.hasReviewer(w, r, c) || !h.decode(w, r, &req) || !h.validTarget(w, r, req.RepositoryId, req.Marker) {
		return
	}

	// The use case reads 0 as a statement that there is no withdrawal, so a request
	// that says nothing must not get that far.
	if req.LatestWithdrawalSeq == nil {
		h.error(w, r, http.StatusUnprocessableEntity, "latest_withdrawal_seq is required, and is 0 if there is no withdrawal")
		return
	}
	on := decide.Target{RepositoryID: req.RepositoryId, Marker: req.Marker}
	got, err := h.decider.Approve(r.Context(), h.decisionCaller(w, r, c), c.repoID, on, &margitv1.Approve{
		OperationId: req.OperationId, PullRequestId: r.PathValue("pull_request_id"), VersionId: r.PathValue("version_id"),
		SourceRef: req.SourceRefRaw, TargetRef: req.TargetRefRaw,
		SourceOid: req.SourceOid, TargetOid: req.TargetOid, MergeBase: req.MergeBase,
		LatestWithdrawalSeq: *req.LatestWithdrawalSeq,
	})
	h.decided(w, r, c, storageapiv1.ReviewReceipt{
		RepositoryId: req.RepositoryId, Marker: req.Marker, OperationId: req.OperationId,
		PullRequestId: r.PathValue("pull_request_id"), VersionId: r.PathValue("version_id"), ReviewerAccountId: c.accountID, Seq: got.Seq,
	}, err)
}

// withdraw withdraws the approval of a version by the caller or, for an admin, by
// anyone.
func (h *handler) withdraw(w http.ResponseWriter, r *http.Request, c *call) {
	var req storageapiv1.WithdrawRequest
	if !h.hasReviewer(w, r, c) || !h.decode(w, r, &req) || !h.validTarget(w, r, req.RepositoryId, req.Marker) {
		return
	}
	on := decide.Target{RepositoryID: req.RepositoryId, Marker: req.Marker}
	got, err := h.decider.Withdraw(r.Context(), h.decisionCaller(w, r, c), c.repoID, on, &margitv1.Withdraw{
		OperationId: req.OperationId, PullRequestId: r.PathValue("pull_request_id"), VersionId: r.PathValue("version_id"),
		ReviewerAccountId: req.ReviewerAccountId,
	})
	h.decided(w, r, c, storageapiv1.ReviewReceipt{
		RepositoryId: req.RepositoryId, Marker: req.Marker, OperationId: req.OperationId,
		PullRequestId: r.PathValue("pull_request_id"), VersionId: r.PathValue("version_id"), ReviewerAccountId: req.ReviewerAccountId, Seq: got.Seq,
	}, err)
}

// hasReviewer checks that authentication found a human account for the caller. It
// answers the request and returns false if not.
func (h *handler) hasReviewer(w http.ResponseWriter, r *http.Request, c *call) bool {
	if c.accountID == "" {
		h.forbidden(w, r, c)
		return false
	}
	return true
}

// decisionCaller returns who decides, with the checks of readmit.
func (h *handler) decisionCaller(w http.ResponseWriter, r *http.Request, c *call) decide.Caller {
	return decide.Caller{Actor: c.actor(r), Authorize: func(ctx context.Context, act authz.Action) (wal.Actor, error) {
		return h.readmit(ctx, w, r, c, act, decisionRefused)
	}}
}

// decided answers the result of an approval or a withdrawal. receipt is the answer if
// err is nil. The request digest covers all of it except the sequence, so it also
// describes the request that a replay repeats.
func (h *handler) decided(w http.ResponseWriter, r *http.Request, c *call, receipt storageapiv1.ReviewReceipt, err error) {
	switch {
	case err == nil:
		h.write(w, r, http.StatusOK, &receipt)
	case errors.Is(err, errAnswered):

	// It can wrap the error of its read-back, so it comes before every other outcome.
	case errors.Is(err, wal.ErrUnknownOutcome):
		h.Log.WarnContext(r.Context(), "storage api: outcome unknown", "route", r.Pattern, "repo", c.repoID, "error", err)
		h.errorCode(w, r, http.StatusServiceUnavailable, outcomeUnknown, "the outcome is unknown, send the same request again")
	case errors.Is(err, decide.ErrOtherCaller), errors.Is(err, decide.ErrNoAccount), errors.Is(err, decide.ErrNoIssueTime):
		h.forbidden(w, r, c)
	case errors.Is(err, decide.ErrInvalid):
		h.error(w, r, http.StatusUnprocessableEntity, "the IDs must be ULIDs, and in an approval the refs two different full branch names of at most 1000 bytes, and the commits 40-character object IDs")
	case errors.Is(err, wal.ErrNotRegistered):
		h.errorCode(w, r, http.StatusNotFound, notRegistered, "the version is not registered")
	case errors.Is(err, decide.ErrOtherRepository):
		h.errorCode(w, r, http.StatusConflict, decisionRefused, otherRepository)
	case errors.Is(err, reviewindex.ErrApprovalRefused):
		h.errorCode(w, r, http.StatusConflict, decisionRefused, err.Error())
	case errors.Is(err, wal.ErrReviewUnavailable):
		// The cause can be the pod's marker file, which only the operator can fix.
		h.Log.WarnContext(r.Context(), "storage api: review unavailable", "route", r.Pattern, "repo", c.repoID, "error", err)
		h.errorCode(w, r, http.StatusConflict, decisionRefused, reviewUnavailable)
	case errors.Is(err, wal.ErrOperationReused):
		h.errorCode(w, r, http.StatusConflict, operationReused, "the operation ID was used for another request")
	case errors.Is(err, wal.ErrManifestTooLarge):
		h.errorCode(w, r, http.StatusConflict, manifestTooLarge, "the approval would grow the repository's manifest past 2 MiB")
	case errors.Is(err, wal.ErrConflict):
		h.errorCode(w, r, http.StatusConflict, decisionConflict, "the repository changed during the request, try again")
	case errors.Is(err, errBusy):
		h.Log.WarnContext(r.Context(), "storage api: approval refused, no free read slot", "route", r.Pattern, "repo", c.repoID)
		h.busy(w, r, "too many reads on this server, try again later")
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, wal.ErrCommitDelay):
		h.Log.WarnContext(r.Context(), "storage api: decision timed out", "route", r.Pattern, "repo", c.repoID, "error", err)
		h.error(w, r, http.StatusServiceUnavailable, "the request took too long, try again")
	default:
		h.fail(w, r, err)
	}
}
