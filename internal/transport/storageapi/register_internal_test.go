package storageapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/refname"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/usecases/register"
	"github.com/KimNorgaard/margit/internal/wal"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// Only an outcome that proves something has a code. An unknown outcome stays one
// whatever its read-back failed with, and a damaged record is never the client's
// fault.
func TestRegisteredErrors(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{fmt.Errorf("%w: read back: %w", wal.ErrUnknownOutcome, objectstore.ErrNotFound), http.StatusServiceUnavailable, outcomeUnknown},
		{fmt.Errorf("%w: read back: %w", wal.ErrUnknownOutcome, context.DeadlineExceeded), http.StatusServiceUnavailable, outcomeUnknown},
		{fmt.Errorf("%w: read back: %w", wal.ErrUnknownOutcome, wal.ErrConflict), http.StatusServiceUnavailable, outcomeUnknown},
		{fmt.Errorf("%w: %w", wal.ErrUnknownOutcome, wal.ErrCommitDelay), http.StatusServiceUnavailable, outcomeUnknown},
		{fmt.Errorf("compare: %w", context.DeadlineExceeded), http.StatusServiceUnavailable, ""},
		{fmt.Errorf("commit: %w", wal.ErrCommitDelay), http.StatusServiceUnavailable, ""},
		{fmt.Errorf("compare: %w", errors.Join(context.DeadlineExceeded, errBusy)), http.StatusTooManyRequests, ""},
		{wal.ErrManifestTooLarge, http.StatusConflict, manifestTooLarge},
		{fmt.Errorf("register: %w", wal.ErrConflict), http.StatusConflict, registrationConflict},
		{register.ErrMismatch, http.StatusConflict, registrationMismatch},
		{fmt.Errorf("%w: a reason", register.ErrRefused), http.StatusConflict, registrationRefused},
		{fmt.Errorf("%w: a reason", wal.ErrReviewUnavailable), http.StatusConflict, registrationRefused},
		{register.ErrNotRegistered, http.StatusNotFound, notRegistered},
		{fmt.Errorf("%w: %w", register.ErrInvalid, reviewindex.ErrRecord), http.StatusUnprocessableEntity, ""},
		{register.ErrNoAccount, http.StatusForbidden, ""},
		{register.ErrOtherCaller, http.StatusForbidden, ""},
		{reviewindex.ErrRecord, http.StatusInternalServerError, ""},
		{reviewindex.ErrRegistered, http.StatusInternalServerError, ""},
		{wal.ErrReviewState, http.StatusInternalServerError, ""},
		{wal.ErrStateRefused, http.StatusInternalServerError, ""},
		{context.Canceled, http.StatusInternalServerError, ""},
	} {
		log := slog.New(slog.DiscardHandler)
		h := &handler{Config: Config{Log: log}, refusals: authn.NewRefusalLog(log, time.Now)}
		w := httptest.NewRecorder()
		h.registered(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil), &call{}, register.ID{}, register.Registration{}, tc.err)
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

type anyForge struct{}

func (anyForge) Authenticate(http.Header, string) (string, error) { return "forge", nil }

// bodyRecorder takes the read deadline that a real connection has.
type bodyRecorder struct{ *httptest.ResponseRecorder }

func (bodyRecorder) SetReadDeadline(time.Time) error { return nil }

// FuzzRegisterBody sends a body to both routes. The first check of an attempt
// refuses the caller, so a 401 means that the body was accepted, and only a body
// whose every value has its form may get that far.
func FuzzRegisterBody(f *testing.F) {
	const (
		repo  = "01ARYZ6S41TSV4RRFFQ69G5FAV"
		oid   = "1111111111111111111111111111111111111111"
		later = `{"repository_id":"` + repo + `","marker":"initial-` + repo + `","version_id":"` + repo + `","source_oid":"` + oid + `","target_oid":"` + oid + `","merge_base":"` + oid + `"`
		first = later + `,"pull_request_id":"` + repo + `","source_ref_raw":"cmVmcy9oZWFkcy9jYWbp","target_ref_raw":"cmVmcy9oZWFkcy9tYWlu"}`
	)
	for _, s := range []string{
		first, later + "}", "", "{}", "null", first + "{}",
		strings.Replace(first, repo, "01arYZ6S41TSV4RRFFQ69G5FAV", 1),
		strings.Replace(first, repo, "01ARYZ6S41TSV4RRFFQ69G5FAW", 1),
		strings.ReplaceAll(first, oid, strings.Repeat("0", 40)),
		strings.Replace(first, oid, oid[1:], 1),
		strings.Replace(first, "cmVmcy9oZWFkcy9jYWbp", "cmVmcy9oZWFkcy9tYWlu", 1),
		strings.Replace(first, "cmVmcy9oZWFkcy9jYWbp", "cmVmcy90YWdzL3Yx", 1),
		strings.Replace(first, "cmVmcy9oZWFkcy9jYWbp", "cmVmcy9oZWFkcy9jYWbp\\n", 1),
		strings.Replace(first, "cmVmcy9oZWFkcy9jYWbp", "cmVmcy9oZWFkcy8teA==", 1), // refs/heads/-x
		strings.Replace(first, "initial-"+repo, "", 1),
		strings.Replace(first, `"marker"`, `"Marker"`, 1),
		later + `,"version_id":"` + repo + `"}`,
		later + `,"author_account_id":"` + repo + `"}`,
	} {
		f.Add([]byte(s), true)
		f.Add([]byte(s), false)
	}

	store := fake.New(nil)
	guard := wal.NewGuard(store, nil)
	log := slog.New(slog.DiscardHandler)
	h := &handler{
		Config:    Config{Log: log, Authn: stubAuthn{err: authn.ErrUnauthenticated}, ForgeClients: anyForge{}},
		refusals:  authn.NewRefusalLog(log, time.Now),
		registrar: register.Registrar{Guard: guard, WAL: wal.NewWriter(store, guard, nil, time.Now)},
	}
	isULID := regexp.MustCompile(`\A[0-7][0-9A-HJKMNP-TV-Z]{25}\z`).MatchString
	isCommit := regexp.MustCompile(`\A[0-9a-f]{40}\z`).MatchString
	// A push can create refs/heads/-x, so CheckBranch is too strict here.
	isBranch := func(ref []byte) bool {
		return len(ref) <= 1000 && bytes.HasPrefix(ref, []byte("refs/heads/")) && refname.Valid(ref)
	}

	f.Fuzz(func(t *testing.T, body []byte, opens bool) {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer t")
		r.Header.Set("Content-Type", "application/json")
		r.SetPathValue("pull_request_id", repo)
		c := &call{principal: authn.Principal{Subject: authn.HumanSubject("https://idp.example.com", "alice")}, accountID: repo, repoID: repo}
		w := bodyRecorder{httptest.NewRecorder()}
		if opens {
			h.registerPullRequest(w, r, c)
		} else {
			h.registerVersion(w, r, c)
		}

		// The second decoder is looser, so it reads whatever the route accepted.
		var got storageapiv1.RegisterPullRequestRequest
		err := json.Unmarshal(body, &got)
		if !opens {
			got.PullRequestId = repo
		}
		valid := err == nil && got.Marker != "" && isULID(got.RepositoryId) && isULID(got.PullRequestId) && isULID(got.VersionId) &&
			isCommit(got.SourceOid) && isCommit(got.TargetOid) && isCommit(got.MergeBase) &&
			(!opens || isBranch(got.SourceRefRaw) && isBranch(got.TargetRefRaw) && !bytes.Equal(got.SourceRefRaw, got.TargetRefRaw))
		switch w.Code {
		case http.StatusUnauthorized:
			if !valid || got.RepositoryId != repo {
				t.Fatalf("accepted %q", body)
			}
		case http.StatusUnprocessableEntity:
			zero := strings.Repeat("0", 40)
			if valid && got.SourceOid != zero && got.TargetOid != zero && got.MergeBase != zero {
				t.Fatalf("refused the values of %q", body)
			}
		case http.StatusConflict:
			if !valid || got.RepositoryId == repo {
				t.Fatalf("refused as another repository: %q", body)
			}
		case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
		default:
			t.Fatalf("status %d for %q", w.Code, body)
		}
	})
}
