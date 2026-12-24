package webui

import (
	"context"
	"crypto/sha512"
	"encoding/json/v2"
	"errors"
	"net/http"
	"regexp"
	"strings"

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
)

// These errors never wrap their cause, because it can quote what the visitor
// wrote and errors are logged.
var (
	errForm         = errors.New("webui: malformed form")
	errFormTooLarge = errors.New("webui: form too large")

	errFormOrigin = errors.New("webui: form from another site")
	errStaleForm  = errors.New("webui: stale form token")
	errOtherForm  = errors.New("webui: form of another account, repository, pull request or comment")
	errBusy       = errors.New("webui: too many pages at once")
)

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
// pull request.
type formUse struct{ accountID, repositoryID, action, pullRequestID string }

// retryHandle lets a visitor send a form again after an unknown outcome. See
// docs/adr/0090-browser-review-actions.md.
type retryHandle struct {
	key string

	// versionID is empty for a form that opens a pull request.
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
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBody)
	if err := r.ParseForm(); err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return commentForm{}, errFormTooLarge
		}
		return commentForm{}, errForm
	}

	// PostForm leaves out the query, and is empty for another content type.
	fields := []string{"csrf", "idempotency_key", "version_id", "context", "body"}
	reply := r.PostForm.Has("parent_id")
	if reply {
		fields = append(fields, "parent_id")
	}
	if len(r.PostForm) != len(fields) {
		return commentForm{}, errForm
	}
	for _, name := range fields {
		if len(r.PostForm[name]) != 1 {
			return commentForm{}, errForm
		}
	}
	f := commentForm{csrf: r.PostForm.Get("csrf"), handle: retryHandle{
		key:       r.PostForm.Get("idempotency_key"),
		versionID: r.PostForm.Get("version_id"),
		context:   r.PostForm.Get("context"),
	}, parentID: r.PostForm.Get("parent_id")}

	// A version ID and a comment ID are ULIDs, like a session ID. An empty parent
	// would turn a reply into a comment of its own.
	if reply && !sessionID.MatchString(f.parentID) {
		return commentForm{}, errForm
	}
	if !validRetryKey(f.handle.key) || !sessionID.MatchString(f.handle.versionID) || !retryContext.MatchString(f.handle.context) {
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

// commentFormView is an empty comment form with its retry handle.
type commentFormView struct {
	URL, Key, Version, Context string

	// Pull is the URL of the pull request.
	Pull string

	// AskParent adds a field for the ID of the comment to reply to, and says how
	// to find it. An error page has it for a reply, because it can't repeat the ID.
	AskParent bool
}

func newCommentFormView(r *http.Request, h retryHandle) *commentFormView {
	pull := pullURL(&storageapiv1.Repository{Org: r.PathValue("org"), Name: r.PathValue("repo")}, r.PathValue("id"))
	return &commentFormView{
		URL: pull + "/comments", Pull: pull,
		Key: h.key, Version: h.versionID, Context: h.context,
	}
}

// offerComment adds a comment form to the page of pr and a reply form to each of
// its comments, or a note if the visitor can't comment. An outage costs only the form, but a session that storage
// refuses costs the page, so that error is returned. This check spares a visitor
// from writing a comment in vain, and postComment repeats it.
func (h *handler) offerComment(ctx context.Context, r *http.Request, v *view, pr *PullDetails) error {
	const denied = "You can't comment here. Commenting needs an account with write access. If you have both, sign out and sign in again."
	s, err := h.session(r)
	if err != nil || s == nil {
		return err
	}
	caller, err := h.client.VerifiedCaller(ctx)
	if err == nil && (caller.Kind != storageapiv1.Human || caller.AccountId == nil) {
		v.CommentNote = denied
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
		v.CommentNote = denied
	case err != nil:
		// The text of a caller error can name the subject and the account.
		h.log.WarnContext(ctx, "pull request page without a comment form", "status", statusCode(err),
			"no_route", errors.Is(err, client.ErrWriteAccessUnavailable), "timeout", ctx.Err() != nil)
		v.CommentNote = "Comments can't be posted right now. Reload the page to try again."
	default:
		form := func(parentID string) *commentFormView {
			use := formUse{*caller.AccountId, repositoryID, commentAction(parentID), pr.ID}
			return newCommentFormView(r, newRetryHandle(use, pr.VersionID))
		}
		v.CommentForm = form("")
		for i := range v.Pull.Comments {
			v.Pull.Comments[i].Reply = form(v.Pull.Comments[i].ID)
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
	org, id := r.PathValue("org"), r.PathValue("id")
	if !orgName.MatchString(org) || org == reservedOrg || !sessionID.MatchString(id) {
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
	redirect(w, pullURL(&storageapiv1.Repository{Org: org, Name: r.PathValue("repo")}, id))
}

// addComment makes every check of f and then posts it. formErr is what
// readCommentForm returned with f. It and a stale form token refuse f only once
// the context matches, because their pages offer the handle again.
func (h *handler) addComment(r *http.Request, f commentForm, formErr error) error {
	select {
	case h.pages <- struct{}{}:
		defer func() { <-h.pages }()
	default:
		return errBusy
	}
	ctx, cancel := context.WithTimeout(r.Context(), apiTimeout)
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

	org, repo, id := r.PathValue("org"), r.PathValue("repo"), r.PathValue("id")
	var parentID *string
	if f.parentID != "" {
		parentID = &f.parentID
	}
	return h.auth.AddComment(ctx, c, CommentPost{
		Org: org, Repo: repo, PullRequestID: id, VersionID: f.handle.versionID,
		IdempotencyKey: f.handle.key, Body: f.body, ParentID: parentID,
		Confirm: func(accountID, repositoryID string) error {
			switch {
			case !f.handle.matches(formUse{accountID, repositoryID, commentAction(f.parentID), id}):
				return errOtherForm
			case !valid:
				return errStaleForm
			}
			return formErr
		},
		WriteAccess: func(ctx context.Context) (string, error) {
			return h.auth.Sessions.WriteAccess(ctx, s.id, s.digest, org, repo)
		},
	})
}

// failComment answers a refused or failed comment. The page repeats nothing of
// the request but the handle of f, in an empty form, and not even that if the
// handle is empty or err makes it useless. The form for a reply asks for the
// parent again.
func (h *handler) failComment(w http.ResponseWriter, r *http.Request, f commentForm, err error) {
	if r.Context().Err() != nil {
		return // The browser is gone.
	}
	status, v := commentFailure(err)
	v.NoForms = errors.Is(err, errFormOrigin)
	if errors.Is(err, errOtherForm) || status == http.StatusConflict {
		f.handle = retryHandle{}
		v.Restart = pullURL(&storageapiv1.Repository{Org: r.PathValue("org"), Name: r.PathValue("repo")}, r.PathValue("id"))
	}
	if f.handle != (retryHandle{}) {
		v.CommentForm = newCommentFormView(r, f.handle)
		v.CommentForm.AskParent = f.parentID != ""
	}
	if status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "10")
	}
	if status >= http.StatusInternalServerError {
		h.log.ErrorContext(r.Context(), "comment failed", "route", r.Pattern, "status", status, "error", err)
	} else {
		h.log.InfoContext(r.Context(), "comment refused", "route", r.Pattern, "status", status, "reason", err)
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
		return page(code, "Form already used", "This form already posted a comment with another text, and that comment stays. Open the pull request to post a new one.")
	case http.StatusUnprocessableEntity:
		return page(code, "Comment refused", "A comment can't be empty or hold a NUL character. This attempt posted nothing.")
	case http.StatusTooManyRequests:
		return page(code, "Storage busy", "The storage server is busy. Wait a few seconds."+maybe)
	}
	return page(http.StatusServiceUnavailable, "Comment not confirmed", "Storage or the database didn't answer as expected. Wait a few seconds."+maybe)
}
