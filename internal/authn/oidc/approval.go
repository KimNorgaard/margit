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

// ErrNoAccess means that the repository of an approval is missing, has another ID
// or isn't open to the person. The reply doesn't say which.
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

// openLogin opens the login cookie, and reports whether it is of a sign-in for an
// approval. That needs Approvals.
func (h *handler) openLogin(v string) (ls *margitv1.LoginState, approval bool, err error) {
	ls, err = h.OpenLogin(v)
	if err == nil || h.Approvals == nil {
		return ls, false, err
	}
	ls, approvalErr := h.Approvals.OpenLogin(v)
	if approvalErr != nil {
		return nil, false, fmt.Errorf("%w, and as a sign-in for an approval: %w", err, approvalErr)
	}
	return ls, true, nil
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

	// The redirect comes from the IdP, and a browser may leave out a Strict cookie
	// after a cross-site one.
	http.SetCookie(w, &http.Cookie{
		Name: reviewCookie, Value: cookie, Path: "/", MaxAge: int(reviewLifetime.Seconds()),
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, confirmPath, http.StatusSeeOther)
}
