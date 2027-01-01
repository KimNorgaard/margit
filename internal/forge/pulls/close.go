package pulls

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
)

var (
	// ErrClosed means another request closed the pull request.
	ErrClosed = errors.New("pulls: pull request is closed")

	// ErrStale means the version isn't the current one of the pull request.
	ErrStale = errors.New("pulls: not the current version")

	// ErrMerging means a merge of the pull request is pending. The pull request
	// opens again if the merge is canceled, so the same request can succeed later.
	ErrMerging = errors.New("pulls: a merge of the pull request is pending")

	// ErrMerged means the pull request is merged, which is final.
	ErrMerged = errors.New("pulls: pull request is merged")
)

const (
	stateClosed  = "closed"
	stateMerging = "merging"
	stateMerged  = "merged"
)

// CloseRequest is the input of Close. The pull request, the version and the key
// come from the caller's request, and the repository ID and the closer from
// storage's answers.
type CloseRequest struct {
	Version        VersionRef // the version the caller expects to be current
	Closer         Actor
	IdempotencyKey string // 1 to 255 visible ASCII characters
}

// Close closes an open pull request, records who closed it, and returns it with
// the version that was current. It moves no ref. It returns ErrNotFound if the
// pull request or version isn't in the repository, ErrClosed if another request
// closed the pull request, ErrMerging or ErrMerged if it is in that state, and
// ErrStale if it has another current version.
//
// On every request, retries included, the caller authenticates the person and
// checks write access. The idempotency key belongs to the closer's account and
// the repository, and Open, AddComment and Refresh use the same keys. A retry
// for the same version returns the first result and keeps the recorded closer,
// even if the login differs now. Any other use of the key returns ErrConflict,
// before the errors above, and changes nothing.
//
// After any other error the pull request may be closed, because the reply to the
// commit can be lost. Retrying with the same key is safe. If the schema doesn't
// match this build, it returns the errors of collabdb.Check.
func Close(ctx context.Context, db *sql.DB, r CloseRequest) (PullRequest, error) {
	if err := checkKey(r.IdempotencyKey); err != nil {
		return PullRequest{}, err
	}
	v := r.Version
	k := keyUse{v.RepositoryID, r.Closer.AccountID, r.IdempotencyKey, r.digest()}
	var pr PullRequest
	err := collabdb.WriteRepository(ctx, db, r.Version.RepositoryID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, closePull, v.RepositoryID, v.PullRequestID, v.VersionID,
			r.Closer.AccountID, []byte(r.Closer.Subject), k.key, k.digest)
		if err != nil {
			return fmt.Errorf("pulls: close: %w", err)
		}

		// If another request used the key, this is ErrConflict, which rolls the
		// update back.
		_, err = k.result(ctx, tx)
		if errors.Is(err, ErrNotFound) {
			// The key comes last, as in StartRefresh.
			reason := v.unchanged(ctx, tx)
			if _, err = k.result(ctx, tx); errors.Is(err, ErrNotFound) {
				return reason
			}
		}
		if err != nil {
			return err
		}
		pr, err = scan(tx.QueryRowContext(ctx, selectVersion, v.RepositoryID, v.PullRequestID, v.VersionID))
		pr.State = stateClosed
		return err
	})
	if err != nil {
		return PullRequest{}, err
	}
	return pr, nil
}

// open returns the pull request with the version v, if it is open at that
// version, and otherwise ErrNotFound, ErrClosed, ErrMerging, ErrMerged or
// ErrStale.
func (v VersionRef) open(ctx context.Context, tx *sql.Tx) (PullRequest, error) {
	// This read only tells an unknown version from one that isn't current. Another
	// request can commit before the next read, so the result comes from that one.
	if _, err := scan(tx.QueryRowContext(ctx, selectVersion, v.RepositoryID, v.PullRequestID, v.VersionID)); err != nil {
		return PullRequest{}, err
	}

	current, err := scan(tx.QueryRowContext(ctx, selectCurrent, v.RepositoryID, v.PullRequestID))
	if err != nil {
		return PullRequest{}, err
	}
	switch {
	case current.State == stateClosed:
		return PullRequest{}, ErrClosed
	case current.State == stateMerged:
		return PullRequest{}, ErrMerged
	case current.Version.ID != v.VersionID:
		return PullRequest{}, ErrStale
	case current.State == stateMerging:
		return PullRequest{}, ErrMerging
	}
	return current, nil
}

// unchanged returns why a statement that requires the pull request to be open at
// v changed nothing. Only a merging pull request can open again, so if it is open
// by now, a merge was pending when the statement ran.
func (v VersionRef) unchanged(ctx context.Context, tx *sql.Tx) error {
	if _, err := v.open(ctx, tx); err != nil {
		return err
	}
	return ErrMerging
}

func (r CloseRequest) digest() []byte {
	return digestOf("close", r.Version.PullRequestID, r.Version.VersionID)
}

// closePull changes the pull request and inserts the key, or does neither if the
// pull request isn't open at that version. If only the key is taken, the caller
// rolls back. A concurrent close or refresh waits for the row and then finds it
// changed. The comment on insertPull describes concurrent requests with one key.
//
// The documented database role can't read the closer columns, so RETURNING must
// leave them out.
const closePull = `
WITH closed AS (
	UPDATE margit_collaboration.pull_requests
	SET state = 'closed', closer_account_id = $4, closer_subject = $5
	WHERE repository_id = $1 AND id = $2 AND current_version_id = $3 AND state = 'open'
	RETURNING repository_id, id, current_version_id
)
INSERT INTO margit_collaboration.idempotency_keys
	(repository_id, pull_request_id, version_id, account_id, idempotency_key, request_digest)
SELECT repository_id, id, current_version_id, $4::text, $6::text, $7::bytea FROM closed
ON CONFLICT (repository_id, account_id, idempotency_key) DO NOTHING`
