package pulls

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// ErrReceiptMismatch means a receipt has another binding or outcome than the
// forge recorded, or an outcome that it doesn't know, so it settles nothing.
var ErrReceiptMismatch = errors.New("pulls: the receipt doesn't match the recorded merge")

// SettleMerge ends the pending merge that got is the receipt of. The pull request
// becomes merged, or open again if the merge was canceled, in the same transaction.
// If the operation already has the outcome in got, it changes nothing and returns
// nil, whatever happened to the pull request since.
//
// got is storage's own answer, which pkg/client has validated. Only a receipt
// settles a merge. After a refusal, a missing receipt, a timeout or the deadline,
// the operation stays pending (docs/adr/0092-browser-merge.md#recovery).
//
// It returns ErrNotFound if the forge has no such pull request or operation, and
// ErrReceiptMismatch if any value of the binding, or an outcome recorded before,
// differs. Both change nothing.
//
// After any other error the merge may be settled, because the reply to the commit
// can be lost. Retrying with the same receipt is safe. If the schema doesn't match
// this build, it returns the errors of collabdb.Check.
func SettleMerge(ctx context.Context, db *sql.DB, got storageapiv1.MergeReceipt) error {
	var state string
	switch got.Outcome {
	case storageapiv1.Committed:
		state = stateMerged
	case storageapiv1.Cancelled: //nolint:misspell // The receipt's spelling.
		state = stateOpen
	default:
		return ErrReceiptMismatch
	}
	b := got.Binding
	return collabdb.Write(ctx, db, func(tx *sql.Tx) error {
		// ReserveMerge takes the same lock first. The IDs are the receipt's until the
		// comparison below, which shows that this is the pull request of the operation.
		pull := VersionRef{RepositoryID: b.RepositoryId, PullRequestID: b.PullRequestId}
		if locked, err := pull.lock(ctx, tx); err != nil {
			return err
		} else if !locked {
			return ErrNotFound
		}

		// A new statement sees what another settlement committed during the wait.
		op, err := scanMerge(tx.QueryRowContext(ctx, selectOperation, b.RepositoryId, b.OperationId))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		outcome := string(got.Outcome)
		if !reflect.DeepEqual(op.Binding, b) || op.State != statePending && op.State != outcome {
			return ErrReceiptMismatch
		}
		if op.State == outcome {
			return nil
		}

		res, err := tx.ExecContext(ctx, settleMerge, b.RepositoryId, b.OperationId, outcome, state)
		if err != nil {
			return fmt.Errorf("pulls: settle merge: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("pulls: count settled pull requests: %w", err)
		}
		if n != 1 {
			return errors.New("pulls: the pull request of a pending merge isn't merging at its version")
		}
		return nil
	})
}

const selectOperation = mergeColumns + `
FROM margit_collaboration.merge_operations m
WHERE m.repository_id = $1 AND m.operation_id = $2`

// settleMerge changes both rows. If it doesn't change the pull request, the caller
// rolls back.
const settleMerge = `
WITH settled AS (
	UPDATE margit_collaboration.merge_operations
	SET state = $3
	WHERE repository_id = $1 AND operation_id = $2 AND state = 'pending'
	RETURNING repository_id, pull_request_id, version_id
)
UPDATE margit_collaboration.pull_requests p
SET state = $4
FROM settled s
WHERE p.repository_id = s.repository_id AND p.id = s.pull_request_id
	AND p.current_version_id = s.version_id AND p.state = 'merging'`
