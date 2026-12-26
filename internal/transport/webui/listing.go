package webui

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	actionList     = "list"
	actionWithdraw = "withdraw"
)

var (
	errListing       = errors.New("webui: reviewer listing unavailable")
	errListingDenied = errors.New("webui: no write access for the reviewer listing")
)

// ListingPost is a submitted form to list the visitor as a reviewer or to
// withdraw. Its strings come from the visitor.
type ListingPost struct {
	Org, Repo, IdempotencyKey string

	// Confirm and WriteAccess are those of CommentPost.
	Confirm     func(accountID, repositoryID string) error
	WriteAccess func(ctx context.Context) (repositoryID string, err error)
}

func listingURL(repo *storageapiv1.Repository) string {
	u := url.URL{Path: "/" + repo.Org + "/" + repo.Name + "/reviewers"}
	return u.String()
}

// requestListingURL returns the listing page of the repository that the path of
// r names.
func requestListingURL(r *http.Request) string {
	return listingURL(&storageapiv1.Repository{Org: r.PathValue("org"), Name: r.PathValue("repo")})
}

// newListingFormView returns the form of the listing page for action.
func newListingFormView(r *http.Request, action string, h retryHandle) *pullFormView {
	target := requestListingURL(r)
	if action == actionWithdraw {
		target += "/withdraw"
	}
	return &pullFormView{URL: target, Key: h.key, Context: h.context}
}

// reviewerListing shows the forms to list the visitor as a reviewer and to
// withdraw. It doesn't say whether the visitor is listed, because the API
// doesn't either.
func (h *handler) reviewerListing(ctx context.Context, r *http.Request) (*view, error) {
	if !h.signedIn {
		return nil, errSignIn
	}
	s, err := h.session(r)
	if err != nil {
		return nil, err
	}
	// The repository comes first, so a visitor who can't read it gets the same
	// answer as for a missing one.
	repo, err := h.client.GetRepo(ctx, r.PathValue("org"), r.PathValue("repo"))
	if err != nil {
		return nil, listingError(ctx, "read repository", err)
	}
	caller, err := h.client.VerifiedCaller(ctx)
	if err != nil {
		return nil, listingError(ctx, "read caller", err)
	}
	if caller.Kind != storageapiv1.Human || caller.AccountId == nil {
		return nil, errListingDenied
	}
	repositoryID, err := h.auth.Sessions.WriteAccess(ctx, s.id, s.digest, repo.Org, repo.Name)
	if err != nil {
		return nil, listingError(ctx, "check write access", err)
	}
	if repositoryID != repo.Id {
		return nil, fmt.Errorf("%w: the repository's name led to two repositories", errListing)
	}

	form := func(action string) *pullFormView {
		return newListingFormView(r, action, newRetryHandle(formUse{*caller.AccountId, repositoryID, action, ""}, ""))
	}
	return &view{
		Template: "listing", Title: "Reviewer listing · " + repo.Org + "/" + repo.Name, Org: repo.Org, Repo: repo.Name,
		ListForm: form(actionList), WithdrawForm: form(actionWithdraw),
	}, nil
}

// listingError maps an error from storage about the repository or the visitor.
// The text of a caller error can name the subject and the account, and other
// errors quote storage, so the text is left out.
func listingError(ctx context.Context, step string, err error) error {
	code := statusCode(err)
	switch {
	case code == http.StatusUnauthorized:
		return errSession
	case errors.Is(err, client.ErrWriteDenied), step == "read caller" && code == http.StatusForbidden:
		return errListingDenied
	case step == "read repository" && (errors.Is(err, client.ErrName) || code == http.StatusForbidden || code == http.StatusNotFound || code == http.StatusUnprocessableEntity):
		return errNotFound
	}
	return fmt.Errorf("%w: %s: status %d, timeout %t", errListing, step, code, ctx.Err() != nil)
}

// postListing lists the visitor as a reviewer or renews the listing.
func (h *handler) postListing(w http.ResponseWriter, r *http.Request) {
	h.changeListing(w, r, actionList, h.auth.ListReviewer)
}

// postWithdrawal withdraws the visitor's listing.
func (h *handler) postWithdrawal(w http.ResponseWriter, r *http.Request) {
	h.changeListing(w, r, actionWithdraw, h.auth.WithdrawReviewer)
}

func (h *handler) changeListing(w http.ResponseWriter, r *http.Request, action string, change func(context.Context, *client.Client, ListingPost) error) {
	if !h.auth.sameOrigin(r) {
		h.failListing(w, r, action, retryHandle{}, errFormOrigin)
		return
	}
	if !validRepoPath(r) {
		h.fail(w, r, errNotFound)
		return
	}

	// The body comes first, as in postComment.
	csrf, handle, err := readListingForm(w, r)
	if err == nil && action == actionList {
		// A stale form to opt in never comes back, whatever fails afterwards. After a
		// restore, or a withdrawal in another session, it could pass an old decision
		// for a new one.
		if err = h.checkFormToken(r, csrf); err != nil {
			handle = retryHandle{}
		}
	}
	if err == nil {
		err = h.submit(r, submission{csrf, handle, action, nil}, func(ctx context.Context, c *client.Client, a formAccess) error {
			return change(ctx, c, ListingPost{
				Org: r.PathValue("org"), Repo: r.PathValue("repo"), IdempotencyKey: handle.key,
				Confirm: a.confirm, WriteAccess: a.writeAccess,
			})
		})
	}
	if err != nil {
		h.failListing(w, r, action, handle, err)
		return
	}
	redirect(w, requestListingURL(r))
}

// validRepoPath reports whether the path of r can name a repository.
func validRepoPath(r *http.Request) bool {
	org, repo := r.PathValue("org"), r.PathValue("repo")
	return orgName.MatchString(org) && org != reservedOrg &&
		repoName.MatchString(repo) && !strings.HasSuffix(repo, ".git")
}

// readListingForm reads the body of a form of the listing page, as readCloseForm
// does. The form has no version ID.
func readListingForm(w http.ResponseWriter, r *http.Request) (csrf string, handle retryHandle, err error) {
	if err := parseForm(w, r); err != nil {
		return "", retryHandle{}, err
	}
	return readUnversionedHandle(r)
}

// checkFormToken compares a form token with the request's cookie, without asking
// storage about the session.
func (h *handler) checkFormToken(r *http.Request, csrf string) error {
	s, err := h.session(r)
	switch {
	case err != nil:
		return err
	case s == nil:
		return errSession
	case !h.auth.validToken(s, csrf):
		return errStaleForm
	}
	return nil
}

// failListing answers a refused or failed form of the listing page. The page
// offers the form again with handle, unless the handle is empty or useless. It
// links to the listing page, whose forms make a new decision, except after a
// request from another site.
func (h *handler) failListing(w http.ResponseWriter, r *http.Request, action string, handle retryHandle, err error) {
	keep := keepsHandle(handle, listingStatus(err), err)
	status, v := listingFailure(action, keep, err)
	if !errors.Is(err, errFormOrigin) {
		v.Listing = requestListingURL(r)
	}

	// The page after a stale form to opt in has no form at all, as ADR 0095
	// requires, so not even the one to sign out.
	v.NoForms = action == actionList && errors.Is(err, errStaleForm)
	switch {
	case keep && action == actionList:
		v.ListForm = newListingFormView(r, action, handle)
	case keep:
		v.WithdrawForm = newListingFormView(r, action, handle)
	}
	h.failForm(w, r, formFailure{form: action + " reviewer", status: status, view: v}, err)
}

// listingStatus returns the status of the page for an error of changeListing or
// changeReviewer.
func listingStatus(err error) int {
	switch {
	case errors.Is(err, errFormOrigin), errors.Is(err, errOtherForm), errors.Is(err, errStaleForm):
		return http.StatusForbidden
	case errors.Is(err, errForm):
		return http.StatusBadRequest
	case errors.Is(err, errFormTooLarge):
		return http.StatusRequestEntityTooLarge
	case errors.Is(err, errSession):
		return http.StatusUnauthorized
	case errors.Is(err, errBusy), errors.Is(err, errUnavailable):
		// errUnavailable can wrap a status that is about the forge's own secret.
		return http.StatusServiceUnavailable
	}
	switch code := statusCode(err); code {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusConflict,
		http.StatusUnprocessableEntity, http.StatusTooManyRequests:
		return code
	}
	return http.StatusServiceUnavailable
}

// listingFailure returns the status and the page for an error of changeListing.
// again says that the page offers the form again. Where the change may have been
// made, also by an earlier attempt, the page says so. It speaks of what attempts
// did and never of the listing now, because the visitor can have made the
// opposite decision since, which a retry doesn't change.
func listingFailure(action string, again bool, err error) (int, *view) {
	nothing, maybe := "This attempt didn't list you or renew your listing.", " An attempt with this form may have listed you or renewed your listing."
	retry := " Sending this form again repeats the same request. If an earlier attempt worked, the retry changes nothing, so it doesn't undo a later withdrawal. To list yourself or renew now, open the reviewer listing and use the form there."
	if action == actionWithdraw {
		nothing, maybe = "This attempt withdrew nothing.", " An attempt with this form may have withdrawn your listing."
		retry = " Sending this form again repeats the same request. If an earlier attempt worked, the retry changes nothing, so it doesn't withdraw a listing that you made later. To withdraw now, open the reviewer listing and use the form there."
	}
	if !again {
		// Only a form without a session gets here with maybe, and it changed nothing.
		maybe = ""
		retry = " An earlier attempt may have worked. If you still want this change, open the reviewer listing and use the form there, which makes a new request."
	}

	status := listingStatus(err)
	page := func(title, message string) (int, *view) {
		return status, &view{Template: errorPage, Title: title, Message: message}
	}
	switch {
	case errors.Is(err, errFormOrigin):
		return page("Request refused", "The request didn't come from a page of this site. Open the reviewer listing of the repository and send the form from there.")
	case errors.Is(err, errOtherForm):
		return page("Request refused", "The form belongs to another account, repository or action. "+nothing+retry)
	case errors.Is(err, errStaleForm):
		return page("Form out of date", "You signed in again or the form expired. "+nothing+retry)
	}
	switch status {
	case http.StatusBadRequest:
		return page("Request refused", "The form is malformed. "+nothing+retry)
	case http.StatusRequestEntityTooLarge:
		return page("Request refused", "The form is too large. "+nothing+retry)
	case http.StatusUnauthorized:
		signIn := " Sign in again in the new tab, and then return to this page."
		if !again {
			signIn = " Sign in again."
		}
		_, v := page("Session ended", "Your session has expired or is no longer valid."+signIn+maybe+retry)
		v.OfferSignIn = true
		return status, v
	case http.StatusForbidden:
		_, v := page("Write access needed", "This needs an account with write access. If you have both, sign in again in the new tab, and then return to this page. If you lost write access, an operator can remove any listing you have."+maybe+retry)
		v.OfferSignIn = true
		return status, v
	case http.StatusNotFound:
		return page("Not found", "The repository doesn't exist, or you don't have access to it."+maybe+retry)
	case http.StatusConflict:
		return page("Form already used", "The key of this form was already used for another request. This attempt doesn't undo that request. "+nothing+" If you still want this change, open the reviewer listing and use the form there.")
	case http.StatusUnprocessableEntity:
		return page("No profile", "Only a person with a profile can be listed. "+nothing+" Contact an administrator if you expected a profile.")
	case http.StatusTooManyRequests:
		return page("Storage busy", "The storage server is busy. Wait a few seconds."+maybe+retry)
	}
	return page("Request not confirmed", "The server is busy, or storage or the database didn't answer as expected. Wait a few seconds."+maybe+retry)
}
