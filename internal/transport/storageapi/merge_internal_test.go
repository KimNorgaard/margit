package storageapi

import (
	"bytes"
	"context"
	"encoding/hex"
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

	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/refname"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"github.com/KimNorgaard/margit/pkg/api/reviewdigest"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// Only a receipt with an outcome that the API knows is a success.
func TestSettledErrors(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{fmt.Errorf("%w: read back: %w", wal.ErrUnknownOutcome, objectstore.ErrNotFound), http.StatusServiceUnavailable, outcomeUnknown},
		{fmt.Errorf("%w: read back: %w", wal.ErrUnknownOutcome, context.DeadlineExceeded), http.StatusServiceUnavailable, outcomeUnknown},
		{fmt.Errorf("%w: read back: %w", wal.ErrUnknownOutcome, wal.ErrConflict), http.StatusServiceUnavailable, outcomeUnknown},
		{fmt.Errorf("%w: read back: %w", wal.ErrUnknownOutcome, wal.ErrManifestTooLarge), http.StatusServiceUnavailable, outcomeUnknown},
		{fmt.Errorf("%w: %w", wal.ErrUnknownOutcome, wal.ErrCommitDelay), http.StatusServiceUnavailable, outcomeUnknown},
		{fmt.Errorf("list: %w", context.DeadlineExceeded), http.StatusServiceUnavailable, ""},
		{fmt.Errorf("commit: %w", wal.ErrCommitDelay), http.StatusServiceUnavailable, ""},
		{fmt.Errorf("list: %w", errors.Join(context.DeadlineExceeded, errBusy)), http.StatusTooManyRequests, ""},
		{wal.ErrManifestTooLarge, http.StatusConflict, manifestTooLarge},
		{fmt.Errorf("decide: %w", wal.ErrConflict), http.StatusConflict, mergeConflict},
		{wal.ErrOperationReused, http.StatusConflict, operationReused},
		{fmt.Errorf("%w: a reason", reviewindex.ErrMergeRefused), http.StatusConflict, mergeRefused},
		{fmt.Errorf("%w: a reason", admission.ErrDenied), http.StatusConflict, mergeRefused},
		{fmt.Errorf("%w: a reason", wal.ErrReviewUnavailable), http.StatusConflict, mergeRefused},
		{decide.ErrOtherRepository, http.StatusConflict, mergeRefused},
		{fmt.Errorf("%w: %w", decide.ErrInvalid, reviewindex.ErrBinding), http.StatusUnprocessableEntity, ""},
		{decide.ErrNoAccount, http.StatusForbidden, ""},
		{decide.ErrOtherCaller, http.StatusForbidden, ""},
		{decide.ErrOtherForge, http.StatusForbidden, ""},
		{reviewindex.ErrRecord, http.StatusInternalServerError, ""},
		{wal.ErrReviewState, http.StatusInternalServerError, ""},
		{context.Canceled, http.StatusInternalServerError, ""},
		{nil, http.StatusInternalServerError, ""},
	} {
		log := slog.New(slog.DiscardHandler)
		h := &handler{Config: Config{Log: log}, refusals: authn.NewRefusalLog(log, time.Now)}
		w := httptest.NewRecorder()
		h.settled(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil), &call{}, wal.ReviewReceipt{Seq: 1, Operation: &margitv1.ReviewOperation{}}, tc.err)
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

type noForge struct{}

func (noForge) Authenticate(http.Header, string) (string, error) {
	return "", authn.ErrUnauthenticated
}

// bindingDigest is computed from the JSON values and not with fromBinding, so a value
// that fromBinding puts in the wrong field fails the digest check.
func bindingDigest(b *storageapiv1.MergeBinding) string {
	return hex.EncodeToString(reviewdigest.Merge(&margitv1.MergeBinding{
		OperationId: b.OperationId, Marker: b.Marker, ForgeClientId: b.ForgeClientId, RepoId: b.RepositoryId,
		PullRequestId: b.PullRequestId, VersionId: b.VersionId, SourceRef: b.SourceRefRaw, TargetRef: b.TargetRefRaw,
		SourceOid: b.SourceOid, TargetOid: b.TargetOid, MergeBase: b.MergeBase,
		ActorAccountId: b.ActorAccountId, ActorSubject: b.ActorSubject,
	}))
}

var (
	ulidForm   = regexp.MustCompile(`\A[0-7][0-9A-HJKMNP-TV-Z]{25}\z`)
	clientForm = regexp.MustCompile(`\A[a-z0-9-]{1,64}\z`)
	digestForm = regexp.MustCompile(`\A[0-9a-f]{96}\z`)
	oidForm    = regexp.MustCompile(`\A[0-9a-f]{40}\z`)
)

// bindingFormed reports whether every value of b has its form.
func bindingFormed(b *storageapiv1.MergeBinding) bool {
	isULID := ulidForm.MatchString
	isCommit := func(s string) bool { return oidForm.MatchString(s) && s != strings.Repeat("0", 40) }

	// A push can create refs/heads/-x, so CheckBranch is too strict here.
	isBranch := func(ref []byte) bool {
		return len(ref) <= 1000 && bytes.HasPrefix(ref, []byte("refs/heads/")) && refname.Valid(ref)
	}
	marker, initial := strings.CutPrefix(b.Marker, "initial-")
	return isULID(b.OperationId) && digestForm.MatchString(b.RequestDigest) && initial && isULID(marker) &&
		clientForm.MatchString(b.ForgeClientId) && isULID(b.RepositoryId) && isULID(b.PullRequestId) && isULID(b.VersionId) &&
		isBranch(b.SourceRefRaw) && isBranch(b.TargetRefRaw) && !bytes.Equal(b.SourceRefRaw, b.TargetRefRaw) &&
		isCommit(b.SourceOid) && isCommit(b.TargetOid) && isCommit(b.MergeBase) &&
		isULID(b.ActorAccountId) && len(b.ActorSubject) <= 293 && authn.IsHuman(b.ActorSubject)
}

// FuzzMergeBody sends a body to both routes. The first check of an attempt refuses
// the credentials, so a 401 means that the body was accepted, and only a binding whose
// every value has its form and fits the request may get that far.
func FuzzMergeBody(f *testing.F) {
	const (
		repo      = "01ARYZ6S41TSV4RRFFQ69G5FAV"
		oid       = "1111111111111111111111111111111111111111"
		malformed = "the body must be a JSON object with the fields of a merge binding and no others"
	)
	person := authn.HumanSubject("https://idp.example.com", "alice")

	binding := storageapiv1.MergeBinding{
		OperationId: repo, Marker: "initial-" + repo, ForgeClientId: "forge", RepositoryId: repo,
		PullRequestId: repo, VersionId: "01ARYZ6S41TSV4RRFFQ69G5FAW",
		SourceRefRaw: []byte("refs/heads/caf\xe9"), TargetRefRaw: []byte("refs/heads/main"),
		SourceOid: strings.Repeat("2", 40), TargetOid: oid, MergeBase: strings.Repeat("3", 40),
		ActorAccountId: repo, ActorSubject: person,
	}
	binding.RequestDigest = bindingDigest(&binding)
	b, err := json.Marshal(&binding)
	if err != nil {
		f.Fatal(err)
	}
	valid, sum := string(b), binding.RequestDigest
	for _, s := range []string{
		valid, "", "{}", "null", "[]", valid + "{}", valid[:len(valid)-1],
		strings.Replace(valid, sum, strings.ToUpper(sum), 1),
		strings.Replace(valid, sum, sum[1:], 1),
		strings.Replace(valid, sum, sum[2:], 1),
		strings.Replace(valid, sum, sum+"00", 1),
		strings.Replace(valid, sum, "x"+sum[1:], 1),
		strings.Replace(valid, sum, strings.Repeat("0", 96), 1),
		strings.Replace(valid, `"`+sum+`"`, "null", 1),
		strings.Replace(valid, `"repository_id":"`+repo, `"repository_id":"01ARYZ6S41TSV4RRFFQ69G5FAW`, 1),
		strings.ReplaceAll(valid, repo, strings.ToLower(repo)),
		strings.Replace(valid, "initial-", "restored-", 1),
		strings.Replace(valid, `"forge"`, `"other"`, 1),
		strings.Replace(valid, `"forge"`, `"Forge"`, 1),
		strings.Replace(valid, oid, strings.Repeat("0", 40), 1),
		strings.Replace(valid, oid, oid[1:], 1),
		strings.Replace(valid, "cmVmcy9oZWFkcy9tYWlu", "cmVmcy90YWdzL3Yx", 1), // refs/tags/v1
		strings.Replace(valid, "cmVmcy9oZWFkcy9tYWlu", "cmVmcy9oZWFkcy9jYWbp", 1),
		strings.Replace(valid, "cmVmcy9oZWFkcy9tYWlu", "!", 1),
		strings.Replace(valid, person, "serviceaccount:ci", 1),
		strings.Replace(valid, ":alice", ":bob", 1),
		strings.Replace(valid, `"marker"`, `"Marker"`, 1),
		strings.Replace(valid, "{", `{"token_id":"x",`, 1),
		strings.Replace(valid, "{", `{"marker":"x",`, 1),
		strings.Replace(strings.Replace(valid, "initial-", "", 1), oid, "main", 1),
	} {
		for _, merges := range []bool{true, false} {
			f.Add([]byte(s), merges, false)
			f.Add([]byte(s), merges, true)
		}
	}

	store := fake.New(nil)
	guard := wal.NewGuard(store, nil)
	decider := decide.Decider{Guard: guard, WAL: wal.NewWriter(store, guard, nil, time.Now)}
	log := slog.New(slog.DiscardHandler)
	merging := &handler{
		Config:   Config{Log: log, Authn: stubAuthn{err: authn.ErrUnauthenticated}, ForgeClients: anyForge{}},
		refusals: authn.NewRefusalLog(log, time.Now),
		merger: decide.Merger{
			Decider: decider, Admit: policy.New(builtin.New()), Refs: policy.RefChecker{},
			CountApprovals: func(context.Context, reviewindex.MergeReview) (int, error) { return 0, nil },
		},
	}
	canceling := &handler{
		Config:   Config{Log: log, ForgeClients: noForge{}},
		refusals: authn.NewRefusalLog(log, time.Now),
		decider:  decider,
	}

	// With signs set, the body gets the digest of its values. Without that, nearly every
	// changed value would be refused for the digest alone.
	f.Fuzz(func(t *testing.T, body []byte, merges, signs bool) {
		// This decoder is looser, so it reads whatever the route accepted.
		var got storageapiv1.MergeBinding
		err := json.Unmarshal(body, &got)
		if signs {
			if err != nil {
				return
			}
			got.RequestDigest = bindingDigest(&got)
			if body, err = json.Marshal(&got); err != nil {
				t.Fatal(err)
			}
		}

		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := bodyRecorder{httptest.NewRecorder()}
		if merges {
			r.Header.Set("Authorization", "Bearer t")
			merging.merge(w, r, &call{principal: authn.Principal{Subject: person}, accountID: repo, repoID: repo})
		} else {
			canceling.cancelMerge(w, r, &call{route: route{caller: forgeOnly}, forgeClient: "forge", repoID: repo})
		}

		formed := err == nil && bindingFormed(&got)
		fits := formed && got.RepositoryId == repo && got.ForgeClientId == "forge" && got.RequestDigest == bindingDigest(&got) &&
			(!merges || got.ActorAccountId == repo && got.ActorSubject == person)
		switch w.Code {
		case http.StatusUnauthorized:
			if !fits {
				t.Fatalf("accepted %q", body)
			}
		case http.StatusUnprocessableEntity:
			if fits {
				t.Fatalf("refused the values of %q", body)
			}
		case http.StatusConflict:
			if !formed || got.RepositoryId == repo {
				t.Fatalf("refused as another repository: %q", body)
			}
		case http.StatusBadRequest:
			if signs {
				t.Fatalf("can't read %q", body)
			}
			var answer storageapiv1.Error
			if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
				t.Fatal(err)
			}
			if !merges && answer.Message != malformed {
				t.Fatalf("message %q for %q", answer.Message, body)
			}
		case http.StatusRequestEntityTooLarge:
		default:
			t.Fatalf("status %d for %q", w.Code, body)
		}
	})
}
