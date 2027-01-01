package pulls

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
)

// MergeCursor is a position in the list of pending merges. The zero value is
// before the first one.
type MergeCursor struct{ repositoryID, pullRequestID string }

// PendingMerges returns up to limit pending merges after the cursor, of every
// repository and forge client. They are in descending order of repository ID and
// then pull request ID, and a pull request has at most one. It reads no deadline
// and changes nothing.
//
// In a round, the cursor strictly decreases in a finite ordered key space, so every
// round ends.
//
// next is where the following call continues. After the last merge it is the zero
// value, and that call starts again. It doesn't depend on what becomes of the
// returned merges, so one that can't be settled never keeps the caller from those
// after it. The caller has to take next even if some of them failed.
//
// Another pod can settle a merge after this read. SettleMerge allows for that.
//
// After an error next is the cursor of the call, so a retry skips nothing. The
// limit has to be positive. If the schema doesn't match this build, it returns the
// errors of collabdb.Check.
func PendingMerges(ctx context.Context, db *sql.DB, after MergeCursor, limit int) (ops []MergeOperation, next MergeCursor, err error) {
	if limit < 1 {
		return nil, after, errors.New("pulls: the limit of pending merges isn't positive")
	}
	from := after
	if from == (MergeCursor{}) {
		from.repositoryID = "~" // Sorts after every ULID.
	}
	err = collabdb.Read(ctx, db, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, selectPending, from.repositoryID, from.pullRequestID, limit)
		if err != nil {
			return fmt.Errorf("pulls: list pending merges: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			op, err := scanMerge(rows)
			if err != nil {
				return err
			}
			ops = append(ops, op)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("pulls: list pending merges: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, after, err
	}
	if len(ops) == limit {
		b := ops[limit-1].Binding
		next = MergeCursor{b.RepositoryId, b.PullRequestId}
	}
	return ops, next, nil
}

// ReplayMerge returns the operation that ReserveMerge recorded for the same
// request, as it is now, settled or not. It returns ErrNotFound if the account
// hasn't used the idempotency key in the repository, and ErrConflict if it used
// the key for another request. It reserves nothing and ignores the login, the names
// and the client ID of r.
//
// On every request, the caller first authenticates the person, checks write access
// and then the WriteIntent of an API request. Only ErrNotFound means that the
// caller has to get the registration from storage before it calls ReserveMerge
// (docs/adr/0099-forge-writes-after-restore.md#merge). Another request can use the
// key in between, and ReserveMerge then returns that operation or ErrConflict.
//
// If the schema doesn't match this build, it returns the errors of collabdb.Check.
func ReplayMerge(ctx context.Context, db *sql.DB, r MergeRequest) (MergeOperation, error) {
	if err := checkKey(r.IdempotencyKey); err != nil {
		return MergeOperation{}, err
	}
	var op MergeOperation
	err := collabdb.ReadRepository(ctx, db, r.Version.RepositoryID, func(tx *sql.Tx) error {
		var err error
		op, err = r.recorded(ctx, tx)
		return err
	})
	if err != nil {
		return MergeOperation{}, err
	}
	return op, nil
}

// PendingBrowserMerge returns the pending merge of a pull request that actor can
// still confirm on storage's page. PostMerge reserved it for the same account and
// subject, and its deadline hasn't passed. Otherwise it returns ErrNotFound, also for
// a merge that the API reserved, which the browser must never continue
// (docs/adr/0113-browser-merge-handoff.md#the-link-and-the-get).
//
// It changes nothing. The caller has checked write access to the repository for this
// request, and never shows the operation ID. If the schema doesn't match this build, it
// returns the errors of collabdb.Check.
func PendingBrowserMerge(ctx context.Context, db *sql.DB, repositoryID, pullRequestID string, actor Actor) (MergeOperation, error) {
	var op MergeOperation
	err := collabdb.ReadRepository(ctx, db, repositoryID, func(tx *sql.Tx) error {
		var err error
		op, err = scanMerge(tx.QueryRowContext(ctx, selectConfirmable, repositoryID, pullRequestID, actor.AccountID, []byte(actor.Subject)))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		// Only the digest of the key tells who reserved the merge.
		form := MergeRequest{Version: VersionRef{PullRequestID: op.Binding.PullRequestId, VersionID: op.Binding.VersionId}, browser: true}
		var reserved bool
		if err := tx.QueryRowContext(ctx, selectMergeKey, repositoryID, op.Binding.OperationId, form.digest()).Scan(&reserved); err != nil {
			return fmt.Errorf("pulls: read the key of a merge: %w", err)
		}
		if !reserved {
			return ErrNotFound
		}
		return nil
	})
	if err != nil {
		return MergeOperation{}, err
	}
	return op, nil
}

// selectConfirmable compares the deadline with the current time, because now() is from
// before collabdb.Read waits for a migrator.
const selectConfirmable = mergeColumns + `
FROM margit_collaboration.merge_operations m
WHERE m.repository_id = $1 AND m.pull_request_id = $2 AND m.state = 'pending'
	AND m.actor_account_id = $3 AND m.actor_subject = $4 AND m.deadline > clock_timestamp()`

const selectMergeKey = `
SELECT EXISTS (
	SELECT FROM margit_collaboration.idempotency_keys
	WHERE repository_id = $1 AND merge_operation_id = $2 AND request_digest = $3)`

// selectPending has the order of merge_operations_pending_key, so PostgreSQL can
// read a page backward from the cursor without sorting every pending merge. The
// planner can still choose another plan, such as a scan when few are pending.
const selectPending = mergeColumns + `
FROM margit_collaboration.merge_operations m
WHERE m.state = 'pending' AND (m.repository_id, m.pull_request_id) < ($1, $2)
ORDER BY m.repository_id DESC, m.pull_request_id DESC
LIMIT $3`
