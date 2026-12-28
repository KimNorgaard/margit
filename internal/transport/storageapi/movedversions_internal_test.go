package storageapi

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/usecases/register"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	movedRepo   = "01ARYZ6S41TSV4RRFFQ69G5FAV"
	movedMarker = "initial-" + movedRepo
	movedOne    = `{"pull_request_id":"` + movedRepo + `","version_id":"` + movedRepo + `"}`
	movedHead   = `{"repository_id":"` + movedRepo + `","marker":"` + movedMarker + `","versions":[`
)

// newMovedHandler returns a handler and an admitted call for a repository with one
// version, whose ref records have the given sequences.
func newMovedHandler(tb testing.TB, sourceSeq, targetSeq uint64) (h *handler, c *call) {
	tb.Helper()
	must := func(r reviewindex.Record, err error) reviewindex.Record {
		if err != nil {
			tb.Fatal(err)
		}
		return r
	}
	const account, subject = movedRepo, "oidc-0123456789abcdef0123456789abcdef:alice"
	source, target := []byte("refs/heads/dev"), []byte("refs/heads/main")
	sourceOID, targetOID := strings.Repeat("a", 40), strings.Repeat("b", 40)
	ref := func(name []byte, seq uint64) reviewindex.Record {
		key, err := reviewindex.RefKey(name)
		return must(reviewindex.Record{Key: key, Seq: seq}, err)
	}
	records := []reviewindex.Record{
		ref(source, sourceSeq), ref(target, targetSeq),
		must(reviewindex.PullRequestRecord(movedRepo, &margitv1.ReviewPullRequest{
			OpenerAccountId: account, OpenerSubject: subject, SourceRef: source, TargetRef: target, FirstVersionId: movedRepo,
		})),
		must(reviewindex.VersionRecord(movedRepo, movedRepo, 3, &margitv1.ReviewVersion{
			AuthorAccountId: account, AuthorSubject: subject, SourceOid: sourceOID, TargetOid: targetOID, MergeBase: targetOID,
		})),
	}
	slices.SortFunc(records, func(a, b reviewindex.Record) int { return bytes.Compare(a.Key, b.Key) })
	s := fake.New(time.Now)
	m := waltest.ReviewManifest(tb, s, movedRepo, movedMarker, 3, 3, records...)
	m.Refs = []*margitv1.Ref{{Name: source, Oid: sourceOID}, {Name: target, Oid: targetOID}}
	h = &handler{
		Config: Config{Log: slog.New(slog.DiscardHandler)},
		registrar: register.Registrar{
			WAL: wal.NewWriter(s, wal.NewGuard(s, nil), nil, time.Now).WithReviewMarkers(map[string]string{movedRepo: movedMarker}),
		},
	}
	c = &call{route: route{caller: automaticForge}, forgeClient: "forge", repoID: movedRepo, snap: manifest.Snapshot{Manifest: m}}
	return h, c
}

// Sequence 1 creates the repository, so an index that has a branch moving there is damaged,
// and no forge may get a report from it.
func TestMovedVersionsSequence(t *testing.T) {
	for _, tc := range []struct {
		source, target uint64
		status         int
	}{
		{2, 2, http.StatusOK},
		{1, 2, http.StatusInternalServerError},
		{2, 1, http.StatusInternalServerError},
		{1, 1, http.StatusInternalServerError},
	} {
		h, c := newMovedHandler(t, tc.source, tc.target)
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(movedHead+movedOne+"]}"))
		r.Header.Set("Content-Type", "application/json")
		w := bodyRecorder{httptest.NewRecorder()}
		h.getMovedVersions(w, r, c)
		if w.Code != tc.status || strings.Contains(w.Body.String(), "source_seq") != (tc.status == http.StatusOK) {
			t.Errorf("sequences %d and %d: status %d, body %s, want %d", tc.source, tc.target, w.Code, w.Body, tc.status)
		}
	}
}

// FuzzMovedVersionsBody sends a body to the route. Only a request for 1 to 100 versions,
// all registered and under the right repository ID and marker, may get an answer, and
// that has the versions of the request in their order. Every other answer has a fixed
// message.
func FuzzMovedVersionsBody(f *testing.F) {
	const (
		repo    = movedRepo
		marker  = movedMarker
		version = movedOne
		head    = movedHead
		valid   = head + version + `]}`
	)
	for _, s := range []string{
		valid, "", "{}", "null", "[]", valid + "{}", valid[:len(valid)-1], head + "]}", head + "null]}", head + version + "," + version + "]}",
		head + strings.Repeat(version+",", 99) + version + "]}", head + strings.Repeat(version+",", 100) + version + "]}",
		strings.Replace(valid, `"marker"`, `"Marker"`, 1), strings.Replace(valid, `"marker"`, `"other"`, 1),
		strings.Replace(valid, "{", `{"marker":"x",`, 1), strings.Replace(valid, "initial-", "restored-", 1),
		strings.Replace(valid, `"version_id":"`+repo, `"version_id":"01ARYZ6S41TSV4RRFFQ69G5FAW`, 1),
		strings.Replace(valid, `"repository_id":"`+repo, `"repository_id":"01ARYZ6S41TSV4RRFFQ69G5FAW`, 1),
		strings.Replace(valid, `"version_id":"`+repo+`"`, `"version_id":1`, 1),
	} {
		f.Add([]byte(s))
	}

	h, c := newMovedHandler(f, 2, 2)
	messages := map[int][]string{
		http.StatusBadRequest: {"the body must be a JSON object with the fields of this request, in their types, and no others"},
		http.StatusUnprocessableEntity: {
			"repository_id must be a ULID, and marker must not be empty",
			"versions must have 1 to 100 entries",
			"the pull request and version IDs must be ULIDs",
		},
		http.StatusNotFound:              {"at least one of the versions is not registered"},
		http.StatusConflict:              {otherRepository, reviewUnavailable},
		http.StatusRequestEntityTooLarge: {"body too large"},
	}

	f.Fuzz(func(t *testing.T, body []byte) {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := bodyRecorder{httptest.NewRecorder()}
		h.getMovedVersions(w, r, c)
		if w.Code != http.StatusOK {
			var answer storageapiv1.Error
			if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(messages[w.Code], answer.Message) {
				t.Fatalf("status %d and message %q for %q", w.Code, answer.Message, body)
			}
			return
		}

		// This decoder is looser, so it reads whatever the route accepted.
		var req storageapiv1.MovedVersionsRequest
		if err := json.Unmarshal(body, &req); err != nil {
			t.Fatalf("accepted %q: %v", body, err)
		}
		if n := len(req.Versions); req.RepositoryId != repo || req.Marker != marker || n == 0 || n > 100 {
			t.Fatalf("accepted %q", body)
		}
		var got storageapiv1.MovedVersions
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		want := storageapiv1.MovedVersion{PullRequestId: repo, VersionId: repo, SourceSeq: 2, TargetSeq: 2}
		if got.RepositoryId != repo || got.Marker != marker || !slices.Equal(got.Versions, slices.Repeat([]storageapiv1.MovedVersion{want}, len(req.Versions))) {
			t.Fatalf("answer %+v for %q", got, body)
		}
	})
}
