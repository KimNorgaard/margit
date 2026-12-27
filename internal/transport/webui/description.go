package webui

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	actionDescription = "description"
	routeDescription  = "description"
)

// revisionNumber matches a revision up to ten digits. The Forge API has the
// exact limit.
var revisionNumber = regexp.MustCompile(`^[1-9][0-9]{0,9}$`)

// DescriptionPost is a submitted description. Its strings come from the visitor.
type DescriptionPost struct {
	Org, Repo, PullRequestID string

	// Revision is the one that the form was made from.
	Revision string

	IdempotencyKey, Description string

	// Confirm and WriteAccess are those of CommentPost.
	Confirm     func(accountID, repositoryID string) error
	WriteAccess func(ctx context.Context) (repositoryID string, err error)
}

// descriptionForm is the form to edit the description. Its handle has the
// revision in the place of the version ID.
type descriptionForm struct {
	pullFormView

	// Text is the stored text, including any bidirectional control characters,
	// because saving the form would otherwise remove them.
	Text string
}

// newDescriptionForm returns the form for the text and revision of pr.
func newDescriptionForm(r *http.Request, u formUse, pr *PullDetails) *descriptionForm {
	u.action = actionDescription
	h := newRetryHandle(u, strconv.FormatInt(pr.DescriptionRevision, 10))
	return &descriptionForm{*newPullFormView(r, routeDescription, h), pr.Description}
}

// readDescriptionForm reads the body of a description form, as readCloseForm
// does. The text can be empty.
func readDescriptionForm(w http.ResponseWriter, r *http.Request) (csrf string, handle retryHandle, text string, err error) {
	if err := parseForm(w, r); err != nil {
		return "", retryHandle{}, "", err
	}
	csrf, handle, err = readUnversionedHandle(r, "description_revision", "description")
	if err != nil {
		return "", retryHandle{}, "", err
	}
	handle.versionID = r.PostForm.Get("description_revision")
	if !revisionNumber.MatchString(handle.versionID) {
		return "", retryHandle{}, "", errForm
	}

	// As in readCommentForm.
	text = strings.ReplaceAll(r.PostForm.Get("description"), "\r\n", "\n")
	b, err := json.Marshal(struct {
		Description string         `json:"description"`
		Revision    jsontext.Value `json:"description_revision"`
	}{text, jsontext.Value(handle.versionID)})
	if err != nil {
		return "", retryHandle{}, "", errForm
	}
	if len(b) > maxAPIBody {
		return "", retryHandle{}, "", errFormTooLarge
	}
	return csrf, handle, text, nil
}

// postDescription stores the description of a pull request and returns to it.
func (h *handler) postDescription(w http.ResponseWriter, r *http.Request) {
	if !h.auth.sameOrigin(r) {
		h.failDescription(w, r, false, errFormOrigin)
		return
	}
	if !validPullPath(r) {
		h.fail(w, r, errNotFound)
		return
	}

	// The body comes first, as in postComment.
	csrf, handle, text, err := readDescriptionForm(w, r)
	maybeStored := false
	if err == nil {
		err = h.submit(r, submission{csrf, handle, actionDescription, nil}, func(ctx context.Context, c *client.Client, a formAccess) error {
			var err error
			maybeStored, err = h.auth.EditDescription(ctx, c, DescriptionPost{
				Org: r.PathValue("org"), Repo: r.PathValue("repo"), PullRequestID: r.PathValue("id"),
				Revision: handle.versionID, IdempotencyKey: handle.key, Description: text,
				Confirm: a.confirm, WriteAccess: a.writeAccess,
			})
			return err
		})
	}
	if err != nil {
		h.failDescription(w, r, maybeStored, err)
		return
	}
	redirect(w, requestPullURL(r))
}

// failDescription answers a refused or failed edit. The page never has the form
// or its handle. An empty form would erase the text, and after a restore of the
// database the same revision can be another text. maybeStored is that of
// Auth.EditDescription, or false if it wasn't called.
func (h *handler) failDescription(w http.ResponseWriter, r *http.Request, maybeStored bool, err error) {
	status, v := descriptionFailure(maybeStored, err)
	v.Restart = requestPullURL(r)
	h.failForm(w, r, formFailure{"description", status, v, v.Restart}, err)
}

// descriptionFailure is commentFailure for postDescription.
func descriptionFailure(maybeStored bool, err error) (int, *view) {
	const (
		nothing = " This attempt stored nothing."
		maybe   = " Your text may have been stored. Open the pull request to see its description."
		back    = " Your browser may still have the text if you go back."
	)
	page := func(status int, title, message string) (int, *view) {
		return status, &view{Template: errorPage, Title: title, Message: message}
	}
	switch {
	case errors.Is(err, errFormOrigin):
		return page(http.StatusForbidden, "Edit refused", "The request didn't come from a page of this site. Open the pull request and edit its description from there.")
	case errors.Is(err, errOtherForm):
		return page(http.StatusForbidden, "Edit refused", "The form belongs to another account, repository or pull request."+nothing+back)
	case errors.Is(err, errStaleForm):
		return page(http.StatusForbidden, "Form out of date", "You signed in again or the form expired."+nothing+back)
	case errors.Is(err, errForm):
		return page(http.StatusBadRequest, "Edit refused", "The form is malformed."+nothing)
	case errors.Is(err, errFormTooLarge):
		return page(http.StatusRequestEntityTooLarge, "Description too long", "A description can have about 16,000 characters, and fewer if it has quotes, line breaks or characters outside ASCII."+nothing+back)
	case errors.Is(err, errBusy), errors.Is(err, errUnavailable):
		return page(http.StatusServiceUnavailable, "Edit refused", "The server is busy or can't check your sign-in."+nothing+back)
	}

	// Each status below but 409 and 422 can come before the edit or after its commit.
	outcome, unavailable := nothing, "Edit refused"
	if maybeStored {
		outcome, unavailable = maybe, "Edit not confirmed"
	}
	code := statusCode(err)
	if errors.Is(err, errSession) {
		code = http.StatusUnauthorized
	}
	switch code {
	case http.StatusUnauthorized:
		status, v := page(code, "Session ended", "Sign in again."+outcome+back)
		v.OfferSignIn = true
		return status, v
	case http.StatusForbidden:
		status, v := page(code, "Edit refused", "Only the person who opened the pull request can edit its description, and only with write access. If that is you, sign in again."+outcome+back)
		v.OfferSignIn = true
		return status, v
	case http.StatusNotFound:
		return page(code, "Not found", "The pull request doesn't exist, or you don't have access to it."+outcome)
	case http.StatusConflict:
		return page(code, "Description changed", "The description was changed after this form was made, or the form was already used for another text."+nothing+back)
	case http.StatusUnprocessableEntity:
		return page(code, "Edit refused", "A description can't hold a NUL character."+nothing+back)
	case http.StatusTooManyRequests:
		return page(code, "Storage busy", "The storage server is busy."+outcome+back)
	}
	return page(http.StatusServiceUnavailable, unavailable, "Storage or the database didn't answer as expected."+outcome+back)
}
