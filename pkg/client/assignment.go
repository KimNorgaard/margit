package client

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"regexp"
)

var (
	// ErrPullClosed means the pull request is closed.
	ErrPullClosed = errors.New("client: pull request closed")

	// ErrPullMerged means the pull request has already been merged.
	ErrPullMerged = errors.New("client: pull request merged")

	// ErrReviewerUnavailable means nobody with this handle can be assigned.
	ErrReviewerUnavailable = errors.New("client: reviewer unavailable")

	// ErrMergePending comes with ErrOutcomeUnknown. If the merge is canceled,
	// the same request with the same key can succeed.
	ErrMergePending = errors.New("client: merge pending")
)

var reviewerHandle = regexp.MustCompile(`^[a-z0-9_-]{1,64}$`)

// AssignmentRequest identifies a reviewer by their whole, canonical handle.
type AssignmentRequest struct {
	PullRequestID, Handle, Intent, IdempotencyKey string
}

// Assignment describes the original result, even if the assignment has since
// changed. Created is false if the person was already assigned.
type Assignment struct {
	Handle  string `json:"handle"`
	Created bool   `json:"-"`
}

// CheckAssignment validates r and returns the exact JSON body for AssignReviewer
// or, when remove is true, RemoveReviewer. It makes no access check.
func CheckAssignment(org, repo string, r AssignmentRequest, remove bool) ([]byte, error) {
	_, b, err := prepareAssignment(org, repo, r, remove)
	return b, err
}

func prepareAssignment(org, repo string, r AssignmentRequest, remove bool) (string, []byte, error) {
	if !ulidForm.MatchString(r.PullRequestID) || !reviewerHandle.MatchString(r.Handle) ||
		!forgeMACForm.MatchString(r.Intent) || len(r.IdempotencyKey) > maxIdempotencyKey || !visibleASCII(r.IdempotencyKey) {
		return "", nil, ErrForgeRequest
	}
	path, err := forgePathFor(org, repo, "/pulls/"+r.PullRequestID+"/reviewers")
	if err != nil {
		return "", nil, err
	}
	// The handle alphabet is safe in both a path segment and a JSON string.
	if remove {
		// A nonempty body with GetBody cleared prevents http.Transport replay.
		return path + "/" + r.Handle, []byte("{}"), nil
	}
	return path, []byte(`{"handle":"` + r.Handle + `"}`), nil
}

// AssignReviewer sends r once with no deadline of its own. Follow AddComment's
// rules for intent, confirmation, saving (with CheckAssignment) and retries.
// Check ErrOutcomeUnknown first, including on ErrMergePending. Stop on
// ErrPullClosed, ErrPullMerged and ErrReviewerUnavailable. As with a stale intent
// or a reused key, these refusals don't settle an earlier send.
func (f *Forge) AssignReviewer(ctx context.Context, org, repo string, r AssignmentRequest) (*Assignment, error) {
	return f.changeAssignment(ctx, org, repo, r, false)
}

// RemoveReviewer follows AssignReviewer's rules. The remote URL contains the
// private handle. Keep it out of logs. Even a 404 leaves the outcome unknown.
// A replay confirms the original removal, not the current state.
func (f *Forge) RemoveReviewer(ctx context.Context, org, repo string, r AssignmentRequest) error {
	_, err := f.changeAssignment(ctx, org, repo, r, true)
	return err
}

func (f *Forge) changeAssignment(ctx context.Context, org, repo string, r AssignmentRequest, remove bool) (*Assignment, error) {
	path, body, err := prepareAssignment(org, repo, r, remove)
	if err != nil {
		return nil, err
	}
	method := http.MethodPost
	if remove {
		method = http.MethodDelete
	}
	status, answer, err := f.sendWrite(ctx, method, path, writeHeaders{r.Intent, r.IdempotencyKey}, body)
	if err != nil {
		return nil, err
	}
	return assignmentAnswer(status, answer, r.Handle, remove)
}

func assignmentAnswer(status int, b []byte, handle string, remove bool) (*Assignment, error) {
	if remove && status == http.StatusNoContent && len(b) == 0 {
		return nil, nil
	}
	if !remove && (status == http.StatusOK || status == http.StatusCreated) {
		var out Assignment
		if len(b) > pullViewLimit || json.Unmarshal(b, &out, json.RejectUnknownMembers(true)) != nil || out.Handle != handle {
			return nil, fmt.Errorf("%w: %w: %w", ErrOutcomeUnknown, errForgeResponse, statusError(status, nil))
		}
		out.Created = status == http.StatusCreated
		return &out, nil
	}
	message := writeMessage(b)
	e := statusError(status, nil)
	if status == http.StatusConflict {
		switch message {
		case "the pull request is closed":
			return nil, fmt.Errorf("%w: %w", ErrPullClosed, e)
		case "the pull request is already merged":
			return nil, fmt.Errorf("%w: %w", ErrPullMerged, e)
		case "a merge of the pull request is pending":
			return nil, fmt.Errorf("%w: %w: %w", ErrOutcomeUnknown, ErrMergePending, e)
		}
	}
	if !remove && status == http.StatusUnprocessableEntity && message == "nobody with this handle can be assigned" {
		return nil, fmt.Errorf("%w: %w", ErrReviewerUnavailable, e)
	}
	return nil, writeFailure(status, message)
}
