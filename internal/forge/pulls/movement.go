package pulls

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/KimNorgaard/margit/pkg/client"
)

// The values of movement.FastForward.
const (
	forwardPossible     = "possible"      // the source is ahead of the target
	forwardRebaseNeeded = "rebase_needed" // the branches have diverged
	forwardIntegrated   = "integrated"    // the target contains the source
)

// The values of movement.Reason.
const (
	reasonBranchGone    = "branch_gone"          // the page of branches shows it
	reasonNotComparable = "not_comparable"       // storage found no branch or no merge base
	reasonTooLarge      = "comparison_too_large" // over the client's size limit
	reasonFailed        = "comparison_failed"    // no valid answer in time
)

// accessReserve is the part of a request's time that an optional comparison leaves
// for the access check after it.
const accessReserve = 10 * time.Second

// tip is where one snapshot has a branch. The zero value means that the snapshot
// doesn't say.
type tip struct {
	known bool
	oid   string // "" if the branch is gone
}

func (t tip) gone() bool { return t.known && t.oid == "" }

// moved returns true if the branch has left recorded, and nil otherwise. It never
// returns false, because a branch can move away and back to the same commit.
func (t tip) moved(recorded string) *bool {
	if !t.known || t.oid == recorded {
		return nil
	}
	return new(true)
}

// movement says what the branches of a version have done since it was recorded.
// All of it but Reason comes from one snapshot.
type movement struct {
	Outdated                 bool
	SourceMoved, TargetMoved *bool // nil if unknown

	// FastForward is nil if a branch is gone, if the branches have no merge base or
	// if they weren't compared.
	FastForward *string

	// Reason says why FastForward is nil, and is nil if it isn't.
	Reason *string
}

func newMovement(v Version, source, target tip) movement {
	m := movement{SourceMoved: source.moved(v.SourceOID), TargetMoved: target.moved(v.TargetOID)}
	m.Outdated = m.SourceMoved != nil || m.TargetMoved != nil
	return m
}

// fastForward tells from two tips and their merge base whether the target can move
// to the source.
func fastForward(source, target, mergeBase string) *string {
	switch mergeBase {
	case source: // Also if both tips are the same commit.
		return new(forwardIntegrated)
	case target:
		return new(forwardPossible)
	}
	return new(forwardRebaseNeeded)
}

// movement returns what the branches of v have done. compareErr says why
// FastForward is nil if the comparison failed after the page of branches had shown
// that v is outdated.
func (c call) movement(ctx context.Context, v Version) (m movement, compareErr, err error) {
	source, target, err := c.tips(ctx, v)
	if err != nil {
		return movement{}, nil, err
	}
	m = newMovement(v, source, target)
	switch {
	case source.gone(), target.gone():
		m.Reason = new(reasonBranchGone)
		return m, nil, nil
	case !m.Outdated && source.known && target.known:
		// These are the recorded tips, and the merge base follows from them.
		m.FastForward = fastForward(v.SourceOID, v.TargetOID, v.MergeBaseOID)
		return m, nil, nil
	case !m.Outdated:
		m, err = c.compareMovement(ctx, v)
		return m, nil, err
	}

	// The page has an answer without the comparison, so a slow one must not use up
	// the time of the request. The deadline can already have passed, and then the
	// client sends nothing.
	limit := time.Now().Add(reviewTimeout)
	if end, ok := ctx.Deadline(); ok && end.Add(-accessReserve).Before(limit) {
		limit = end.Add(-accessReserve)
	}
	ctx, cancel := context.WithDeadline(ctx, limit)
	defer cancel()
	compared, compareErr := c.compareMovement(ctx, v)
	if compareErr != nil {
		m.Reason = new(reasonFailed)
		return m, compareErr, nil
	}
	if compared.FastForward == nil {
		m.Reason = compared.Reason
		return m, nil, nil
	}

	// The branches can have moved since the page, so nothing of it is used.
	return compared, nil, nil
}

// compareMovement is movement from a comparison of the branches alone.
func (c call) compareMovement(ctx context.Context, v Version) (movement, error) {
	cmp, err := c.client.Compare(ctx, c.org, c.repo, v.TargetRef, v.SourceRef)
	switch {
	// The recorded commits have a merge base and a comparison that fits, so in the
	// first two cases a branch is gone or points elsewhere. The answer doesn't say
	// which.
	case status(err) == http.StatusNotFound:
		return movement{Outdated: true, Reason: new(reasonNotComparable)}, nil
	case errors.Is(err, client.ErrTooLarge):
		return movement{Outdated: true, Reason: new(reasonTooLarge)}, nil
	case err != nil:
		return movement{}, storageError("comparison", err)
	case !validOID(cmp.HeadOid), !validOID(cmp.BaseOid), !validOID(cmp.MergeBase):
		return movement{}, errors.New("pulls: storage sent a malformed comparison")
	}
	m := newMovement(v, tip{true, cmp.HeadOid}, tip{true, cmp.BaseOid})
	m.FastForward = fastForward(cmp.HeadOid, cmp.BaseOid, cmp.MergeBase)
	return m, nil
}
