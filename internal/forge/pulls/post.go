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
	author, repositoryID, err := c.writer(ctx, func(accountID, repositoryID string) error {
		if err := p.Confirm(accountID, repositoryID); err != nil {
			return err
		}
		id, err := p.WriteAccess(ctx)
		if err != nil {
			return sessionWriteError(err)
		}
		if id != repositoryID {
			return errTwoRepositories
		}
		return nil
	})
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
