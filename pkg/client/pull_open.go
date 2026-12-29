package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"
)

var (
	// ErrRegistrationRefused means storage refused the registration and no
	// outstanding send can commit it. Another attempt needs a new key.
	ErrRegistrationRefused = errors.New("client: registration refused")

	// ErrRefreshSuperseded means a close, merge or refresh prevented publication
	// of this version. No retry can publish it.
	ErrRefreshSuperseded = errors.New("client: refresh superseded")

	// ErrOriginalLoginRequired comes with ErrOutcomeUnknown. Only the login
	// that started the registration can finish it.
	ErrOriginalLoginRequired = errors.New("client: registration needs the original login")
)

// OpenRequest names two distinct full branch refs in the repository from storage.
type OpenRequest struct {
	RepositoryID, Title, Description, SourceRef, TargetRef, Intent, IdempotencyKey string
}

// RefreshRequest names the version to replace, with the same fields as CloseRequest.
type RefreshRequest CloseRequest

// CheckOpen validates r and returns the exact JSON body for OpenPullRequest.
// The 16 KiB limit includes escapes. It makes no access check.
func CheckOpen(org, repo string, r OpenRequest) ([]byte, error) {
	_, b, err := prepareOpen(org, repo, r)
	return b, err
}

// CheckRefresh validates r and returns the exact JSON body for RefreshPullRequest.
// It makes no access check.
func CheckRefresh(org, repo string, r RefreshRequest) ([]byte, error) {
	_, b, err := prepareVersion(org, repo, "/versions", CloseRequest(r))
	return b, err
}

func prepareOpen(org, repo string, r OpenRequest) (string, []byte, error) {
	const limit = 16 << 10
	headers := writeHeaders{r.Intent, r.IdempotencyKey}
	if !headers.valid() || !ulidForm.MatchString(r.RepositoryID) || r.SourceRef == r.TargetRef ||
		r.Title == "" || len(r.Title) > 256*utf8.UTFMax || !utf8.ValidString(r.Title) || utf8.RuneCountInString(r.Title) > 256 || strings.ContainsRune(r.Title, 0) ||
		len(r.Description) > limit || !utf8.ValidString(r.Description) || strings.ContainsRune(r.Description, 0) {
		return "", nil, ErrForgeRequest
	}
	for _, ref := range []string{r.SourceRef, r.TargetRef} {
		if !pullBranch(ref) || !utf8.ValidString(ref) || badRefName.MatchString(ref) {
			return "", nil, ErrForgeRequest
		}
	}
	path, err := forgePathFor(org, repo, "/pulls")
	if err != nil {
		return "", nil, err
	}
	body, err := json.Marshal(struct {
		Title       string `json:"title"`
		Description string `json:"description,omitempty"`
		SourceRef   string `json:"source_ref"`
		TargetRef   string `json:"target_ref"`
	}{r.Title, r.Description, r.SourceRef, r.TargetRef})
	if err != nil || len(body) > limit {
		return "", nil, ErrForgeRequest
	}
	return path, body, nil
}

// OpenPullRequest sends r once with no deadline of its own. Follow AddComment's
// rules for intent, confirmation, saving (with CheckOpen) and retries.
// Check ErrOutcomeUnknown first, including on ErrOriginalLoginRequired and
// comparison failures (422). ErrRegistrationRefused settles even an earlier
// send with this key, but cannot rule out a change lost in a restore.
func (f *Forge) OpenPullRequest(ctx context.Context, org, repo string, r OpenRequest) (*PullRequest, error) {
	path, body, err := prepareOpen(org, repo, r)
	if err != nil {
		return nil, err
	}
	status, b, err := f.sendWrite(ctx, http.MethodPost, path, writeHeaders{r.Intent, r.IdempotencyKey}, body)
	if err != nil {
		return nil, err
	}
	return openAnswer(status, b, r)
}

// RefreshPullRequest follows OpenPullRequest's rules with CheckRefresh and
// ClosePullRequest's version and state refusals. ErrRefreshSuperseded settles
// the key like ErrRegistrationRefused. A replay returns the version originally
// published, even after another refresh.
func (f *Forge) RefreshPullRequest(ctx context.Context, org, repo string, r RefreshRequest) (*PullRequest, error) {
	path, body, err := prepareVersion(org, repo, "/versions", CloseRequest(r))
	if err != nil {
		return nil, err
	}
	status, b, err := f.sendWrite(ctx, http.MethodPost, path, writeHeaders{r.Intent, r.IdempotencyKey}, body)
	if err != nil {
		return nil, err
	}
	return refreshAnswer(status, b, r)
}

func openAnswer(status int, b []byte, r OpenRequest) (*PullRequest, error) {
	if status != http.StatusCreated {
		return nil, publicationFailure(status, writeMessage(b), false)
	}
	p := changedPull(b, r.RepositoryID, "")
	// On replay only the description fields can have changed (ADR 0105).
	if p == nil || p.State != pullOpen || p.Title != r.Title || p.Version.SourceRef != r.SourceRef ||
		p.Version.TargetRef != r.TargetRef || p.DescriptionRevision == 1 && *p.Description != r.Description {
		return nil, fmt.Errorf("%w: %w: %w", ErrOutcomeUnknown, errForgeResponse, statusError(status, nil))
	}
	return p, nil
}

func refreshAnswer(status int, b []byte, r RefreshRequest) (*PullRequest, error) {
	if status != http.StatusCreated {
		return nil, publicationFailure(status, writeMessage(b), true)
	}
	p := changedPull(b, r.RepositoryID, r.PullRequestID)
	// The tips can be unchanged. Only the version ID must be new.
	if p == nil || p.State != pullOpen || p.Version.ID == r.VersionID || badRefName.MatchString(p.Version.SourceRef) || badRefName.MatchString(p.Version.TargetRef) {
		return nil, fmt.Errorf("%w: %w: %w", ErrOutcomeUnknown, errForgeResponse, statusError(status, nil))
	}
	return p, nil
}

func publicationFailure(status int, message string, refresh bool) error {
	if status == http.StatusConflict {
		e := statusError(status, nil)
		switch message {
		case "storage refused to register the version, so a new request needs a new Idempotency-Key":
			return fmt.Errorf("%w: %w", ErrRegistrationRefused, e)
		case "another login of this account started the request, and only that login can finish it":
			return fmt.Errorf("%w: %w: %w", ErrOutcomeUnknown, ErrOriginalLoginRequired, e)
		case "the pull request was closed, merged or refreshed before the new version was published":
			if refresh {
				return fmt.Errorf("%w: %w", ErrRefreshSuperseded, e)
			}
		}
	}
	if refresh {
		return versionFailure(status, message)
	}
	return writeFailure(status, message)
}
