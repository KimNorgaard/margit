package oidc

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	// reviewCookie holds the confirmation of one approval.
	reviewCookie = "__Host-margit-review"

	// reviewLifetime matches token.ConfirmationLifetime, which
	// token.OpenConfirmation enforces.
	reviewLifetime = 30 * time.Minute

	// confirmPath is the page on which the person confirms the approval.
	confirmPath = "/-/review/confirm"
)

// ErrNoAccess means that the repository of an approval or a merge is missing, has
// another ID or isn't open to the person or, for a merge, to the forge client. The reply
// doesn't say which.
var ErrNoAccess = errors.New("oidc: no such repository, or no access to it")

// ApprovalConfig completes a sign-in for an approval. Every field is required. The
// callback calls LatestWithdrawal, then Issue, each at most once for a sign-in. See
// docs/adr/0091-browser-approval.md and docs/adr/0109-review-grant-event.md.
type ApprovalConfig struct {
	// OpenLogin checks a cookie value from HandlerConfig.SealApprovalLogin. It must
	// refuse the state of an ordinary login.
	OpenLogin func(string) (*margitv1.LoginState, error)

	// LatestWithdrawal checks that the person may approve a, and then returns the
	// WAL sequence of the latest withdrawal of their approval, or 0. It runs after
	// the account policy has admitted the login, and before any credential exists.
	// issued is the ID token's iat.
	//
	// An error that wraps ErrNoAccess refuses the sign-in for the repository, ErrRefused
	// for the person's account and ErrInvalid for a revoked subject. Any other error
	// means there is no decision. The error is logged, so it must not hold the subject
	// or an account ID.
	LatestWithdrawal func(ctx context.Context, c Claims, issued time.Time, a Approval) (uint64, error)

	// Issue completes rc, which holds the version, the subject and the latest
	// withdrawal, and records one ReviewGrant event. It returns the cookie value and
	// its token ID. Its errors are like those of an Issuer.
	Issue func(ctx context.Context, rc *margitv1.ReviewConfirmation) (cookie, id string, err error)
}

// purpose is what a sign-in ends in, as the error page names it. It is empty for an
// ordinary login.
type purpose string

const (
	purposeApproval purpose = "approval"
	purposeMerge    purpose = "merge"
)

// openLogin opens the login cookie, and returns the purpose of its sign-in. An approval
// needs Approvals, a merge needs Merges and SSH login keys need SSH.
func (h *handler) openLogin(v string) (*margitv1.LoginState, purpose, error) {
	ls, err := h.OpenLogin(v)
	if err == nil {
		return ls, "", nil
	}
	if h.Approvals != nil {
		ls, approvalErr := h.Approvals.OpenLogin(v)
		if approvalErr == nil {
			return ls, purposeApproval, nil
		}
		err = fmt.Errorf("%w, and as a sign-in for an approval: %w", err, approvalErr)
	}
	if h.Merges != nil {
		ls, mergeErr := h.Merges.OpenLogin(v)
		if mergeErr == nil {
			return ls, purposeMerge, nil
		}
		err = fmt.Errorf("%w, and as a sign-in for a merge: %w", err, mergeErr)
	}
	if h.SSH != nil {
		ls, sshErr := h.SSH.OpenLogin(v)
		if sshErr == nil {
			return ls, purposeSSH, nil
		}
		err = fmt.Errorf("%w, and as a sign-in for SSH login keys: %w", err, sshErr)
	}
	return nil, "", err
}

// approve ends a sign-in for the approval in ls by id, whom the account policy has
// admitted. It sets the confirmation cookie and redirects to the page. It issues no
// access token.
func (h *handler) approve(w http.ResponseWriter, r *http.Request, ls *margitv1.LoginState, id Identity) {
	latest, err := h.Approvals.LatestWithdrawal(r.Context(), id.Claims, id.Login.IDTokenIssued, Approval{
		Org:           ls.GetOrg(),
		Repo:          ls.GetRepo(),
		RepoID:        ls.GetRepoId(),
		PullRequestID: ls.GetPullRequestId(),
		VersionID:     ls.GetVersionId(),
	})
	if err != nil {
		h.refusePage(w, r, loginStatus(err), err)
		return
	}
	cookie, tokenID, err := h.Approvals.Issue(r.Context(), &margitv1.ReviewConfirmation{
		Org:                 ls.GetOrg(),
		Repo:                ls.GetRepo(),
		RepoId:              ls.GetRepoId(),
		PullRequestId:       ls.GetPullRequestId(),
		VersionId:           ls.GetVersionId(),
		LatestWithdrawalSeq: latest,
		Subject:             id.Claims.Subject,
	})
	if err != nil {
		h.refusePage(w, r, loginStatus(err), err)
		return
	}
	if err := h.Provider.confirm(r.Context(), id.Login, tokenID); err != nil {
		h.refusePage(w, r, loginStatus(err), err)
		return
	}
	h.Log.InfoContext(r.Context(), "signed in for an approval", "subject", id.Claims.Subject, "token_id", tokenID)

	redirectWithConfirmation(w, r, reviewCookie, cookie, reviewLifetime, confirmPath)
}

// redirectWithConfirmation sets the confirmation cookie name for lifetime, which is
// positive, and redirects to the page that reads it.
func redirectWithConfirmation(w http.ResponseWriter, r *http.Request, name, value string, lifetime time.Duration, path string) { //nolint:revive // argument-limit: the cookie and the page of one confirmation.
	// The redirect comes from the IdP, and a browser may leave out a Strict cookie
	// after a cross-site one. A Max-Age of 0 would be left out, so the seconds are
	// rounded up. The confirmation holds its exact end.
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: "/", MaxAge: int((lifetime + time.Second - 1) / time.Second),
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, path, http.StatusSeeOther)
}
