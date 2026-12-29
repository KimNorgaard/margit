package client

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"math"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func closeRequest() CloseRequest {
	return CloseRequest{RepositoryID: activeRepo, PullRequestID: pullID, VersionID: activeB, Intent: checkedValue, IdempotencyKey: "close"}
}

func editRequest() EditRequest {
	return EditRequest{RepositoryID: activeRepo, PullRequestID: pullID, Description: "見て <&>\n", DescriptionRevision: 1, Intent: checkedValue, IdempotencyKey: "edit"}
}

func pullChangeCalls() []forgeCall {
	return []forgeCall{
		{name: "close", method: http.MethodPost, send: func(ctx context.Context, f *Forge) error {
			_, err := f.ClosePullRequest(ctx, "acme", "app", closeRequest())
			return err
		}},
		{name: "edit", method: http.MethodPost, send: func(ctx context.Context, f *Forge) error {
			_, err := f.EditDescription(ctx, "acme", "app", editRequest())
			return err
		}},
	}
}

func changedFields() (item, version map[string]any) {
	item, version = pullFields(false)
	item["state"], item["description"] = "closed", editRequest().Description
	item["description_revision"], item["description_edited_at"] = 2.0, forgeExpires
	return item, version
}

func TestPullChangeRequests(t *testing.T) {
	item, _ := changedFields()
	reply := checkJSON(t, item)
	check := func(path, key, body string, saved []byte, err error) *Forge {
		t.Helper()
		if err != nil || string(saved) != body {
			t.Fatalf("checked %s, %v, want %s", saved, err, body)
		}
		return forgeWith(t, func(r *http.Request) (*http.Response, error) {
			b, err := io.ReadAll(r.Body)
			if err != nil || !bytes.Equal(b, saved) || r.Method != http.MethodPost || r.URL.RequestURI() != pullsPath+"/"+pullID+path || r.GetBody != nil {
				t.Errorf("%s %s body %s, %v", r.Method, r.URL, b, err)
			}
			if r.Header.Get("Authorization") != "Bearer "+forgeToken || r.Header.Get("Content-Type") != "application/json" ||
				r.Header.Get("Idempotency-Key") != key || r.Header.Get("Margit-Write-Intent") != checkedValue {
				t.Error("wrong write headers")
			}
			return pullResponse(reply), nil
		})
	}
	want := func(p *PullRequest, err error) {
		t.Helper()
		if err != nil || p == nil {
			t.Fatalf("missing result: %v", err)
		}
		var fields map[string]any
		if err := json.Unmarshal([]byte(checkJSON(t, p)), &fields); err != nil || !reflect.DeepEqual(fields, item) {
			t.Errorf("output %+v, %v, want %+v", fields, err, item)
		}
	}
	b, err := CheckClose("acme", "app", closeRequest())
	f := check("/close", "close", `{"version_id":"`+activeB+`"}`, b, err)
	want(f.ClosePullRequest(t.Context(), "acme", "app", closeRequest()))
	b, err = CheckEdit("acme", "app", editRequest())
	f = check("/description", "edit", `{"description":"見て \u003c\u0026\u003e\n","description_revision":1}`, b, err)
	want(f.EditDescription(t.Context(), "acme", "app", editRequest()))
}

func TestPullChangeInvalid(t *testing.T) {
	f := forgeWith(t, func(*http.Request) (*http.Response, error) {
		t.Fatal("sent invalid request")
		return nil, nil
	})
	closeCheck := func(org string, r CloseRequest, want error) {
		t.Helper()
		if b, err := CheckClose(org, "app", r); b != nil || !errors.Is(err, want) {
			t.Errorf("close preflight got bytes or error %v", err)
		}
		if p, err := f.ClosePullRequest(t.Context(), org, "app", r); p != nil || !errors.Is(err, want) || errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("close got result or error %v", err)
		}
	}
	closeCheck("api", closeRequest(), ErrName)
	for _, change := range []func(*CloseRequest){
		func(r *CloseRequest) { r.VersionID = "8" + activeB[1:] },
		func(r *CloseRequest) { r.RepositoryID = "" },
		func(r *CloseRequest) { r.PullRequestID = "../" + pullID },
		func(r *CloseRequest) { r.IdempotencyKey = "a b" },
		func(r *CloseRequest) { r.Intent = checkedValue[:63] + "=" },
	} {
		r := closeRequest()
		change(&r)
		closeCheck("acme", r, ErrForgeRequest)
	}
	editCheck := func(repo string, r EditRequest, want error) {
		t.Helper()
		if b, err := CheckEdit("acme", repo, r); b != nil || !errors.Is(err, want) {
			t.Errorf("edit preflight got bytes or error %v", err)
		}
		if p, err := f.EditDescription(t.Context(), "acme", repo, r); p != nil || !errors.Is(err, want) || errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("edit got result or error %v", err)
		}
	}
	editCheck("../app", editRequest(), ErrName)
	for _, change := range []func(*EditRequest){
		func(r *EditRequest) { r.PullRequestID = "" },
		func(r *EditRequest) { r.RepositoryID = activeRepo + "\u202e" },
		func(r *EditRequest) { r.IdempotencyKey = strings.Repeat("x", 256) },
		func(r *EditRequest) { r.Intent = "" },
		func(r *EditRequest) { r.DescriptionRevision = 0 },
		func(r *EditRequest) { r.DescriptionRevision = math.MaxInt32 + 1 },
		func(r *EditRequest) { r.Description = "x\x00" },
		func(r *EditRequest) { r.Description = "\xff" },
	} {
		r := editRequest()
		change(&r)
		editCheck("app", r, ErrForgeRequest)
	}
	r := editRequest()
	r.Description, r.DescriptionRevision = "", math.MaxInt32
	b, err := CheckEdit("acme", "app", r)
	if err != nil || string(b) != `{"description":"","description_revision":2147483647}` {
		t.Fatalf("clear: %s, %v", b, err)
	}
	r.Description = strings.Repeat("x", (16<<10)-len(b)-2) + "\n"
	if b, err := CheckEdit("acme", "app", r); err != nil || len(b) != 16<<10 {
		t.Fatalf("limit: %d bytes, %v", len(b), err)
	}
	r.Description += "x"
	editCheck("app", r, ErrForgeRequest)
}

func TestPullChangeOutcomes(t *testing.T) {
	const opener = `{"message":"only the person who opened the pull request can edit its description"}`
	const pending = `{"message":"a merge of the pull request is pending"}`
	item, _ := changedFields()
	for _, tt := range []struct {
		status            int
		reply             string
		closeErr, editErr error
	}{
		{409, `{"message":"intent value is stale"}`, ErrWriteIntentStale, ErrWriteIntentStale},
		{409, `{"message":"the Idempotency-Key was used for another request"}`, ErrIdempotencyKeyReused, ErrIdempotencyKeyReused},
		{409, `{"message":"the pull request is already closed"}`, ErrPullClosed, ErrOutcomeUnknown},
		{409, `{"message":"the pull request is already merged"}`, ErrPullMerged, ErrOutcomeUnknown},
		{409, `{"message":"version_id is not the current version of the pull request"}`, ErrVersionChanged, ErrOutcomeUnknown},
		{409, pending, ErrMergePending, ErrOutcomeUnknown},
		{409, `{"message":"the pull request is closed"}`, ErrOutcomeUnknown, ErrOutcomeUnknown},
		{409, `{"message":"the description has changed"}`, ErrOutcomeUnknown, ErrDescriptionChanged},
		{403, opener, ErrOutcomeUnknown, ErrNotOpener},
		{409, opener, ErrOutcomeUnknown, ErrOutcomeUnknown},
		{403, pending, ErrOutcomeUnknown, ErrOutcomeUnknown},
		{403, `{"extra":true,` + opener[1:], ErrOutcomeUnknown, ErrOutcomeUnknown},
		{409, `{"message":"other",` + pending[1:], ErrOutcomeUnknown, ErrOutcomeUnknown},
		{404, `{"message":"` + forgeToken + `"}`, ErrOutcomeUnknown, ErrOutcomeUnknown},
		{201, checkJSON(t, item), ErrOutcomeUnknown, ErrOutcomeUnknown},
	} {
		for _, call := range pullChangeCalls() {
			want := tt.closeErr
			if call.name == "edit" {
				want = tt.editErr
			}
			f := forgeWith(t, func(*http.Request) (*http.Response, error) {
				resp := pullResponse(tt.reply)
				resp.StatusCode = tt.status
				resp.Header.Set("X-Request-Id", activeA)
				return resp, nil
			})
			err := call.send(t.Context(), f)
			e, ok := errors.AsType[*Error](err)
			unknown := errors.Is(want, ErrOutcomeUnknown) || errors.Is(want, ErrMergePending)
			if !errors.Is(err, want) || errors.Is(err, ErrOutcomeUnknown) != unknown || errors.Is(err, ErrMergePending) != errors.Is(want, ErrMergePending) ||
				!ok || *e != (Error{StatusCode: tt.status, Message: http.StatusText(tt.status)}) || strings.Contains(err.Error(), forgeToken) {
				t.Errorf("%s %d %q: %v, want %v", call.name, tt.status, tt.reply, err, want)
			}
		}
	}
}

func TestPullChangeReplies(t *testing.T) {
	check := func(reply string, closeOK, editOK bool) {
		t.Helper()
		verify := func(name string, ok bool, p *PullRequest, err error) {
			t.Helper()
			if (p != nil) != ok || (err == nil) != ok || errors.Is(err, ErrOutcomeUnknown) == ok {
				t.Errorf("%s %.120q: got %+v, %v, want success %t", name, reply, p, err, ok)
			}
		}
		p, err := closeAnswer(200, []byte(reply), closeRequest())
		verify("close", closeOK, p, err)
		p, err = editAnswer(200, []byte(reply), editRequest())
		verify("edit", editOK, p, err)
	}
	for key, value := range map[string]any{
		"repository_id": activeA, "id": activeB, "state": "unknown", "description": nil, "description_revision": 0,
		"description_edited_at": nil, "title": "", "extra": true, "independent_review_eligible": nil,
	} {
		item, _ := changedFields()
		item[key] = value
		check(checkJSON(t, item), false, false)
	}
	for _, k := range []string{"outdated", "source_moved", "target_moved", "fast_forward", "fast_forward_reason"} {
		item, v := changedFields()
		v[k] = nil
		check(checkJSON(t, item), false, false)
	}
	item, v := changedFields()
	b := checkJSON(t, item)
	check(b+strings.Repeat(" ", pullViewLimit-len(b)), true, true)
	check(b+strings.Repeat(" ", pullViewLimit+1-len(b)), false, false)
	check(b+"{}", false, false)
	v["id"] = activeA
	check(checkJSON(t, item), false, true)
	item["description"] = "later"
	check(checkJSON(t, item), false, false)
	item["description_revision"] = 3
	for _, state := range []string{"open", "merging", "merged", "closed"} {
		item["state"] = state
		check(checkJSON(t, item), false, true)
	}
	v["id"] = activeB
	check(checkJSON(t, item), true, true)
	item["description_revision"] = 1
	delete(item, "description_edited_at")
	check(checkJSON(t, item), true, false)
	delete(item, "description")
	check(checkJSON(t, item), false, false)
}

func FuzzPullChangeAnswer(f *testing.F) {
	item, _ := changedFields()
	f.Add(200, checkJSON(f, item))
	f.Add(200, `{"version":null}`)
	f.Add(409, `{"message":"the description has changed"}`)
	f.Fuzz(func(t *testing.T, status int, body string) {
		for _, edit := range []bool{false, true} {
			var p *PullRequest
			var err error
			if edit {
				p, err = editAnswer(status, []byte(body), editRequest())
			} else {
				p, err = closeAnswer(status, []byte(body), closeRequest())
			}
			if err != nil {
				if p != nil || strings.Contains(err.Error(), forgeToken) {
					t.Error("exposed data on error")
				}
				continue
			}
			if status != 200 || p == nil || p.ID != pullID || p.RepositoryID != activeRepo || p.Description == nil || p.Version.Outdated != nil || p.Version.PullComparison != nil ||
				edit && p.DescriptionRevision <= editRequest().DescriptionRevision || !edit && (p.State != "closed" || p.Version.ID != activeB) {
				t.Error("accepted a malformed write result")
			}
		}
	})
}
