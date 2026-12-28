package webui

import (
	"context"
	"crypto/sha512"
	"encoding/json/v2"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	// maxFormBody bounds the encoded body of a pull request form.
	maxFormBody = 64 << 10

	// maxAPIBody is the Forge API's limit on a request body (Spec 14 section 3).
	// The import rules keep internal/forge/pulls, which enforces it, out of reach.
	maxAPIBody = 16 << 10

	actionComment = "comment"
	actionClose   = "close"

	// The last segment of the path that each form posts to.
	routeComments = "comments"
	routeClose    = "close"
)

// These errors never wrap their cause, because it can quote what the visitor
// wrote and errors are logged.
var (
	errForm         = errors.New("webui: malformed form")
	errFormTooLarge = errors.New("webui: form too large")

	errFormOrigin = errors.New("webui: form from another site")
	errStaleForm  = errors.New("webui: stale form token")
	errOtherForm  = errors.New("webui: form of another account, repository, pull request, comment or reviewer")
	errBusy       = errors.New("webui: too many pages at once")
)

// ErrMerging is wrapped by a refusal of Auth.ClosePull, Auth.RefreshPull,
// Auth.MergePull, Auth.AssignReviewer or Auth.RemoveReviewer with status 409, while
// another request's merge of the pull request is pending. The same form can succeed if
// that merge is canceled.
var ErrMerging = errors.New("webui: a merge of the pull request is pending")

// ErrMerged is wrapped by a refusal of Auth.AssignReviewer or Auth.RemoveReviewer with
// status 409, if the pull request is merged. The form can never succeed.
var ErrMerged = errors.New("webui: the pull request is merged")

// retryContext covers every encoding of 48 bytes, which leaves no unused bits.
var retryContext = regexp.MustCompile(`^[A-Za-z0-9_-]{64}$`)

// validRetryKey reports whether s is a key as randomString makes it.
func validRetryKey(s string) bool {
	b, err := base64url.DecodeString(s)

	// The decoder skips line breaks, so the encoded length counts too.
	return err == nil && len(b) == 32 && len(s) == base64url.EncodedLen(32)
}

// commentAction returns the action of a comment form in formUse. A reply has its
// parent in it, so the handle of a reply to one comment doesn't fit another.
// parentID is empty for a comment that isn't a reply.
func commentAction(parentID string) string {
	if parentID == "" {
		return actionComment
	}
	return "reply:" + parentID
}

// formUse is what a form is for. pullRequestID is empty for a form that opens a
// pull request or belongs to the reviewer listing. action names the reviewer or
// the parent comment too, if the form has one.
type formUse struct{ accountID, repositoryID, action, pullRequestID string }

// retryHandle lets a visitor send a form again after an unknown outcome. See
// docs/adr/0090-browser-review-actions.md.
type retryHandle struct {
	key string

	// versionID is empty for a form that opens a pull request, belongs to the
	// reviewer listing or changes the reviewers of a pull request.
	versionID string

	// context is a checksum without a secret. It catches an accidental switch of
	// account or form, and proves nothing about the visitor.
	context string
}

func newRetryHandle(u formUse, versionID string) retryHandle {
	h := retryHandle{key: randomString(), versionID: versionID}
	h.context = h.contextFor(u)
	return h
}

// contextFor returns the context of h in a form for u. Every pod and release has
// to compute the same one, or a retry is refused.
func (h retryHandle) contextFor(u formUse) string {
	sum := sha512.Sum384([]byte(strings.Join([]string{
		h.key, u.accountID, u.repositoryID, u.action, u.pullRequestID, h.versionID,
	}, "\x00")))
	return base64url.EncodeToString(sum[:])
}

func (h retryHandle) matches(u formUse) bool { return h.context == h.contextFor(u) }

// commentForm is a submitted comment form. Neither the form token nor the
// context of the handle has been compared yet.
type commentForm struct {
	csrf     string
	handle   retryHandle
	parentID string // the comment to reply to, or empty
	body     string // with LF line ends, and possibly empty or with NUL
}

// readCommentForm reads the body of a comment form. The caller has checked the
// origin.
//
// It returns errForm for a malformed form, and errFormTooLarge for one over a
// size limit. If only the comment is at fault, the form comes with the error but
// without the comment, so the page can offer the handle again. Otherwise the
// form is empty.
func readCommentForm(w http.ResponseWriter, r *http.Request) (commentForm, error) {
	if err := parseForm(w, r); err != nil {
		return commentForm{}, err
	}
	fields := []string{"body"}
	reply := r.PostForm.Has("parent_id")
	if reply {
		fields = append(fields, "parent_id")
	}
	csrf, handle, err := readHandle(r, fields...)
	if err != nil {
		return commentForm{}, err
	}
	f := commentForm{csrf: csrf, handle: handle, parentID: r.PostForm.Get("parent_id")}

	// A comment ID is a ULID, like a session ID. An empty parent would turn a
	// reply into a comment of its own.
	if reply && !sessionID.MatchString(f.parentID) {
		return commentForm{}, errForm
	}

	// The API's limit counts JSON escapes. Marshal uses the shortest ones and
	// refuses text that isn't UTF-8.
	body := strings.ReplaceAll(r.PostForm.Get("body"), "\r\n", "\n")
	b, err := json.Marshal(struct {
		VersionID string `json:"version_id"`
		Body      string `json:"body"`
		ParentID  string `json:"parent_id,omitzero"`
	}{f.handle.versionID, body, f.parentID})
	if err != nil {
		return f, errForm
	}
	if len(b) > maxAPIBody {
		return f, errFormTooLarge
	}
	f.body = body
	return f, nil
}

// readCloseForm reads the body of a close form, as readCommentForm does. A form
// with an error is empty, because only its handle and form token can be at fault.
func readCloseForm(w http.ResponseWriter, r *http.Request) (csrf string, handle retryHandle, err error) {
	if err := parseForm(w, r); err != nil {
		return "", retryHandle{}, err
	}
	return readHandle(r)
}

// parseForm parses the body of a pull request form of at most maxFormBody bytes.
func parseForm(w http.ResponseWriter, r *http.Request) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBody)
	if err := r.ParseForm(); err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return errFormTooLarge
		}
		return errForm
	}
	return nil
}

// readHandle returns the form token and the retry handle of a parsed form. It
// refuses a form that doesn't have each of their fields and of others once, or
// that has any other field.
func readHandle(r *http.Request, others ...string) (csrf string, handle retryHandle, err error) {
	csrf, h, err := readUnversionedHandle(r, append([]string{"version_id"}, others...)...)
	if err != nil {
		return "", retryHandle{}, err
	}

	// A version ID is a ULID, like a session ID.
	h.versionID = r.PostForm.Get("version_id")
	if !sessionID.MatchString(h.versionID) {
		return "", retryHandle{}, errForm
	}
	return csrf, h, nil
}

// readUnversionedHandle is readHandle for a form without a version ID.
func readUnversionedHandle(r *http.Request, others ...string) (csrf string, handle retryHandle, err error) {
	// PostForm leaves out the query, and is empty for another content type.
	fields := append([]string{"csrf", "idempotency_key", "context"}, others...)
	if len(r.PostForm) != len(fields) {
		return "", retryHandle{}, errForm
	}
	for _, name := range fields {
		if len(r.PostForm[name]) != 1 {
			return "", retryHandle{}, errForm
		}
	}
	h := retryHandle{key: r.PostForm.Get("idempotency_key"), context: r.PostForm.Get("context")}
	if !validRetryKey(h.key) || !retryContext.MatchString(h.context) {
		return "", retryHandle{}, errForm
	}
	return r.PostForm.Get("csrf"), h, nil
}

// CommentPost is a submitted comment. Its strings come from the visitor.
type CommentPost struct {
	Org, Repo, PullRequestID, VersionID string

	IdempotencyKey, Body string

	// ParentID is the comment to reply to, or nil.
	ParentID *string

	// Confirm must accept the account and the repository, as storage names them,
	// before anything is looked up or changed.
	Confirm func(accountID, repositoryID string) error

	// WriteAccess asks storage whether the visitor may write, and returns the ID
	// of the repository it checked. Its errors are those of
	// client.Sessions.WriteAccess.
	WriteAccess func(ctx context.Context) (repositoryID string, err error)
}

// ClosePost is a submitted close. Its strings come from the visitor.
type ClosePost struct {
	Org, Repo, PullRequestID string

	// VersionID is the version that the page showed as the current one.
	VersionID string

	IdempotencyKey string

	// Confirm and WriteAccess are those of CommentPost.
	Confirm     func(accountID, repositoryID string) error
	WriteAccess func(ctx context.Context) (repositoryID string, err error)
}

// pullFormView is a form that changes a pull request or the visitor's reviewer
// listing, with its retry handle and without any input.
type pullFormView struct {
	URL, Key, Version, Context string

	// Pull is the URL of the pull request. It and Version are empty for a form of
	// the reviewer listing or of the reviewers page.
	Pull string

	// AskParent adds a field for the ID of the comment to reply to, and says how
	// to find it. An error page has it for a reply, because it can't repeat the ID.
	AskParent bool

	// Retry is set on an error page for a refresh, whose form can repeat a request
	// that already recorded its commits.
	Retry bool
}

// newPullFormView returns the form that posts to route under the pull request.
func newPullFormView(r *http.Request, route string, h retryHandle) *pullFormView {
	pull := requestPullURL(r)
	return &pullFormView{
		URL: pull + "/" + route, Pull: pull,
		Key: h.key, Version: h.versionID, Context: h.context,
	}
}

// offerForms adds a comment form to the page of pr, a reply form to each of its
// comments, a link to its reviewers, a form for its description if the visitor
// opened pr and, while pr is open, a close form and, if it is refreshable, a refresh
// form, or a note if the visitor can't write. With browserMerge it also adds a merge form
// or the link to confirm a pending merge. An outage costs only these, but a
// session that storage refuses costs the page, so that error is returned. This check
// spares a visitor from writing a comment in vain, and every submission repeats it.
func (h *handler) offerForms(ctx context.Context, r *http.Request, v *view, pr *PullDetails) error {
	const denied = "You can't comment on or close pull requests here. That needs an account with write access. If you have both, sign out and sign in again."
	s, err := h.session(r)
	if err != nil || s == nil {
		return err
	}
	caller, err := h.client.VerifiedCaller(ctx)
	if err == nil && (caller.Kind != storageapiv1.Human || caller.AccountId == nil) {
		v.FormNote = denied
		return nil
	}
	writeAccess := func(ctx context.Context) (string, error) {
		return h.auth.Sessions.WriteAccess(ctx, s.id, s.digest, v.Org, v.Repo)
	}
	repositoryID := ""
	if err == nil {
		repositoryID, err = writeAccess(ctx)
	}
	switch {
	case statusCode(err) == http.StatusUnauthorized:
		return err
	case errors.Is(err, client.ErrWriteDenied):
		v.FormNote = denied
	case err != nil:
		// The text of a caller error can name the subject and the account.
		h.log.WarnContext(ctx, "pull request page without a comment form", "status", statusCode(err),
			"no_route", errors.Is(err, client.ErrWriteAccessUnavailable), "timeout", ctx.Err() != nil)
		v.FormNote = "You can't comment on or close this pull request right now."
		if h.auth.browserMerge() && pr.State == stateMerging {
			v.FormNote += " " + noteMergeLink
		}
		v.FormNote += noteReload
	default:
		form := func(route, action string) *pullFormView {
			use := formUse{*caller.AccountId, repositoryID, action, pr.ID}
			return newPullFormView(r, route, newRetryHandle(use, pr.VersionID))
		}
		if h.auth.ReadReviewers != nil {
			v.Pull.Reviewers = reviewersURL(&storageapiv1.Repository{Org: v.Org, Name: v.Repo}, pr.ID)
		}
		v.CommentForm = form(routeComments, commentAction(""))
		for i := range v.Pull.Comments {
			v.Pull.Comments[i].Reply = form(routeComments, commentAction(v.Pull.Comments[i].ID))
		}
		if pr.State == stateOpen {
			v.CloseForm = form(routeClose, actionClose)
		}
		if h.auth.RefreshPull != nil && pr.State == stateOpen && pr.Refreshable {
			v.RefreshForm = form(routeVersions, actionRefresh)
		}
		if h.auth.browserMerge() {
			switch {
			case pr.State == stateOpen && pr.Registered && !pr.Outdated && pr.fastForwards():
				v.MergeForm = form(routeMerge, actionMerge)
			case pr.State == stateMerging:
				if err := h.offerMerge(ctx, v, pr, writeAccess); err != nil {
					return err
				}
			}
		}
		if pr.OpenedBy != nil && pr.OpenedBy(*caller.AccountId) {
			v.Pull.EditForm = newDescriptionForm(r, formUse{accountID: *caller.AccountId, repositoryID: repositoryID, pullRequestID: pr.ID}, pr)
		}
	}
	return nil
}

// postComment posts a comment and returns to the pull request.
func (h *handler) postComment(w http.ResponseWriter, r *http.Request) {
	if !h.auth.sameOrigin(r) {
		h.failComment(w, r, commentForm{}, errFormOrigin)
		return
	}
	if !validPullPath(r) {
		h.fail(w, r, errNotFound)
		return
	}

	// The body comes first, because the server's read timeout can pass while
	// storage answers.
	f, err := readCommentForm(w, r)
	if err == nil || f.handle != (retryHandle{}) {
		err = h.addComment(r, f, err)
	}
	if err != nil {
		h.failComment(w, r, f, err)
		return
	}
	redirect(w, requestPullURL(r))
}

// postClose closes a pull request and returns to it.
func (h *handler) postClose(w http.ResponseWriter, r *http.Request) {
	if !h.auth.sameOrigin(r) {
		h.failClose(w, r, retryHandle{}, errFormOrigin)
		return
	}
	if !validPullPath(r) {
		h.fail(w, r, errNotFound)
		return
	}

	// The body comes first, as in postComment.
	csrf, handle, err := readCloseForm(w, r)
	if err == nil {
		err = h.submit(r, submission{csrf, handle, actionClose, nil}, func(ctx context.Context, c *client.Client, a formAccess) error {
			return h.auth.ClosePull(ctx, c, ClosePost{
				Org: r.PathValue("org"), Repo: r.PathValue("repo"), PullRequestID: r.PathValue("id"),
				VersionID: handle.versionID, IdempotencyKey: handle.key,
				Confirm: a.confirm, WriteAccess: a.writeAccess,
			})
		})
	}
	if err != nil {
		h.failClose(w, r, handle, err)
		return
	}
	redirect(w, requestPullURL(r))
}

// validPullPath reports whether the path of r can name a pull request.
func validPullPath(r *http.Request) bool {
	org, repo := r.PathValue("org"), r.PathValue("repo")
	return orgName.MatchString(org) && org != reservedOrg &&
		repoName.MatchString(repo) && !strings.HasSuffix(repo, ".git") &&
		sessionID.MatchString(r.PathValue("id"))
}

// requestPullURL returns the page of the pull request that the path of r names.
func requestPullURL(r *http.Request) string {
	return pullURL(&storageapiv1.Repository{Org: r.PathValue("org"), Name: r.PathValue("repo")}, r.PathValue("id"))
}

// addComment makes every check of f and then posts it. formErr is what
// readCommentForm returned with f.
func (h *handler) addComment(r *http.Request, f commentForm, formErr error) error {
	var parentID *string
	if f.parentID != "" {
		parentID = &f.parentID
	}
	return h.submit(r, submission{f.csrf, f.handle, commentAction(f.parentID), formErr}, func(ctx context.Context, c *client.Client, a formAccess) error {
		return h.auth.AddComment(ctx, c, CommentPost{
			Org: r.PathValue("org"), Repo: r.PathValue("repo"), PullRequestID: r.PathValue("id"),
			VersionID: f.handle.versionID, IdempotencyKey: f.handle.key, Body: f.body, ParentID: parentID,
			Confirm: a.confirm, WriteAccess: a.writeAccess,
		})
	})
}

// formAccess has the functions Confirm and WriteAccess of CommentPost, and
// ActiveAccounts of ReviewerQuery.
type formAccess struct {
	confirm     func(accountID, repositoryID string) error
	writeAccess func(ctx context.Context) (repositoryID string, err error)

	activeAccounts func(ctx context.Context, credential string, accountIDs []string) (repositoryID string, active []string, err error)

	// session is the visitor's, for the forms that register in storage.
	session *session
}

// submission is what the checks of a form need. err is what is wrong with its
// other fields, or nil.
type submission struct {
	csrf   string
	handle retryHandle
	action string // as in formUse
	err    error
}

// submit calls send with a client for the visitor's session and the checks of f.
// f.err and a stale form token refuse f only once the context matches, because
// their pages offer the handle again.
func (h *handler) submit(r *http.Request, f submission, send func(context.Context, *client.Client, formAccess) error) error {
	return h.submitWithin(r, apiTimeout, f, send)
}

// submitWithin is submit with a time limit for everything it does.
func (h *handler) submitWithin(r *http.Request, limit time.Duration, f submission, send func(context.Context, *client.Client, formAccess) error) error {
	select {
	case h.pages <- struct{}{}:
		defer func() { <-h.pages }()
	default:
		return errBusy
	}
	ctx, cancel := context.WithTimeout(r.Context(), limit)
	defer cancel()
	s, err := h.session(r)
	if err != nil {
		return err
	}
	if s == nil {
		return errSession
	}
	valid := h.auth.validToken(s, f.csrf)
	c, err := h.sessionClient(ctx, s)
	if err != nil {
		return err
	}

	return send(ctx, c, formAccess{
		confirm: func(accountID, repositoryID string) error {
			switch {
			case !f.handle.matches(formUse{accountID, repositoryID, f.action, r.PathValue("id")}):
				return errOtherForm
			case !valid:
				return errStaleForm
			}
			return f.err
		},
		writeAccess: func(ctx context.Context) (string, error) {
			return h.auth.Sessions.WriteAccess(ctx, s.id, s.digest, r.PathValue("org"), r.PathValue("repo"))
		},
		activeAccounts: h.activeAccounts(s, r.PathValue("org"), r.PathValue("repo")),
		session:        s,
	})
}

// failComment answers a refused or failed comment. The page repeats nothing of
// the request but the handle of f, in an empty form, and not even that if the
// handle is empty or err makes it useless. The form for a reply asks for the
// parent again.
func (h *handler) failComment(w http.ResponseWriter, r *http.Request, f commentForm, err error) {
	status, v := commentFailure(err)
	if keepsHandle(f.handle, status, err) {
		v.CommentForm = newPullFormView(r, routeComments, f.handle)
		v.CommentForm.AskParent = f.parentID != ""
	}
	h.failForm(w, r, formFailure{"comment", status, v, requestPullURL(r)}, err)
}

// failClose answers a refused or failed close, as failComment does.
func (h *handler) failClose(w http.ResponseWriter, r *http.Request, handle retryHandle, err error) {
	status, v := closeFailure(err)
	if keepsHandle(handle, status, err) {
		v.CloseForm = newPullFormView(r, routeClose, handle)
	}
	h.failForm(w, r, formFailure{"close", status, v, requestPullURL(r)}, err)
}

// uselessHandle reports whether the handle of a form that failed with status and
// err can't succeed later, so the visitor has to start from the page of the form.
// A retry can end the conflict with another login or with a pending merge. A merge
// whose registration storage doesn't confirm could succeed later too, but the person
// has to decide on it again.
// failRegister makes one more exception, for a form that opens a pull request.
func uselessHandle(status int, err error) bool {
	return errors.Is(err, errOtherForm) || errors.Is(err, ErrUnregistrable) ||
		errors.Is(err, ErrUnchanged) || errors.Is(err, ErrRebaseNeeded) || errors.Is(err, ErrIntegrated) ||
		status == http.StatusConflict && !errors.Is(err, ErrOtherLogin) && !errors.Is(err, ErrMerging)
}

func keepsHandle(handle retryHandle, status int, err error) bool {
	return handle != (retryHandle{}) && !uselessHandle(status, err)
}

// formFailure is the answer to a form that failed. form names it in the log.
type formFailure struct {
	form   string
	status int
	view   *view

	// restart is the pull request, which the page links to if the form can't
	// succeed later. It is empty for a form that opens a pull request or belongs to
	// the reviewer listing or the reviewers page, whose error page has a link of its
	// own.
	restart string
}

// failForm logs err and sends the page of f.
func (h *handler) failForm(w http.ResponseWriter, r *http.Request, f formFailure, err error) {
	if r.Context().Err() != nil {
		return // The browser is gone.
	}
	status, v := f.status, f.view
	v.NoForms = v.NoForms || errors.Is(err, errFormOrigin)
	if uselessHandle(status, err) {
		v.Restart = f.restart
	}
	if status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "10")
	}
	if status >= http.StatusInternalServerError {
		h.log.ErrorContext(r.Context(), f.form+" failed", "route", r.Pattern, "status", status, "error", err)
	} else {
		h.log.InfoContext(r.Context(), f.form+" refused", "route", r.Pattern, "status", status, "reason", err)
	}
	h.render(w, r, status, v)
}

// commentFailure returns the status and the page for an error of postComment.
// Where the comment may exist, also from an earlier attempt, the page says so.
func commentFailure(err error) (int, *view) {
	const maybe = " Your comment may have been posted. To make sure, fill in this form with the same values as before and send it again. It is posted only once."
	page := func(status int, title, message string) (int, *view) {
		return status, &view{Template: errorPage, Title: title, Message: message}
	}
	switch {
	case errors.Is(err, errFormOrigin):
		return page(http.StatusForbidden, "Comment refused", "The request didn't come from a page of this site. Open the pull request and comment from there.")
	case errors.Is(err, errOtherForm):
		return page(http.StatusForbidden, "Comment refused", "The form belongs to another account, repository or pull request, or to a reply to another comment, so this attempt posted nothing. An earlier attempt may have posted your comment. Look for it in the pull request before you comment again. If the pull request has a newer version since then, its page no longer shows that comment, and only the API still lists it under the earlier version.")
	case errors.Is(err, errStaleForm):
		return page(http.StatusForbidden, "Form out of date", "This attempt posted nothing, because you signed in again or the form expired. Fill in this form with the same values as before. If an earlier attempt posted it, it isn't posted twice.")
	case errors.Is(err, errForm):
		return page(http.StatusBadRequest, "Comment refused", "The form is malformed, so this attempt posted nothing.")
	case errors.Is(err, errFormTooLarge):
		return page(http.StatusRequestEntityTooLarge, "Comment too long", "This attempt posted nothing. A comment can have about 16,000 characters, and fewer if it has quotes, line breaks or characters outside ASCII.")
	case errors.Is(err, errBusy), errors.Is(err, errUnavailable):
		// errUnavailable can wrap a status that is about the forge's own secret.
		return page(http.StatusServiceUnavailable, "Comment not confirmed", "The server is busy or can't check your sign-in."+maybe)
	}

	code := statusCode(err)
	if errors.Is(err, errSession) {
		code = http.StatusUnauthorized
	}
	switch code {
	case http.StatusUnauthorized:
		status, v := page(code, "Session ended", "Sign in again in the new tab, and then return to this page."+maybe)
		v.OfferSignIn = true
		return status, v
	case http.StatusForbidden:
		status, v := page(code, "Comment refused", "Commenting needs an account with write access. If you have both, sign in again in the new tab, and then return to this page."+maybe)
		v.OfferSignIn = true
		return status, v
	case http.StatusNotFound:
		return page(code, "Not found", "The pull request or the comment to reply to doesn't exist, or you don't have access to it."+maybe)
	case http.StatusConflict:
		return page(code, "Form already used", "This attempt posted nothing, because the key of this form was already used for another request, such as a comment with another text. What that request did stays. Open the pull request to post a new comment.")
	case http.StatusUnprocessableEntity:
		return page(code, "Comment refused", "A comment can't be empty or hold a NUL character. This attempt posted nothing.")
	case http.StatusTooManyRequests:
		return page(code, "Storage busy", "The storage server is busy. Wait a few seconds."+maybe)
	}
	return page(http.StatusServiceUnavailable, "Comment not confirmed", "Storage or the database didn't answer as expected. Wait a few seconds."+maybe)
}

// closeFailure is commentFailure for postClose.
func closeFailure(err error) (int, *view) {
	const maybe = " The pull request may be closed. To make sure, send this form again. It closes the pull request only once."
	page := func(status int, title, message string) (int, *view) {
		return status, &view{Template: errorPage, Title: title, Message: message}
	}
	switch {
	case errors.Is(err, errFormOrigin):
		return page(http.StatusForbidden, "Close refused", "The request didn't come from a page of this site. Open the pull request and close it from there.")
	case errors.Is(err, errOtherForm):
		return page(http.StatusForbidden, "Close refused", "The form belongs to another account, repository or pull request, so this attempt closed nothing. An earlier attempt may have closed the pull request. Open it to see its state.")
	case errors.Is(err, errStaleForm):
		return page(http.StatusForbidden, "Form out of date", "This attempt closed nothing, because you signed in again or the form expired. Send this form to close the pull request. If an earlier attempt closed it, nothing more changes.")
	case errors.Is(err, errForm):
		return page(http.StatusBadRequest, "Close refused", "The form is malformed, so this attempt closed nothing.")
	case errors.Is(err, errFormTooLarge):
		return page(http.StatusRequestEntityTooLarge, "Close refused", "The form is too large, so this attempt closed nothing.")
	case errors.Is(err, errBusy), errors.Is(err, errUnavailable):
		return page(http.StatusServiceUnavailable, "Close not confirmed", "The server is busy or can't check your sign-in."+maybe)
	case errors.Is(err, ErrMerging):
		return page(http.StatusConflict, "Merge pending", "A merge of the pull request is pending, so this form closed nothing. Wait until the merge has ended. If it was canceled, send this form again to close the pull request. A merged pull request can't be closed.")
	}

	code := statusCode(err)
	if errors.Is(err, errSession) {
		code = http.StatusUnauthorized
	}
	switch code {
	case http.StatusUnauthorized:
		status, v := page(code, "Session ended", "Sign in again in the new tab, and then return to this page."+maybe)
		v.OfferSignIn = true
		return status, v
	case http.StatusForbidden:
		status, v := page(code, "Close refused", "Closing needs an account with write access. If you have both, sign in again in the new tab, and then return to this page."+maybe)
		v.OfferSignIn = true
		return status, v
	case http.StatusNotFound:
		return page(code, "Not found", "The pull request doesn't exist, or you don't have access to it."+maybe)
	case http.StatusConflict:
		return page(code, "Close refused", "This form closed nothing. Either the pull request was closed, merged or refreshed after this form was made, or the key of this form was already used for another request. Open the pull request to see its current state.")
	case http.StatusTooManyRequests:
		return page(code, "Storage busy", "The storage server is busy. Wait a few seconds."+maybe)
	}
	return page(http.StatusServiceUnavailable, "Close not confirmed", "Storage or the database didn't answer as expected. Wait a few seconds."+maybe)
}
