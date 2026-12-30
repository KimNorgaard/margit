package pulls

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// registerReserve is the part of a refresh's time that the optional calls of matchRefresh
// leave for the registration, which can wait 30 seconds in storage, and the checks around it.
const registerReserve = 30*time.Second + accessReserve

// MovedFunc asks storage which branches have moved, as SourcePoll.Moved does. AskMoved
// returns one. Nil means that the forge has no automatic versions, and nothing is asked.
type MovedFunc func(context.Context, MovedScope, []VersionRef) (MovedReport, error)

// matching returns the match of movement for pr, or nil if storage's record has nothing to
// add. A failure is only for the log, and goes to failed.
func (c call) matching(db *sql.DB, pr PullRequest, failed *error) func(context.Context, Movement) Movement {
	if c.moved == nil || pr.State != stateOpen || !pr.Registered {
		return nil
	}
	return func(ctx context.Context, m Movement) Movement {
		m, _, *failed = c.matchMoves(ctx, db, pr, m, nil)
		return m
	}
}

// matchRefresh applies checkRefresh again with storage's record of branch moves. refused is
// the ErrUnchanged or ErrRebaseNeeded that cmp alone gives, and stays the answer unless the
// record and a comparison match. The comparison it returns is then the one that names the
// commits to register, and can be a later one than cmp.
func (c call) matchRefresh(ctx context.Context, db *sql.DB, pr PullRequest, cmp *storageapiv1.Comparison, refused error) (*storageapiv1.Comparison, error) {
	m, err := comparedMovement(pr.Version, cmp.HeadOid, cmp.BaseOid, cmp.MergeBase)
	if err != nil {
		return cmp, err
	}
	ctx, cancel := withReserve(ctx, reviewTimeout, registerReserve)
	defer cancel()
	if ctx.Err() != nil {
		return cmp, refused
	}
	m, matched, err := c.matchMoves(ctx, db, pr, m, cmp)
	switch {
	case err != nil:
		// refused comes first, because its status is the answer. The rest is for the log.
		return cmp, fmt.Errorf("%w (branch moves unknown: %w)", refused, err)
	case matched == nil:
		return cmp, refused
	}
	return matched, m.checkRefresh()
}

// movable reports whether a move that the tips don't show can lift err, the refusal that
// checkRefresh gave for cmp. None can if the target contains the source, also at the
// recorded tips, where the refusal is ErrUnchanged.
func movable(err error, cmp *storageapiv1.Comparison) bool {
	return (errors.Is(err, ErrUnchanged) || errors.Is(err, ErrRebaseNeeded)) && cmp.MergeBase != cmp.HeadOid
}

// matchMoves adds to m the moves that only storage's record shows, such as one away from
// the recorded commit and back. pr is open at a registered version, and m is from the tips
// of its branches. c.moved asks with the forge's own credential, and c compares as the reader.
// cmp is the comparison that m comes from, if it was made for a registration, or nil.
//
// Unless the record adds a move, and a comparison with the same marker and sequences
// confirms it, matchMoves returns m as it is and no comparison. err then says what failed,
// and is nil if nothing did. The result otherwise comes from the comparison it returns and
// the record alone.
//
// See docs/adr/0132-matched-branch-movement.md.
func (c call) matchMoves(ctx context.Context, db *sql.DB, pr PullRequest, m Movement, cmp *storageapiv1.Comparison) (Movement, *storageapiv1.Comparison, error) {
	if m.SourceMoved != nil && m.TargetMoved != nil {
		return m, nil, nil
	}

	// After any other reason, the comparison that a match needs would fail too.
	if m.Reason != nil && *m.Reason != reasonFailed {
		return m, nil, nil
	}
	v := VersionRef{pr.RepositoryID, pr.ID, pr.Version.ID}
	var reg Registration
	err := collabdb.Read(ctx, db, func(tx *sql.Tx) error {
		var err error
		_, reg, err = v.registered(ctx, tx)
		return err
	})
	if err != nil {
		return m, nil, automaticError(err)
	}

	poll, scope := SourcePoll{Moved: c.moved}, MovedScope{v.RepositoryID, c.org, c.repo, reg.Marker}

	// A branch can move between the two answers, so a mismatch gets one more try.
	for range 2 {
		report, err := poll.report(ctx, scope, []VersionRef{v})
		if err != nil {
			return m, nil, err
		}
		r := report[0]
		if (!r.SourceMoved || m.SourceMoved != nil) && (!r.TargetMoved || m.TargetMoved != nil) {
			return m, nil, nil
		}
		if cmp == nil {
			if cmp, err = c.client.CompareForRegistration(ctx, c.org, c.repo, pr.Version.TargetRef, pr.Version.SourceRef); err != nil {
				return m, nil, storageError("matching comparison", err)
			}
		}
		review := cmp.Review
		if review.Marker == nil || *review.Marker != reg.Marker || review.SourceSeq == nil || review.TargetSeq == nil {
			return m, nil, nil
		}
		if *review.SourceSeq != r.SourceSeq || *review.TargetSeq != r.TargetSeq {
			cmp = nil
			continue
		}
		matched, err := comparedMovement(pr.Version, cmp.HeadOid, cmp.BaseOid, cmp.MergeBase)
		if err != nil {
			return m, nil, err
		}
		if r.SourceMoved {
			matched.SourceMoved = new(true)
		}
		if r.TargetMoved {
			matched.TargetMoved = new(true)
		}
		matched.Outdated = true
		return matched, cmp, nil
	}
	return m, nil, nil
}
