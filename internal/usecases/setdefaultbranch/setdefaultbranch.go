// Package setdefaultbranch sets a repository's default branch, which HEAD
// names. See docs/adr/0013-orgs-and-repositories.md.
package setdefaultbranch

import (
	"context"
	"fmt"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/refname"
	"github.com/KimNorgaard/margit/internal/wal"
)

type store interface {
	objectstore.Getter
	objectstore.Putter
}

// Set makes branch the default branch of orgName/repoName. branch must be a
// ref in the repository, or Set returns wal.ErrStale. It returns the snapshot
// it committed, or the one it read when nothing changed. A missing repository
// wraps objectstore.ErrNotFound. It doesn't authorize the caller.
func Set(ctx context.Context, s store, w *wal.Writer, a wal.Actor, orgName, repoName string, branch []byte) (manifest.Snapshot, error) { //nolint:revive // argument-limit: ADR 0013 sets this signature, and ADR 0026 adds the actor.
	if err := refname.CheckBranch(branch); err != nil {
		return manifest.Snapshot{}, fmt.Errorf("setdefaultbranch: %w", err)
	}
	c, err := names.Read(ctx, s, orgName, repoName)
	if err != nil {
		return manifest.Snapshot{}, fmt.Errorf("setdefaultbranch: %w", err)
	}
	snap, err := manifest.Read(ctx, s, c.GetRepoId())
	if err != nil {
		return manifest.Snapshot{}, fmt.Errorf("setdefaultbranch: %s/%s: %w", orgName, repoName, err)
	}
	if snap, err = w.SetDefaultBranch(ctx, a, c.GetRepoId(), snap, branch); err != nil {
		return manifest.Snapshot{}, fmt.Errorf("setdefaultbranch: %s/%s: %w", orgName, repoName, err)
	}
	return snap, nil
}
