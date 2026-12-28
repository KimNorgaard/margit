package pulls

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
)

var (
	// ErrNoRepositoryName means that no registered version has been published since the
	// forge began to store the repository's name.
	ErrNoRepositoryName = errors.New("pulls: the repository's name is unknown")

	// ErrOtherMarker means that the registration of the current version or the recorded
	// request has another review marker than storage's report.
	ErrOtherMarker = errors.New("pulls: another review marker")

	// ErrReportOutdated means that a merge of the current version was canceled after the
	// forge counted those merges, so storage's report can be from before the cancellation.
	ErrReportOutdated = errors.New("pulls: a merge was canceled since storage's report")

	// ErrOtherClient means that another forge client made the recorded request. Storage
	// repeats its first answer only to that client.
	ErrOtherClient = errors.New("pulls: another forge client made the request")
)

// SourceMove is storage's report that the source branch of a registered version has
// moved since the registration.
type SourceMove struct {
	Version VersionRef

	// Marker is the review marker that storage accepted when it made the report.
	Marker string

	// ForgeClientID is the client that got the report and will send the request.
	ForgeClientID string

	// SourceSeq is the sequence of the last move.
	SourceSeq uint64

	// CanceledMerges is how many merges of Version the forge had recorded as canceled at
	// some time before it asked for the report. ClaimAutomaticSend returns it. Only
	// PublishAutomaticVersion uses it, and refuses the report if the number has changed.
	CanceledMerges int64
}

// AutomaticRequest is a pending request for an automatic version. Every send repeats
// all of it.
type AutomaticRequest struct {
	RepositoryID, PullRequestID  string
	VersionID, PreviousVersionID string
	SourceSeq                    uint64

	// Org and Repo name the repository in storage's paths. The name can lead to another
	// repository by now, so only RepositoryID identifies it.
	Org, Repo             string
	Marker, ForgeClientID string
}

// ReserveAutomaticVersion commits a pending request for the move m, with a new version
// ID, and returns it. If the move has a pending request, it returns that one unchanged,
// so all pods get the same request. It sends nothing to storage.
//
// It returns ErrNotFound if the repository has no such pull request or version, ErrClosed,
// ErrMerged or ErrMerging if the pull request is in that state, ErrStale if it has
// another current version, ErrUnregistered if that version was published without a
// registration, ErrOtherMarker, ErrNoRepositoryName, ErrOtherClient, and ErrNotPending
// if the request has ended or its version was published. All of them change nothing.
//
// The caller gets m from storage, outside any transaction and with its own forge
// credential, for the name that the pull request holds. Storage has checked the
// repository ID, the marker and that the review index is complete, and says that the
// source moved. A move of only the target must never get here. The report can't become
// wrong while the version is current. If the source moves again, storage refuses the
// older sequence.
//
// The recorded request can name an earlier version than m, if a person's version that
// storage registered before the move was published after the request.
//
// Nothing here blocks a close, a merge or a refresh. Before each send, the caller must
// therefore call ClaimAutomaticSend, which checks again that the pull request is open,
// and also that the request is pending and due.
//
// After any other error the request may be recorded, because the reply to the commit can
// be lost. The caller must not send anything then, and calling again is safe. If the
// schema doesn't match this build, it returns the errors of collabdb.Check.
//
// See docs/adr/0112-automatic-pull-request-versions.md#forge.
func ReserveAutomaticVersion(ctx context.Context, db *sql.DB, m SourceMove) (AutomaticRequest, error) {
	var req AutomaticRequest
	err := collabdb.Write(ctx, db, func(tx *sql.Tx) error {
		// The lock also makes the reservations of a pull request wait for each other, so
		// the insert below never meets another request for the move.
		locked, err := m.Version.lock(ctx, tx)
		if err != nil {
			return err
		}
		if !locked {
			return ErrNotFound
		}
		org, repo, err := m.reservable(ctx, tx)
		if err != nil {
			return err
		}
		if req, err = m.recorded(ctx, tx); !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		req = AutomaticRequest{
			RepositoryID: m.Version.RepositoryID, PullRequestID: m.Version.PullRequestID,
			VersionID: newID(time.Now()), PreviousVersionID: m.Version.VersionID, SourceSeq: m.SourceSeq,
			Org: org, Repo: repo, Marker: m.Marker, ForgeClientID: m.ForgeClientID,
		}
		_, err = tx.ExecContext(ctx, insertAutomatic, req.RepositoryID, req.PullRequestID, req.VersionID,
			req.PreviousVersionID, seqText(req.SourceSeq), req.Org, req.Repo, req.Marker, req.ForgeClientID)
		if err != nil {
			return fmt.Errorf("pulls: insert an automatic version request: %w", err)
		}
		return nil
	})
	if err != nil {
		return AutomaticRequest{}, err
	}
	return req, nil
}

// reservable returns the repository's name if the pull request, which the caller has
// locked, allows a request for m.
func (m SourceMove) reservable(ctx context.Context, tx *sql.Tx) (org, repo string, err error) {
	_, reg, err := m.Version.registered(ctx, tx)
	if err != nil {
		return "", "", err
	}
	if reg.Marker != m.Marker {
		return "", "", ErrOtherMarker
	}
	err = tx.QueryRowContext(ctx, selectRepositoryName, m.Version.RepositoryID, m.Version.PullRequestID).Scan(&org, &repo)
	if err != nil {
		return "", "", fmt.Errorf("pulls: read the repository's name: %w", err)
	}
	if org == "" {
		return "", "", ErrNoRepositoryName
	}
	return org, repo, nil
}

// recorded returns the request for the move of m if m's client may send it. Its error
// is sql.ErrNoRows if the move has none.
func (m SourceMove) recorded(ctx context.Context, tx *sql.Tx) (AutomaticRequest, error) {
	req, state, err := m.stored(ctx, tx)
	switch {
	case err != nil:
		return AutomaticRequest{}, err
	case state != statePending:
		return AutomaticRequest{}, ErrNotPending
	case req.Marker != m.Marker:
		return AutomaticRequest{}, ErrOtherMarker
	case req.ForgeClientID != m.ForgeClientID:
		return AutomaticRequest{}, ErrOtherClient
	}
	return req, nil
}

// stored returns the request for the move of m and its state, whatever its marker and
// client. Its error is sql.ErrNoRows if the move has none.
func (m SourceMove) stored(ctx context.Context, tx *sql.Tx) (req AutomaticRequest, state string, err error) {
	req = AutomaticRequest{
		RepositoryID: m.Version.RepositoryID, PullRequestID: m.Version.PullRequestID, SourceSeq: m.SourceSeq,
	}
	err = tx.QueryRowContext(ctx, selectAutomatic, req.RepositoryID, req.PullRequestID, seqText(req.SourceSeq)).
		Scan(&req.VersionID, &req.PreviousVersionID, &req.Org, &req.Repo, &req.Marker, &req.ForgeClientID, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return AutomaticRequest{}, "", sql.ErrNoRows
	}
	if err != nil {
		return AutomaticRequest{}, "", fmt.Errorf("pulls: read an automatic version request: %w", err)
	}
	return req, state, nil
}

// canceledMerges counts the canceled merges of v. The caller has locked the pull request,
// which a cancellation locks too. Canceled operations are never deleted or changed, so the
// same number later means that no merge of v was canceled in between.
func (v VersionRef) canceledMerges(ctx context.Context, tx *sql.Tx) (n int64, err error) {
	err = tx.QueryRowContext(ctx, countCanceledMerges, v.RepositoryID, v.PullRequestID, v.VersionID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("pulls: count canceled merges: %w", err)
	}
	return n, nil
}

// countCanceledMerges has the state as a literal, because a parameter can keep the planner
// from using a partial index.
const countCanceledMerges = `
SELECT count(*) FROM margit_collaboration.merge_operations
WHERE repository_id = $1 AND pull_request_id = $2 AND version_id = $3 AND state = 'cancelled'`

// seqText returns seq as decimal text, because database/sql refuses a uint64 with its
// high bit set.
func seqText(seq uint64) string { return strconv.FormatUint(seq, 10) }

const selectRepositoryName = `
SELECT coalesce(org, ''), coalesce(repo, '') FROM margit_collaboration.pull_requests
WHERE repository_id = $1 AND id = $2`

const selectAutomatic = `
SELECT version_id, previous_version_id, org, repo, marker, forge_client_id, state
FROM margit_collaboration.automatic_version_requests
WHERE repository_id = $1 AND pull_request_id = $2 AND source_seq = $3::text::numeric`

const insertAutomatic = `
INSERT INTO margit_collaboration.automatic_version_requests
	(repository_id, pull_request_id, version_id, previous_version_id, source_seq, org, repo, marker, forge_client_id)
VALUES ($1, $2, $3, $4, $5::text::numeric, $6, $7, $8, $9)`
