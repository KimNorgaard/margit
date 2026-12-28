package pulls

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// errMovedReport has a fixed text, because a report can hold anything.
var errMovedReport = errors.New("pulls: storage's report about moved versions doesn't match the request")

// SourcePoll finds the source branches that have moved and records a request for each
// move. It holds no person's credentials.
type SourcePoll struct {
	// ForgeClientID is the client that Moved authenticates as.
	ForgeClientID string

	// Moved asks storage about versions, which all belong to scope, with the forge's own
	// credential. It returns one report for all of them, from one manifest. Storage must
	// have checked the repository ID, the marker and that the review index is complete.
	Moved func(ctx context.Context, scope MovedScope, versions []VersionRef) (MovedReport, error)
}

// MovedScope is what the versions in one question to storage have in common. The path
// can lead to another repository by now, so only RepositoryID identifies it.
type MovedScope struct{ RepositoryID, Org, Repo, Marker string }

// MovedReport is storage's answer to one question. The marker and the versions are those
// that storage answered for, not copies of the question.
type MovedReport struct {
	Marker   string
	Versions []MovedVersion
}

// MovedVersion says whether the branches of a version have moved since its registration,
// and the sequence of the last move of each. A branch that moved away and back has moved.
type MovedVersion struct {
	Version                  VersionRef
	SourceMoved, TargetMoved bool
	SourceSeq, TargetSeq     uint64
}

// Page asks storage about the versions in one page of OpenVersions, and calls
// ReserveAutomaticVersion for each one whose source has moved. A move of only the target
// records nothing. It asks once for each MovedScope in the page, so limit must be at most
// the number of versions that storage takes in one request. No transaction is open while
// it asks. It sends no registration.
//
// next is where the following call continues, also after an error, and the zero value ends
// the round, as for OpenVersions. If the page can't be read or ctx ends, next is after, and
// the same page is safe to repeat. Any other failure skips only the versions that it
// concerns. The next round asks about those that are still current and finds the last move
// of each source, which can be later than the one missed. The error then counts the
// failures and wraps the first one. Requests that were recorded before an error stay.
//
// A pull request that changed after the page was read isn't a failure, and neither is a
// move whose request has ended or was published.
//
// Each step has its own time limit, so ctx needs no deadline. The errors have fixed texts
// that name no record and quote neither storage nor the database, so they can be logged.
//
// It asks one scope at a time, so an unresponsive storage costs lookupTimeout
// for each. Ask in parallel if the measured loop is too slow.
//
// See docs/adr/0112-automatic-pull-request-versions.md#forge.
func (p SourcePoll) Page(ctx context.Context, db *sql.DB, after OpenVersionCursor, limit int) (next OpenVersionCursor, err error) {
	listCtx, cancel := context.WithTimeout(ctx, databaseTimeout)
	defer cancel()
	open, next, err := OpenVersions(listCtx, db, after, limit)
	if err != nil {
		if ctx.Err() != nil {
			return after, ctx.Err()
		}
		return after, databaseError(err)
	}

	var scopes []MovedScope
	versions := map[MovedScope][]VersionRef{}
	for _, v := range open {
		s := MovedScope{v.Version.RepositoryID, v.Org, v.Repo, v.Marker}
		if versions[s] == nil {
			scopes = append(scopes, s)
		}
		versions[s] = append(versions[s], v.Version)
	}

	var failures int
	var first error
	for _, s := range scopes {
		n, err := p.scope(ctx, db, s, versions[s])
		if ctx.Err() != nil {
			return after, ctx.Err()
		}
		if first == nil {
			first = err
		}
		failures += n
	}
	if failures > 0 {
		return next, fmt.Errorf("pulls: %d failures in a page of the source poll, the first: %w", failures, first)
	}
	return next, nil
}

// scope asks about the versions of s and records the moves of their sources. It returns
// the number of failures and the first one.
func (p SourcePoll) scope(ctx context.Context, db *sql.DB, s MovedScope, versions []VersionRef) (failures int, first error) {
	moves, err := p.moves(ctx, s, versions)
	if err != nil {
		return 1, err
	}
	for _, m := range moves {
		if err := reserveMove(ctx, db, m); err != nil {
			failures++
			if first == nil {
				first = err
			}
		}
	}
	return failures, first
}

// moves returns the moves of the sources of versions. It returns none unless the whole
// report is about s and has exactly versions, in their order.
func (p SourcePoll) moves(ctx context.Context, s MovedScope, versions []VersionRef) ([]SourceMove, error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	report, err := p.Moved(ctx, s, versions)
	if err != nil {
		if code := status(err); code != 0 {
			return nil, fmt.Errorf("pulls: storage answered the moved versions request with status %d", code)
		}
		return nil, storageError("moved versions", err)
	}
	if report.Marker != s.Marker || len(report.Versions) != len(versions) {
		return nil, errMovedReport
	}
	var moves []SourceMove
	for i, v := range report.Versions {
		// Sequence 1 creates the repository, so no branch has its last move there.
		if v.Version != versions[i] || v.SourceSeq < 2 || v.TargetSeq < 2 {
			return nil, errMovedReport
		}
		if v.SourceMoved {
			moves = append(moves, SourceMove{
				Version: v.Version, Marker: s.Marker, ForgeClientID: p.ForgeClientID, SourceSeq: v.SourceSeq,
			})
		}
	}
	return moves, nil
}

// reserveMove records a request for m, unless the pull request or the request has changed
// in a way that leaves nothing to record.
func reserveMove(ctx context.Context, db *sql.DB, m SourceMove) error {
	ctx, cancel := context.WithTimeout(ctx, databaseTimeout)
	defer cancel()
	_, err := ReserveAutomaticVersion(ctx, db, m)
	for _, changed := range []error{ErrStale, ErrClosed, ErrMerging, ErrMerged, ErrNotPending} {
		if errors.Is(err, changed) {
			return nil
		}
	}
	for _, fixed := range []error{ErrOtherMarker, ErrOtherClient, ErrNoRepositoryName} {
		if errors.Is(err, fixed) {
			return fixed
		}
	}
	return databaseError(err)
}
