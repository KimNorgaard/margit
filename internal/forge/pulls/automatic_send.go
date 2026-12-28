package pulls

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
)

// ErrNotDue means that the wait after the last claimed send hasn't passed.
var ErrNotDue = errors.New("pulls: the automatic version request isn't due")

// ClaimAutomaticSend allows the caller one send of the pending request for the move m,
// and returns that request as ReserveAutomaticVersion recorded it. Before it returns, it
// commits when the next send is due. The first wait is 10 seconds, and each claim doubles
// the next one, up to 15 minutes. It sends nothing to storage.
//
// canceled is how many merges of m.Version were canceled before the claim. The caller sets
// it as CanceledMerges of the report about that version that it asks for after the claim
// and passes to PublishAutomaticVersion.
//
// It returns ErrNotDue until the stored wait has passed, and ErrNotFound if the move has
// no request. The wait starts at the update of the last claim and is checked at the
// update of this one. Its other errors are those of ReserveAutomaticVersion. All of them
// change nothing.
//
// The caller gets m from storage again before each claim, as for
// ReserveAutomaticVersion, and sends only what this returns, once, after it returned
// without an error.
//
// After any other error the wait may be recorded, because the reply to the commit can be
// lost. The caller must not send then, and claims again later.
//
// The claim is no lock. Its commit or the send can outlast the wait, and another caller
// can then claim and send the same request. Storage repeats its answer only after it
// registered the version, and a refusal can change. The pull request can also close or
// start to merge during a send, so a publication has to check it again.
//
// See docs/adr/0112-automatic-pull-request-versions.md#forge.
func ClaimAutomaticSend(ctx context.Context, db *sql.DB, m SourceMove) (req AutomaticRequest, canceled int64, err error) {
	return m.claim(ctx, db, m.SourceSeq)
}

// claim is ClaimAutomaticSend for the request for the move at seq. That can be an earlier
// move than the last one, which m reports. Storage then answers that the request is
// superseded, or repeats its first answer.
func (m SourceMove) claim(ctx context.Context, db *sql.DB, seq uint64) (req AutomaticRequest, canceled int64, err error) {
	err = collabdb.Write(ctx, db, func(tx *sql.Tx) error {
		// The pull request comes first, as in every transaction that changes its state.
		// The next claim waits here and then sees the new due time, which can have passed
		// if this commit took longer than the wait.
		locked, err := m.Version.lock(ctx, tx)
		if err != nil {
			return err
		}
		if !locked {
			return ErrNotFound
		}
		if _, _, err := m.reservable(ctx, tx); err != nil {
			return err
		}
		requested := m
		requested.SourceSeq = seq
		req, err = requested.recorded(ctx, tx)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		res, err := tx.ExecContext(ctx, claimAutomatic, req.RepositoryID, req.PullRequestID, req.VersionID)
		if err != nil {
			return fmt.Errorf("pulls: claim a send of an automatic version request: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("pulls: count claimed sends: %w", err)
		}
		if n == 0 {
			return ErrNotDue
		}

		// The pull request is locked and open, so no merge is pending now.
		canceled, err = m.Version.canceledMerges(ctx, tx)
		return err
	})
	if err != nil {
		return AutomaticRequest{}, 0, err
	}
	return req, canceled, nil
}

// claimAutomatic uses clock_timestamp(), because now() is from before the wait for the
// lock.
const claimAutomatic = `
UPDATE margit_collaboration.automatic_version_requests
SET next_send_at = clock_timestamp() + make_interval(secs => retry_wait_seconds),
	retry_wait_seconds = least(retry_wait_seconds * 2, 900)
WHERE repository_id = $1 AND pull_request_id = $2 AND version_id = $3
	AND state = 'pending' AND next_send_at <= clock_timestamp()`
