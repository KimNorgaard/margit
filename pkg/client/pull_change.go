package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"unicode/utf8"
)

var (
	// ErrVersionChanged means the requested version isn't current.
	ErrVersionChanged = errors.New("client: pull request version changed")

	// ErrNotOpener means the caller didn't open the pull request.
	ErrNotOpener = errors.New("client: only the opener can edit the description")

	// ErrDescriptionChanged means the submitted revision isn't current.
	ErrDescriptionChanged = errors.New("client: description changed")
)

// CloseRequest names the version to close and the repository ID from storage.
type CloseRequest struct {
	RepositoryID, PullRequestID, VersionID, Intent, IdempotencyKey string
}

// EditRequest replaces the whole description, even with empty text.
// DescriptionRevision is the revision edited from, RepositoryID the ID from storage.
type EditRequest struct {
	RepositoryID, PullRequestID, Description, Intent, IdempotencyKey string
	DescriptionRevision                                              int64
}

// CheckClose validates r and returns the exact JSON body for ClosePullRequest.
// It makes no access check.
func CheckClose(org, repo string, r CloseRequest) ([]byte, error) {
	_, b, err := prepareVersion(org, repo, "/close", r)
	return b, err
}

// CheckEdit validates r and returns the exact JSON body for EditDescription.
// The 16 KiB limit includes escapes. It makes no access check.
func CheckEdit(org, repo string, r EditRequest) ([]byte, error) {
	_, b, err := prepareEdit(org, repo, r)
	return b, err
}

func (h writeHeaders) valid() bool {
	return forgeMACForm.MatchString(h.intent) && len(h.key) <= maxIdempotencyKey && visibleASCII(h.key)
}

func changePath(org, repo, repositoryID, pullID string, h writeHeaders) (string, error) {
	if !ulidForm.MatchString(repositoryID) || !ulidForm.MatchString(pullID) || !h.valid() {
		return "", ErrForgeRequest
	}
	return forgePathFor(org, repo, "/pulls/"+pullID)
}

func prepareVersion(org, repo, suffix string, r CloseRequest) (string, []byte, error) {
	if !ulidForm.MatchString(r.VersionID) {
		return "", nil, ErrForgeRequest
	}
	path, err := changePath(org, repo, r.RepositoryID, r.PullRequestID, writeHeaders{r.Intent, r.IdempotencyKey})
	if err != nil {
		return "", nil, err
	}
	return path + suffix, []byte(`{"version_id":"` + r.VersionID + `"}`), nil
}

func prepareEdit(org, repo string, r EditRequest) (string, []byte, error) {
	const limit = 16 << 10
	if r.DescriptionRevision < 1 || r.DescriptionRevision > math.MaxInt32 ||
		len(r.Description) > limit || !utf8.ValidString(r.Description) || strings.ContainsRune(r.Description, 0) {
		return "", nil, ErrForgeRequest
	}
	path, err := changePath(org, repo, r.RepositoryID, r.PullRequestID, writeHeaders{r.Intent, r.IdempotencyKey})
	if err != nil {
		return "", nil, err
	}
	b, err := json.Marshal(struct {
		Text     string `json:"description"`
		Revision int64  `json:"description_revision"`
	}{r.Description, r.DescriptionRevision})
	if err != nil || len(b) > limit {
		return "", nil, ErrForgeRequest
	}
	return path + "/description", b, nil
}

// ClosePullRequest sends r once with no deadline of its own. Follow AddComment's
// rules for intent, confirmation, saving (with CheckClose) and retries.
// Check ErrOutcomeUnknown first, including on ErrMergePending. Stop on
// ErrPullClosed, ErrPullMerged and ErrVersionChanged. These refusals don't
// settle an earlier send.
func (f *Forge) ClosePullRequest(ctx context.Context, org, repo string, r CloseRequest) (*PullRequest, error) {
	path, body, err := prepareVersion(org, repo, "/close", r)
	if err != nil {
		return nil, err
	}
	status, b, err := f.sendWrite(ctx, http.MethodPost, path, writeHeaders{r.Intent, r.IdempotencyKey}, body)
	if err != nil {
		return nil, err
	}
	return closeAnswer(status, b, r)
}

// EditDescription follows ClosePullRequest's rules with CheckEdit. Read the
// current description and revision before confirmation. Stop on ErrNotOpener,
// ErrDescriptionChanged or ErrWriteIntentStale. Never retry a stale edit. Read
// the description again and make a new edit with a fresh key (ADR 0105).
// A replay returns the original version with current state and description.
func (f *Forge) EditDescription(ctx context.Context, org, repo string, r EditRequest) (*PullRequest, error) {
	path, body, err := prepareEdit(org, repo, r)
	if err != nil {
		return nil, err
	}
	status, b, err := f.sendWrite(ctx, http.MethodPost, path, writeHeaders{r.Intent, r.IdempotencyKey}, body)
	if err != nil {
		return nil, err
	}
	return editAnswer(status, b, r)
}

// Only an opening has no pull request ID to match.
func changedPull(b []byte, repositoryID, pullID string) *PullRequest {
	var p PullRequest
	if len(b) > pullViewLimit || !decodePull(b, &p, pullPost) || p.RepositoryID != repositoryID || pullID != "" && p.ID != pullID {
		return nil
	}
	return &p
}

func closeAnswer(status int, b []byte, r CloseRequest) (*PullRequest, error) {
	if status == http.StatusOK {
		p := changedPull(b, r.RepositoryID, r.PullRequestID)
		if p == nil || p.State != "closed" || p.Version.ID != r.VersionID {
			return nil, fmt.Errorf("%w: %w: %w", ErrOutcomeUnknown, errForgeResponse, statusError(status, nil))
		}
		return p, nil
	}
	return nil, versionFailure(status, writeMessage(b))
}

const pendingMergeMessage = "a merge of the pull request is pending"

// A close and a refresh have the same preconditions on the current version.
// A merge handles pendingMergeMessage separately because it ends retries.
func versionFailure(status int, message string) error {
	if status == http.StatusConflict {
		e := statusError(status, nil)
		switch message {
		case "the pull request is already closed":
			return fmt.Errorf("%w: %w", ErrPullClosed, e)
		case "the pull request is already merged":
			return fmt.Errorf("%w: %w", ErrPullMerged, e)
		case "version_id is not the current version of the pull request":
			return fmt.Errorf("%w: %w", ErrVersionChanged, e)
		case pendingMergeMessage:
			return fmt.Errorf("%w: %w: %w", ErrOutcomeUnknown, ErrMergePending, e)
		}
	}
	return writeFailure(status, message)
}

func editAnswer(status int, b []byte, r EditRequest) (*PullRequest, error) {
	if status == http.StatusOK {
		p := changedPull(b, r.RepositoryID, r.PullRequestID)
		// Only a later edit can replace the text returned on replay (ADR 0105).
		if p == nil || p.DescriptionRevision <= r.DescriptionRevision ||
			p.DescriptionRevision == r.DescriptionRevision+1 && *p.Description != r.Description {
			return nil, fmt.Errorf("%w: %w: %w", ErrOutcomeUnknown, errForgeResponse, statusError(status, nil))
		}
		return p, nil
	}
	message := writeMessage(b)
	if status == http.StatusForbidden && message == "only the person who opened the pull request can edit its description" {
		return nil, fmt.Errorf("%w: %w", ErrNotOpener, statusError(status, nil))
	}
	if status == http.StatusConflict && message == "the description has changed" {
		return nil, fmt.Errorf("%w: %w", ErrDescriptionChanged, statusError(status, nil))
	}
	return nil, writeFailure(status, message)
}
