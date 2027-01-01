package pulls

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
)

var (
	// ErrNotOpener means the caller didn't open the pull request.
	ErrNotOpener = errors.New("pulls: not the opener of the pull request")

	// ErrDescriptionChanged means the description has another revision than the
	// one that the caller edited.
	ErrDescriptionChanged = errors.New("pulls: the description has changed")

	// errUnconfirmed means the commit of an edit failed and may have been sent, so
	// the text may be stored.
	errUnconfirmed = errors.New("pulls: commit not confirmed")
)

// maxRevision is the highest revision that a request can name (Spec 14).
const maxRevision = 1<<31 - 1

// EditRequest is the input of EditDescription. The pull request, the text, its
// revision and the key come from the caller's request, and the repository ID and
// the editor from storage's answers.
type EditRequest struct {
	RepositoryID, PullRequestID string

	Description    string // can be empty
	Revision       int64  // the revision that the text was edited from
	Editor         Actor
	IdempotencyKey string // 1 to 255 visible ASCII characters
}

// EditDescription replaces the description of a pull request in any state and
// returns the pull request with the version that was current then. It returns ErrNotFound if
// the repository has no such pull request, ErrNotOpener if another account opened
// it, and ErrDescriptionChanged if the revision isn't the current one.
//
// On every request, retries included, the caller authenticates the person and
// checks write access. The idempotency key belongs to the editor's account and
// the repository, like those of Open, AddComment, Close and Refresh. A retry
// changes nothing and returns the same version, but the description and the state
// as they are now. Any other use of the key returns ErrConflict, before the errors above, and changes nothing.
//
// After any other error the text may be stored, because the reply to the commit
// can be lost. Retrying with the same key is safe. If the schema doesn't match
// this build, it returns the errors of collabdb.Check.
func EditDescription(ctx context.Context, db *sql.DB, r EditRequest) (PullRequest, error) {
	if err := r.check(); err != nil {
		return PullRequest{}, err
	}
	k := keyUse{r.RepositoryID, r.Editor.AccountID, r.IdempotencyKey, r.digest()}
	var pr PullRequest
	committing := false
	err := collabdb.WriteRepository(ctx, db, r.RepositoryID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, editDescription, r.RepositoryID, r.PullRequestID, r.Editor.AccountID,
			r.Revision, r.Description, k.key, k.digest)
		if err != nil {
			return fmt.Errorf("pulls: edit description: %w", err)
		}

		// If another request used the key, this is ErrConflict, which rolls the
		// update back.
		res, err := k.result(ctx, tx)
		if err == nil {
			pr, err = scan(tx.QueryRowContext(ctx, selectVersion, r.RepositoryID, r.PullRequestID, res.versionID))
			committing = err == nil
			return err
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		pr, err = scan(tx.QueryRowContext(ctx, selectCurrent, r.RepositoryID, r.PullRequestID))
		switch {
		case err != nil:
			return err
		case pr.Opener.AccountID != r.Editor.AccountID:
			return ErrNotOpener
		default:
			return ErrDescriptionChanged
		}
	})
	if err != nil && committing && !commitNotSent(err) {
		return PullRequest{}, fmt.Errorf("%w: %w", errUnconfirmed, err)
	}
	if err != nil {
		return PullRequest{}, err
	}
	return pr, nil
}

// commitNotSent reports whether err, from collabdb.Write after its function
// returned nil, proves that no COMMIT reached PostgreSQL. False means that the
// outcome is unknown.
func commitNotSent(err error) bool {
	// database/sql returns the context's own error if it ended before the commit.
	// pgx wraps a deadline that passes while it waits for the reply, but not a
	// cancellation, so context.Canceled proves nothing.
	expired := errors.Unwrap(err) == context.DeadlineExceeded //nolint:errorlint // A wrapped one can follow the COMMIT.

	// ErrTxDone means that database/sql had already rolled back for the context.
	return expired || errors.Is(err, sql.ErrTxDone) || pgconn.SafeToRetry(err)
}

func (r EditRequest) check() error {
	if err := checkDescription(r.Description); err != nil {
		return err
	}
	if r.Revision < 1 || r.Revision > maxRevision {
		return fmt.Errorf("%w: description_revision must be from 1 to %d", ErrInvalid, maxRevision)
	}
	return checkKey(r.IdempotencyKey)
}

func (r EditRequest) digest() []byte {
	return digestOf("description", r.PullRequestID, strconv.FormatInt(r.Revision, 10), r.Description)
}

func checkDescription(s string) error {
	if !utf8.ValidString(s) || strings.Contains(s, "\x00") {
		return fmt.Errorf("%w: the description must be UTF-8 without NUL", ErrInvalid)
	}
	return nil
}

// editDescription changes the description and inserts the key, or does neither
// if the caller isn't the opener or the revision isn't the current one. If only
// the key is taken, the caller rolls back. A concurrent edit waits for the row
// and then finds another revision. The key names the version that was current,
// because every key that isn't for a reviewer has one.
const editDescription = `
WITH edited AS (
	UPDATE margit_collaboration.pull_requests
	SET description = $5, description_revision = description_revision + 1, description_edited_at = now()
	WHERE repository_id = $1 AND id = $2 AND opener_account_id = $3 AND description_revision = $4
	RETURNING repository_id, id, current_version_id
)
INSERT INTO margit_collaboration.idempotency_keys
	(repository_id, pull_request_id, version_id, account_id, idempotency_key, request_digest)
SELECT repository_id, id, current_version_id, $3::text, $6::text, $7::bytea FROM edited
ON CONFLICT (repository_id, account_id, idempotency_key) DO NOTHING`
