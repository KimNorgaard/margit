package pulls

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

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
	req, err := newComment(p.IdempotencyKey, p.VersionID, p.ParentID, p.Body)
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
// same rules. Status 409 means that p closed nothing. After any other error
// but one from Confirm, the pull request may be closed.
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

// sessionWriter is writer for a visitor with a session. confirm and writeAccess
// are those of CommentPost.
func (c call) sessionWriter(ctx context.Context, confirm func(accountID, repositoryID string) error, writeAccess func(context.Context) (string, error)) (Actor, string, error) {
	return c.writer(ctx, func(accountID, repositoryID string) error {
		if err := confirm(accountID, repositoryID); err != nil {
			return err
		}
		id, err := writeAccess(ctx)
		if err != nil {
			return sessionWriteError(err)
		}
		if id != repositoryID {
			return errTwoRepositories
		}
		return nil
	})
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
