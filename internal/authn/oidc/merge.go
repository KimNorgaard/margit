package oidc

import (
	"context"
	"fmt"
	"net/http"
	"time"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	// mergeCookie holds the confirmation of one merge. It isn't reviewCookie, so
	// neither sign-in replaces the confirmation of the other.
	mergeCookie = "__Host-margit-review-merge"

	// mergeConfirmPath is the page on which the person confirms the merge. No handler
	// serves it yet.
	mergeConfirmPath = "/-/review/merge/confirm"
)

// MergeConfig completes a sign-in for a merge. Every field is required. The callback
// calls CheckAccess, Covers and Issue in this order, each at most once for a sign-in.
// See docs/adr/0092-browser-merge.md and docs/adr/0109-review-grant-event.md.
type MergeConfig struct {
	// OpenLogin checks a cookie value from HandlerConfig.SealMergeLogin, and the
	// deadline of its ticket. It must refuse every other login state.
	OpenLogin func(string) (*margitv1.LoginState, error)

	// CheckAccess checks that the person may merge in the repository of mt. It has the
	// arguments, the place and the errors of ApprovalConfig.LatestWithdrawal.
	CheckAccess func(ctx context.Context, c Claims, issued time.Time, mt *margitv1.MergeTicket) error

	// Covers reports whether the forge client may still act on the repository.
	Covers func(clientID, repoID string) bool

	// Issue makes the confirmation of mt by subject, and records one ReviewGrant event
	// that expires at the deadline. It returns the cookie value and its token ID. Its
	// errors are like those of an Issuer, and a passed deadline is ErrInvalid.
	Issue func(ctx context.Context, mt *margitv1.MergeTicket, subject string) (cookie, id string, err error)
}

// merge ends a sign-in for the merge in mt by id, whom the account policy has admitted.
// It sets the confirmation cookie and redirects to the page. It issues no access token,
// and doesn't compare the person with the one in the request digest, which only the page
// can compute.
func (h *handler) merge(w http.ResponseWriter, r *http.Request, mt *margitv1.MergeTicket, id Identity) {
	if err := h.Merges.CheckAccess(r.Context(), id.Claims, id.Login.IDTokenIssued, mt); err != nil {
		h.refusePage(w, r, loginStatus(err), err)
		return
	}
	if !h.Merges.Covers(mt.GetForgeClientId(), mt.GetRepoId()) {
		err := fmt.Errorf("%w: the forge client doesn't cover it", ErrNoAccess)
		h.refusePage(w, r, loginStatus(err), err)
		return
	}
	cookie, tokenID, err := h.Merges.Issue(r.Context(), mt, id.Claims.Subject)
	if err != nil {
		h.refusePage(w, r, loginStatus(err), err)
		return
	}
	if err := h.Provider.confirm(r.Context(), id.Login, tokenID); err != nil {
		h.refusePage(w, r, loginStatus(err), err)
		return
	}
	h.Log.InfoContext(r.Context(), "authorized a sign-in for a merge", "subject", id.Claims.Subject, "token_id", tokenID)

	// The audit write, the account check and the log write take time, so nothing that
	// can block may come after this check.
	left := mt.GetDeadline().AsTime().Sub(h.Now())
	if left <= 0 {
		err := fmt.Errorf("%w: merge deadline passed", ErrInvalid)
		h.refusePage(w, r, loginStatus(err), err)
		return
	}
	redirectWithConfirmation(w, r, mergeCookie, cookie, left, mergeConfirmPath)
}
