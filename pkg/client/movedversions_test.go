package client

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

func movedRequest() storageapiv1.MovedVersionsRequest {
	return storageapiv1.MovedVersionsRequest{RepositoryId: activeRepo, Marker: regMark, Versions: []storageapiv1.RegisteredVersion{
		{PullRequestId: regPull, VersionId: regLater}, {PullRequestId: activeB, VersionId: regFirst},
	}}
}

// movedAnswer answers movedRequest. A float64 can't hold its largest sequence.
func movedAnswer() storageapiv1.MovedVersions {
	return storageapiv1.MovedVersions{RepositoryId: activeRepo, Marker: regMark, Versions: []storageapiv1.MovedVersion{
		{PullRequestId: regPull, VersionId: regLater, SourceMoved: true, SourceSeq: math.MaxUint64, TargetSeq: 1<<53 + 1},
		{PullRequestId: activeB, VersionId: regFirst, SourceSeq: 4, TargetMoved: true, TargetSeq: 7},
	}}
}

func askMoved(ctx context.Context, c *Client, cred string) (*storageapiv1.MovedVersions, error) {
	return c.GetMovedVersions(ctx, "acme", "app", cred, movedRequest())
}

func TestGetMovedVersions(t *testing.T) {
	want := movedAnswer()
	c, reqs := serveActive(t, http.StatusOK, strings.ReplaceAll(receiptJSON(t, want), "{", `{"later":1,`))
	got, err := askMoved(t.Context(), c, regCredential)
	if err != nil || !reflect.DeepEqual(*got, want) {
		t.Errorf("got %+v, %v, want %+v", got, err, want)
	}
	if len(*reqs) != 1 {
		t.Fatalf("%d requests, want 1", len(*reqs))
	}
	r := (*reqs)[0]
	if r.Method != http.MethodPost || r.URL.RequestURI() != "/-/api/v1/repos/acme/app/review/moved-versions" || r.Header.Get("Content-Type") != "application/json" {
		t.Errorf("%s %s with %v", r.Method, r.URL.RequestURI(), r.Header)
	}
	var sent storageapiv1.MovedVersionsRequest
	if err := json.UnmarshalRead(r.Body, &sent, json.RejectUnknownMembers(true)); err != nil || !reflect.DeepEqual(sent, movedRequest()) {
		t.Errorf("sent %+v, %v, want %+v", sent, err, movedRequest())
	}

	// The most versions fit in the limit, also if one is repeated.
	req := movedRequest()
	req.Versions = slices.Repeat(req.Versions, maxMovedVersions/2)
	want.Versions = slices.Repeat(want.Versions, maxMovedVersions/2)
	c, _ = serveActive(t, http.StatusOK, receiptJSON(t, want))
	if got, err := c.GetMovedVersions(t.Context(), "acme", "app", regCredential, req); err != nil || !reflect.DeepEqual(*got, want) {
		t.Errorf("%d versions: got %+v, %v", maxMovedVersions, got, err)
	}
}

func TestGetMovedVersionsNotSent(t *testing.T) {
	c := New("https://git.example", nil, &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		t.Error("request sent")
		return nil, errors.New("sent")
	})})
	for name, change := range map[string]func(*storageapiv1.MovedVersionsRequest){
		"repository":      func(r *storageapiv1.MovedVersionsRequest) { r.RepositoryId = "../x" },
		"no marker":       func(r *storageapiv1.MovedVersionsRequest) { r.Marker = "" },
		"marker":          func(r *storageapiv1.MovedVersionsRequest) { r.Marker = "initial-x" },
		"restored marker": func(r *storageapiv1.MovedVersionsRequest) { r.Marker = "restored-" + activeA },
		"no versions":     func(r *storageapiv1.MovedVersionsRequest) { r.Versions = nil },
		"101 versions":    func(r *storageapiv1.MovedVersionsRequest) { r.Versions = slices.Repeat(r.Versions[:1], 101) },
		"pull request":    func(r *storageapiv1.MovedVersionsRequest) { r.Versions[1].PullRequestId = "" },
		"version":         func(r *storageapiv1.MovedVersionsRequest) { r.Versions[1].VersionId = strings.ToLower(regFirst) },
	} {
		req := movedRequest()
		change(&req)
		got, err := c.GetMovedVersions(t.Context(), "acme", "app", regCredential, req)
		checkReceiptError(t, name, err, ErrReceiptRequest)
		if got != nil {
			t.Errorf("%s: got %+v", name, got)
		}
	}
	for _, name := range [][2]string{{"acme", ".."}, {"Acme", "app"}, {"api", "app"}, {"acme", "app.git"}} {
		_, err := c.GetMovedVersions(t.Context(), name[0], name[1], regCredential, movedRequest())
		checkReceiptError(t, "name", err, ErrName)
	}
}

// movedSchema is what the client relies on in the API's document.
type movedSchema struct {
	Paths map[string]map[string]struct {
		OperationID string           `json:"operationId"`
		Security    []map[string]any `json:"security"`
	} `json:"paths"`
	Components struct {
		Schemas map[string]struct {
			Required   []string `json:"required"`
			Properties map[string]struct {
				MaxItems int `json:"maxItems"`
			} `json:"properties"`
		} `json:"schemas"`
	} `json:"components"`
}

// The client refuses an answer that lacks any field that the API's document requires, and
// one with a value that isn't an answer to the request.
func TestGetMovedVersionsMalformed(t *testing.T) {
	b, err := os.ReadFile("../api/storageapi/v1/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc movedSchema
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	op := doc.Paths["/-/api/v1/repos/{org}/{repo}/review/moved-versions"]["post"]
	if op.OperationID != "getMovedVersions" || len(op.Security) != 1 || len(op.Security[0]) != 1 || op.Security[0]["forgeClient"] == nil {
		t.Errorf("operation %+v, want getMovedVersions with only the forge credential", op)
	}
	schemas := doc.Components.Schemas
	if n := schemas["MovedVersionsRequest"].Properties["versions"].MaxItems; n != maxMovedVersions {
		t.Errorf("the document allows %d versions, want %d", n, maxMovedVersions)
	}

	whole := receiptJSON(t, movedAnswer())
	bodies := map[string]string{
		"none": "", "null": "null", "array": "[]", "cut off": whole[:len(whole)-1], "data after": whole + "{}",
		"repeated field": strings.Replace(whole, "{", `{"marker":"`+regMark+`",`, 1),
		"over the limit": whole + strings.Repeat(" ", movedVersionsLimit),
	}

	// The sequences of movedAnswer don't survive a map[string]any, which holds a float64,
	// and the client would refuse every body for them.
	exact := movedAnswer()
	exact.Versions[0].SourceSeq, exact.Versions[0].TargetSeq = 5, 2
	edited := func(change func(answer map[string]any, versions []map[string]any)) string {
		var versions []map[string]any
		if err := json.Unmarshal([]byte(receiptJSON(t, exact.Versions)), &versions); err != nil {
			t.Fatal(err)
		}
		answer := map[string]any{"repository_id": activeRepo, "marker": regMark, "versions": versions}
		change(answer, versions)
		return receiptJSON(t, answer)
	}
	req := movedRequest()
	if got, err := parseMovedVersions([]byte(edited(func(map[string]any, []map[string]any) {})), &req); err != nil || !reflect.DeepEqual(*got, exact) {
		t.Fatalf("without a change: got %+v, %v, want %+v", got, err, exact)
	}
	edit := func(name string, change func(answer map[string]any, versions []map[string]any)) {
		bodies[name] = edited(change)
	}
	for schema, fields := range map[string]int{"MovedVersions": 3, "MovedVersion": 6} {
		required := schemas[schema].Required
		if len(required) != fields || len(schemas[schema].Properties) != fields {
			t.Errorf("%s has the fields %v, want %d and all required", schema, required, fields)
		}
		in := func(answer map[string]any, versions []map[string]any) map[string]any {
			if schema == "MovedVersion" {
				return versions[1]
			}
			return answer
		}
		for _, field := range required {
			edit("no "+field, func(answer map[string]any, versions []map[string]any) { delete(in(answer, versions), field) })
			edit("null "+field, func(answer map[string]any, versions []map[string]any) { in(answer, versions)[field] = nil })
			edit("object in "+field, func(answer map[string]any, versions []map[string]any) { in(answer, versions)[field] = map[string]any{} })
		}
	}
	for field, values := range map[string][]any{
		"pull_request_id": {regPull, strings.ToLower(activeB)}, "version_id": {regLater, "alice"},
		"source_moved": {"false", 0}, "target_moved": {"true", 1},
		"source_seq": {0, 1, -1, 4.5, "4", 1e20}, "target_seq": {0, 1, -1, 7.5, "7", 1e20},
	} {
		for _, value := range values {
			edit(fmt.Sprintf("%s %T %v", field, value, value), func(_ map[string]any, versions []map[string]any) { versions[1][field] = value })
		}
	}
	edit("other repository", func(answer map[string]any, _ []map[string]any) { answer["repository_id"] = activeA })
	edit("other marker", func(answer map[string]any, _ []map[string]any) { answer["marker"] = "initial-" + activeA })
	edit("too few", func(answer map[string]any, versions []map[string]any) { answer["versions"] = versions[1:] })
	edit("too many", func(answer map[string]any, versions []map[string]any) {
		answer["versions"] = append(versions, versions[1])
	})
	edit("other order", func(_ map[string]any, versions []map[string]any) { slices.Reverse(versions) })

	for name, body := range bodies {
		c, _ := serveActive(t, http.StatusOK, body)
		got, err := askMoved(t.Context(), c, regCredential)
		checkReceiptError(t, name, err, errReceiptResponse)
		if got != nil {
			t.Errorf("%s: got %+v", name, got)
		}
	}
}

// Storage answers from one manifest, so a repeated version can't have two answers.
func TestGetMovedVersionsContradiction(t *testing.T) {
	req := movedRequest()
	req.Versions = append(req.Versions, req.Versions[0])
	for name, change := range map[string]func(*storageapiv1.MovedVersion){
		"source_moved": func(v *storageapiv1.MovedVersion) { v.SourceMoved = !v.SourceMoved },
		"source_seq":   func(v *storageapiv1.MovedVersion) { v.SourceSeq-- },
		"target_moved": func(v *storageapiv1.MovedVersion) { v.TargetMoved = !v.TargetMoved },
		"target_seq":   func(v *storageapiv1.MovedVersion) { v.TargetSeq-- },
	} {
		answer := movedAnswer()
		answer.Versions = append(answer.Versions, answer.Versions[0])
		change(&answer.Versions[2])
		c, _ := serveActive(t, http.StatusOK, receiptJSON(t, answer))
		got, err := c.GetMovedVersions(t.Context(), "acme", "app", regCredential, req)
		checkReceiptError(t, name, err, errReceiptResponse)
		if got != nil {
			t.Errorf("%s: got %+v", name, got)
		}
	}
}

// A code counts only as storage sends it, and a failure isn't retried, not even by
// http.Transport after REFUSED_STREAM.
func TestGetMovedVersionsRefused(t *testing.T) {
	for _, tt := range []struct {
		status     int
		body, code string
	}{
		{404, regError(CodeNotRegistered), CodeNotRegistered},
		{502, regError(CodeNotRegistered), ""},
		{409, regError(CodeMergeRefused), ""},
		{201, receiptJSON(t, movedAnswer()), ""},
	} {
		c, reqs := serveActive(t, tt.status, tt.body)
		got, err := askMoved(t.Context(), c, regCredential)
		checkReceiptError(t, fmt.Sprint(tt.status), err, err)
		if e, ok := errors.AsType[*Error](err); !ok || got != nil || e.StatusCode != tt.status || e.Code != tt.code || e.RequestID != "" {
			t.Errorf("%d: got %+v, %v, want the code %q and no request ID", tt.status, got, err, tt.code)
		}
		if len(*reqs) != 1 {
			t.Errorf("%d: %d requests, want 1", tt.status, len(*reqs))
		}
	}

	c, n := refuseHTTP2(t, []byte{0, 0, 4, 3, 0, 0, 0, 0, 1, 0, 0, 0, 7})
	_, err := askMoved(t.Context(), c, regCredential)
	checkReceiptError(t, "refused stream", err, errReceiptFailed)
	if n.Load() != 1 {
		t.Errorf("refused stream: %d requests, want 1", n.Load())
	}
}

// FuzzGetMovedVersions checks that every accepted answer has the versions of the request
// in their order, and the same values as in the JSON.
func FuzzGetMovedVersions(f *testing.F) {
	whole := receiptJSON(f, movedAnswer())
	for _, body := range []string{
		whole, "", "null", "{}", strings.Replace(whole, "true", "null", 1), strings.Replace(whole, `"source_seq":4`, `"source_seq":4.0`, 1),
		strings.Replace(whole, "source_moved", "Source_moved", 1), strings.Replace(whole, regLater, regFirst, 1),
		strings.Replace(whole, `"source_seq":4`, `"source_seq":1`, 1),
	} {
		f.Add([]byte(body))
	}
	req := movedRequest()
	f.Fuzz(func(t *testing.T, b []byte) {
		got, err := parseMovedVersions(b, &req)
		if err != nil {
			if got != nil || !errors.Is(err, errReceiptResponse) {
				t.Fatalf("got %+v, %v", got, err)
			}
			return
		}
		var want storageapiv1.MovedVersions
		if err := json.Unmarshal(b, &want); err != nil || !reflect.DeepEqual(*got, want) {
			t.Fatalf("got %+v, want %+v, %v", got, want, err)
		}
		if got.RepositoryId != req.RepositoryId || got.Marker != req.Marker || len(got.Versions) != len(req.Versions) {
			t.Fatalf("accepted %+v", got)
		}
		for i, v := range got.Versions {
			if v.PullRequestId != req.Versions[i].PullRequestId || v.VersionId != req.Versions[i].VersionId || v.SourceSeq < 2 || v.TargetSeq < 2 {
				t.Fatalf("accepted %+v", v)
			}
		}
	})
}
