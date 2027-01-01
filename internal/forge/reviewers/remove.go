package reviewers

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
)

// ErrNotAssigned means the handle belongs to nobody who is assigned to the pull
// request. It doesn't say whether anyone has the handle.
var ErrNotAssigned = errors.New("reviewers: person isn't assigned")

// RemoveRequest is the input of Remove. The pull request, the handle and the key
// come from the caller's request, and the repository ID and the remover from
// storage's answers.
type RemoveRequest struct {
	RepositoryID, PullRequestID string

	RemoverAccountID string

	// RemoverSubject is the issuer-qualified subject of the login that acted. It
	// can hold NUL. A retry doesn't change the recorded one.
	RemoverSubject string

	Handle         string // the reviewer's whole handle
	IdempotencyKey string // 1 to 255 visible ASCII characters
}

// Remove removes the person's assignment to an open pull request, whoever made
// it. The person needs no listing and no active account. It returns ErrNotFound
// if the pull request isn't in the repository, ErrClosed, pulls.ErrMerging or
// pulls.ErrMerged if it is in that state, and ErrNotAssigned if nobody with the
// handle is assigned to it.
//
// On every request, retries included, the caller first authenticates the remover,
// checks write access and then checks the intent value of ADR 0099, or the form
// token of ADR 0095 for a browser form. Without that last check, a request from
// before a restore could remove an assignment that was made after it.
//
// The idempotency key belongs to the remover's account and the repository, and
// the other operations of this package and those of package pulls use the same
// keys. A retry for the same pull request and handle succeeds
// and changes nothing, even if the pull request was closed or the person
// assigned again since, or the login differs now. Any other use of the key in a
// well-formed request returns ErrConflict, before the errors above.
//
// A malformed request is refused before the key is looked up, as in Assign, but
// with ErrNotAssigned for the handle.
//
// Those errors change nothing and don't record the key. If an earlier request
// used it, as with ErrConflict, it stays used. After any other error the
// assignment may be gone, because the reply to the commit can be lost. Retrying
// with the same key is safe. If the schema doesn't match this build, it returns
// the errors of collabdb.Check.
func Remove(ctx context.Context, db *sql.DB, r RemoveRequest) error {
	if err := r.check(); err != nil {
		return err
	}
	return collabdb.WriteRepository(ctx, db, r.RepositoryID, func(tx *sql.Tx) error {
		// Assign and closing also lock the pull request before the key.
		if _, err := tx.ExecContext(ctx, lockPull, r.RepositoryID, r.PullRequestID); err != nil {
			return fmt.Errorf("reviewers: lock pull request: %w", err)
		}
		res, err := tx.ExecContext(ctx, deleteAssignment, r.RepositoryID, r.PullRequestID, r.Handle,
			r.RemoverAccountID, []byte(r.RemoverSubject), r.IdempotencyKey, r.digest())
		if err != nil {
			return fmt.Errorf("reviewers: remove assignment: %w", err)
		}
		removed, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("reviewers: count removed assignments: %w", err)
		}
		if removed > 0 {
			return nil
		}
		return r.unchanged(ctx, tx)
	})
}

// unchanged returns nil if an earlier attempt removed the assignment, and
// otherwise the reason why this one can't.
func (r RemoveRequest) unchanged(ctx context.Context, tx *sql.Tx) error {
	var (
		stored    []byte
		expiresAt sql.NullTime // always null for a removal
	)
	err := tx.QueryRowContext(ctx, selectKey, r.RepositoryID, r.RemoverAccountID, r.IdempotencyKey).Scan(&stored, &expiresAt)
	switch {
	case err == nil && bytes.Equal(stored, r.digest()):
		return nil
	case err == nil:
		return ErrConflict
	case !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("reviewers: look up idempotency key: %w", err)
	}

	var state string
	err = tx.QueryRowContext(ctx, selectState, r.RepositoryID, r.PullRequestID).Scan(&state)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrNotFound
	case err != nil:
		return fmt.Errorf("reviewers: look up pull request: %w", err)
	}
	if err := requireOpen(state); err != nil {
		return err
	}
	return ErrNotAssigned
}

// check refuses what no row can match, as AssignRequest.check does.
func (r RemoveRequest) check() error {
	if err := checkKey(r.IdempotencyKey); err != nil {
		return err
	}
	if !searchULID.MatchString(r.PullRequestID) {
		return ErrNotFound
	}
	if r.Handle == "" || !searchText.MatchString(r.Handle) {
		return ErrNotAssigned
	}
	return nil
}

// digest covers what the caller sent, encoded as in AssignRequest.digest.
func (r RemoveRequest) digest() []byte {
	return digestOf("remove reviewer", r.PullRequestID+"\x00"+r.Handle)
}

// deleteAssignment claims the key and deletes the assignment, or does neither if
// the key is taken, the pull request isn't open or the person isn't assigned. It
// needs lockPull first, so that the assignment it finds can't change.
const deleteAssignment = `
WITH claimed AS (
	INSERT INTO margit_collaboration.idempotency_keys
		(repository_id, pull_request_id, account_id, idempotency_key, request_digest,
		 assignment_operation, assignment_account_id, assignment_subject)
	SELECT a.repository_id, a.pull_request_id, $4::text, $6::text, $7::bytea, 'remove', a.account_id, $5::bytea
	FROM margit_collaboration.reviewer_assignments a
	JOIN margit_collaboration.pull_requests p ON p.repository_id = a.repository_id AND p.id = a.pull_request_id
	JOIN margit_collaboration.profiles f ON f.account_id = a.account_id
	WHERE a.repository_id = $1 AND a.pull_request_id = $2 AND f.handle = $3 AND p.state = 'open'
	ON CONFLICT (repository_id, account_id, idempotency_key) DO NOTHING
	RETURNING repository_id, pull_request_id, assignment_account_id
)
DELETE FROM margit_collaboration.reviewer_assignments a
USING claimed c
WHERE a.repository_id = c.repository_id AND a.pull_request_id = c.pull_request_id AND a.account_id = c.assignment_account_id`

const selectState = `
SELECT state
FROM margit_collaboration.pull_requests
WHERE repository_id = $1 AND id = $2`
