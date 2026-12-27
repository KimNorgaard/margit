package storageapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/wal"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// Only an outcome that proves something has a code, as for a registration.
func TestDecidedErrors(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{fmt.Errorf("%w: read back: %w", wal.ErrUnknownOutcome, objectstore.ErrNotFound), http.StatusServiceUnavailable, outcomeUnknown},
		{fmt.Errorf("%w: read back: %w", wal.ErrUnknownOutcome, context.DeadlineExceeded), http.StatusServiceUnavailable, outcomeUnknown},
		{fmt.Errorf("%w: read back: %w", wal.ErrUnknownOutcome, wal.ErrConflict), http.StatusServiceUnavailable, outcomeUnknown},
		{fmt.Errorf("%w: %w", wal.ErrUnknownOutcome, wal.ErrCommitDelay), http.StatusServiceUnavailable, outcomeUnknown},
		{fmt.Errorf("list: %w", context.DeadlineExceeded), http.StatusServiceUnavailable, ""},
		{fmt.Errorf("commit: %w", wal.ErrCommitDelay), http.StatusServiceUnavailable, ""},
		{fmt.Errorf("list: %w", errors.Join(context.DeadlineExceeded, errBusy)), http.StatusTooManyRequests, ""},
		{wal.ErrManifestTooLarge, http.StatusConflict, manifestTooLarge},
		{fmt.Errorf("decide: %w", wal.ErrConflict), http.StatusConflict, decisionConflict},
		{wal.ErrOperationReused, http.StatusConflict, operationReused},
		{fmt.Errorf("%w: a reason", reviewindex.ErrApprovalRefused), http.StatusConflict, decisionRefused},
		{fmt.Errorf("%w: a reason", wal.ErrReviewUnavailable), http.StatusConflict, decisionRefused},
		{decide.ErrOtherRepository, http.StatusConflict, decisionRefused},
		{wal.ErrNotRegistered, http.StatusNotFound, notRegistered},
		{fmt.Errorf("%w: %w", decide.ErrInvalid, reviewindex.ErrRecord), http.StatusUnprocessableEntity, ""},
		{decide.ErrNoAccount, http.StatusForbidden, ""},
		{decide.ErrNoIssueTime, http.StatusForbidden, ""},
		{decide.ErrOtherCaller, http.StatusForbidden, ""},
		{reviewindex.ErrRecord, http.StatusInternalServerError, ""},
		{wal.ErrReviewState, http.StatusInternalServerError, ""},
		{context.Canceled, http.StatusInternalServerError, ""},
	} {
		log := slog.New(slog.DiscardHandler)
		h := &handler{Config: Config{Log: log}, refusals: authn.NewRefusalLog(log, time.Now)}
		w := httptest.NewRecorder()
		h.decided(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil), &call{}, storageapiv1.ReviewReceipt{}, tc.err)
		var got storageapiv1.Error
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		code := ""
		if got.Code != nil {
			code = *got.Code
		}
		if w.Code != tc.status || code != tc.code {
			t.Errorf("%v: status %d and code %q, want %d and %q", tc.err, w.Code, code, tc.status, tc.code)
		}
	}
}
