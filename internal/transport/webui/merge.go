package webui

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	// stateMerging is the state of a pull request with a pending merge.
	stateMerging = "merging"

	actionMerge = "merge"

	// routeMerge is the last segment of the path that a merge form posts to.
	routeMerge = "merge"

	// mergeLinkTimeout bounds the lookup of a pending merge. mergeLinkReserve is the part
	// of the page's time that the lookup leaves to the check of access after it, so that
	// an outage of the database costs only the link, also on a page that is already slow.
	mergeLinkTimeout = 10 * time.Second
	mergeLinkReserve = 10 * time.Second

	noteMergeLink = "This page can't tell right now whether you can confirm the pending merge."
	noteReload    = " Reload the page to try again."
)

// MergePost is a submitted form to merge. Its strings come from the visitor.
type MergePost struct {
	Org, Repo, PullRequestID string

	// VersionID is the version that the page showed as the current one.
	VersionID string

	IdempotencyKey string

	// Confirm and WriteAccess are those of CommentPost.
	Confirm     func(accountID, repositoryID string) error
	WriteAccess func(ctx context.Context) (repositoryID string, err error)
}

// mergeOrigin is sameOrigin for the merge form, which also needs Fetch Metadata. A
// browser that leaves it out could reserve a merge that it can't confirm
// (docs/adr/0113-browser-merge-handoff.md#the-link-and-the-get).
func (a *Auth) mergeOrigin(r *http.Request) bool {
	return len(r.Header.Values("Sec-Fetch-Site")) > 0 && a.sameOrigin(r)
}

// browserMerge reports whether a visitor can reserve a merge here and then confirm it. A
// form without the rest would only block the pull request until recovery cancels the merge.
func (a *Auth) browserMerge() bool {
	return a.MergePull != nil && a.MergeTicket != nil && a.MergeLink != nil && a.StorageOrigin != ""
}

// offerMerge adds the link that continues the pending merge of pr to v, if the visitor can
// confirm that merge and it is for the version on the page. An outage costs only the link,
// but a session that storage refuses costs the page, as in offerForms.
//
// Access can end during the lookup, so whatever that returns, the page also needs a new
// check that the visitor can read the repository. Without time for both, there is no lookup.
func (h *handler) offerMerge(ctx context.Context, v *view, pr *PullDetails, writeAccess func(context.Context) (string, error)) error {
	limit := time.Now().Add(mergeLinkTimeout)
	if end, ok := ctx.Deadline(); ok && end.Add(-mergeLinkReserve).Before(limit) {
		limit = end.Add(-mergeLinkReserve)
	}
	linkCtx, cancel := context.WithDeadline(ctx, limit)
	defer cancel()
	continuation, err := "", linkCtx.Err()
	if err == nil {
		continuation, err = h.auth.MergeLink(linkCtx, h.client, MergeContinuation{
			Org: v.Org, Repo: v.Repo, PullRequestID: pr.ID, VersionID: pr.VersionID, CSRFKey: h.auth.CSRFKey, WriteAccess: writeAccess,
		})
	}
	if readErr := h.checkRead(ctx, v.Org, v.Repo, pr.RepositoryID); readErr != nil {
		return readErr
	}
	switch statusCode(err) {
	case http.StatusUnauthorized:
		return err
	case http.StatusForbidden, http.StatusNotFound:
		return nil
	}
	if err != nil {
		h.log.WarnContext(ctx, "pull request page without a merge link", "error", err)
		v.FormNote = noteMergeLink + noteReload
		return nil
	}
	v.Pull.ConfirmMerge = v.Pull.URL + "/" + routeMerge + "/" + continuation
	return nil
}

// checkRead asks storage again whether the visitor can read the repository, and that its
// name still leads to repositoryID. Any other answer than a refusal is an outage, without
// the text of storage.
func (h *handler) checkRead(ctx context.Context, org, name, repositoryID string) error {
	repo, err := h.client.GetRepo(ctx, org, name)
	switch code := statusCode(err); {
	case code == http.StatusUnauthorized, code == http.StatusForbidden, code == http.StatusNotFound:
		return err
	case err != nil:
		return fmt.Errorf("%w: no valid answer from storage on the last check of access, status %d", errPulls, code)
	case repo.Id != repositoryID:
		return fmt.Errorf("%w: the name of the repository led to two repositories", errPulls)
	}
	return nil
}

// postMerge reserves a merge and returns to the pull request. It never redirects to
// storage, because browsers can apply form-action to that redirect. Its form has the
// fields of a close form.
func (h *handler) postMerge(w http.ResponseWriter, r *http.Request) {
	if !h.auth.mergeOrigin(r) {
		h.failMerge(w, r, retryHandle{}, errFormOrigin)
		return
	}
	if !validPullPath(r) {
		h.fail(w, r, errNotFound)
		return
	}

	// The body comes first, as in postComment.
	csrf, handle, err := readCloseForm(w, r)
	if err == nil {
		err = h.submit(r, submission{csrf, handle, actionMerge, nil}, func(ctx context.Context, c *client.Client, a formAccess) error {
			return h.auth.MergePull(ctx, c, MergePost{
				Org: r.PathValue("org"), Repo: r.PathValue("repo"), PullRequestID: r.PathValue("id"),
				VersionID: handle.versionID, IdempotencyKey: handle.key,
				Confirm: a.confirm, WriteAccess: a.writeAccess,
			})
		})
	}
	if err != nil {
		h.failMerge(w, r, handle, err)
		return
	}
	redirect(w, requestPullURL(r))
}

// failMerge answers a refused or failed merge form, as failComment does.
func (h *handler) failMerge(w http.ResponseWriter, r *http.Request, handle retryHandle, err error) {
	status := listingStatus(err)
	f := formFailure{"merge", status, mergeFailure(status, err), requestPullURL(r)}
	switch {
	case status == http.StatusUnprocessableEntity:
		// The version can never be merged, so the form can't succeed later.
		f.view.Restart = f.restart
	case keepsHandle(handle, status, err):
		f.view.MergeForm = newPullFormView(r, routeMerge, handle)
	}
	h.failForm(w, r, f, err)
}

// mergeFailure returns the page for an error of postMerge. Where the merge may be
// reserved, also by an earlier attempt, the page says so.
func mergeFailure(status int, err error) *view {
	const (
		nothing = " This attempt reserved no merge."
		maybe   = " The merge may be reserved, also by an earlier attempt. To make sure, send this form again. It reserves the merge only once."
	)
	page := func(title, message string) *view {
		return &view{Template: errorPage, Title: title, Message: message}
	}
	signIn := func(title, message string) *view {
		v := page(title, message)
		v.OfferSignIn = true
		return v
	}
	switch {
	case errors.Is(err, errFormOrigin):
		return page("Merge refused", "The request didn't come from a page of this site, or the browser or a proxy left out the Sec-Fetch-Site header, which merging needs."+nothing+" Open the pull request and merge it from there.")
	case errors.Is(err, errOtherForm):
		return page("Merge refused", "The form belongs to another account, repository or pull request."+nothing+" An earlier attempt may have reserved one. Open the pull request to see its state.")
	case errors.Is(err, errStaleForm):
		return page("Form out of date", "You signed in again or the form expired."+nothing+" An earlier attempt may have reserved one. Look at the pull request before you send this form, because it reserves the merge if no earlier attempt did.")
	case errors.Is(err, ErrMerging):
		return page("Merge pending", "Another merge of the pull request is pending."+nothing+" Wait until that merge has ended. If it was canceled, send this form again. A merged pull request can't be merged again.")
	}
	switch status {
	case http.StatusBadRequest:
		return page("Merge refused", "The form is malformed."+nothing)
	case http.StatusRequestEntityTooLarge:
		return page("Merge refused", "The form is too large."+nothing)
	case http.StatusUnauthorized:
		return signIn("Session ended", "Sign in again in the new tab, and then return to this page."+maybe)
	case http.StatusForbidden:
		return signIn("Merge refused", "Merging needs an account with write access. If you have both, sign in again in the new tab, and then return to this page."+maybe)
	case http.StatusNotFound:
		return page("Not found", "The pull request doesn't exist, or you don't have access to it."+maybe)
	case http.StatusConflict:
		return page("Merge refused", "This form has no pending merge. Either its merge was canceled, the pull request was closed, merged or refreshed after the form was made, storage doesn't confirm the registration of the version, or the key of the form was already used for another request. Open the pull request to see its current state.")
	case http.StatusUnprocessableEntity:
		return page("Can't merge this version", "The version isn't registered in storage, it isn't a fast-forward of the target branch, or the values of the merge are too large for storage."+nothing)
	case http.StatusTooManyRequests:
		return page("Storage busy", "The storage server is busy. Wait a few seconds."+maybe)
	}
	return page("Merge not confirmed", "The server is busy, or storage or the database didn't answer as expected. Wait a few seconds."+maybe)
}

// MergeContinuation is a request to confirm a reserved merge on storage's page. Its
// strings but VersionID come from the visitor. It holds a secret, so never log it.
type MergeContinuation struct {
	Org, Repo, PullRequestID string

	// VersionID is the version that the page shows, and only for Auth.MergeLink.
	VersionID string

	// Continuation is the last segment of the path. It has the right form, but only
	// Auth.MergeTicket can tell whether it is that of the pending merge.
	Continuation string

	// CSRFKey is Auth.CSRFKey, which the continuation is made with.
	CSRFKey [32]byte

	// WriteAccess is that of CommentPost.
	WriteAccess func(ctx context.Context) (repositoryID string, err error)
}

var errMergeLink = errors.New("webui: merge link from another site")

// mergeLinkSite reports whether a link on the forge's own page started r, or no site did,
// as for a bookmark. A missing header shows nothing, so it is refused
// (docs/adr/0113-browser-merge-handoff.md#the-link-and-the-get).
func mergeLinkSite(r *http.Request) bool {
	site := r.Header.Values("Sec-Fetch-Site")
	return len(site) == 1 && (site[0] == sameOriginSite || site[0] == "none")
}

// continueMerge sends the visitor to storage's page with a ticket for the merge that they
// reserved. The ticket is only in the Location header. http.Redirect would also write it
// into a body.
func (h *handler) continueMerge(w http.ResponseWriter, r *http.Request) {
	if !validPullPath(r) {
		h.fail(w, r, errNotFound)
		return
	}
	continuation := r.PathValue("continuation")
	var err error
	switch {
	case !mergeLinkSite(r):
		err = errMergeLink
	case r.URL.RawQuery != "" || r.URL.ForceQuery || !retryContext.MatchString(continuation):
		err = errNotFound
	}
	ticket := ""
	if err == nil {
		// The request has no form, so nothing calls the confirm of its access.
		err = h.submit(r, submission{}, func(ctx context.Context, c *client.Client, a formAccess) (err error) {
			ticket, err = h.auth.MergeTicket(ctx, c, MergeContinuation{
				Org: r.PathValue("org"), Repo: r.PathValue("repo"), PullRequestID: r.PathValue("id"),
				Continuation: continuation, CSRFKey: h.auth.CSRFKey, WriteAccess: a.writeAccess,
			})
			return err
		})
	}
	if err != nil {
		status, v := continuationFailure(err)
		v.Restart = requestPullURL(r)
		h.failForm(w, r, formFailure{"merge continuation", status, v, v.Restart}, err)
		return
	}
	redirect(w, h.auth.StorageOrigin+"/-/review/merge?"+url.Values{"ticket": {ticket}}.Encode())
}

// continuationFailure returns the status and the page for an error of continueMerge,
// which never changes the merge.
func continuationFailure(err error) (int, *view) {
	status := listingStatus(err)
	switch {
	case errors.Is(err, errMergeLink):
		status = http.StatusForbidden
	case errors.Is(err, errNotFound):
		status = http.StatusNotFound
	}
	v := &view{Template: errorPage, Title: "Merge not confirmed"}
	switch {
	case errors.Is(err, errMergeLink):
		v.Message = "The link was opened from another site, or the browser or a proxy left out the Sec-Fetch-Site header, which merging needs. Open the pull request and continue from there."
	case status == http.StatusUnauthorized:
		v.Title, v.Message, v.OfferSignIn = "Session ended", "Sign in again, and then continue from the pull request.", true
	case status == http.StatusForbidden:
		v.Message, v.OfferSignIn = "Merging needs an account with write access. If you have both, sign in again, and then continue from the pull request.", true
	case status == http.StatusNotFound:
		v.Title, v.Message = "No merge to confirm", "This link leads to no pending merge that you can confirm. The merge may have ended or passed its deadline, or you reserved it with another sign-in. Open the pull request to see its current state."
	case status == http.StatusConflict:
		v.Message = "Storage doesn't let this merge continue. Open the pull request to see its current state."
	case status == http.StatusTooManyRequests:
		v.Title, v.Message = "Storage busy", "The storage server is busy. Wait a few seconds, and then continue from the pull request."
	default:
		v.Message = "The server is busy, or storage or the database didn't answer as expected. Wait a few seconds, and then continue from the pull request."
	}
	return status, v
}
