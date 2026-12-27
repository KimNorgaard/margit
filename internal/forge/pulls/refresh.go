package pulls

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
)

// RefreshRequest is the input of StartRefresh and Refresh. The pull request,
// the version and the key come from the caller's request, and everything else
// from storage's answers.
type RefreshRequest struct {
	Version        VersionRef // the version the caller expects to be current
	Author         Actor
	IdempotencyKey string // 1 to 255 visible ASCII characters

	// The tips and their merge base come from one manifest snapshot of the
	// version's refs. StartRefresh ignores them.
	SourceOID, TargetOID, MergeBaseOID string
}

// StartRefresh returns what Refresh returned for the same request, with done
// set. If the author hasn't used the idempotency key in the repository, it
// returns the pull request with the expected version, whose refs the caller then
// compares for Refresh. It writes nothing.
//
// It returns ErrConflict if the key was used for another request, ErrUnpublished
// if the same request started a registration that isn't published, and otherwise
// the ErrNotFound, ErrClosed and ErrStale of Refresh. A retry works after the
// pull request was closed or refreshed again, or a branch was deleted. The
// caller has authenticated the author and checked write access for this request.
// If the schema doesn't match this build, it returns the errors of
// collabdb.Check.
func StartRefresh(ctx context.Context, db *sql.DB, r RefreshRequest) (pr PullRequest, done bool, err error) {
	if err := checkKey(r.IdempotencyKey); err != nil {
		return PullRequest{}, false, err
	}
	err = collabdb.Read(ctx, db, func(tx *sql.Tx) error {
		// The key comes last. If another attempt with it commits in between, its
		// result then replaces the ErrStale that the attempt caused.
		expected, stateErr := r.expected(ctx, tx)
		recorded, err := r.recorded(ctx, tx)
		if errors.Is(err, ErrNotFound) {
			pr = expected
			return stateErr
		}
		pr, done = recorded, true
		return err
	})
	if err != nil {
		return PullRequest{}, false, err
	}
	return pr, done, nil
}

// Refresh adds a version with new commits to an open pull request, makes it the
// current one and returns the pull request with it. The refs are those of the
// expected version, and the opener stays. The commits can be the same as before.
// The new version isn't registered in storage. Refresh returns ErrNotFound if
// the pull request or version isn't in the repository, ErrClosed if the pull
// request is closed, and ErrStale if it has another current version.
//
// On every request, retries included, the caller authenticates the author,
// checks write access and calls StartRefresh first. The idempotency key belongs
// to the author's account and the repository, and Open, AddComment and Close use
// the same keys. A concurrent request can use it after StartRefresh. If that was
// for the same version, Refresh returns its result, even if the OIDs or the
// login differ now. Any other use of the key returns ErrConflict, or
// ErrUnpublished if the same request started a registration, before the errors
// above, and changes nothing.
//
// After any other error the version may exist, because the reply to the commit
// can be lost. Retrying with the same key is safe. If the schema doesn't match
// this build, it returns the errors of collabdb.Check.
func Refresh(ctx context.Context, db *sql.DB, r RefreshRequest) (PullRequest, error) {
	if err := checkKey(r.IdempotencyKey); err != nil {
		return PullRequest{}, err
	}
	v := r.Version
	var pr PullRequest
	err := collabdb.Write(ctx, db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, refreshPull, v.RepositoryID, v.PullRequestID, v.VersionID,
			newID(time.Now()), r.Author.AccountID, []byte(r.Author.Subject),
			r.SourceOID, r.TargetOID, r.MergeBaseOID, r.IdempotencyKey, r.digest())
		if err != nil {
			return fmt.Errorf("pulls: refresh: %w", err)
		}

		// If another request used the key, this is ErrConflict, which rolls the
		// new version back.
		pr, err = r.recorded(ctx, tx)
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		pr, err = scan(tx.QueryRowContext(ctx, selectVersion, v.RepositoryID, v.PullRequestID, v.VersionID))
		switch {
		case err != nil:
			return err
		case pr.State == stateClosed:
			return ErrClosed
		default:
			return ErrStale
		}
	})
	if err != nil {
		return PullRequest{}, err
	}
	return pr, nil
}

// expected returns the pull request with the expected version, if it is open at
// that version.
func (r RefreshRequest) expected(ctx context.Context, tx *sql.Tx) (PullRequest, error) {
	v := r.Version
	pr, err := scan(tx.QueryRowContext(ctx, selectVersion, v.RepositoryID, v.PullRequestID, v.VersionID))
	if err != nil {
		return PullRequest{}, err
	}

	// A close can commit between the two reads, so the state comes from the
	// second one.
	current, err := scan(tx.QueryRowContext(ctx, selectCurrent, v.RepositoryID, v.PullRequestID))
	if err != nil {
		return PullRequest{}, err
	}
	if current.State == stateClosed {
		return PullRequest{}, ErrClosed
	}
	if current.Version.ID != v.VersionID {
		return PullRequest{}, ErrStale
	}
	return pr, nil
}

// recorded returns the pull request with the version that r's idempotency key
// created. It is open, as it was then, even if it is closed now.
func (r RefreshRequest) recorded(ctx context.Context, tx *sql.Tx) (PullRequest, error) {
	v := r.Version
	res, err := keyUse{v.RepositoryID, r.Author.AccountID, r.IdempotencyKey, r.digest()}.result(ctx, tx)
	if err != nil {
		return PullRequest{}, err
	}
	pr, err := scan(tx.QueryRowContext(ctx, selectVersion, v.RepositoryID, res.pullRequestID, res.versionID))
	if err != nil {
		return PullRequest{}, err
	}
	pr.State = stateOpen
	return pr, nil
}

// digest leaves out the OIDs for the same reason as OpenRequest.digest.
func (r RefreshRequest) digest() []byte {
	return digestOf("refresh", r.Version.PullRequestID, r.Version.VersionID)
}

// refreshPull changes the pull request and inserts the version and the key, or
// does none of it if the pull request isn't open at the expected version. If
// only the key is taken, the caller rolls back. A concurrent refresh or close
// waits for the row and then finds it changed. The refs come from the expected
// version, so they can't change. The key names the new version, and its digest
// covers the expected one.
const refreshPull = `
WITH refreshed AS (
	UPDATE margit_collaboration.pull_requests
	SET current_version_id = $4
	WHERE repository_id = $1 AND id = $2 AND current_version_id = $3 AND state = 'open'
	RETURNING repository_id, id
), version AS (
	INSERT INTO margit_collaboration.pull_request_versions
		(repository_id, pull_request_id, id, author_account_id, author_subject,
		 source_ref, target_ref, source_oid, target_oid, merge_base_oid)
	SELECT v.repository_id, v.pull_request_id, $4::text, $5::text, $6::bytea,
		v.source_ref, v.target_ref, $7::text, $8::text, $9::text
	FROM refreshed r
	JOIN margit_collaboration.pull_request_versions v
		ON v.repository_id = r.repository_id AND v.pull_request_id = r.id AND v.id = $3
	RETURNING repository_id, pull_request_id, id, author_account_id
)
INSERT INTO margit_collaboration.idempotency_keys
	(repository_id, pull_request_id, version_id, account_id, idempotency_key, request_digest)
SELECT repository_id, pull_request_id, id, author_account_id, $10::text, $11::bytea FROM version
ON CONFLICT (repository_id, account_id, idempotency_key) DO NOTHING`
