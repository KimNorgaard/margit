package reviewers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
	caller, _, err := sessionWriter(ctx, storage, p, sessionWrite(p.WriteAccess))
	if err != nil {
		return err
	}

	// The API refuses an empty consent value, so its requests never have this
	// digest.
	_, err = commit(ctx, db, caller, c, digestOf(c.operation, ""))
	return changeError(err)
}

// AssignmentPost is a request of a signed-in visitor, sent with a form of the web
// UI, to assign or remove a reviewer. All its strings come from the visitor's
// request.
type AssignmentPost struct {
	Org, Repo, PullRequestID string

	Handle         string // the reviewer's whole handle
	IdempotencyKey string

	// Confirm is that of ListingPost. Its check of the form token stands in for the
	// intent value of the API.
	Confirm func(accountID, repositoryID string) error

	// WriteAccess and ActiveAccounts are those of PageRequest. Only PostRemoval uses
	// WriteAccess, and only PostAssignment uses ActiveAccounts.
	WriteAccess    func(ctx context.Context) (repositoryID string, err error)
	ActiveAccounts func(ctx context.Context, credential string, accountIDs []string) (repositoryID string, active []string, err error)
}

// PostAssignment is the API's route to assign a reviewer, for the web UI. storage
// acts as the signed-in visitor with a token that only reads, and credential is
// the forge's secret for p.ActiveAccounts.
//
// The rules for errors are those of PostListing, and no error holds the handle.
// The API and the forms share the keys and their results, so a retry with either
// changes nothing. A refusal wraps pulls.ErrMerging if a merge of the pull request
// is pending, and pulls.ErrMerged if the pull request is merged.
func PostAssignment(ctx context.Context, db *sql.DB, storage *client.Client, credential string, p AssignmentPost) error {
	caller, s, err := p.begin(ctx, storage, sessionActive(credential, p.ActiveAccounts))
	if err != nil {
		return err
	}
	_, err = s.assign(ctx, db, AssignRequest{
		RepositoryID: caller.RepositoryID, PullRequestID: p.PullRequestID,
		AssignerAccountID: caller.AccountID, AssignerSubject: caller.Subject,
		Handle: p.Handle, IdempotencyKey: p.IdempotencyKey,
	})
	return err
}

// PostRemoval is the API's route to remove a reviewer, for the web UI, under the
// rules of PostAssignment.
func PostRemoval(ctx context.Context, db *sql.DB, storage *client.Client, p AssignmentPost) error {
	caller, s, err := p.begin(ctx, storage, sessionWrite(p.WriteAccess))
	if err != nil {
		return err
	}
	return s.outcome(ctx, Remove(ctx, db, RemoveRequest{
		RepositoryID: caller.RepositoryID, PullRequestID: p.PullRequestID,
		RemoverAccountID: caller.AccountID, RemoverSubject: caller.Subject,
		Handle: p.Handle, IdempotencyKey: p.IdempotencyKey,
	}))
}

// begin answers a visitor who can't read the repository like ReadSessionPage.
func (p AssignmentPost) begin(ctx context.Context, storage *client.Client, check activeCheck) (Request, search, error) {
	caller, s, err := sessionWriter(ctx, storage, ListingPost{
		Org: p.Org, Repo: p.Repo, IdempotencyKey: p.IdempotencyKey, Confirm: p.Confirm,
	}, check)
	if errors.Is(err, errUnreadable) {
		err = errNoRepository
	}
	return caller, s, err
}

// sessionWriter is writer for a form, whose key it checks and returns too. It
// returns an error of p.Confirm as it is, before it checks write access. It uses
// check in place of p.WriteAccess.
func sessionWriter(ctx context.Context, storage *client.Client, p ListingPost, check activeCheck) (Request, search, error) {
	caller, repositoryID, err := access(ctx, storage, p.Org, p.Repo)
	if err != nil {
		return Request{}, search{}, err
	}
	if err := p.Confirm(*caller.AccountId, repositoryID); err != nil {
		return Request{}, search{}, err
	}
	s := search{check, repositoryID, *caller.AccountId}
	if _, err := s.active(ctx, nil); err != nil {
		return Request{}, search{}, err
	}
	if err := checkKey(p.IdempotencyKey); err != nil {
		return Request{}, search{}, &searchRefusal{http.StatusUnprocessableEntity, strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": ")}
	}
	return Request{
		RepositoryID: repositoryID, AccountID: *caller.AccountId, Subject: caller.Subject, IdempotencyKey: p.IdempotencyKey,
	}, s, nil
}

// sessionWrite is the activeCheck of a session for an operation that only checks
// write access, so it never gets account IDs.
func sessionWrite(writeAccess func(context.Context) (string, error)) activeCheck {
	return func(ctx context.Context, _ []string) (string, []string, error) {
		repositoryID, err := writeAccess(ctx)
		if err != nil {
			return "", nil, sessionError("write access", err)
		}
		return repositoryID, nil, nil
	}
}

// sessionActive is the activeCheck of a session for a search or an assignment.
func sessionActive(credential string, activeAccounts func(context.Context, string, []string) (string, []string, error)) activeCheck {
	return func(ctx context.Context, accountIDs []string) (string, []string, error) {
		repositoryID, active, err := activeAccounts(ctx, credential, accountIDs)
		if err != nil {
			return "", nil, sessionError("active accounts", err)
		}
		return repositoryID, active, nil
	}
}

// sessionError is searchStorageError for the methods WriteAccess and
// ActiveAccounts of client.Sessions. A 403 there without client.ErrWriteDenied
// means that storage refused one of the forge's own secrets, which says nothing
// about the visitor.
func sessionError(step string, err error) error {
	if errors.Is(err, client.ErrWriteAccessUnavailable) || errors.Is(err, client.ErrActiveAccountsUnavailable) {
		return fmt.Errorf("reviewers: storage doesn't serve the session route for the %s request", step)
	}
	if e, ok := errors.AsType[*client.Error](err); ok {
		switch {
		case e.StatusCode == http.StatusForbidden && e.Code != client.CodeInvalidReviewerClient && !errors.Is(err, client.ErrWriteDenied):
			return errors.New("reviewers: storage refused the session secret")
		case e.StatusCode == http.StatusNotFound:
			return errNoRepository
		}
	}
	return searchStorageError(step, err)
}
