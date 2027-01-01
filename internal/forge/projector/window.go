package projector

import (
	"context"
	"errors"
	"fmt"

	"github.com/KimNorgaard/margit/pkg/client"
)

// Replay identifies the persisted positions for one enrolled repository.
// A zero cursor means that replay starts at sequence one.
type Replay struct {
	RepositoryID   string
	Cursor, Target client.WALPosition
}

// Next requires startup validation of all present positions with CheckCursor.
// Next returns the next contiguous batch through the captured target.
// Continue with no entries means that the target has been reached and rechecked.
// The caller must compare the persisted state before applying a batch (ADR 0138).
func (r Replay) Next(ctx context.Context, storage *client.Client, org, repo string) ([]client.WALChange, Status, error) {
	if !r.Target.Valid() || r.Target.RepositoryID != r.RepositoryID ||
		r.Cursor != (client.WALPosition{}) && (!r.Cursor.Valid() || r.Cursor.RepositoryID != r.RepositoryID || r.Cursor.Seq > r.Target.Seq) {
		return nil, Undecided, errors.New("projector: invalid replay positions")
	}
	if r.Cursor.Seq == r.Target.Seq && r.Cursor != r.Target {
		return nil, Mismatch, nil
	}
	if r.Cursor == r.Target {
		status, err := r.check(ctx, storage, org, repo)
		return nil, status, err
	}

	// The list excludes its cursor. Read the captured head separately.
	limit := min(uint64(100), max(uint64(1), r.Target.Seq-r.Cursor.Seq-1))
	for {
		q := client.WALWindow{RepositoryID: r.RepositoryID, End: r.Cursor.Seq + limit, Limit: limit}
		entries, readErr := storage.GetWALWindow(ctx, org, repo, q)
		status, err := r.check(ctx, storage, org, repo)
		if readErr == nil && q.End == r.Target.Seq && entries[0].EntryID != r.Target.EntryID {
			return nil, Mismatch, nil
		}
		if status != Continue {
			return nil, status, err
		}
		if readErr != nil {
			return nil, Undecided, fmt.Errorf("projector: read WAL window: %w", readErr)
		}
		if uint64(len(entries)) == limit {
			return entries, Continue, nil
		}
		// Short pages contain the newest entries, leaving a gap after the cursor.
		limit /= 2
	}
}

func (r Replay) check(ctx context.Context, storage *client.Client, org, repo string) (Status, error) {
	var cursorErr error
	cursorStatus := Continue
	if r.Cursor.Seq != 0 && r.Cursor != r.Target {
		cursorStatus, cursorErr = CheckCursor(ctx, storage, org, repo, r.Cursor)
	}
	targetStatus, targetErr := CheckCursor(ctx, storage, org, repo, r.Target)
	// A definite history change takes precedence over an inconclusive read.
	if cursorStatus == Mismatch || cursorStatus == Rewind {
		return cursorStatus, nil
	}
	if targetStatus != Continue {
		return targetStatus, targetErr
	}
	return cursorStatus, cursorErr
}
