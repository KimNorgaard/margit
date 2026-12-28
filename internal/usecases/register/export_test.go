package register

import (
	"context"
	"time"

	"github.com/KimNorgaard/margit/internal/manifest"
)

// CheckEligible is eligibleAutomatic with reads of its own.
func (r Registrar) CheckEligible(ctx context.Context, repoID string, snap manifest.Snapshot, req AutomaticRequest) (AutomaticDecision, error) {
	return r.eligibleAutomatic(ctx, r.WAL.ReviewReads(), repoID, snap, req)
}

// SetPrepareTimeout sets the bound on what an attempt does before its commit.
func SetPrepareTimeout(d time.Duration) (restore func()) {
	old := prepareTimeout
	prepareTimeout = d
	return func() { prepareTimeout = old }
}
