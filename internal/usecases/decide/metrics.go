package decide

import (
	"errors"
	"time"

	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/reviewindex"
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

// record records a request of operation that began at start and gave got and err.
func (d Decider) record(operation string, start time.Time, got wal.ReviewReceipt, err error) {
	d.Seconds.Observe(time.Since(start).Seconds(), operation, resultOf(got, err))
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
