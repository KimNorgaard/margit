package reviewers

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/KimNorgaard/margit/pkg/client"
)

// ListingPost is a request of a signed-in visitor, sent with a form of the web
// UI, to list themselves or withdraw. All its strings come from the visitor's
// request.
type ListingPost struct {
	Org, Repo, IdempotencyKey string

	// Confirm gets the IDs of the visitor's account and of the repository from
	// storage's answers, before the database is used. It must refuse a form whose
	// token was made with another CSRF key, because a form has no consent value.
	// An error ends the request and is returned as it is.
	Confirm func(accountID, repositoryID string) error

	// WriteAccess is client.Sessions.WriteAccess for the visitor's session and the
	// repository.
	WriteAccess func(ctx context.Context) (repositoryID string, err error)
}

// PostListing is AddListing for the web UI. storage acts as the signed-in
// visitor with a token that only reads.
//
// An error that has a method HTTPStatus is a refusal with the status of the API.
// No error holds text from storage or the database. After any error but one from
// Confirm, the person may be listed, and sending the same key again is safe.
//
// The key belongs to the form's operation, so using it in the API, or the other
// way around, is a conflict. A retry finds the first result even if the CSRF key
// was replaced in between and Confirm accepts a new form token.
func PostListing(ctx context.Context, db *sql.DB, storage *client.Client, p ListingPost) error {
	return post(ctx, db, storage, p, listReviewer)
}

// PostWithdrawal is WithdrawListing for the web UI, under the rules of
// PostListing.
func PostWithdrawal(ctx context.Context, db *sql.DB, storage *client.Client, p ListingPost) error {
	return post(ctx, db, storage, p, withdrawReviewer)
}

func post(ctx context.Context, db *sql.DB, storage *client.Client, p ListingPost, c change) error {
	caller, repositoryID, err := access(ctx, storage, p.Org, p.Repo)
	if err != nil {
		return err
	}
	if err := p.Confirm(*caller.AccountId, repositoryID); err != nil {
		return err
	}
	id, err := p.WriteAccess(ctx)
	if err != nil {
		return sessionWriteError(err)
	}
	if id != repositoryID {
		return errTwoRepositories
	}
	if err := checkKey(p.IdempotencyKey); err != nil {
		return &searchRefusal{http.StatusUnprocessableEntity, strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": ")}
	}

	// The API refuses an empty consent value, so its requests never have this
	// digest.
	_, err = commit(ctx, db, Request{
		RepositoryID: repositoryID, AccountID: *caller.AccountId, Subject: caller.Subject, IdempotencyKey: p.IdempotencyKey,
	}, c, digestOf(c.operation, ""))
	return changeError(err)
}

// sessionWriteError is searchStorageError for client.Sessions.WriteAccess. A 403
// there without client.ErrWriteDenied means that storage refused the forge's own
// secret, which says nothing about the visitor.
func sessionWriteError(err error) error {
	if errors.Is(err, client.ErrWriteAccessUnavailable) {
		return errors.New("reviewers: storage doesn't serve the session write access route")
	}
	if e, ok := errors.AsType[*client.Error](err); ok {
		switch {
		case e.StatusCode == http.StatusForbidden && !errors.Is(err, client.ErrWriteDenied):
			return errors.New("reviewers: storage refused the session secret")
		case e.StatusCode == http.StatusNotFound:
			return &searchRefusal{http.StatusNotFound, "repository not found"}
		}
	}
	return searchStorageError("write access", err)
}
