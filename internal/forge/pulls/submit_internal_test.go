package pulls

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// After every answer without a receipt of this merge, a refusal included, the merge is
// pending. None of them reaches the database, so the handler has none.
func TestSubmitMergeAnswers(t *testing.T) {
	const id = "01JR0000000000000000000001"
	source, target := strings.Repeat("1", 40), strings.Repeat("2", 40)
	op := MergeOperation{Org: "acme", Repo: "app", State: statePending, Binding: storageapiv1.MergeBinding{
		OperationId: id, RequestDigest: strings.Repeat("a", 96), Marker: "initial-" + id, ForgeClientId: "forge",
		RepositoryId: id, PullRequestId: id, VersionId: id,
		SourceRefRaw: []byte("refs/heads/topic"), TargetRefRaw: []byte("refs/heads/main"),
		SourceOid: source, TargetOid: target, MergeBase: target,
		ActorAccountId: id, ActorSubject: "oidc-0123456789abcdef0123456789abcdef:alice",
	}}
	other := op.Binding
	other.VersionId = "01JR0000000000000000000002"
	mismatch, err := json.Marshal(storageapiv1.MergeReceipt{
		Binding: other, Outcome: storageapiv1.Committed, Seq: 7,
		EntryKey: "repos/" + id + "/wal/00000000000000000007-" + id,
	})
	if err != nil {
		t.Fatal(err)
	}
	coded := func(code string) string {
		return fmt.Sprintf(`{"message":"sentinel","request_id":%q,"code":%q}`, id, code)
	}

	for name, tt := range map[string]struct {
		status int
		body   string
	}{
		"refused":             {http.StatusConflict, coded(client.CodeMergeRefused)},
		"lost races":          {http.StatusConflict, coded(client.CodeMergeConflict)},
		"manifest full":       {http.StatusConflict, coded(client.CodeManifestTooLarge)},
		"409 without code":    {http.StatusConflict, "sentinel"},
		"code of another 409": {http.StatusServiceUnavailable, coded(client.CodeMergeRefused)},
		"unknown outcome":     {http.StatusServiceUnavailable, coded(client.CodeOutcomeUnknown)},
		"token refused":       {http.StatusUnauthorized, "sentinel"},
		"forbidden":           {http.StatusForbidden, "sentinel"},
		"forge credential":    {http.StatusForbidden, coded(client.CodeInvalidForgeClient)},
		"busy":                {http.StatusTooManyRequests, "sentinel"},
		"index unreadable":    {http.StatusInternalServerError, "sentinel"},
		"malformed":           {http.StatusOK, "{}"},
		"other merge":         {http.StatusOK, string(mismatch)},
	} {
		t.Run(name, func(t *testing.T) {
			var sends atomic.Int32
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				sends.Add(1)
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			var log bytes.Buffer
			h := &handler{forgeCredential: "forge:" + strings.Repeat("s", 43), log: slog.New(slog.NewTextHandler(&log, nil))}
			c := call{client: client.New(srv.URL, nil, srv.Client()).WithToken("mgt_xQ"), org: "acme", repo: "app"}
			if state := h.submitMerge(t.Context(), c, op); state != statePending {
				t.Errorf("got the state %q, want pending", state)
			}
			if n := sends.Load(); n != 1 {
				t.Errorf("%d sends, want 1", n)
			}
			if !strings.Contains(log.String(), "submit merge") {
				t.Error("the failure isn't in the log")
			}
			for _, s := range []string{"sentinel", id, "alice", "sss", "mgt_", source, target} {
				if strings.Contains(log.String(), s) {
					t.Errorf("%q in the log %s", s, log.String())
				}
			}
		})
	}
}

func TestMergeRefusal(t *testing.T) {
	for err, want := range map[error]int{
		ErrUnregistered:            http.StatusUnprocessableEntity,
		ErrBindingTooLarge:         http.StatusUnprocessableEntity,
		ErrRegistrationUnconfirmed: http.StatusConflict,
		databaseError(ErrMerging):  http.StatusConflict,
		errTwoRepositories:         0,
	} {
		if got := refusalStatus(mergeRefusal(err)); got != want {
			t.Errorf("%v: got status %d, want %d", err, got, want)
		}
	}
	// The API's ref limits keep requests below this limit (TestCheckBinding).
	if got := mergeRefusal(ErrBindingTooLarge).Error(); got != "the values of this merge are too large for storage" {
		t.Errorf("oversized binding: unexpected refusal %q", got)
	}
	if err := errors.New("other"); mergeRefusal(err) != err { //nolint:errorlint // The same error, not one that wraps it.
		t.Error("another error changed")
	}
}
