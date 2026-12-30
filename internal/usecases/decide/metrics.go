package decide

import (
	"context"
	"errors"
	"time"

	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/tracing"
	"github.com/KimNorgaard/margit/internal/wal"
)

// Operations of Decider.Seconds. They are label values.
const (
	opApproval          = "approval"
	opWithdrawal        = "withdrawal"
	opMerge             = "merge"
	opMergeCancellation = "merge_cancellation"
)

// refusals are the errors that count as denied, because the request itself, its caller
// or a rule stopped it.
var refusals = []error{
	ErrNoAccount, ErrNoIssueTime, ErrOtherCaller, ErrOtherForge, ErrInvalid, ErrOtherRepository, ErrNoAccess,
	ErrAccountRefused, ErrOtherMerge, ErrPatchNotShown,
	admission.ErrDenied, authn.ErrUnauthenticated, reviewindex.ErrApprovalRefused, reviewindex.ErrMergeRefused,
	wal.ErrNotRegistered, wal.ErrOperationReused, wal.ErrReviewUnavailable, wal.ErrManifestTooLarge,
}

type observation struct {
	operation string
	start     time.Time
	trace     tracing.Trace
}

// One interval covers all attempts. Withdrawals and cancellations have
// metrics only (ADR 0130).
func (d Decider) start(ctx context.Context, operation string) (context.Context, observation) {
	o := observation{operation: operation, start: time.Now()}
	if operation == opApproval || operation == opMerge {
		o.trace = d.Tracing.Start(operation)
		ctx = tracing.WithTrace(ctx, o.trace)
	}
	return ctx, o
}

func (d Decider) record(o observation, got wal.ReviewReceipt, err error) {
	took := time.Since(o.start)
	result := resultOf(got, err)
	o.trace.End(result, err != nil)
	d.Seconds.Observe(took.Seconds(), o.operation, result)
}

func resultOf(got wal.ReviewReceipt, err error) string {
	switch {
	case err == nil && got.Replayed:
		return "replayed"
	case err == nil:
		return "committed"

	// It can wrap the error of its read-back, so it comes before the other errors.
	case errors.Is(err, wal.ErrUnknownOutcome):
		return "unknown_outcome"
	case errors.Is(err, wal.ErrConflict):
		return "conflict"
	}
	for _, refusal := range refusals {
		if errors.Is(err, refusal) {
			return "denied"
		}
	}
	return "error"
}
