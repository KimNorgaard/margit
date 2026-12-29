package pulls

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

var (
	errMergeCanceled = &refusal{http.StatusConflict, "the merge was canceled, so a new merge needs a new Idempotency-Key"}
	errMergePending  = &refusal{http.StatusServiceUnavailable, "the merge is pending, so send the same request again later"}
)

// mergePull is the merge route of the API.
//
// Only the request that made the reservation sends the merge, and it sends it once. A
// retry never does, even if the first request stopped before its send, because nothing
// records whether it did.
func (h *handler) mergePull(r *http.Request, c call) (int, any, error) {
	ctx := r.Context()
	start := time.Now()
	op, fresh, err := h.reserveMerge(r, c)
	if err != nil {
		err = mergeRefusal(err)
		observeRequest(ctx, start, refusedResult(err))
		return 0, nil, err
	}
	result := resultReplayed
	if fresh {
		op.State = h.submitMerge(ctx, c, op)
		result = mergeResult(op.State)
	}
	pr, err := c.merged(ctx, h.db, op)

	// The caller doesn't learn the outcome then. SettleMerge has reported it.
	if err != nil && !errors.Is(err, errMergeCanceled) && !errors.Is(err, errMergePending) {
		result = resultError
	}
	observeRequest(ctx, start, result)
	return http.StatusOK, body(pr), err
}

// mergeRefusal gives the errors of reserveMerge that have no status one. Nothing was
// reserved after any of them, and the key is still free.
func mergeRefusal(err error) error {
	switch {
	case errors.Is(err, ErrUnregistered):
		return &refusal{http.StatusUnprocessableEntity, "the version isn't registered in storage, so it can't be merged"}
	case errors.Is(err, ErrBindingTooLarge):
		return &refusal{http.StatusUnprocessableEntity, "the values of this merge are too large for storage"}
	case errors.Is(err, ErrRegistrationUnconfirmed):
		return &refusal{http.StatusConflict, "storage doesn't confirm the registration of the version, so it can't be merged now"}
	}
	return err
}

// submitMerge sends the merge of op, which this request reserved, and records the
// outcome in the receipt. It returns the state of op after that, which is still pending
// if there is no receipt or its outcome couldn't be recorded.
//
// A refusal by storage also leaves it pending. It proves only that the refused request
// committed nothing, and a proxy can have delivered the merge twice
// (docs/adr/0107-merge-manifest-cap.md#refusal-and-retries).
func (h *handler) submitMerge(ctx context.Context, c call, op MergeOperation) string {
	got, err := c.client.SubmitMerge(ctx, op.Org, op.Repo, h.forgeCredential, op.Binding)
	if err != nil {
		err = fmt.Errorf("%w: %w", errNoReceipt, err)
	} else if err = SettleMerge(ctx, h.db, *got); err == nil {
		return string(got.Outcome)
	}

	// As in MergeRecovery, the log names no merge and quotes no error.
	h.log.WarnContext(ctx, "submit merge", "error", recoveryError(err))
	return statePending
}

// merged returns the pull request of op if op is committed, and otherwise a refusal. A
// merged pull request never changes its version or state, so a retry gets the same ones.
func (c call) merged(ctx context.Context, db *sql.DB, op MergeOperation) (PullRequest, error) {
	b := op.Binding
	switch op.State {
	case string(storageapiv1.Committed):
		pr, err := Get(ctx, db, b.RepositoryId, b.PullRequestId)
		return c.created(ctx, b.RepositoryId, pr, err)
	case string(storageapiv1.Cancelled): //nolint:misspell // The receipt's spelling.
		if err := c.checkRead(ctx, b.RepositoryId); err != nil {
			return PullRequest{}, err
		}
		return PullRequest{}, errMergeCanceled
	}

	// Not a 2xx, because a client keeps the request until it has the outcome
	// (docs/adr/0099-forge-writes-after-restore.md#outstanding-requests).
	return PullRequest{}, errMergePending
}
