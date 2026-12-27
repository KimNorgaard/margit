package storageapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// FuzzMergeTicketBody sends a body to the route. Only a request whose every value has
// its form and fits the credential, the repository and the clock may get a ticket, and
// the ticket holds those values. Every other answer has a fixed message. Which refusal a
// request gets is up to TestMergeTicketRefused and TestMergeTicketDeadline.
func FuzzMergeTicketBody(f *testing.F) {
	const (
		repo   = "01ARYZ6S41TSV4RRFFQ69G5FAV"
		marker = "initial-" + repo
	)
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	req := storageapiv1.MergeTicketRequest{
		Binding: storageapiv1.MergeBinding{
			OperationId: repo, Marker: marker, ForgeClientId: "forge", RepositoryId: repo,
			PullRequestId: repo, VersionId: "01ARYZ6S41TSV4RRFFQ69G5FAW",
			SourceRefRaw: []byte("refs/heads/caf\xe9"), TargetRefRaw: []byte("refs/heads/main"),
			SourceOid: strings.Repeat("2", 40), TargetOid: strings.Repeat("1", 40), MergeBase: strings.Repeat("3", 40),
			ActorAccountId: repo, ActorSubject: authn.HumanSubject("https://idp.example.com", "alice"),
		},
		Deadline: now.Add(15 * time.Minute),
	}
	req.Binding.RequestDigest = bindingDigest(&req.Binding)
	b, err := json.Marshal(&req)
	if err != nil {
		f.Fatal(err)
	}
	valid, at := string(b), "2026-12-27T12:15:00Z"
	if !strings.Contains(valid, at) {
		f.Fatalf("no deadline in %s", valid)
	}
	for _, s := range []string{
		valid, "", "{}", "null", "[]", `"x"`, valid + "{}", valid[:len(valid)-1],
		strings.Replace(valid, at, "2026-12-27T14:15:00+02:00", 1),
		strings.Replace(valid, at, "2026-12-27T12:00:00.000000001Z", 1),
		strings.Replace(valid, at, "2026-12-27T12:00:00Z", 1),
		strings.Replace(valid, at, "2026-12-27T12:16:00Z", 1),
		strings.Replace(valid, at, "2026-12-27T12:16:00.000000001Z", 1),
		strings.Replace(valid, at, "0000-01-01T00:00:00Z", 1),
		strings.Replace(valid, at, "9999-12-31T23:59:59Z", 1),
		strings.Replace(valid, at, "2026-12-27T12:15:00", 1),
		strings.Replace(valid, at, "2026-12-27T12:15:00,1Z", 1), // encoding/json takes the comma, the route doesn't.
		strings.Replace(valid, `"`+at+`"`, "null", 1),
		strings.Replace(valid, `"`+at+`"`, "1", 1),
		strings.Replace(valid, `"`+at+`"`, "1,", 1),
		strings.Replace(valid, `"`+at+`"`, `1,"unexpected":true`, 1),
		strings.Replace(valid, `"deadline"`, `"Deadline"`, 1),
		strings.Replace(valid, `"binding"`, `"other"`, 1),
		strings.Replace(valid, "{", `{"binding":{},`, 1),
		strings.Replace(valid, `"marker"`, `"Marker"`, 1),
		strings.Replace(valid, "cmVmcy9oZWFkcy9tYWlu", "!", 1),
		strings.Replace(valid, "cmVmcy9oZWFkcy9tYWlu", "cmVmcy90YWdzL3Yx", 1), // refs/tags/v1
		strings.Replace(valid, "initial-", "restored-", 1),
		strings.Replace(valid, marker, "initial-01ARYZ6S41TSV4RRFFQ69G5FAW", 1),
		strings.Replace(valid, `"forge"`, `"other"`, 1),
		strings.Replace(valid, `"repository_id":"`+repo, `"repository_id":"01ARYZ6S41TSV4RRFFQ69G5FAW`, 1),
		strings.Replace(strings.Replace(valid, `"forge"`, `"other"`, 1), `"repository_id":"`+repo, `"repository_id":"01ARYZ6S41TSV4RRFFQ69G5FAW`, 1),

		// This one fits in maxBody until it is encoded again with a digest.
		`{"binding":{"actor_subject":"` + strings.Repeat("a", 65480) + `"}}`,
	} {
		f.Add([]byte(s), false)
		f.Add([]byte(s), true)
	}

	key, err := token.NewKey([]byte(strings.Repeat("k", 48)))
	if err != nil {
		f.Fatal(err)
	}
	h := &handler{Config: Config{
		Log: slog.New(slog.DiscardHandler),
		WAL: wal.NewWriter(nil, nil, nil, time.Now).WithReviewMarkers(map[string]string{repo: marker}),
		SealMergeTicket: func(mt *margitv1.MergeTicket) (string, error) {
			s, err := token.SealMergeTicket(key, mt, now)
			if errors.Is(err, token.ErrInvalid) {
				err = fmt.Errorf("%w: %w", ErrInvalid, err)
			}
			return s, err
		},
	}}
	c := &call{route: route{caller: ticketIssuer}, org: "acme", repo: "app", forgeClient: "forge", repoID: repo}
	c.snap = manifest.Snapshot{Manifest: &margitv1.Manifest{Seq: 1, Review: &margitv1.ReviewState{
		Marker: marker, ThroughSeq: 1,
		Root: &margitv1.ObjectRef{Key: "repos/" + repo + "/review/" + repo, Size: 1, Sha384: make([]byte, 48)},
	}}}
	messages := map[int][]string{
		http.StatusBadRequest: {"the body must be a JSON object with a merge binding, a deadline and no other fields"},
		http.StatusUnprocessableEntity: {
			"a value in the body has the wrong type or form",
			"the binding is malformed, is for another person or forge client, or has the wrong request digest",
			"the deadline must be in the future and at most 16 minutes ahead",
		},
		http.StatusConflict:              {otherRepository, reviewUnavailable},
		http.StatusRequestEntityTooLarge: {"body too large"},
	}

	// With signs set, the binding gets the digest of its values, as in FuzzMergeBody.
	f.Fuzz(func(t *testing.T, body []byte, signs bool) {
		var got storageapiv1.MergeTicketRequest
		if signs {
			if json.Unmarshal(body, &got) != nil {
				return
			}
			got.Binding.RequestDigest = bindingDigest(&got.Binding)
			var err error
			if body, err = json.Marshal(&got); err != nil {
				return
			}
		}
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := bodyRecorder{httptest.NewRecorder()}
		h.issueMergeTicket(w, r, c)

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
		got = storageapiv1.MergeTicketRequest{}
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatalf("accepted %q: %v", body, err)
		}
		bind := &got.Binding
		if !bindingFormed(bind) || bind.ForgeClientId != "forge" || bind.RepositoryId != repo || bind.Marker != marker ||
			bind.RequestDigest != bindingDigest(bind) || !got.Deadline.After(now) || got.Deadline.After(now.Add(16*time.Minute)) {
			t.Fatalf("accepted %q", body)
		}
		var res storageapiv1.MergeTicket
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		ticket, err := token.OpenMergeTicket(token.Keys{key.ID: key}, res.Ticket, now)
		want := &margitv1.MergeTicket{
			SchemaVersion: 1, Org: "acme", Repo: "app", RepoId: repo, PullRequestId: bind.PullRequestId,
			VersionId: bind.VersionId, OperationId: bind.OperationId, ForgeClientId: "forge",
			Deadline: timestamppb.New(got.Deadline), RequestDigest: fromBinding(bind).GetRequestDigest(),
		}
		if err != nil || !proto.Equal(ticket, want) {
			t.Fatalf("ticket %v, %v for %q", ticket, err, body)
		}
	})
}
