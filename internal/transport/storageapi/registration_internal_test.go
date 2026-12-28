package storageapi

import (
	"encoding/json/v2"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/usecases/register"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// The answer for an automatic version has no author and doesn't name the client, and
// that for a person's version has no new field. No writer registers an automatic
// version yet, so the test calls the handler with a manifest that has one.
func TestGetRegistrationAutomatic(t *testing.T) {
	const (
		repoID, marker     = "01JF0000000000000000000000", "initial-01ARYZ6S41TSV4RRFFQ69G5FAV"
		pull, first, later = "01ARYZ6S41TSV4RRFFQ69G5FP1", "01ARYZ6S41TSV4RRFFQ69G5FV1", "01ARYZ6S41TSV4RRFFQ69G5FV2"
		account, subject   = "01ARYZ6S41TSV4RRFFQ69G5FA1", "oidc-0123456789abcdef0123456789abcdef:alice"
		client             = "client-7"
	)
	must := func(r reviewindex.Record, err error) reviewindex.Record {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	source, target, base := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	automatic := func(version, previous string) reviewindex.Record {
		return must(reviewindex.AutomaticVersionRecord(pull, version, 987655, &margitv1.ReviewAutomaticVersion{
			ForgeClientId: client, PreviousVersionId: previous, SourceSeq: 987654, SourceOid: source, TargetOid: target, MergeBase: base,
		}))
	}
	opened := must(reviewindex.PullRequestRecord(pull, &margitv1.ReviewPullRequest{
		OpenerAccountId: account, OpenerSubject: subject, SourceRef: []byte("refs/heads/dev"), TargetRef: []byte("refs/heads/main"), FirstVersionId: first,
	}))
	person := func(version string) reviewindex.Record {
		return must(reviewindex.VersionRecord(pull, version, 5, &margitv1.ReviewVersion{
			AuthorAccountId: account, AuthorSubject: subject, SourceOid: source, TargetOid: target, MergeBase: base,
		}))
	}

	var log strings.Builder
	s := fake.New(time.Now)
	h := &handler{
		Config:   Config{Log: slog.New(slog.NewTextHandler(&log, nil)), ForgeClients: anyForge{}},
		refusals: authn.NewRefusalLog(slog.New(slog.DiscardHandler), time.Now),
		registrar: register.Registrar{
			WAL: wal.NewWriter(s, wal.NewGuard(s, nil), nil, time.Now).WithReviewMarkers(map[string]string{repoID: marker}),
		},
	}
	get := func(version string, records ...reviewindex.Record) (int, string) {
		t.Helper()
		m := waltest.ReviewManifest(t, s, repoID, marker, 5, 987655, records...)
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/?repository_id="+repoID+"&marker="+marker, http.NoBody)
		r.Header.Set("Authorization", "Bearer x")
		r.SetPathValue("pull_request_id", pull)
		r.SetPathValue("version_id", version)
		w := httptest.NewRecorder()
		h.getRegistration(w, r, &call{repoID: repoID, snap: manifest.Snapshot{Manifest: m}})
		if body := w.Body.String(); strings.Contains(body, client) || strings.Contains(body, "987654") {
			t.Errorf("%s: answer %s shows the client or the source move", version, body)
		}
		return w.Code, w.Body.String()
	}

	common := map[string]any{
		"repository_id": repoID, "marker": marker, "pull_request_id": pull, "opener_account_id": account, "opener_subject": subject,
		"source_ref": "refs/heads/dev", "source_ref_raw": "cmVmcy9oZWFkcy9kZXY=", "target_ref": "refs/heads/main", "target_ref_raw": "cmVmcy9oZWFkcy9tYWlu",
		"first_version_id": first, "source_oid": source, "target_oid": target, "merge_base": base,
	}
	for version, own := range map[string]map[string]any{
		first: {"version_id": first, "author_account_id": account, "author_subject": subject},
		later: {"version_id": later, "author_account_id": "", "author_subject": "", "automatic": true},
	} {
		status, body := get(version, opened, person(first), automatic(later, first))
		var got map[string]any
		if err := json.Unmarshal([]byte(body), &got); err != nil || status != http.StatusOK {
			t.Fatalf("%s: status %d, %v: %s", version, status, err, body)
		}
		if len(got) != len(common)+len(own) {
			t.Errorf("%s: answer %s, want %d fields", version, body, len(common)+len(own))
		}
		for _, fields := range []map[string]any{common, own} {
			for name, want := range fields {
				if got[name] != want {
					t.Errorf("%s: %s is %v, want %v", version, name, got[name], want)
				}
			}
		}
	}

	// A corrupt index is never an absent registration.
	if status, body := get(later, opened, person(later), automatic(later, first)); status != http.StatusInternalServerError {
		t.Errorf("both kinds: status %d, want 500: %s", status, body)
	}
	for name, orphan := range map[string]reviewindex.Record{"person's": person(later), "automatic": automatic(later, first)} {
		if status, body := get(later, orphan); status != http.StatusInternalServerError {
			t.Errorf("%s version without its pull request: status %d, want 500: %s", name, status, body)
		}
	}
	if strings.Contains(log.String(), client) {
		t.Errorf("the log names the client: %s", log.String())
	}
}
