package pulls

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"github.com/KimNorgaard/margit/pkg/client"
)

// Continue takes the pending request r, from PendingAutomaticRequests, as far as it can
// go now. It ends the request, or claims one send, sends it and publishes the answer. If
// the request has to wait or something else ended it, Continue also returns nil, so nil
// doesn't tell what became of the request.
//
// Continue ends a request without asking storage if the pull request is closed or merged
// or has a published automatic version for a later move. While a merge is pending or the
// request isn't due, it does nothing more. Otherwise it asks storage about r.Current, and
// ends the request if storage registered that version after the move.
//
// If the source has moved again, Continue still sends the request, because only storage
// knows whether an earlier send registered it. Storage then refuses it as superseded,
// which ends it, or repeats its first answer, which Continue doesn't publish. A published
// version for the later move ends the request in that case.
//
// A merge can start and be canceled during the send, and the source can move, so Continue
// asks about r.Current again before it publishes. It publishes only if the last move is
// still the one in r and no merge of r.Current was canceled since the claim, because the
// second report can be from before that cancellation. A person's refresh during the send
// also stops the publication. The next call then gets the new current version in r, and
// storage repeats its answer.
//
// It returns an error if storage or the database failed, if the second report contradicts
// the first one, or if storage refused the request for another reason. The request then stays pending, and a claimed send still counts for
// the wait. Calling again with a new r is always safe, also from several pods at once.
//
// No transaction is open while it waits for storage. Each step has its own time limit, so
// ctx needs no deadline. The errors have fixed texts that name no record and quote neither
// storage nor the database, so they can be logged.
//
// See docs/adr/0112-automatic-pull-request-versions.md#forge.
func (p SourcePoll) Continue(ctx context.Context, db *sql.DB, r PendingAutomaticRequest) error {
	if r.ForgeClientID != p.ForgeClientID {
		return ErrOtherClient
	}
	err := p.advance(ctx, db, r)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (p SourcePoll) advance(ctx context.Context, db *sql.DB, r PendingAutomaticRequest) error {
	// This also checks the state of the pull request again, so the report below is from
	// after a merge that was canceled since r was read.
	err := r.end(ctx, db, AutomaticEvidence{})
	if !errors.Is(err, ErrStillPending) || !r.Due {
		return automaticError(err)
	}

	scope := MovedScope{r.RepositoryID, r.Org, r.Repo, r.Marker}
	first, err := p.current(ctx, scope, r)
	if err != nil {
		return err
	}
	if !first.SourceMoved {
		return automaticError(r.end(ctx, db, AutomaticEvidence{Current: SourceReport{
			Version: first.Version, Marker: scope.Marker, ForgeClientID: p.ForgeClientID, Unmoved: true, SourceSeq: first.SourceSeq,
		}}))
	}

	claimCtx, cancelClaim := context.WithTimeout(ctx, databaseTimeout)
	defer cancelClaim()
	req, canceled, err := p.move(scope, first).claim(claimCtx, db, r.SourceSeq)
	if err != nil {
		return automaticError(err)
	}
	got, err := p.register(ctx, req)
	if errors.Is(err, ErrOtherClient) {
		return ErrOtherClient
	}
	if superseded(err) {
		return automaticError(r.end(ctx, db, AutomaticEvidence{Refusal: refusalSuperseded}))
	}
	if err != nil {
		return pollError("automatic version", err)
	}

	last, err := p.current(ctx, scope, r)
	if err != nil {
		return err
	}
	if !last.follows(first) {
		return errMovedReport
	}
	if last.SourceSeq != req.SourceSeq {
		return nil
	}

	// The count is from before the report, so a merge that was canceled during the report
	// stops the publication too.
	move := p.move(scope, last)
	move.CanceledMerges = canceled
	publishCtx, cancelPublish := context.WithTimeout(ctx, databaseTimeout)
	defer cancelPublish()
	return automaticError(PublishAutomaticVersion(publishCtx, db, move, req, got))
}

func (r PendingAutomaticRequest) end(ctx context.Context, db *sql.DB, e AutomaticEvidence) error {
	ctx, cancel := context.WithTimeout(ctx, databaseTimeout)
	defer cancel()
	return EndAutomaticRequest(ctx, db, r.AutomaticRequest, e)
}

// current returns storage's report about r.Current. Its last move is never before the one
// in r, because storage reported that one before and the sequence only grows.
func (p SourcePoll) current(ctx context.Context, s MovedScope, r PendingAutomaticRequest) (MovedVersion, error) {
	report, err := p.report(ctx, s, []VersionRef{r.Current})
	if err != nil {
		return MovedVersion{}, err
	}
	if report[0].SourceSeq < r.SourceSeq {
		return MovedVersion{}, errMovedReport
	}
	return report[0], nil
}

// follows reports whether storage can have made the report v after the report earlier about
// the same version.
func (v MovedVersion) follows(earlier MovedVersion) bool {
	return moveFollows(earlier.SourceMoved, v.SourceMoved, earlier.SourceSeq, v.SourceSeq) &&
		moveFollows(earlier.TargetMoved, v.TargetMoved, earlier.TargetSeq, v.TargetSeq)
}

// moveFollows is follows for one branch. The version was registered before both reports, so
// a later sequence is a move after the registration, and the same one is the same move.
func moveFollows(movedBefore, moved bool, seqBefore, seq uint64) bool {
	if seq == seqBefore {
		return moved == movedBefore
	}
	return seq > seqBefore && moved
}

// register sends req. A registration is one commit in storage, as a cancellation is, so
// it gets the same time.
func (p SourcePoll) register(ctx context.Context, req AutomaticRequest) (AutomaticAnswer, error) {
	ctx, cancel := context.WithTimeout(ctx, cancelTimeout)
	defer cancel()
	return p.Register(ctx, req)
}

// superseded reports whether err is the one refusal of storage that is final.
func superseded(err error) bool {
	e, ok := errors.AsType[*client.Error](err)
	return ok && e.StatusCode == http.StatusConflict && e.Code == refusalSuperseded && !errors.Is(err, client.ErrOutcomeUnknown)
}
