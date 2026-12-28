package pulls

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Round polls every repository once. It calls Page for all open versions, and then
// Continue for all pending requests, so a move that it finds can be published in the same
// round. It reads both lists in pages of limit, which has to be positive and at most the
// number of versions that storage takes in one request.
//
// A failed question, reservation or request skips only what it concerns. If a page of a
// list can't be read, that list ends for this round, and a failure to read the open
// versions doesn't keep the pending requests from being continued. The error then counts
// the failed pages and requests and wraps the first failure. It has a fixed text, as for
// Page and Continue, so it can be logged.
//
// If ctx ends, Round starts nothing more and returns ctx.Err(). All progress is in the
// database, so the next round can run in another process, and several pods can run rounds
// at once. Round doesn't wait between rounds. The caller has to, also after an error.
//
// It does one thing at a time, so an unresponsive storage delays everything after
// it by the time limits of each step. Continue requests in parallel if the measured round
// is too slow.
//
// See docs/adr/0112-automatic-pull-request-versions.md#forge.
func (p SourcePoll) Round(ctx context.Context, db *sql.DB, limit int) error {
	if limit < 1 {
		return errors.New("pulls: the limit of a source poll round isn't positive")
	}
	var failures int
	var first error
	failed := func(err error) {
		if err == nil {
			return
		}
		if first == nil {
			first = err
		}
		failures++
	}

	// An unchanged cursor means that the page couldn't be read.
	for after := (OpenVersionCursor{}); ; {
		next, err := p.Page(ctx, db, after, limit)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		failed(err)
		if next == after || next == (OpenVersionCursor{}) {
			break
		}
		after = next
	}

	for after := (AutomaticCursor{}); ; {
		reqs, next, err := p.pending(ctx, db, after, limit)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		failed(err)
		for _, r := range reqs {
			err := p.Continue(ctx, db, r)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			failed(err)
		}
		if next == after || next == (AutomaticCursor{}) {
			break
		}
		after = next
	}

	if failures > 0 {
		return fmt.Errorf("pulls: %d pages or requests failed in a round of the source poll, the first: %w", failures, first)
	}
	return nil
}

// pending is PendingAutomaticRequests for the poll's client, with a time limit and errors
// of fixed text.
func (p SourcePoll) pending(ctx context.Context, db *sql.DB, after AutomaticCursor, limit int) ([]PendingAutomaticRequest, AutomaticCursor, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseTimeout)
	defer cancel()
	reqs, next, err := PendingAutomaticRequests(ctx, db, p.ForgeClientID, after, limit)
	return reqs, next, databaseError(err)
}
