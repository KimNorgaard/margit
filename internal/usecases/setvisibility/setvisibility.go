// Package setvisibility sets who may read a repository. See
// docs/adr/0021-visibility-and-builtin-authorizer.md.
package setvisibility

import (
	"context"
	"fmt"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

type store interface {
	objectstore.Getter
	objectstore.Putter
}

// Set makes orgName/repoName private or public. Any other v wraps
// manifest.ErrVisibility, and a missing repository wraps
// objectstore.ErrNotFound. It doesn't authorize the caller. It returns the snapshot it
// committed, or the one it read when nothing changed.
func Set(ctx context.Context, s store, g *wal.Guard, w *wal.Writer, a wal.Actor, orgName, repoName string, v margitv1.Visibility) (manifest.Snapshot, error) { //nolint:revive // argument-limit: ADR 0021 sets this signature, ADR 0026 adds the actor, and ADR 0052 the guard.
	if err := manifest.CheckVisibility(v); err != nil {
		return manifest.Snapshot{}, fmt.Errorf("setvisibility: %w", err)
	}
	c, err := names.Read(ctx, s, orgName, repoName)
	if err != nil {
		return manifest.Snapshot{}, fmt.Errorf("setvisibility: %w", err)
	}
	snap, err := g.Read(ctx, c.GetRepoId())
	if err != nil {
		return manifest.Snapshot{}, fmt.Errorf("setvisibility: %s/%s: %w", orgName, repoName, err)
	}
	if snap, err = w.SetVisibility(ctx, a, c.GetRepoId(), snap, v); err != nil {
		return manifest.Snapshot{}, fmt.Errorf("setvisibility: %s/%s: %w", orgName, repoName, err)
	}
	return snap, nil
}
