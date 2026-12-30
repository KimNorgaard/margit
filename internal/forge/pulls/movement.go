package pulls

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/KimNorgaard/margit/pkg/client"
)

// The values of Movement.FastForward.
const (
	forwardPossible     = "possible"      // the source is ahead of the target
	forwardRebaseNeeded = "rebase_needed" // the branches have diverged
	forwardIntegrated   = "integrated"    // the target contains the source
)

// The values of Movement.Reason.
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

// Movement says what the branches of a version have done since it was recorded.
// All of it but Reason comes from one snapshot, or from a comparison and storage's record
// of branch moves whose sequences match. FastForward and Reason have the values of Spec 14
// section 6.2.
type Movement struct {
	Outdated                 bool
	SourceMoved, TargetMoved *bool // nil if unknown

	// FastForward is nil if a branch is gone, if the branches have no merge base or
	// if they weren't compared.
	FastForward *string

	// Reason says why FastForward is nil, and is nil if it isn't.
	Reason *string
}

func newMovement(v Version, source, target tip) Movement {
	m := Movement{SourceMoved: source.moved(v.SourceOID), TargetMoved: target.moved(v.TargetOID)}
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

// checkRefresh returns nil if the web UI may refresh a version whose branches have
// done m, and otherwise a refusal that says why not
// (docs/adr/0112-automatic-pull-request-versions.md#forge). The page and the
// submitted form both use it.
//
// A source that moved away and back looks unmoved unless matchMoves found the move, so a
// diverged one is refused then.
func (m Movement) checkRefresh() error {
	refuse := func(reason error, message string) error {
		return fmt.Errorf("%w: %w", reason, &refusal{http.StatusUnprocessableEntity, message})
	}
	switch {
	case m.FastForward == nil:
		return errors.New("pulls: the branches weren't compared")
	case !m.Outdated:
		return refuse(ErrUnchanged, "the branches of this pull request haven't moved")
	case *m.FastForward == forwardIntegrated:
		return refuse(ErrIntegrated, "the target branch contains the source branch")
	case *m.FastForward == forwardRebaseNeeded && m.SourceMoved == nil:
		return refuse(ErrRebaseNeeded, "the source branch needs a rebase")
	}
	return nil
}

// movement returns what the branches of v have done. compareErr says why
// FastForward is nil if the comparison failed after the page of branches had shown
// that v is outdated. That comparison is bounded by limit and reserve, as in withReserve.
//
// match, unless it is nil, gets the result of these checks and returns it with the moves
// that they can't show, or as it is. It shares the bound of the comparison.
func (c call) movement(ctx context.Context, v Version, limit, reserve time.Duration, match func(context.Context, Movement) Movement) (m Movement, compareErr, err error) {
	source, target, err := c.tips(ctx, v)
	if err != nil {
		return Movement{}, nil, err
	}
	m = newMovement(v, source, target)
	decided := m.Outdated || source.known && target.known
	if !decided {
		if m, err = c.compareMovement(ctx, v); err != nil {
			return Movement{}, nil, err
		}
	}

	// There is an answer without any later call, so slow ones must not use up the time
	// of the request.
	ctx, cancel := withReserve(ctx, limit, reserve)
	defer cancel()
	switch {
	case !decided:
	case source.gone(), target.gone():
		m.Reason = new(reasonBranchGone)
	case !m.Outdated:
		// These are the recorded tips, and the merge base follows from them.
		m.FastForward = fastForward(v.SourceOID, v.TargetOID, v.MergeBaseOID)
	default:
		var compared Movement
		compared, compareErr = c.compareMovement(ctx, v)
		switch {
		case compareErr != nil:
			m.Reason = new(reasonFailed)
		case compared.FastForward == nil:
			m.Reason = compared.Reason
		default:
			// The branches can have moved since the page, so nothing of it is used.
			m = compared
		}
	}
	if match != nil && ctx.Err() == nil {
		if m = match(ctx, m); m.FastForward != nil {
			compareErr = nil
		}
	}
	return m, compareErr, nil
}

// withReserve returns ctx with a deadline after limit, or at reserve before the deadline
// of ctx if that is earlier. It can already have passed, and then the client sends
// nothing.
func withReserve(ctx context.Context, limit, reserve time.Duration) (context.Context, context.CancelFunc) {
	deadline := time.Now().Add(limit)
	if end, ok := ctx.Deadline(); ok && end.Add(-reserve).Before(deadline) {
		deadline = end.Add(-reserve)
	}
	return context.WithDeadline(ctx, deadline)
}

// compareMovement is movement from a comparison of the branches alone.
func (c call) compareMovement(ctx context.Context, v Version) (Movement, error) {
	cmp, err := c.client.Compare(ctx, c.org, c.repo, v.TargetRef, v.SourceRef)
	switch {
	// The recorded commits have a merge base and a comparison that fits, so in the
	// first two cases a branch is gone or points elsewhere. The answer doesn't say
	// which.
	case status(err) == http.StatusNotFound:
		return Movement{Outdated: true, Reason: new(reasonNotComparable)}, nil
	case errors.Is(err, client.ErrTooLarge):
		return Movement{Outdated: true, Reason: new(reasonTooLarge)}, nil
	case err != nil:
		return Movement{}, storageError("comparison", err)
	}
	return comparedMovement(v, cmp.HeadOid, cmp.BaseOid, cmp.MergeBase)
}

// comparedMovement returns what the branches of v have done from the two tips and the
// merge base of one comparison.
func comparedMovement(v Version, source, target, mergeBase string) (Movement, error) {
	if !validOID(source) || !validOID(target) || !validOID(mergeBase) {
		return Movement{}, errors.New("pulls: storage sent a malformed comparison")
	}
	m := newMovement(v, tip{true, source}, tip{true, target})
	m.FastForward = fastForward(source, target, mergeBase)
	return m, nil
}
