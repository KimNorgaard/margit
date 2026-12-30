package pulls

import (
	"context"
	"database/sql"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
)

// matchMoves adds to m the moves that only storage's record shows, such as one away from
// the recorded commit and back. pr is open at a registered version, and m is from the tips
// of its branches. moved asks with the forge's own credential, and c compares as the reader.
//
// Unless the record adds a move, and a comparison with the same marker and sequences
// confirms it, matchMoves returns m as it is. err then says what failed, and is nil if
// nothing did. The result otherwise comes from that comparison and the record alone.
//
// See docs/adr/0132-matched-branch-movement.md.
func (c call) matchMoves(ctx context.Context, db *sql.DB, moved func(context.Context, MovedScope, []VersionRef) (MovedReport, error), pr PullRequest, m Movement) (Movement, error) {
	if m.SourceMoved != nil && m.TargetMoved != nil {
		return m, nil
	}

	// After any other reason, the comparison that a match needs would fail too.
	if m.Reason != nil && *m.Reason != reasonFailed {
		return m, nil
	}
	v := VersionRef{pr.RepositoryID, pr.ID, pr.Version.ID}
	var reg Registration
	err := collabdb.Read(ctx, db, func(tx *sql.Tx) error {
		var err error
		_, reg, err = v.registered(ctx, tx)
		return err
	})
	if err != nil {
		return m, automaticError(err)
	}

	poll, scope := SourcePoll{Moved: moved}, MovedScope{v.RepositoryID, c.org, c.repo, reg.Marker}

	// A branch can move between the two answers, so a mismatch gets one more try.
	for range 2 {
		report, err := poll.report(ctx, scope, []VersionRef{v})
		if err != nil {
			return m, err
		}
		r := report[0]
		if (!r.SourceMoved || m.SourceMoved != nil) && (!r.TargetMoved || m.TargetMoved != nil) {
			return m, nil
		}
		cmp, err := c.client.CompareForRegistration(ctx, c.org, c.repo, pr.Version.TargetRef, pr.Version.SourceRef)
		if err != nil {
			return m, storageError("matching comparison", err)
		}
		review := cmp.Review
		if review.Marker == nil || *review.Marker != reg.Marker || review.SourceSeq == nil || review.TargetSeq == nil {
			return m, nil
		}
		if *review.SourceSeq != r.SourceSeq || *review.TargetSeq != r.TargetSeq {
			continue
		}
		matched, err := comparedMovement(pr.Version, cmp.HeadOid, cmp.BaseOid, cmp.MergeBase)
		if err != nil {
			return m, err
		}
		if r.SourceMoved {
			matched.SourceMoved = new(true)
		}
		if r.TargetMoved {
			matched.TargetMoved = new(true)
		}
		matched.Outdated = true
		return matched, nil
	}
	return m, nil
}
