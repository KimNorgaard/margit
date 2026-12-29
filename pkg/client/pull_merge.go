package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
)

var (
	// ErrMergeCanceled means the forge recorded a cancellation receipt for this key.
	ErrMergeCanceled = errors.New("client: merge canceled")

	// ErrOtherMergePending stops this merge request. A different key has the reservation.
	ErrOtherMergePending = errors.New("client: another merge is pending")

	// ErrRegistrationUnconfirmed means storage didn't confirm the version's registration.
	ErrRegistrationUnconfirmed = errors.New("client: registration unconfirmed")

	// ErrVersionUnregistered means the version was published without registration.
	ErrVersionUnregistered = errors.New("client: version not registered")

	// ErrMergeTooLarge means the merge binding is too large for storage.
	ErrMergeTooLarge = errors.New("client: merge binding too large")
)

// MergeRequest names the version to merge, with the same fields as CloseRequest.
type MergeRequest CloseRequest

// CheckMerge validates r and returns the exact JSON body for MergePullRequest.
// It makes no access or mergeability check.
func CheckMerge(org, repo string, r MergeRequest) ([]byte, error) {
	_, b, err := prepareVersion(org, repo, "/merge", CloseRequest(r))
	return b, err
}

// MergePullRequest sends r once with no deadline of its own. Follow AddComment's
// rules for intent, confirmation, saving (with CheckMerge) and retries.
// Check ErrOutcomeUnknown first. Keep the request on any 503, even after a
// refusal by storage. A retry of a reservation asks for the outcome (Spec 14
// section 6.23). After ErrWriteIntentStale follow section 5.1. On every other
// recognized refusal stop and use fresh confirmation and a new key for another
// merge. Only ErrMergeCanceled settles an earlier send with this key, and it
// cannot rule out a change lost in a restore.
func (f *Forge) MergePullRequest(ctx context.Context, org, repo string, r MergeRequest) (*PullRequest, error) {
	path, body, err := prepareVersion(org, repo, "/merge", CloseRequest(r))
	if err != nil {
		return nil, err
	}
	status, b, err := f.sendWrite(ctx, http.MethodPost, path, writeHeaders{r.Intent, r.IdempotencyKey}, body)
	if err != nil {
		return nil, err
	}
	return mergeAnswer(status, b, r)
}

func mergeAnswer(status int, b []byte, r MergeRequest) (*PullRequest, error) {
	if status == http.StatusOK {
		p := changedPull(b, r.RepositoryID, r.PullRequestID)
		// Storage only commits a fast-forward of a registered version.
		if p == nil || p.State != "merged" || p.Version.ID != r.VersionID || !p.IndependentReviewEligible ||
			p.Version.TargetOID != p.Version.MergeBaseOID || p.Version.TargetOID == p.Version.SourceOID ||
			badRefName.MatchString(p.Version.SourceRef) || badRefName.MatchString(p.Version.TargetRef) {
			return nil, fmt.Errorf("%w: %w: %w", ErrOutcomeUnknown, errForgeResponse, statusError(status, nil))
		}
		return p, nil
	}
	message := writeMessage(b)
	e := statusError(status, nil)
	switch status {
	case http.StatusConflict:
		switch message {
		case pendingMergeMessage:
			return nil, fmt.Errorf("%w: %w", ErrOtherMergePending, e)
		case "the merge was canceled, so a new merge needs a new Idempotency-Key":
			return nil, fmt.Errorf("%w: %w", ErrMergeCanceled, e)
		case "storage doesn't confirm the registration of the version, so it can't be merged now":
			return nil, fmt.Errorf("%w: %w", ErrRegistrationUnconfirmed, e)
		}
	case http.StatusUnprocessableEntity:
		switch message {
		case "the version isn't registered in storage, so it can't be merged":
			return nil, fmt.Errorf("%w: %w", ErrVersionUnregistered, e)
		case "the values of this merge are too large for storage":
			return nil, fmt.Errorf("%w: %w", ErrMergeTooLarge, e)
		}
	}
	return nil, versionFailure(status, message)
}
