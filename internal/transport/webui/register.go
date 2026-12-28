package webui

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"strings"
	"time"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	actionOpen    = "open"
	actionRefresh = "refresh"

	// routeVersions is the last segment of the path that a refresh form posts to.
	routeVersions = "versions"

	// registerTimeout bounds a form that registers in storage. internal/forge/pulls
	// gives its own work 90 seconds, and the rest is for the session exchange. With 10
	// seconds to read the request and 10 to record a refusal, the answer still fits
	// the 2 minutes that the server has to write it.
	registerTimeout = 95 * time.Second

	// maxRegistrations bounds the forms that register at once. Each also holds
	// one of the 16 page slots for up to registerTimeout and the time to record a
	// refusal, so a slow storage server or database leaves 12 for everything else.
	maxRegistrations = 4
)

// Auth.OpenPull and Auth.RefreshPull wrap these errors around a refusal that the
// page has to explain. The refusal keeps its status.
var (
	// ErrNotPending means that storage refused the registration for good, with
	// status 409. Only a form with a new key can start another attempt.
	ErrNotPending = errors.New("webui: storage refused the registration")

	// ErrOtherLogin means that another login of the account sent the form first, with
	// status 409. Only that login can finish it, with the same key.
	ErrOtherLogin = errors.New("webui: another login of the account sent the form first")

	// ErrUnregistrable means that storage can't register the pull request, with status
	// 422. Only the API can open or refresh it.
	ErrUnregistrable = errors.New("webui: storage can't register the pull request")

	// ErrUnchanged means that the branches still point at the commits of the version
	// that the form refreshes, with status 422. Only the API adds a version then.
	ErrUnchanged = errors.New("webui: the branches of the pull request haven't moved")

	// ErrRebaseNeeded means that the branches have diverged and the source branch still
	// points at the commit of the version that the form refreshes, with status 422.
	ErrRebaseNeeded = errors.New("webui: the source branch needs a rebase")

	// ErrIntegrated means that the target branch contains the source branch, with
	// status 422. It doesn't mean that the pull request was merged.
	ErrIntegrated = errors.New("webui: the target branch contains the source branch")
)

// OpenPost is a submitted form to open a pull request. Its strings but those of the
// session come from the visitor. It holds secrets, so never log it.
type OpenPost struct {
	Org, Repo string

	IdempotencyKey, Title, Description string

	// SourceRef and TargetRef are full names.
	SourceRef, TargetRef string

	// Confirm is that of CommentPost.
	Confirm func(accountID, repositoryID string) error

	// Sessions confirms write access and registers for the visitor's session.
	Sessions                 *client.Sessions
	SessionID, SessionDigest string
}

// RefreshPost is a submitted form to refresh a pull request. The rules are those of
// OpenPost.
type RefreshPost struct {
	Org, Repo, PullRequestID string

	// VersionID is the version that the page showed as the current one.
	VersionID string

	IdempotencyKey string

	Confirm                  func(accountID, repositoryID string) error
	Sessions                 *client.Sessions
	SessionID, SessionDigest string
}

// openForm is a submitted form to open a pull request, as commentForm is one to
// comment.
type openForm struct {
	csrf   string
	handle retryHandle

	// These have LF line ends, and can break any rule of the API but its size limit.
	title, description, sourceRef, targetRef string
}

// readOpenForm reads the body of a form that opens a pull request, with the errors
// of readCommentForm. If only the title, the description or a branch is at fault, the
// form comes with the error but without any of them.
func readOpenForm(w http.ResponseWriter, r *http.Request) (openForm, error) {
	if err := parseForm(w, r); err != nil {
		return openForm{}, err
	}
	csrf, handle, err := readUnversionedHandle(r, "title", "description", "source_ref", "target_ref")
	if err != nil {
		return openForm{}, err
	}
	text := func(name string) string { return strings.ReplaceAll(r.PostForm.Get(name), "\r\n", "\n") }
	f := openForm{csrf, handle, text("title"), text("description"), text("source_ref"), text("target_ref")}

	// As in readCommentForm.
	b, err := json.Marshal(struct {
		Title       string `json:"title"`
		Description string `json:"description,omitzero"`
		SourceRef   string `json:"source_ref"`
		TargetRef   string `json:"target_ref"`
	}{f.title, f.description, f.sourceRef, f.targetRef})
	switch {
	case err != nil:
		return openForm{csrf: csrf, handle: handle}, errForm
	case len(b) > maxAPIBody:
		return openForm{csrf: csrf, handle: handle}, errFormTooLarge
	}
	return f, nil
}

// requestPullsURL returns the list of pull requests of the repository that the path
// of r names.
func requestPullsURL(r *http.Request) string {
	return pullURL(&storageapiv1.Repository{Org: r.PathValue("org"), Name: r.PathValue("repo")}, "")
}

func newOpenFormView(r *http.Request, h retryHandle) *pullFormView {
	return &pullFormView{URL: requestPullsURL(r), Key: h.key, Context: h.context}
}

// offerOpen adds a form that opens a pull request to the list, or a note if the
// visitor can't write. Its rules are those of offerForms.
func (h *handler) offerOpen(ctx context.Context, r *http.Request, v *view) error {
	const denied = "You can't open pull requests here. That needs an account with write access. If you have both, sign out and sign in again."
	s, err := h.session(r)
	if err != nil || s == nil {
		return err
	}
	caller, err := h.client.VerifiedCaller(ctx)
	if err == nil && (caller.Kind != storageapiv1.Human || caller.AccountId == nil) {
		v.FormNote = denied
		return nil
	}
	repositoryID := ""
	if err == nil {
		repositoryID, err = h.auth.Sessions.WriteAccess(ctx, s.id, s.digest, v.Org, v.Repo)
	}
	switch {
	case statusCode(err) == http.StatusUnauthorized:
		return err
	case errors.Is(err, client.ErrWriteDenied):
		v.FormNote = denied
	case err != nil:
		// As in offerForms, the error can name the visitor.
		h.log.WarnContext(ctx, "pull request list without a form", "status", statusCode(err),
			"no_route", errors.Is(err, client.ErrWriteAccessUnavailable), "timeout", ctx.Err() != nil)
		v.FormNote = "You can't open a pull request right now. Reload the page to try again."
	default:
		v.OpenForm = newOpenFormView(r, newRetryHandle(formUse{*caller.AccountId, repositoryID, actionOpen, ""}, ""))
	}
	return nil
}

// submitRegistration is submit for a form that registers in storage.
func (h *handler) submitRegistration(r *http.Request, f submission, send func(context.Context, *client.Client, formAccess) error) error {
	select {
	case h.registrations <- struct{}{}:
		defer func() { <-h.registrations }()
	default:
		return errBusy
	}
	return h.submitWithin(r, registerTimeout, f, send)
}

// postOpen opens a pull request and shows it.
func (h *handler) postOpen(w http.ResponseWriter, r *http.Request) {
	if !h.auth.sameOrigin(r) {
		h.failRegister(w, r, actionOpen, retryHandle{}, errFormOrigin)
		return
	}
	if !validRepoPath(r) {
		h.fail(w, r, errNotFound)
		return
	}

	// The body comes first, as in postComment.
	f, err := readOpenForm(w, r)
	id := ""
	if err == nil || f.handle != (retryHandle{}) {
		err = h.submitRegistration(r, submission{f.csrf, f.handle, actionOpen, err}, func(ctx context.Context, c *client.Client, a formAccess) error {
			var err error
			id, err = h.auth.OpenPull(ctx, c, OpenPost{
				Org: r.PathValue("org"), Repo: r.PathValue("repo"),
				IdempotencyKey: f.handle.key, Title: f.title, Description: f.description,
				SourceRef: f.sourceRef, TargetRef: f.targetRef,
				Confirm: a.confirm, Sessions: h.auth.Sessions, SessionID: a.session.id, SessionDigest: a.session.digest,
			})
			return err
		})
	}
	if err != nil {
		h.failRegister(w, r, actionOpen, f.handle, err)
		return
	}
	redirect(w, pullURL(&storageapiv1.Repository{Org: r.PathValue("org"), Name: r.PathValue("repo")}, id))
}

// postRefresh adds a version to a pull request and returns to it. Its form has the
// fields of a close form.
func (h *handler) postRefresh(w http.ResponseWriter, r *http.Request) {
	if !h.auth.sameOrigin(r) {
		h.failRegister(w, r, actionRefresh, retryHandle{}, errFormOrigin)
		return
	}
	if !validPullPath(r) {
		h.fail(w, r, errNotFound)
		return
	}

	// The body comes first, as in postComment.
	csrf, handle, err := readCloseForm(w, r)
	if err == nil {
		err = h.submitRegistration(r, submission{csrf, handle, actionRefresh, nil}, func(ctx context.Context, c *client.Client, a formAccess) error {
			return h.auth.RefreshPull(ctx, c, RefreshPost{
				Org: r.PathValue("org"), Repo: r.PathValue("repo"), PullRequestID: r.PathValue("id"),
				VersionID: handle.versionID, IdempotencyKey: handle.key,
				Confirm: a.confirm, Sessions: h.auth.Sessions, SessionID: a.session.id, SessionDigest: a.session.digest,
			})
		})
	}
	if err != nil {
		h.failRegister(w, r, actionRefresh, handle, err)
		return
	}
	redirect(w, requestPullURL(r))
}

// failRegister answers a refused or failed form to open or refresh a pull request, as
// failComment does. After an attempt to open one, the page links to the list, which
// shows whether it exists and has a form with a new key.
func (h *handler) failRegister(w http.ResponseWriter, r *http.Request, action string, handle retryHandle, err error) {
	status := listingStatus(err)
	keep := keepsHandle(handle, status, err)
	if action == actionOpen && status == http.StatusConflict && !errors.Is(err, ErrNotPending) {
		// The key was used with other values, such as before a typing error in a retry.
		// That request can still be pending, and only its handle can finish it.
		keep = handle != (retryHandle{})
	}
	f := formFailure{form: action, status: status}
	if action == actionOpen {
		f.view = openFailure(r, status, err)
		if !errors.Is(err, errFormOrigin) {
			f.view.PullList = requestPullsURL(r)
		}
		if keep {
			f.view.OpenForm = newOpenFormView(r, handle)
		}
	} else {
		f.view = refreshFailure(r, status, err)
		f.restart = requestPullURL(r)
		if keep {
			f.view.RefreshForm = newPullFormView(r, routeVersions, handle)
			f.view.RefreshForm.Retry = true
		}
	}
	h.failForm(w, r, f, err)
}

const otherLogin = " Another login of your account sent this form first, and only that login can finish it. Sign in with it in the new tab, and then return to this page."

// openFailure returns the page for an error of postOpen. Where the pull request may
// exist, also from an earlier attempt, the page says so.
func openFailure(r *http.Request, status int, err error) *view {
	const (
		nothing = " This attempt opened nothing."
		again   = " Fill in this form with the same values as before and send it again. The pull request is opened only once."
		maybe   = " The pull request may have been opened, or may still be opened by an earlier attempt." + again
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
		return page("Pull request refused", "The request didn't come from a page of this site. Open the list of pull requests and send the form from there.")
	case errors.Is(err, errOtherForm):
		return page("Pull request refused", "The form belongs to another account or repository."+nothing+" An earlier attempt may have opened the pull request, or may still open one that the list doesn't show yet. A new form could open a second pull request.")
	case errors.Is(err, errStaleForm):
		return page("Form out of date", "You signed in again or the form expired."+nothing+maybe)
	case errors.Is(err, ErrOtherLogin):
		return signIn("Another login needed", "The pull request isn't open yet."+otherLogin+again)
	case errors.Is(err, ErrNotPending):
		return page("Registration refused", "Storage refused to register the pull request, so this form opened nothing and can't be used again. A branch may have moved, or the repository may be at a limit. Use the form in the list to try again.")
	case errors.Is(err, ErrUnregistrable):
		return page("Can't open it here", "Storage can't register pull requests in this repository, and the browser opens none without that."+nothing+" The API can open one, but it can never get independent review: POST /-/forge/v1/repos/"+r.PathValue("org")+"/"+r.PathValue("repo")+"/pulls with an access token.")
	}
	switch status {
	case http.StatusBadRequest:
		return page("Pull request refused", "The form is malformed."+nothing)
	case http.StatusRequestEntityTooLarge:
		return page("Pull request too long", "The title, description and branch names can have about 16,000 characters together, and fewer if they have quotes, line breaks or characters outside ASCII."+nothing)
	case http.StatusUnauthorized:
		return signIn("Session ended", "Sign in again in the new tab, and then return to this page."+maybe)
	case http.StatusForbidden:
		return signIn("Pull request refused", "Opening a pull request needs an account with write access. If you have both, sign in again in the new tab, and then return to this page."+maybe)
	case http.StatusNotFound:
		return page("Not found", "The repository doesn't exist, or you don't have access to it."+maybe)
	case http.StatusConflict:
		return page("Form already used", "This form was already sent with other values, such as another title."+nothing+" The first request may have opened a pull request, or may still open one that the list doesn't show yet. To finish it, fill in this form with exactly the values of the first request and send it again. A new form could open a second pull request.")
	case http.StatusUnprocessableEntity:
		return page("Pull request refused", "It needs a title of at most 256 characters and two different branches that exist and have common history, each written as refs/heads/ and its name. No field can hold a NUL character, and branches with a very large comparison can't be used."+nothing)
	case http.StatusTooManyRequests:
		return page("Storage busy", "The storage server is busy. Wait a few seconds."+maybe)
	}
	return page("Pull request not confirmed", "The server is busy, or storage or the database didn't answer as expected. Wait a few seconds."+maybe)
}

// refreshFailure is openFailure for postRefresh.
func refreshFailure(r *http.Request, status int, err error) *view {
	const (
		nothing = " This attempt added no version."
		again   = " Send this form again. It adds the version only once."
		maybe   = " The new version may have been added, or may still be added by an earlier attempt." + again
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
		return page("Refresh refused", "The request didn't come from a page of this site. Open the pull request and refresh it from there.")
	case errors.Is(err, errOtherForm):
		return page("Refresh refused", "The form belongs to another account, repository or pull request."+nothing+" An earlier attempt may have added one. Open the pull request to see its current version.")
	case errors.Is(err, errStaleForm):
		return page("Form out of date", "You signed in again or the form expired."+nothing+maybe)
	case errors.Is(err, ErrOtherLogin):
		return signIn("Another login needed", "The new version isn't there yet."+otherLogin+again)
	case errors.Is(err, ErrNotPending):
		return page("Registration refused", "Storage refused to register the new version, so this form added none and can't be used again. A branch may have moved, or the repository may be at a limit. Open the pull request to try again.")
	case errors.Is(err, ErrMerging):
		return page("Merge pending", "A merge of the pull request is pending, so the new version isn't there yet. Wait until the merge has ended. If it was canceled, send this form again. It adds the version only once. A merged pull request can't be refreshed.")
	case errors.Is(err, ErrUnchanged):
		return page("Nothing to refresh", "Both branches point at the commits of the version that this form refreshes."+nothing+" A new version would have the same commits and take the comments off the page. The API can still add one: POST /-/forge/v1/repos"+requestPullURL(r)+"/versions with an access token.")
	case errors.Is(err, ErrRebaseNeeded):
		return page("Rebase needed", "The branches have diverged, and the source branch still points at the commit of the version that this form refreshes."+nothing+" Rebase the source branch onto the target branch and push it. Then open the pull request and refresh it from there.")
	case errors.Is(err, ErrIntegrated):
		return page("Nothing to refresh", "The target branch already contains the source branch."+nothing+" The pull request stays open, because this doesn't show that it was merged.")
	case errors.Is(err, ErrUnregistrable):
		return page("Can't refresh it here", "Storage can't register a new version of this pull request, and the browser adds none without that. Either the pull request was opened without registration, or review is off in the repository."+nothing+" The API can refresh it, but that version can't get independent review: POST /-/forge/v1/repos"+requestPullURL(r)+"/versions with an access token.")
	}
	switch status {
	case http.StatusBadRequest:
		return page("Refresh refused", "The form is malformed."+nothing)
	case http.StatusRequestEntityTooLarge:
		return page("Refresh refused", "The form is too large."+nothing)
	case http.StatusUnauthorized:
		return signIn("Session ended", "Sign in again in the new tab, and then return to this page."+maybe)
	case http.StatusForbidden:
		return signIn("Refresh refused", "Refreshing needs an account with write access. If you have both, sign in again in the new tab, and then return to this page."+maybe)
	case http.StatusNotFound:
		return page("Not found", "The pull request doesn't exist, or you don't have access to it."+maybe)
	case http.StatusConflict:
		return page("Refresh refused", "This form added no version. Either the pull request was closed, merged or refreshed after this form was made, or the key of this form was already used for another request. Open the pull request to see its current state.")
	case http.StatusUnprocessableEntity:
		return page("Refresh refused", "A branch of the pull request is gone, or the branches have no common history or can't be compared."+nothing+" Once the branches are repaired, you can send this form again.")
	case http.StatusTooManyRequests:
		return page("Storage busy", "The storage server is busy. Wait a few seconds."+maybe)
	}
	return page("Refresh not confirmed", "The server is busy, or storage or the database didn't answer as expected. Wait a few seconds."+maybe)
}
