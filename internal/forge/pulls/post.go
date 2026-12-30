package pulls

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// CommentPost is a comment that a signed-in visitor sends with a form of the web
// UI. All its strings come from the visitor's request.
type CommentPost struct {
	Org, Repo, PullRequestID, VersionID string

	IdempotencyKey, Body string

	// ParentID is the comment to reply to, on the same version, or nil. An empty
	// ID is refused.
	ParentID *string

	// Confirm gets the IDs of the visitor's account and of the repository from
	// storage's answers, before anything is looked up in the database. An error
	// ends the request and is returned as it is.
	Confirm func(accountID, repositoryID string) error

	// WriteAccess is client.Sessions.WriteAccess for the visitor's session and the
	// repository.
	WriteAccess func(ctx context.Context) (repositoryID string, err error)
}

// PostComment is the API's route for a new comment, for the web UI. It differs
// only in how storage confirms write access, because storage acts as the
// signed-in visitor with a token that only reads. The caller has checked the
// size of the request.
//
// An error that has a method HTTPStatus is a refusal with the status of the API.
// No error holds text from storage, the database or the comment. After any error
// but one from Confirm, the comment may exist, and sending it again with the same
// key is safe.
func PostComment(ctx context.Context, db *sql.DB, storage *client.Client, p CommentPost) error {
	c := call{client: storage, org: p.Org, repo: p.Repo}
	author, repositoryID, err := c.sessionWriter(ctx, p.Confirm, p.WriteAccess)
	if err != nil {
		return err
	}
	req, err := newComment(p.IdempotencyKey, p.VersionID, p.ParentID, p.Body, Position{})
	if err != nil {
		return err
	}
	req.Author, req.Version.RepositoryID, req.Version.PullRequestID = author, repositoryID, p.PullRequestID
	_, err = c.comment(ctx, db, req)
	return err
}

// ClosePost is a close that a signed-in visitor sends with a form of the web UI.
// All its strings come from the visitor's request.
type ClosePost struct {
	Org, Repo, PullRequestID string

	// VersionID is the version that the visitor saw as the current one.
	VersionID string

	IdempotencyKey string

	// Confirm and WriteAccess are those of CommentPost.
	Confirm     func(accountID, repositoryID string) error
	WriteAccess func(ctx context.Context) (repositoryID string, err error)
}

// PostClose is the API's route to close a pull request, for the web UI. It
// differs from it as PostComment does from its route, and its errors follow the
// same rules. Status 409 means that p closed nothing. It wraps ErrMerging if a merge
// of the pull request is pending, and sending p again with the same key can succeed
// if the merge is canceled. After any other error but one from Confirm, the pull
// request may be closed.
func PostClose(ctx context.Context, db *sql.DB, storage *client.Client, p ClosePost) error {
	c := call{client: storage, org: p.Org, repo: p.Repo}
	closer, repositoryID, err := c.sessionWriter(ctx, p.Confirm, p.WriteAccess)
	if err != nil {
		return err
	}
	req, err := newClose(p.IdempotencyKey, p.VersionID)
	if err != nil {
		return err
	}
	req.Closer, req.Version.RepositoryID, req.Version.PullRequestID = closer, repositoryID, p.PullRequestID
	_, err = c.close(ctx, db, req)
	return err
}

// MergePost is a merge that a signed-in visitor asks for with a form of the web UI. All
// its strings come from the visitor's request.
type MergePost struct {
	Org, Repo, PullRequestID string

	// VersionID is the version that the visitor saw as the current one.
	VersionID string

	IdempotencyKey string

	// Confirm and WriteAccess are those of CommentPost.
	Confirm     func(accountID, repositoryID string) error
	WriteAccess func(ctx context.Context) (repositoryID string, err error)
}

// PostMerge reserves a merge for the web UI and sends nothing to storage that could
// commit one. The visitor has to confirm the merge on storage's page, and
// PendingBrowserMerge returns what that needs. MergeRecovery ends a merge that nobody
// confirms, so a build that serves the form must require -recover-merges.
//
// credential is the forge's own, as for client.GetRegistration. Without it, nothing is
// reserved. The caller has checked the origin of the request, and Confirm checks the
// form token, which takes the place of the API's intent value
// (docs/adr/0099-forge-writes-after-restore.md#merge).
//
// It returns nil if the merge is reserved or already committed, for a retry too. A retry
// through another login of the account gets nil for a merge that only the first login can
// confirm. The errors follow the rules of PostComment. Status 409 or 422 means that p has
// no pending merge, and 422 is also the answer for a version that isn't a fast-forward,
// unless the key already has a merge. A 409 wraps ErrMerging if another merge of the pull
// request is pending, and sending p again with the same key can then succeed if that one
// is canceled.
func PostMerge(ctx context.Context, db *sql.DB, storage *client.Client, credential string, p MergePost) error {
	c := call{client: storage, org: p.Org, repo: p.Repo}
	actor, repositoryID, err := c.sessionWriter(ctx, p.Confirm, p.WriteAccess)
	if err != nil {
		return err
	}
	in, err := newClose(p.IdempotencyKey, p.VersionID)
	if err != nil {
		return err
	}
	req := MergeRequest{Version: in.Version, Actor: actor, IdempotencyKey: in.IdempotencyKey, browser: true}
	req.Version.RepositoryID, req.Version.PullRequestID = repositoryID, p.PullRequestID
	op, _, err := c.merge(ctx, db, req, credential, func(ctx context.Context) error {
		return checkSessionWrite(ctx, repositoryID, p.WriteAccess)
	})
	if err != nil {
		return mergeRefusal(err)
	}
	if op.State == string(storageapiv1.Cancelled) { //nolint:misspell // The receipt's spelling.
		return errMergeCanceled
	}
	return nil
}

// DescriptionPost is a description that a signed-in visitor sends with a form of
// the web UI. All its strings come from the visitor's request.
type DescriptionPost struct {
	Org, Repo, PullRequestID string

	// Revision is the one that the visitor edited, in decimal.
	Revision string

	IdempotencyKey, Description string

	// Confirm and WriteAccess are those of CommentPost.
	Confirm     func(accountID, repositoryID string) error
	WriteAccess func(ctx context.Context) (repositoryID string, err error)
}

// PostDescription is the API's route to edit a description, for the web UI. It
// differs from it as PostComment does from its route, and its errors follow the
// same rules, except that with an error, maybeStored reports whether p can have
// stored the text. An earlier attempt with the same key can have stored it either
// way.
func PostDescription(ctx context.Context, db *sql.DB, storage *client.Client, p DescriptionPost) (maybeStored bool, err error) {
	c := call{client: storage, org: p.Org, repo: p.Repo}
	editor, repositoryID, err := c.sessionWriter(ctx, p.Confirm, p.WriteAccess)
	if err != nil {
		return false, err
	}
	req, err := newEdit(p.IdempotencyKey, p.Description, p.Revision)
	if err != nil {
		return false, err
	}
	req.Editor, req.RepositoryID, req.PullRequestID = editor, repositoryID, p.PullRequestID
	_, maybeStored, err = c.editDescription(ctx, db, req)
	return maybeStored, err
}

// OpenPost is a new pull request that a signed-in visitor sends with a form of the
// web UI. All its strings but those of the session come from the visitor's request.
// It holds secrets, so never log it.
type OpenPost struct {
	Org, Repo string

	IdempotencyKey, Title, Description string

	// SourceRef and TargetRef are full names.
	SourceRef, TargetRef string

	// Confirm is that of CommentPost.
	Confirm func(accountID, repositoryID string) error

	// Sessions confirms write access and registers for the visitor's session, which
	// has SessionID and SessionDigest. It is never nil.
	Sessions                 *client.Sessions
	SessionID, SessionDigest string
}

// PostOpen is the API's route to open a pull request, for the web UI, and returns
// the ID of the pull request. storage has a read token of the same session, and
// credential is the forge's own, as for client.GetRegistration.
//
// It differs from its route as PostComment does. It also registers the pull request
// with the session, and never opens one without registration
// (docs/adr/0090-browser-review-actions.md#registration-and-retries).
//
// The caller has checked the origin of the request. Confirm checks the form token
// and the handle, retries included, and runs before the key is looked up. The errors
// follow the rules of PostComment, and a refusal can also wrap one of these:
//
//   - ErrNotPending: storage refused the registration for good, so the form needs a
//     new key.
//   - ErrOtherLogin: only the login that sent the form first can finish it, with
//     the same key.
//   - ErrUnregistrable: this request opened nothing, and only the API can.
//
// After any other error but one from Confirm, whatever its status, a registration can
// be pending, and only the same key can finish it.
//
// PostOpen gives its work 90 seconds. Subtracting a send that registered nothing has
// 10 seconds of its own, also after that deadline or the end of ctx, so PostOpen can
// take about 100 seconds. An earlier deadline of ctx can cut a registration off, which
// leaves it pending.
func PostOpen(ctx context.Context, db *sql.DB, storage *client.Client, credential string, p OpenPost) (id string, err error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	c := call{client: storage, org: p.Org, repo: p.Repo}
	d := Dispatcher{
		Storage: storage, Credential: credential, Org: p.Org, Repo: p.Repo,
		Sessions: p.Sessions, SessionID: p.SessionID, SessionDigest: p.SessionDigest,
	}
	opener, repositoryID, err := c.sessionRegistrant(ctx, p.Confirm, &d)
	if err != nil {
		return "", err
	}
	req, err := newOpen(OpenRequest{
		IdempotencyKey: p.IdempotencyKey, Title: p.Title, Description: p.Description, SourceRef: p.SourceRef, TargetRef: p.TargetRef,
	})
	if err != nil {
		return "", err
	}
	req.Opener, req.RepositoryID = opener, repositoryID
	pr, err := c.open(ctx, db, req, d)
	return pr.ID, err
}

// RefreshPost is a refresh that a signed-in visitor sends with a form of the web UI.
// All its strings but those of the session come from the visitor's request. It holds
// secrets, so never log it.
type RefreshPost struct {
	Org, Repo, PullRequestID string

	// VersionID is the version that the visitor saw as the current one.
	VersionID string

	IdempotencyKey string

	// Moved is as for ReadPull. With it, a branch that moved away and back counts as
	// moved, so the same commits can be recorded again. It comes from the forge's
	// configuration, never from the visitor's request.
	Moved MovedFunc

	// The rest is as in OpenPost.
	Confirm                  func(accountID, repositoryID string) error
	Sessions                 *client.Sessions
	SessionID, SessionDigest string
}

// PostRefresh is the API's route to refresh a pull request, for the web UI, in the
// way that PostOpen is the one to open it. It returns ErrUnregistrable also for a
// pull request that was opened without registration. A request with a new key also gets
// ErrUnchanged for the same commits if no branch move is confirmed. Otherwise it gets
// ErrRebaseNeeded if the branches have diverged and only the target has moved, and
// ErrIntegrated if the target contains the source.
//
// A refusal wraps ErrMerging if a merge of the pull request is pending. If the merge
// is canceled, sending p again with the same key can succeed. Status 409 without
// ErrMerging or ErrOtherLogin means that p never makes a version current.
func PostRefresh(ctx context.Context, db *sql.DB, storage *client.Client, credential string, p RefreshPost) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	c := call{client: storage, org: p.Org, repo: p.Repo, moved: p.Moved}
	d := Dispatcher{
		Storage: storage, Credential: credential, Org: p.Org, Repo: p.Repo,
		Sessions: p.Sessions, SessionID: p.SessionID, SessionDigest: p.SessionDigest,
	}
	author, repositoryID, err := c.sessionRegistrant(ctx, p.Confirm, &d)
	if err != nil {
		return err
	}
	in, err := newClose(p.IdempotencyKey, p.VersionID)
	if err != nil {
		return err
	}
	req := RefreshRequest{Version: in.Version, Author: author, IdempotencyKey: in.IdempotencyKey}
	req.Version.RepositoryID, req.Version.PullRequestID = repositoryID, p.PullRequestID
	_, err = c.refresh(ctx, db, req, d)
	return err
}

// sessionRegistrant is sessionWriter with the session of d, and sets d.CheckWrite to
// the same check of write access.
func (c call) sessionRegistrant(ctx context.Context, confirm func(accountID, repositoryID string) error, d *Dispatcher) (Actor, string, error) {
	writeAccess := func(ctx context.Context) (string, error) {
		return d.Sessions.WriteAccess(ctx, d.SessionID, d.SessionDigest, d.Org, d.Repo)
	}
	who, repositoryID, err := c.sessionWriter(ctx, confirm, writeAccess)
	d.CheckWrite = func(ctx context.Context) error { return checkSessionWrite(ctx, repositoryID, writeAccess) }
	return who, repositoryID, err
}

// sessionWriter is writer for a visitor with a session. confirm and writeAccess
// are those of CommentPost.
func (c call) sessionWriter(ctx context.Context, confirm func(accountID, repositoryID string) error, writeAccess func(context.Context) (string, error)) (Actor, string, error) {
	return c.writer(ctx, func(accountID, repositoryID string) error {
		if err := confirm(accountID, repositoryID); err != nil {
			return err
		}
		return checkSessionWrite(ctx, repositoryID, writeAccess)
	})
}

// checkSessionWrite is the handler's checkWrite for a visitor with a session.
func checkSessionWrite(ctx context.Context, repositoryID string, writeAccess func(context.Context) (string, error)) error {
	id, err := writeAccess(ctx)
	if err != nil {
		return sessionWriteError(err)
	}
	if id != repositoryID {
		return errTwoRepositories
	}
	return nil
}

// sessionWriteError is storageError for client.Sessions.WriteAccess. A 403
// there without client.ErrWriteDenied means that storage refused the forge's own
// secret, which is an outage and says nothing about the visitor. A 404 there
// always means a missing repository.
func sessionWriteError(err error) error {
	if status(err) == http.StatusForbidden && !errors.Is(err, client.ErrWriteDenied) {
		return errors.New("pulls: storage refused the session secret")
	}
	if errors.Is(err, client.ErrWriteAccessUnavailable) {
		return errors.New("pulls: storage doesn't serve the session write access route")
	}
	if status(err) == http.StatusNotFound {
		return &refusal{http.StatusNotFound, "the repository no longer exists"}
	}
	return storageError("write access", err)
}
