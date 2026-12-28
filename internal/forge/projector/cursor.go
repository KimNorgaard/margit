// Package projector has the parts of the forge's WAL projector
// (docs/adr/0078-forge-persistence.md). So far that is the check of its cursor.
package projector

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/KimNorgaard/margit/pkg/client"
)

// Status is what storage's log says about a cursor.
type Status int

const (
	// Undecided comes with an error. The projector keeps the cursor, applies nothing and
	// reports the error.
	Undecided Status = iota

	// Continue means that the entry at the cursor is still the one that was applied.
	Continue

	// Mismatch means that another entry has the cursor's sequence number.
	Mismatch

	// Rewind means that the log ends below the cursor.
	Rewind
)

var errCursor = errors.New("projector: the cursor has a missing, malformed or unknown repository ID, sequence number or entry ID")

// CheckCursor compares cursor, the last entry that was applied, with the log of the
// repository at org and repo. The projector calls it before it applies newer entries.
// After Mismatch and Rewind, ADR 0078 requires it to block the repository's collaboration
// operations and reconcile them before it rebuilds the projection.
//
// It sends one request, and a second one only after a 404. storage's token must be that of
// a signed-in caller who may read the repository. The function sets no time limit.
//
// Continue covers only the entry at the cursor. A restore can happen right after the
// answer, so the caller can't take it as proof for the entries that it reads next.
//
// See docs/adr/0115-wal-entry-id.md.
func CheckCursor(ctx context.Context, storage *client.Client, org, repo string, cursor client.WALPosition) (Status, error) {
	if !cursor.Valid() {
		return Undecided, errCursor
	}
	entry, err := storage.GetWALPosition(ctx, org, repo, cursor.Seq)

	// Only an answer from storage is a bare *client.Error. A failed token source or
	// transport can wrap one from another request.
	if e, ok := err.(*client.Error); ok && e.StatusCode == http.StatusNotFound { //nolint:errorlint // A wrapped one isn't storage's answer.
		return checkHead(ctx, storage, org, repo, cursor)
	}
	switch {
	case err != nil:
		return Undecided, fmt.Errorf("projector: read the entry at the cursor: %w", err)
	case entry.RepositoryID != cursor.RepositoryID:
		return Undecided, otherRepository(entry, cursor)
	case entry.EntryID != cursor.EntryID:
		return Mismatch, nil
	}
	return Continue, nil
}

// checkHead decides after a 404 for the entry at the cursor. A missing repository gives
// that too, so only the head can show that the log is shorter now.
func checkHead(ctx context.Context, storage *client.Client, org, repo string, cursor client.WALPosition) (Status, error) {
	head, err := storage.GetWALHead(ctx, org, repo)
	switch {
	case err != nil:
		return Undecided, fmt.Errorf("projector: no entry at the cursor, read the newest one: %w", err)
	case head.RepositoryID != cursor.RepositoryID:
		return Undecided, otherRepository(head, cursor)
	case head.Seq >= cursor.Seq:
		return Undecided, fmt.Errorf("projector: storage found no entry %d, but the newest one is %d", cursor.Seq, head.Seq)
	}
	return Rewind, nil
}

func otherRepository(got *client.WALPosition, cursor client.WALPosition) error {
	return fmt.Errorf("projector: storage answered for repository %s, and the cursor is for %s", got.RepositoryID, cursor.RepositoryID)
}
