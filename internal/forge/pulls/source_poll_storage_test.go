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

// Every value goes to its own field, and only for the client that the request names.
func TestRegisterAutomatic(t *testing.T) {
	req := pulls.AutomaticRequest{
		RepositoryID: repo, PullRequestID: "01JP0000000000000000000001", VersionID: "01JV0000000000000000000002", PreviousVersionID: "01JV0000000000000000000001",
		SourceSeq: 9, Org: "acme", Repo: "app", Marker: marker, ForgeClientID: "forge-1",
	}
	want := pulls.AutomaticAnswer{SourceOID: strings.Repeat("a", 40), TargetOID: strings.Repeat("b", 40), MergeBaseOID: strings.Repeat("c", 40)}
	credential := "forge-1:" + strings.Repeat("A", 43)
	status, body, requests := http.StatusOK, "", 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		var got storageapiv1.RegisterAutomaticVersionRequest
		err := json.UnmarshalRead(r.Body, &got)
		sent := storageapiv1.RegisterAutomaticVersionRequest{
			RepositoryId: req.RepositoryID, Marker: req.Marker, VersionId: req.VersionID, PreviousVersionId: req.PreviousVersionID, SourceSeq: req.SourceSeq,
		}
		if err != nil || r.URL.Path != "/-/api/v1/repos/acme/app/review/pull-requests/"+req.PullRequestID+"/automatic-versions" ||
			r.Header.Get("Margit-Forge-Client") != credential || got != sent {
			t.Errorf("%s with %+v, %v, want %+v with the forge credential", r.URL.Path, got, err, sent)
		}
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, body)
	}))
	defer srv.Close()
	storage := client.New(srv.URL, func(context.Context) (string, error) {
		t.Error("the token was read")
		return "", nil
	}, srv.Client())
	register := pulls.SourcePoll{Register: pulls.RegisterAutomatic(storage, credential)}.Register

	body = fmt.Sprintf(`{"repository_id":%q,"marker":%q,"pull_request_id":%q,"version_id":%q,"previous_version_id":%q,"source_seq":9,"source_oid":%q,"target_oid":%q,"merge_base":%q}`,
		repo, marker, req.PullRequestID, req.VersionID, req.PreviousVersionID, want.SourceOID, want.TargetOID, want.MergeBaseOID)
	if got, err := register(t.Context(), req); err != nil || got != want {
		t.Errorf("got %+v, %v, want %+v", got, err, want)
	}

	// The poll ends a request for superseded only if the outcome is known.
	body = `{"code":"superseded","message":"m","request_id":"01JR0000000000000000000001"}`
	for _, tt := range []struct {
		status  int
		code    string
		unknown bool
	}{{http.StatusConflict, client.CodeSuperseded, false}, {http.StatusBadGateway, "", true}} {
		status = tt.status
		got, err := register(t.Context(), req)
		if e, ok := errors.AsType[*client.Error](err); !ok || e.StatusCode != tt.status || e.Code != tt.code || errors.Is(err, client.ErrOutcomeUnknown) != tt.unknown || got != (pulls.AutomaticAnswer{}) {
			t.Errorf("%d: got %+v, %v, want the client's error with code %q and an unknown outcome: %t", tt.status, got, err, tt.code, tt.unknown)
		}
	}

	sent := requests
	other := req
	other.ForgeClientID = "forge-2"
	if got, err := register(t.Context(), other); !errors.Is(err, pulls.ErrOtherClient) || got != (pulls.AutomaticAnswer{}) || requests != sent {
		t.Errorf("another client: got %+v, %v after %d requests, want ErrOtherClient and none", got, err, requests-sent)
	}
}
