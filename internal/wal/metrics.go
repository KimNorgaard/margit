package wal

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/tracing"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Results of a publication and of a manifest CAS. They are label values.
const (
	resultCommitted = "committed"
	resultConflict  = "conflict"
	resultDenied    = "denied"
	resultUnknown   = "unknown_outcome"
	resultError     = "error"
)

// casOperations are the values that casOperation returns.
var casOperations = []string{
	"create_repository", "push", "merge", "merge_cancellation", "registration", "approval", "withdrawal", "check_report", "settings",
}

// casOperation returns the label value for the CAS that commits e.
func casOperation(e *margitv1.Entry) string {
	switch b := e.GetBody().(type) {
	case *margitv1.Entry_CreateRepository:
		return "create_repository"
	case *margitv1.Entry_Push:
		if b.Push.GetMerge() != nil {
			return "merge"
		}
		return "push"
	case *margitv1.Entry_CancelMerge:
		return "merge_cancellation"
	case *margitv1.Entry_RegisterPullRequest, *margitv1.Entry_RegisterVersion, *margitv1.Entry_RegisterAutomaticVersion:
		return "registration"
	case *margitv1.Entry_Approve:
		return "approval"
	case *margitv1.Entry_Withdraw:
		return "withdrawal"
	case *margitv1.Entry_ReportCheck:
		return "check_report"
	default:
		// The default branch, the visibility, the ref policy and enabling review.
		return "settings"
	}
}

// InitCAS makes every series of operation in c appear at 0. c has the labels operation
// and result.
func InitCAS(c *metrics.Counter, operation string) {
	for _, r := range []string{resultCommitted, resultConflict, resultUnknown, resultError} {
		c.Add(0, operation, r)
	}
}

// CountCAS counts one manifest CAS of operation in c. err is what the store returned
// for it, which can differ from the outcome that a read-back finds.
func CountCAS(c *metrics.Counter, operation string, err error) {
	result := resultError
	switch {
	case err == nil:
		result = resultCommitted
	case errors.Is(err, objectstore.ErrUnknownOutcome):
		result = resultUnknown
	case errors.Is(err, objectstore.ErrPreconditionFailed):
		result = resultConflict
	}
	c.Inc(operation, result)
}

// WithMetrics returns a copy of w that records each publication in seconds, which has
// the label result, and each manifest CAS in cas, which has the labels operation and
// result. Both writers share the Guard.
func (w *Writer) WithMetrics(seconds *metrics.Histogram, cas *metrics.Counter) *Writer {
	c := *w
	c.publishSeconds, c.cas = seconds, cas
	for _, op := range casOperations {
		InitCAS(cas, op)
	}
	return &c
}

// publication is one commit with all its attempts.
type publication struct {
	operation string

	// retries tells that the caller makes several attempts and needs entry.
	retries bool

	// authorize is the current attempt's final check, or nil.
	authorize func(context.Context, *margitv1.Manifest) error

	// upload is the time before the first upload, and entry the time on the writer's
	// clock before the first entry upload. Both are zero until then.
	upload, entry time.Time
	span          tracing.Span
}

// uploading records the time of the first upload.
func (p *publication) uploading(ctx context.Context) {
	if p.upload.IsZero() {
		p.span = tracing.FromContext(ctx).Step("wal.publish")
		p.upload = time.Now()
	}
}

// timedPut calls before ahead of each Put. Pack.Upload checks a whole pack before its
// first one, and that isn't part of the publication.
type timedPut struct {
	objectstore.Putter
	before func(context.Context)
}

func (p timedPut) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	p.before(ctx)
	return p.Putter.Put(ctx, key, body, size, cond)
}

// published records p, which ended with err, unless it uploaded nothing.
func (w *Writer) published(p *publication, err error) {
	if p.upload.IsZero() {
		return
	}
	p.span.End()
	result := resultError
	switch {
	case err == nil:
		result = resultCommitted

	// It can wrap the error of its read-back, so it comes before the other errors.
	case errors.Is(err, ErrUnknownOutcome):
		result = resultUnknown
	case errors.Is(err, ErrConflict):
		result = resultConflict
	case errors.Is(err, ErrManifestTooLarge):
		result = resultDenied
	}
	w.publishSeconds.Observe(time.Since(p.upload).Seconds(), result)
}
