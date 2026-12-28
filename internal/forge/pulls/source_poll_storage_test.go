package pulls_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// Every value goes to its own field. cmd/margit-store has the test against storage's route.
func TestAskMoved(t *testing.T) {
	const pullA, pullB = "01JP0000000000000000000001", "01JP0000000000000000000002"
	const versionA, versionB = "01JV0000000000000000000001", "01JV0000000000000000000002"
	credential := "forge-1:" + strings.Repeat("A", 43)
	status := http.StatusOK
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got storageapiv1.MovedVersionsRequest
		err := json.UnmarshalRead(r.Body, &got)
		want := storageapiv1.MovedVersionsRequest{RepositoryId: repo, Marker: marker, Versions: []storageapiv1.RegisteredVersion{
			{PullRequestId: pullB, VersionId: versionB}, {PullRequestId: pullA, VersionId: versionA},
		}}
		if err != nil || r.URL.Path != "/-/api/v1/repos/acme/app/review/moved-versions" || r.Header.Get("Margit-Forge-Client") != credential || !reflect.DeepEqual(got, want) {
			t.Errorf("%s with %+v, %v, want %+v with the forge credential", r.URL.Path, got, err, want)
		}
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"repository_id":%q,"marker":%q,"versions":[
{"pull_request_id":%q,"version_id":%q,"source_moved":true,"source_seq":9,"target_moved":false,"target_seq":3},
{"pull_request_id":%q,"version_id":%q,"source_moved":false,"source_seq":4,"target_moved":true,"target_seq":8}]}`,
			repo, marker, pullB, versionB, pullA, versionA)
	}))
	defer srv.Close()
	storage := client.New(srv.URL, func(context.Context) (string, error) {
		t.Error("the token was read")
		return "", nil
	}, srv.Client())
	moved := pulls.AskMoved(storage, credential)
	scope := pulls.MovedScope{RepositoryID: repo, Org: "acme", Repo: "app", Marker: marker}
	a, b := pulls.VersionRef{RepositoryID: repo, PullRequestID: pullA, VersionID: versionA}, pulls.VersionRef{RepositoryID: repo, PullRequestID: pullB, VersionID: versionB}

	want := pulls.MovedReport{Marker: marker, Versions: []pulls.MovedVersion{
		{Version: b, SourceMoved: true, SourceSeq: 9, TargetSeq: 3},
		{Version: a, SourceSeq: 4, TargetMoved: true, TargetSeq: 8},
	}}
	if got, err := moved(t.Context(), scope, []pulls.VersionRef{b, a}); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, %v, want %+v", got, err, want)
	}

	// The poll takes the status from the client's error.
	status = http.StatusForbidden
	got, err := moved(t.Context(), scope, []pulls.VersionRef{b, a})
	if e, ok := errors.AsType[*client.Error](err); !ok || e.StatusCode != status || !reflect.DeepEqual(got, pulls.MovedReport{}) {
		t.Errorf("got %+v, %v, want only the client's error with status %d", got, err, status)
	}
}
