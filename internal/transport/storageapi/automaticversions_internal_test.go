package storageapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/usecases/register"
	"github.com/KimNorgaard/margit/internal/wal"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// An unknown outcome stays one whatever its read-back failed with, and only the errors
// that decide something have a code.
func TestAutomaticRefusedErrors(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{fmt.Errorf("%w: read back: %w", wal.ErrUnknownOutcome, objectstore.ErrNotFound), http.StatusServiceUnavailable, outcomeUnknown},
		{fmt.Errorf("%w: read back: %w", wal.ErrUnknownOutcome, wal.ErrConflict), http.StatusServiceUnavailable, outcomeUnknown},
		{fmt.Errorf("%w: %w", wal.ErrUnknownOutcome, wal.ErrCommitDelay), http.StatusServiceUnavailable, outcomeUnknown},
		{fmt.Errorf("prepare: %w", context.DeadlineExceeded), http.StatusServiceUnavailable, ""},
		{fmt.Errorf("commit: %w", wal.ErrCommitDelay), http.StatusServiceUnavailable, ""},
		{fmt.Errorf("compare: %w", errors.Join(context.DeadlineExceeded, errBusy)), http.StatusTooManyRequests, ""},
		{register.ErrSourceSeqAhead, http.StatusConflict, sourceSeqAhead},
		{register.ErrSuperseded, http.StatusConflict, superseded},
		{register.ErrNotRegistered, http.StatusConflict, registrationRefused},
		{fmt.Errorf("%w: the branches have no merge base", register.ErrRefused), http.StatusConflict, registrationRefused},
		{fmt.Errorf("%w: a reason", wal.ErrReviewUnavailable), http.StatusConflict, registrationRefused},
		{register.ErrMismatch, http.StatusConflict, registrationMismatch},
		{wal.ErrManifestTooLarge, http.StatusConflict, manifestTooLarge},
		{fmt.Errorf("commit: %w", wal.ErrConflict), http.StatusConflict, registrationConflict},
		{fmt.Errorf("%w: %w", register.ErrInvalid, reviewindex.ErrKey), http.StatusUnprocessableEntity, ""},
		{reviewindex.ErrNode, http.StatusInternalServerError, ""},
		{errors.New("the index is damaged"), http.StatusInternalServerError, ""},
	} {
		var logs strings.Builder
		log := slog.New(slog.NewTextHandler(&logs, nil))
		h := &handler{Config: Config{Log: log}, refusals: authn.NewRefusalLog(log, time.Now)}
		w := httptest.NewRecorder()
		h.automaticRefused(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil), &call{repoID: movedRepo}, register.ID{}, fmt.Errorf("refs/heads/private: %w", tc.err))
		if strings.Contains(logs.String()+w.Body.String(), "refs/heads/private") {
			t.Errorf("error detail in the log or response for %v", tc.err)
		}
		if errors.Is(tc.err, wal.ErrUnknownOutcome) && errors.Is(tc.err, wal.ErrCommitDelay) && !strings.Contains(logs.String(), wal.ErrCommitDelay.Error()) {
			t.Errorf("unknown outcome log lacks commit delay: %s", logs.String())
		}
		if errors.Is(tc.err, reviewindex.ErrNode) && (!strings.Contains(logs.String(), movedRepo) || !strings.Contains(logs.String(), reviewindex.ErrNode.Error())) {
			t.Errorf("log lacks repository or cause: %s", logs.String())
		}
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

// A decoded request can name only the move and its IDs. Storage supplies the commits.
func FuzzAutomaticVersionBody(f *testing.F) {
	const valid = `{"repository_id":"` + movedRepo + `","marker":"` + movedMarker + `","version_id":"01ARYZ6S41TSV4RRFFQ69G5FAW","previous_version_id":"` + movedRepo + `","source_seq":5}`
	for _, s := range []string{valid, "", "null", "[]", "{}", valid + "{}", `{"source_seq":null}`, `{"source_seq":-1}`, `{"source_seq":18446744073709551616}`, `{"source_seq":2,"source_seq":3}`, `{"source_oid":"x"}`, `{"client_id":"forge"}`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		var req storageapiv1.RegisterAutomaticVersionRequest
		if unmarshal(body, &req) != nil {
			return
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
			t.Fatalf("accepted a non-object: %q", body)
		}
		for k := range fields {
			switch k {
			case "repository_id", "marker", "version_id", "previous_version_id", "source_seq":
			default:
				t.Fatalf("accepted field %q", k)
			}
		}
		var want storageapiv1.RegisterAutomaticVersionRequest
		if err := json.Unmarshal(body, &want); err != nil || want != req {
			t.Fatalf("inconsistent decode of %q: %+v, %+v, %v", body, req, want, err)
		}
	})
}
