package pulls

import (
	"context"
	"errors"
	"net/http"
	"time"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// MergeObserver gets the results of merges. Every result is one of those in
// docs/spec/12-operations.md.
type MergeObserver struct {
	// Request gets each request to the merge route, except one without a token or a free
	// slot.
	Request func(result string, took time.Duration)

	// Settled gets each merge once, from the pod that recorded its outcome. age is the
	// time since the reservation, and 0 if the database's clock went back since.
	Settled func(result string, age time.Duration)
}

// Results of a MergeObserver.
const (
	resultCommitted = "committed"
	resultCanceled  = "canceled"
	resultPending   = "pending"
	resultReplayed  = "replayed"
	resultDenied    = "denied"
	resultConflict  = "conflict"
	resultError     = "error"
)

type observerKey struct{}

// WithMergeObserver returns a copy of ctx whose merges o gets. Both functions of o are
// set.
func WithMergeObserver(ctx context.Context, o MergeObserver) context.Context {
	return context.WithValue(ctx, observerKey{}, o)
}

func observeRequest(ctx context.Context, start time.Time, result string) {
	if o, ok := ctx.Value(observerKey{}).(MergeObserver); ok {
		o.Request(result, time.Since(start))
	}
}

func observeSettled(ctx context.Context, state string, age time.Duration) {
	if o, ok := ctx.Value(observerKey{}).(MergeObserver); ok {
		o.Settled(mergeResult(state), max(0, age))
	}
}

// mergeResult returns the result for the state of a MergeOperation.
func mergeResult(state string) string {
	switch state {
	case string(storageapiv1.Committed):
		return resultCommitted
	case string(storageapiv1.Cancelled): //nolint:misspell // The receipt's spelling.
		return resultCanceled
	}
	return resultPending
}

// refusedResult returns the result for an error of mergeRefusal. A 429 is storage's
// load and says nothing about the request.
func refusedResult(err error) string {
	ref, ok := errors.AsType[*refusal](err)
	switch {
	case !ok, ref.status >= http.StatusInternalServerError, ref.status == http.StatusTooManyRequests:
		return resultError
	case ref.status == http.StatusConflict:
		return resultConflict
	}
	return resultDenied
}
