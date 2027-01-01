package pulls

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/pkg/api/reviewdigest"
)

var errApprovalComparison = errors.New("pulls: approval doesn't match the recorded comparison")

// reserveApproval durably assigns the operation ID before any send to storage.
// The caller has checked write access and supplies the same validated request
// and authenticated login on every attempt, leaving OperationID empty.
// Only storage can say whether the approval committed. A retry can still find
// its receipt after a close, refresh or withdrawal.
func reserveApproval(ctx context.Context, db *sql.DB, key string, a reviewdigest.Approval) (string, error) {
	if err := checkKey(key); err != nil {
		return "", err
	}
	if a.OperationID != "" {
		return "", fmt.Errorf("%w: the forge chooses the approval operation ID", ErrInvalid)
	}
	a.OperationID = newID(time.Now())
	err := collabdb.WriteRepository(ctx, db, a.RepoID, func(tx *sql.Tx) error {
		var exists bool
		err := tx.QueryRowContext(ctx, insertApprovalKey, a.RepoID, a.PullRequestID, a.VersionID,
			a.SourceRef, a.TargetRef, a.SourceOID, a.TargetOID, a.MergeBase,
			a.AccountID, key, approvalDigest(a), a.OperationID, []byte(a.Subject), a.Marker, seqText(a.WithdrawalSeq)).Scan(&exists)
		if err != nil {
			return fmt.Errorf("pulls: reserve approval: %w", err)
		}

		// A separate statement sees a concurrent winner. Its key takes
		// precedence even over a missing version or a changed comparison.
		var stored []byte
		err = tx.QueryRowContext(ctx, selectApprovalKey, a.RepoID, a.AccountID, key).Scan(&stored, &a.OperationID)
		if errors.Is(err, sql.ErrNoRows) {
			if !exists {
				return ErrNotFound
			}
			return errApprovalComparison
		}
		if err != nil {
			return fmt.Errorf("pulls: look up approval key: %w", err)
		}
		// The digest includes the winning ID and the exact subject. Another
		// login of the same account mustn't make the first send.
		if a.OperationID == "" || !bytes.Equal(stored, approvalDigest(a)) {
			return ErrConflict
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return a.OperationID, nil
}

// Keep the forge key digest separate from storage's request digest (ADR 0100).
func approvalDigest(a reviewdigest.Approval) []byte {
	return digestOf("approval", string(reviewdigest.Approve(a)))
}

// The immutable version holds the comparison. Require the caller's own
// values even when the forge already has the rest of the request.
const insertApprovalKey = `
WITH version AS (
	SELECT repository_id, pull_request_id, id,
		source_ref = $4::bytea AND target_ref = $5::bytea
		AND source_oid = $6 AND target_oid = $7 AND merge_base_oid = $8 AS matches
	FROM margit_collaboration.pull_request_versions
	WHERE repository_id = $1 AND pull_request_id = $2 AND id = $3
), claimed AS (
	INSERT INTO margit_collaboration.idempotency_keys
		(repository_id, pull_request_id, version_id, account_id, idempotency_key, request_digest,
		 approval_operation_id, approval_subject, approval_marker, approval_withdrawal_seq)
	SELECT repository_id, pull_request_id, id, $9, $10, $11::bytea, $12, $13::bytea, $14, $15::text::numeric
	FROM version WHERE matches
	ON CONFLICT (repository_id, account_id, idempotency_key) DO NOTHING
)
SELECT EXISTS (SELECT FROM version)`

const selectApprovalKey = `
SELECT request_digest, coalesce(approval_operation_id, '')
FROM margit_collaboration.idempotency_keys
WHERE repository_id = $1 AND account_id = $2 AND idempotency_key = $3`
