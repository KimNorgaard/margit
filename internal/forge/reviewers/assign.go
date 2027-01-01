package reviewers

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/internal/forge/pulls"
)

var (
	// ErrNotFound means the repository has no pull request with the ID.
	ErrNotFound = errors.New("reviewers: no such pull request")

	// ErrClosed means the pull request is closed.
	ErrClosed = errors.New("reviewers: pull request is closed")

	// ErrNotAssignable means the handle belongs to nobody with an unexpired
	// listing in the repository, or to the opener of the pull request. A caller
	// that finds the account inactive must answer in the same way, so that nobody
	// learns which it was.
	ErrNotAssignable = errors.New("reviewers: person can't be assigned")
)

// AssignRequest is the input of StartAssignment and Assign. The pull request,
// the handle and the key come from the caller's request, and the repository ID
// and the assigner from storage's answers.
type AssignRequest struct {
	RepositoryID, PullRequestID string

	AssignerAccountID string

	// AssignerSubject is the issuer-qualified subject of the login that acted. It
	// can hold NUL. A retry doesn't change the recorded one.
	AssignerSubject string

	Handle         string // the reviewer's whole handle
	IdempotencyKey string // 1 to 255 visible ASCII characters

	// ReviewerAccountID is what StartAssignment returned, once storage said that
	// the account is active. StartAssignment ignores it.
	ReviewerAccountID string
}

// Assignment is the result of a request to assign a reviewer.
type Assignment struct {
	ReviewerAccountID string

	// Created is false if the person was already assigned. The request then
	// changed nothing, and the earlier assigner stays on record.
	Created bool
}

// StartAssignment returns what Assign returned for the same request, with done
// set. If the assigner hasn't used the idempotency key in the repository, it
// returns only the account ID of the person with the handle, and the caller asks
// storage whether that account is active before it calls Assign. It writes
// nothing.
//
// It returns ErrConflict if the key was used for another request, and otherwise
// the errors of Assign for a pull request that is missing or not open, and
// ErrNotAssignable. Like Assign, it refuses a malformed request before it looks up
// the key. A retry works in every state of the pull request, and after the
// reviewer was suspended or withdrew. If the schema doesn't match this build, it
// returns the errors of collabdb.Check.
//
// On every request, retries included, the caller first authenticates the
// assigner, checks write access and then checks the intent value of ADR 0099, or
// the form token of ADR 0095 for a browser form. Without that last check, a
// request from before a restore could assign a reviewer who was removed.
func StartAssignment(ctx context.Context, db *sql.DB, r AssignRequest) (a Assignment, done bool, err error) {
	if err := r.check(); err != nil {
		return Assignment{}, false, err
	}
	err = collabdb.ReadRepository(ctx, db, r.RepositoryID, func(tx *sql.Tx) error {
		// The key comes last. If another attempt with it commits in between and the
		// pull request is then closed, the retry still finds its result.
		candidate, candidateErr := r.candidate(ctx, tx)
		recorded, found, err := r.recorded(ctx, tx)
		if err != nil {
			return err
		}
		if found {
			a, done = recorded, true
			return nil
		}
		a.ReviewerAccountID = candidate
		return candidateErr
	})
	if err != nil {
		return Assignment{}, false, err
	}
	return a, done, nil
}

// Assign assigns the person as a reviewer of an open pull request, or keeps the
// assignment if there is one. It grants no access. It returns ErrNotFound if the
// pull request isn't in the repository, ErrClosed, pulls.ErrMerging or
// pulls.ErrMerged if it is in that state, and ErrNotAssignable if the handle and
// the account ID don't both belong to one person with an unexpired listing in the
// repository, or if that account opened the pull request.
//
// On every request, retries included, the caller makes the checks that
// StartAssignment requires and calls StartAssignment first. The idempotency key
// belongs to the assigner's account and the repository, and the other operations
// of this package and those of package pulls use the same keys. A concurrent
// request can use it after StartAssignment. If that was for the same pull
// request and handle, Assign returns its result, even if the login differs now.
// Any other use of the key in a well-formed request returns ErrConflict, before
// the errors above.
//
// A malformed request is refused before the key is looked up, even if the key was
// used. That is ErrInvalid for the key, ErrNotFound for a pull request ID that
// isn't a ULID, and ErrNotAssignable for a handle that isn't 1 to 64 characters
// from a-z, 0-9, _ and -.
//
// Those errors change nothing and don't record the key. If an earlier request
// used it, as with ErrConflict, it stays used. After any other error the
// assignment may exist, because the reply to the commit can be lost. Retrying
// with the same key is safe. If the schema doesn't match this build, it returns
// the errors of collabdb.Check.
func Assign(ctx context.Context, db *sql.DB, r AssignRequest) (Assignment, error) {
	if err := r.check(); err != nil {
		return Assignment{}, err
	}
	var a Assignment
	err := collabdb.Write(ctx, db, func(tx *sql.Tx) error {
		// The order of the locks is the pull request, the key and then the listing.
		// Closing takes the first two in this order and listing the last two, so no
		// two requests wait for each other.
		if _, err := tx.ExecContext(ctx, lockPull, r.RepositoryID, r.PullRequestID); err != nil {
			return fmt.Errorf("reviewers: lock pull request: %w", err)
		}
		var operation string
		err := tx.QueryRowContext(ctx, claimAssignment, r.RepositoryID, r.PullRequestID, r.ReviewerAccountID, r.Handle,
			r.AssignerAccountID, []byte(r.AssignerSubject), r.IdempotencyKey, r.digest()).Scan(&operation)
		claimed := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("reviewers: claim idempotency key: %w", err)
		}
		if !claimed {
			recorded, found, err := r.recorded(ctx, tx)
			if found || err != nil {
				a = recorded
				return err
			}
		}

		// The checks run in a statement after the lock, so they see what a request
		// that held it changed, and the time after the wait.
		res, err := tx.ExecContext(ctx, lockListing, r.RepositoryID, r.ReviewerAccountID)
		if err != nil {
			return fmt.Errorf("reviewers: lock listing: %w", err)
		}
		locked, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("reviewers: count locked listings: %w", err)
		}
		candidate, err := r.candidate(ctx, tx)
		if err != nil {
			return err
		}

		// Without a lock, candidate found a listing made after lockListing ran,
		// which can be withdrawn before the commit.
		if !claimed || locked == 0 || candidate != r.ReviewerAccountID {
			return ErrNotAssignable
		}
		a = Assignment{ReviewerAccountID: candidate, Created: operation == operationAssign}
		if !a.Created {
			return nil
		}
		_, err = tx.ExecContext(ctx, insertAssignment, r.RepositoryID, r.PullRequestID, r.ReviewerAccountID,
			r.AssignerAccountID, []byte(r.AssignerSubject))
		if err != nil {
			return fmt.Errorf("reviewers: insert assignment: %w", err)
		}
		return nil
	})
	if err != nil {
		return Assignment{}, err
	}
	return a, nil
}

// check refuses what no row can match, before it reaches the database. No recorded
// request has these values, so a used key can't make this a retry.
func (r AssignRequest) check() error {
	if err := checkKey(r.IdempotencyKey); err != nil {
		return err
	}
	if !searchULID.MatchString(r.PullRequestID) {
		return ErrNotFound
	}
	if r.Handle == "" || !searchText.MatchString(r.Handle) {
		return ErrNotAssignable
	}
	return nil
}

// digest covers what the caller sent. check has refused NUL in both fields, so
// it separates them unambiguously.
func (r AssignRequest) digest() []byte {
	return digestOf("assign reviewer", r.PullRequestID+"\x00"+r.Handle)
}

// candidate returns the account ID of the person with the handle, if they can be
// assigned now.
func (r AssignRequest) candidate(ctx context.Context, tx *sql.Tx) (string, error) {
	var state, opener, accountID string
	err := tx.QueryRowContext(ctx, selectCandidate, r.RepositoryID, r.PullRequestID, r.Handle).Scan(&state, &opener, &accountID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", ErrNotFound
	case err != nil:
		return "", fmt.Errorf("reviewers: look up reviewer: %w", err)
	}
	if err := requireOpen(state); err != nil {
		return "", err
	}
	if accountID == "" || accountID == opener {
		return "", ErrNotAssignable
	}
	return accountID, nil
}

// requireOpen returns why the reviewers of a pull request in state can't change, or
// nil if it is open. A pending merge has an error of its own, because the same
// request can succeed if the merge is canceled.
func requireOpen(state string) error {
	switch state {
	case "open":
		return nil
	case "merging":
		return pulls.ErrMerging
	case "merged":
		return pulls.ErrMerged
	}
	return ErrClosed
}

// recorded returns the result of the request that used r's idempotency key, and
// whether there is one. It returns ErrConflict if that was another request.
func (r AssignRequest) recorded(ctx context.Context, tx *sql.Tx) (a Assignment, found bool, err error) {
	var (
		stored    []byte
		operation string
	)
	err = tx.QueryRowContext(ctx, selectAssignmentKey, r.RepositoryID, r.AssignerAccountID, r.IdempotencyKey).
		Scan(&stored, &operation, &a.ReviewerAccountID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return Assignment{}, false, nil
	case err != nil:
		return Assignment{}, false, fmt.Errorf("reviewers: look up idempotency key: %w", err)
	case !bytes.Equal(stored, r.digest()):
		return Assignment{}, false, ErrConflict
	}
	a.Created = operation == operationAssign
	return a, true, nil
}

const operationAssign = "assign"

// lockPull makes closes, refreshes and other assignments and removals of the pull
// request wait. A stronger lock would also block the foreign key check of a
// comment, which can hold the idempotency key that Assign or Remove waits for.
const lockPull = `
SELECT FROM margit_collaboration.pull_requests
WHERE repository_id = $1 AND id = $2
FOR NO KEY UPDATE`

// lockListing makes a renewal or withdrawal wait. It locks nothing if there is no
// listing.
const lockListing = `
SELECT FROM margit_collaboration.reviewer_listings
WHERE repository_id = $1 AND account_id = $2
FOR SHARE`

// claimAssignment inserts the key, unless it is taken or the pull request or
// the profile doesn't exist. lockPull keeps the assignment that it looks for
// from appearing or going away before the commit, so every statement that
// changes assignments needs that lock first.
const claimAssignment = `
INSERT INTO margit_collaboration.idempotency_keys
	(repository_id, pull_request_id, account_id, idempotency_key, request_digest,
	 assignment_operation, assignment_account_id, assignment_subject)
SELECT p.repository_id, p.id, $5::text, $7::text, $8::bytea,
	CASE WHEN EXISTS (
		SELECT FROM margit_collaboration.reviewer_assignments a
		WHERE a.repository_id = p.repository_id AND a.pull_request_id = p.id AND a.account_id = f.account_id
	) THEN 'keep' ELSE 'assign' END,
	f.account_id, $6::bytea
FROM margit_collaboration.pull_requests p, margit_collaboration.profiles f
WHERE p.repository_id = $1 AND p.id = $2 AND f.account_id = $3 AND f.handle = $4
ON CONFLICT (repository_id, account_id, idempotency_key) DO NOTHING
RETURNING assignment_operation`

// selectCandidate finds the pull request also if nobody listed has the handle.
// The comment on selectListed explains the clock.
const selectCandidate = `
SELECT p.state, p.opener_account_id, coalesce(l.account_id, '')
FROM margit_collaboration.pull_requests p
LEFT JOIN margit_collaboration.profiles f ON f.handle = $3
LEFT JOIN margit_collaboration.reviewer_listings l
	ON l.repository_id = p.repository_id AND l.account_id = f.account_id AND l.expires_at > statement_timestamp()
WHERE p.repository_id = $1 AND p.id = $2`

const selectAssignmentKey = `
SELECT request_digest, coalesce(assignment_operation, ''), coalesce(assignment_account_id, '')
FROM margit_collaboration.idempotency_keys
WHERE repository_id = $1 AND account_id = $2 AND idempotency_key = $3`

const insertAssignment = `
INSERT INTO margit_collaboration.reviewer_assignments
	(repository_id, pull_request_id, account_id, assigner_account_id, assigner_subject)
VALUES ($1, $2, $3, $4, $5)`
