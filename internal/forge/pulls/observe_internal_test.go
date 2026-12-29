package pulls

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

func TestRefusedResult(t *testing.T) {
	for want, errs := range map[string][]error{
		"denied": {
			ErrUnregistered, ErrBindingTooLarge, databaseError(ErrNotFound),
			storageError("write access", &client.Error{StatusCode: http.StatusForbidden}),
		},
		"conflict": {
			ErrRegistrationUnconfirmed, databaseError(ErrMerging), databaseError(ErrMerged), databaseError(ErrClosed),
			databaseError(ErrStale), databaseError(ErrConflict),
		},
		"error": {
			databaseError(errors.New("lost")), databaseError(errInconsistent),
			storageError("write access", &client.Error{StatusCode: http.StatusTooManyRequests}),
			storageError("write access", &client.Error{StatusCode: http.StatusBadGateway}),
			fmt.Errorf("wrapped: %w", &refusal{http.StatusServiceUnavailable, "busy"}),
		},
	} {
		for _, err := range errs {
			if got := refusedResult(mergeRefusal(err)); got != want {
				t.Errorf("%v: got %s, want %s", err, got, want)
			}
		}
	}
}

func TestMergeResult(t *testing.T) {
	for state, want := range map[string]string{
		string(storageapiv1.Committed): "committed",
		string(storageapiv1.Cancelled): "canceled", //nolint:misspell // The receipt's spelling.
		statePending:                   "pending",
	} {
		if got := mergeResult(state); got != want {
			t.Errorf("%s: got %s, want %s", state, got, want)
		}
	}
}

// A negative duration would decrease the sum of the histogram.
func TestObserveSettledClockWentBack(t *testing.T) {
	var got []time.Duration
	ctx := WithMergeObserver(t.Context(), MergeObserver{Settled: func(_ string, age time.Duration) { got = append(got, age) }})
	observeSettled(ctx, string(storageapiv1.Committed), -time.Second)
	observeSettled(ctx, string(storageapiv1.Committed), time.Second)
	if len(got) != 2 || got[0] != 0 || got[1] != time.Second {
		t.Errorf("got %v, want 0s and 1s", got)
	}
}
