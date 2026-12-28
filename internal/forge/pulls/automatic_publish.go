package pulls

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
)

// AutomaticAnswer is what storage answers for an AutomaticRequest that it registered.
type AutomaticAnswer struct {
	SourceOID, TargetOID, MergeBaseOID string
}

// PublishAutomaticVersion makes the version that storage registered for req the current
// one of its pull request. Earlier versions keep their comments, and their approvals in
// storage. If the version was published before with the same answer, it changes nothing
// and returns nil, whatever became of the pull request since.
//
// req is what ClaimAutomaticSend returned for the send, and got is storage's answer to
// it. m is storage's report about the version that is current now, which can be later
// than req.PreviousVersionID if a person's version was published after the request. The
// report must be of the move in req. A version that was registered after that move has no
// such report, and must not be replaced. The caller gets both from storage outside any
// transaction.
//
// It returns ErrNotFound if the repository has no such pull request or version or the
// move in m has no request, ErrMismatch if the recorded request differs from req or the
// published version from got, ErrOtherMarker and ErrOtherClient if m doesn't match the
// request, and ErrNotPending if the request has ended. For a pending request it also
// returns the ErrClosed, ErrMerged, ErrMerging, ErrStale, ErrUnregistered and
// ErrOtherMarker of ReserveAutomaticVersion, and ErrReportOutdated. All of them change
// nothing.
//
// After ErrMerging the caller waits until the pull request is open again, and then gets a
// new m from storage before it calls again. The source can have moved during the merge,
// and the version ID doesn't show that, because a canceled merge leaves it unchanged.
// m.CanceledMerges shows it. If the number of canceled merges of the version isn't the
// same anymore, this returns ErrReportOutdated, and the caller needs a new count and then a
// new report. If that report names a later move, that move needs its own request, and req
// must not be published.
//
// After ErrStale the caller needs a report about the new current version. The request
// stays pending after every error, also one that can never be published.
//
// After any other error the version may be published, because the reply to the commit
// can be lost. Calling again with the same m is safe. If the schema doesn't match this
// build, it returns the errors of collabdb.Check.
//
// See docs/adr/0112-automatic-pull-request-versions.md#forge.
func PublishAutomaticVersion(ctx context.Context, db *sql.DB, m SourceMove, req AutomaticRequest, got AutomaticAnswer) error {
	return collabdb.Write(ctx, db, func(tx *sql.Tx) error {
		// The pull request comes first, as in ClaimAutomaticSend. Another publication
		// waits here and then sees the state that this one committed.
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
		case stored.Marker != m.Marker:
			return ErrOtherMarker
		case stored.ForgeClientID != m.ForgeClientID:
			return ErrOtherClient
		case stored != req:
			return ErrMismatch
		case state == statePublished:
			return req.published(ctx, tx, got)
		case state != statePending:
			return ErrNotPending
		}

		_, reg, err := m.Version.registered(ctx, tx)
		if err != nil {
			return err
		}
		if reg.Marker != m.Marker {
			return ErrOtherMarker
		}
		canceled, err := m.Version.canceledMerges(ctx, tx)
		if err != nil {
			return err
		}
		if canceled != m.CanceledMerges {
			return ErrReportOutdated
		}

		ids := []any{req.RepositoryID, req.PullRequestID, req.VersionID}
		if err := changeOne(ctx, tx, insertAutomaticVersion, append(ids, got.SourceOID, got.TargetOID, got.MergeBaseOID)...); err != nil {
			return err
		}
		if err := changeOne(ctx, tx, setAutomaticCurrent, append(ids, m.Version.VersionID)...); err != nil {
			return err
		}
		if err := changeOne(ctx, tx, publishAutomatic, ids...); err != nil {
			return err
		}
		return req.published(ctx, tx, got)
	})
}

// published returns nil if the version of req is stored as every read expects it, with
// the commits of got.
func (req AutomaticRequest) published(ctx context.Context, tx *sql.Tx, got AutomaticAnswer) error {
	pr, err := scan(tx.QueryRowContext(ctx, selectVersion, req.RepositoryID, req.PullRequestID, req.VersionID))
	if errors.Is(err, ErrNotFound) {
		return errInconsistent
	}
	if err != nil {
		return fmt.Errorf("pulls: read back an automatic version: %w", err)
	}

	// Storage registers an automatic version only for a pull request that was opened
	// with registration, which Registered tells here.
	v := pr.Version
	if !v.automatic || !pr.Registered {
		return errInconsistent
	}
	if got != (AutomaticAnswer{v.SourceOID, v.TargetOID, v.MergeBaseOID}) {
		return ErrMismatch
	}
	return nil
}

const (
	// insertAutomaticVersion copies the refs from the version that the request named to
	// storage, and created_at from the request, whose time is also in the version ID.
	insertAutomaticVersion = `
INSERT INTO margit_collaboration.pull_request_versions
	(repository_id, pull_request_id, id, source_ref, target_ref,
	 source_oid, target_oid, merge_base_oid, created_at, automatic_source_seq)
SELECT r.repository_id, r.pull_request_id, r.version_id, v.source_ref, v.target_ref,
	$4::text, $5::text, $6::text, r.created_at, r.source_seq
FROM margit_collaboration.automatic_version_requests r
JOIN margit_collaboration.pull_request_versions v
	ON v.repository_id = r.repository_id AND v.pull_request_id = r.pull_request_id AND v.id = r.previous_version_id
WHERE r.repository_id = $1 AND r.pull_request_id = $2 AND r.version_id = $3 AND r.state = 'pending'`

	// setAutomaticCurrent leaves the repository's name alone. The request can hold an
	// older one than the last publication by a person.
	setAutomaticCurrent = `
UPDATE margit_collaboration.pull_requests
SET current_version_id = $3
WHERE repository_id = $1 AND id = $2 AND current_version_id = $4 AND state = 'open'`

	publishAutomatic = `
UPDATE margit_collaboration.automatic_version_requests
SET state = 'published'
WHERE repository_id = $1 AND pull_request_id = $2 AND version_id = $3 AND state = 'pending'`
)
