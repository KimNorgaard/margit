package pulls

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/pkg/client"
)

// ErrStillPending means that nothing shows that the automatic version request has to
// end.
var ErrStillPending = errors.New("pulls: the automatic version request is still pending")

const (
	stateEnded = "ended"

	// refusalSuperseded is the only code of a refusal that storage can't take back,
	// because the sequence of a branch only grows.
	refusalSuperseded = client.CodeSuperseded
)

// AutomaticEvidence is what storage said that can end an AutomaticRequest. The zero
// value says nothing.
type AutomaticEvidence struct {
	// Refusal is the code of storage's 409 to a send of exactly this request, and "" if
	// there was none or the outcome is unknown.
	Refusal string

	// Current is storage's report about the version that is current now.
	Current SourceReport
}

// SourceReport is storage's report about the source branch of a registered version.
type SourceReport struct {
	Version VersionRef

	// Marker and ForgeClientID are as for SourceMove.
	Marker, ForgeClientID string

	// Unmoved says that the branch hasn't moved since storage registered the version.
	Unmoved bool

	// SourceSeq is the sequence of the last move, before the registration if Unmoved.
	SourceSeq uint64
}

// EndAutomaticRequest ends the pending request req, so no later call claims a send of it
// or publishes it, for one of these reasons:
//
//   - The pull request is closed or merged. This needs no evidence.
//   - Storage refused req as superseded, which is final.
//   - Storage registered a published version after the move in req, so that version has
//     the move. An automatic version shows this without evidence, if it was requested for
//     a later move under the marker of req. It doesn't have to be the current one, so a
//     refresh by a person doesn't hide it. For any other version, only the report in
//     e.Current shows it, if the version is current, the source hasn't moved since the
//     registration and its last move is the one in req or a later one.
//
// A send that was claimed before can still reach storage, which can then register the
// version. PublishAutomaticVersion refuses it.
//
// With zero evidence, the call first checks repository availability. A refusal
// (collabdb.ErrUnavailable) changes nothing. Calls with evidence continue a job
// already admitted and skip that check.
//
// If the request has already ended, it changes nothing and returns nil. It never
// changes a pull request, a version or a published request.
//
// The caller gets e from storage outside any transaction. The report stays valid while
// its version is current, even if the source moves again. Closing, merging and
// refreshing don't call this and don't wait for it longer than for its transaction.
//
// It returns ErrStillPending if no reason applies. That includes every other refusal,
// such as manifest_too_large, and a report that the source has moved again, which alone
// doesn't tell on which side of the registration the move in req was. While a merge is
// pending it returns ErrMerging, whatever e says. It returns ErrNotFound if the pull
// request has no request for the move, ErrMismatch if the recorded request differs from
// req or the report is about another pull request, ErrOtherClient if the report was
// made to another client, and ErrNotPending if the request was published. For a report
// that shows the third reason, it also returns the ErrNotFound, ErrStale,
// ErrUnregistered and ErrOtherMarker of ReserveAutomaticVersion. All of them change
// nothing.
//
// After any other error the request may have ended, because the reply to the commit can
// be lost. Calling again is safe. If the schema doesn't match this build, it returns the
// errors of collabdb.Check.
//
// See docs/adr/0112-automatic-pull-request-versions.md#forge.
func EndAutomaticRequest(ctx context.Context, db *sql.DB, req AutomaticRequest, e AutomaticEvidence) error {
	return collabdb.Write(ctx, db, func(tx *sql.Tx) error {
		if e == (AutomaticEvidence{}) {
			if err := collabdb.CheckRepositoryTx(ctx, tx, req.RepositoryID); err != nil {
				return err
			}
		}
		// The pull request comes first, as in ClaimAutomaticSend. A claim or a publication
		// that waits here then finds that the request has ended.
		m := SourceMove{Version: VersionRef{RepositoryID: req.RepositoryID, PullRequestID: req.PullRequestID}, SourceSeq: req.SourceSeq}
		locked, err := m.Version.lock(ctx, tx)
		if err != nil {
			return err
		}
		if !locked {
			return ErrNotFound
		}
		stored, state, err := m.stored(ctx, tx)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrNotFound
		case err != nil:
			return err
		case stored != req:
			return ErrMismatch
		case state == stateEnded:
			return nil
		case state != statePending:
			return ErrNotPending
		}
		if err := req.over(ctx, tx, e); err != nil {
			return err
		}
		return changeOne(ctx, tx, endAutomatic, req.RepositoryID, req.PullRequestID, req.VersionID)
	})
}

// over returns nil if req, whose pull request the caller has locked, has to end.
func (req AutomaticRequest) over(ctx context.Context, tx *sql.Tx, e AutomaticEvidence) error {
	pr, err := scan(tx.QueryRowContext(ctx, selectCurrent, req.RepositoryID, req.PullRequestID))
	switch {
	case err != nil:
		return err
	case pr.State == stateClosed || pr.State == stateMerged:
		return nil
	case pr.State == stateMerging:
		return ErrMerging
	case e.Refusal == refusalSuperseded:
		return nil
	}

	// The report can't show this anymore once the source has moved again, for example
	// because the branch was deleted.
	var covering string
	err = tx.QueryRowContext(ctx, selectCoveringAutomatic, req.RepositoryID, req.PullRequestID,
		req.Marker, seqText(req.SourceSeq)).Scan(&covering)
	switch {
	case err == nil:
		return nil
	case !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("pulls: look for a later automatic version: %w", err)
	case !e.Current.Unmoved || e.Current.SourceSeq < req.SourceSeq:
		return ErrStillPending
	}

	v := e.Current.Version
	switch {
	case v.RepositoryID != req.RepositoryID || v.PullRequestID != req.PullRequestID:
		return ErrMismatch
	case e.Current.ForgeClientID != req.ForgeClientID:
		return ErrOtherClient
	}
	_, reg, err := v.registered(ctx, tx)
	switch {
	case err != nil:
		return err
	case reg.Marker != e.Current.Marker || reg.Marker != req.Marker:
		return ErrOtherMarker
	case v.VersionID == req.PreviousVersionID:
		// The request exists because storage reported that the source of this version
		// moved after its registration.
		return fmt.Errorf("%w: storage reported the move of the source both before and after the version", errInconsistent)
	}
	return nil
}

// selectCoveringAutomatic returns the first automatic version for a later move than $4,
// whose request and opening both have marker $3. Sequences under different markers can't
// be compared, because a restore can rewind them. As for selectOpeningMarker, several
// published openings show nothing, even with the same marker. Neither does a version that
// also has a registration by a person, in any state, because scan refuses it too.
//
// The order lets the scan of automatic_version_requests_move_key start after $4 and stop
// at the first match. Without a match it reads every later request of the pull request.
const selectCoveringAutomatic = `
SELECT v.id
FROM margit_collaboration.automatic_version_requests r
JOIN margit_collaboration.pull_request_versions v
	ON v.repository_id = r.repository_id AND v.pull_request_id = r.pull_request_id
		AND v.id = r.version_id AND v.automatic_source_seq = r.source_seq
WHERE r.repository_id = $1 AND r.pull_request_id = $2 AND r.source_seq > $4::text::numeric
	AND r.state = 'published' AND r.marker = $3
	AND $3 = (
		SELECT min(o.marker) FROM margit_collaboration.pull_request_registrations o
		WHERE o.repository_id = $1 AND o.pull_request_id = $2 AND o.expected_version_id IS NULL AND o.state = 'published'
		HAVING count(*) = 1)
	AND NOT EXISTS (
		SELECT FROM margit_collaboration.pull_request_registrations p
		WHERE p.repository_id = v.repository_id AND p.pull_request_id = v.pull_request_id AND p.version_id = v.id)
ORDER BY r.source_seq
LIMIT 1`

const endAutomatic = `
UPDATE margit_collaboration.automatic_version_requests
SET state = 'ended'
WHERE repository_id = $1 AND pull_request_id = $2 AND version_id = $3 AND state = 'pending'`
