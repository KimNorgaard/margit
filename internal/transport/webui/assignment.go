package webui

import (
	"context"
	"errors"
	"net/http"

	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	actionAssign = "assign"
	actionRemove = "remove"
)

// AssignmentPost is a submitted form to assign or remove a reviewer of a pull
// request. Its strings come from the visitor.
type AssignmentPost struct {
	Org, Repo, PullRequestID string

	Handle         string // the reviewer's whole handle, possibly malformed
	IdempotencyKey string

	// Confirm is that of CommentPost, and WriteAccess and ActiveAccounts are those
	// of ReviewerQuery. A removal uses WriteAccess, and an assignment uses
	// ActiveAccounts.
	Confirm        func(accountID, repositoryID string) error
	WriteAccess    func(ctx context.Context) (repositoryID string, err error)
	ActiveAccounts func(ctx context.Context, credential string, accountIDs []string) (repositoryID string, active []string, err error)
}

// reviewerForm is a form that assigns or removes one reviewer. Handle is empty on
// an error page, which can't repeat it and asks for it.
type reviewerForm struct {
	pullFormView
	Handle string
	Assign bool
}

// reviewerAction returns the action of a form in formUse. It has the reviewer's
// handle in it, so a retry can't change another person's assignment.
func reviewerAction(action, handle string) string { return action + ":" + handle }

// newReviewerForm returns the form of the reviewers page at page for action.
func newReviewerForm(page, action, handle string, h retryHandle) reviewerForm {
	f := reviewerForm{pullFormView{URL: page, Key: h.key, Context: h.context}, handle, action == actionAssign}
	if !f.Assign {
		f.URL += "/remove"
	}
	return f
}

// postAssignment assigns a reviewer.
func (h *handler) postAssignment(w http.ResponseWriter, r *http.Request) {
	h.changeReviewer(w, r, actionAssign, h.auth.AssignReviewer)
}

// postRemoval removes an assigned reviewer.
func (h *handler) postRemoval(w http.ResponseWriter, r *http.Request) {
	h.changeReviewer(w, r, actionRemove, h.auth.RemoveReviewer)
}

func (h *handler) changeReviewer(w http.ResponseWriter, r *http.Request, action string, change func(context.Context, *client.Client, AssignmentPost) error) {
	if !h.auth.sameOrigin(r) {
		h.failReviewer(w, r, action, retryHandle{}, errFormOrigin)
		return
	}
	if !validPullPath(r) {
		h.fail(w, r, errNotFound)
		return
	}

	// The body comes first, as in postComment.
	csrf, handle, reviewer, err := readReviewerForm(w, r)
	if err == nil {
		err = h.submit(r, submission{csrf, handle, reviewerAction(action, reviewer), nil}, func(ctx context.Context, c *client.Client, a formAccess) error {
			return change(ctx, c, AssignmentPost{
				Org: r.PathValue("org"), Repo: r.PathValue("repo"), PullRequestID: r.PathValue("id"),
				Handle: reviewer, IdempotencyKey: handle.key,
				Confirm: a.confirm, WriteAccess: a.writeAccess, ActiveAccounts: a.activeAccounts,
			})
		})
	}
	if err != nil {
		h.failReviewer(w, r, action, handle, err)
		return
	}
	redirect(w, requestPullURL(r)+"/reviewers")
}

// readReviewerForm reads the body of a form of the reviewers page, as
// readCloseForm does. The form has no version ID. reviewer isn't checked, because
// the context of the retry handle fits only the one that the page filled in.
func readReviewerForm(w http.ResponseWriter, r *http.Request) (csrf string, handle retryHandle, reviewer string, err error) {
	if err := parseForm(w, r); err != nil {
		return "", retryHandle{}, "", err
	}
	csrf, handle, err = readUnversionedHandle(r, "handle")
	if err != nil {
		return "", retryHandle{}, "", err
	}
	return csrf, handle, r.PostForm.Get("handle"), nil
}

// failReviewer answers a refused or failed form of the reviewers page. The page
// asks for the reviewer again unless the retry handle is empty or useless. It
// links to the reviewers page, except after a request from another site.
func (h *handler) failReviewer(w http.ResponseWriter, r *http.Request, action string, handle retryHandle, err error) {
	keep := keepsHandle(handle, listingStatus(err), err)
	status, v := reviewerFailure(action, keep, err)
	page := requestPullURL(r) + "/reviewers"
	if !errors.Is(err, errFormOrigin) {
		v.Reviewers = &reviewerPage{URL: page}
	}
	if keep {
		form := newReviewerForm(page, action, "", handle)
		v.ReviewerForm = &form
	}
	h.failForm(w, r, formFailure{form: action + " reviewer", status: status, view: v}, err)
}

// reviewerFailure returns the status and the page for an error of
// changeReviewer. again says that the page offers the form again. Where the
// change may have been made, also by an earlier attempt, the page says so. It
// promises that a retry changes nothing only while the database has the key, which
// a restore can lose. It says the same about everyone who can't be assigned.
func reviewerFailure(action string, again bool, err error) (int, *view) {
	nothing, maybe := "This attempt assigned nobody.", " An attempt with this form may have assigned the reviewer."
	later := "removed the reviewer"
	if action == actionRemove {
		nothing, maybe = "This attempt removed nobody.", " An attempt with this form may have removed the reviewer."
		later = "assigned the reviewer again"
	}
	retry := " To repeat the same request, enter the same reviewer's handle in this form. With another handle the form is refused and lost. If an earlier attempt worked and the database still has its record, the retry changes nothing, even if someone " + later + " since. If the database was restored from an older backup, that record can be missing, and the retry can make the change again. To make a new request, use the form on the reviewers page."
	if !again {
		// Only a form without a session gets here with maybe, and it changed nothing.
		maybe = ""
		retry = " An earlier attempt may have worked. Open the reviewers page to see who is assigned, and use the form there if you still want this change."
	}

	status := listingStatus(err)
	page := func(title, message string) (int, *view) {
		return status, &view{Template: errorPage, Title: title, Message: message}
	}
	switch {
	case errors.Is(err, errFormOrigin):
		return page("Request refused", "The request didn't come from a page of this site. Open the reviewers of the pull request and send the form from there.")
	case errors.Is(err, errOtherForm):
		return page("Request refused", "The form belongs to another account, repository, pull request, reviewer or action. "+nothing+retry)
	case errors.Is(err, errStaleForm):
		return page("Form out of date", "You signed in again or the form expired. "+nothing+" Look at who is assigned first, and send this form only if you still want this change."+retry)
	case errors.Is(err, ErrMerging):
		return page("Merge pending", "A merge of the pull request is pending. "+nothing+" Wait until the merge has ended. If it was canceled, this form works again. The reviewers of a merged pull request can't be changed."+retry)
	case errors.Is(err, ErrMerged):
		return page("Pull request merged", "The pull request is merged, so its reviewers can't be changed. "+nothing)
	}
	switch status {
	case http.StatusBadRequest:
		return page("Request refused", "The form is malformed. "+nothing+retry)
	case http.StatusRequestEntityTooLarge:
		return page("Request refused", "The form is too large. "+nothing+retry)
	case http.StatusUnauthorized:
		_, v := page("Session ended", "Sign in again in the new tab, and then return to this page."+maybe+retry)
		v.OfferSignIn = true
		return status, v
	case http.StatusForbidden:
		_, v := page("Write access needed", "This needs an account with write access. If you have both, sign in again in the new tab, and then return to this page."+maybe+retry)
		v.OfferSignIn = true
		return status, v
	case http.StatusNotFound:
		message := "The pull request doesn't exist, or you don't have access to it."
		if action == actionRemove {
			message = "The pull request doesn't exist, you don't have access to it, or the person isn't assigned to it."
		}
		return page("Not found", message+maybe+retry)
	case http.StatusConflict:
		return page("Request refused", "Either the pull request is closed, or the key of this form was already used for another request, whose result stays. "+nothing)
	case http.StatusUnprocessableEntity:
		return page("Reviewer not assigned", "This person can't be assigned to the pull request, and the forge doesn't say why. "+nothing+retry)
	case http.StatusTooManyRequests:
		return page("Storage busy", "The storage server is busy. Wait a few seconds."+maybe+retry)
	}
	return page("Request not confirmed", "The server is busy, or storage or the database didn't answer as expected. Wait a few seconds."+maybe+retry)
}
