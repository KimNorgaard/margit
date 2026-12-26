package push

import (
	"context"

	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// IntroducedCommits is introducedCommits as a push calls it, for tests that need
// the cache and the WAL.
var IntroducedCommits = func(ctx context.Context, req Request, m *margitv1.Manifest, updates []*margitv1.RefUpdate) ([]IntroducedCommit, error) {
	return introducedCommits(ctx, req, m, updates, false)
}

// Review is what Commit passes to the WAL.
var Review = review

// Recheck is what Commit passes to the WAL for a retry.
var Recheck = recheck

// IntroducedCommit is what IntroducedCommits returns.
type IntroducedCommit = wal.IntroducedCommit
