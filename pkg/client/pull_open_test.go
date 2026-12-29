package client

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func openRequest() OpenRequest {
	return OpenRequest{
		RepositoryID: activeRepo, Title: "Search", Description: "Look <&>\n", SourceRef: "refs/heads/topic", TargetRef: "refs/heads/main",
		Intent: checkedValue, IdempotencyKey: "open",
	}
}

func refreshRequest() RefreshRequest {
	return RefreshRequest{RepositoryID: activeRepo, PullRequestID: pullID, VersionID: activeA, Intent: checkedValue, IdempotencyKey: "refresh"}
}

func openRefreshCalls() []forgeCall {
	return []forgeCall{
		{name: "open", method: http.MethodPost, send: func(ctx context.Context, f *Forge) error {
			_, err := f.OpenPullRequest(ctx, "acme", "app", openRequest())
			return err
		}},
		{name: "refresh", method: http.MethodPost, send: func(ctx context.Context, f *Forge) error {
			_, err := f.RefreshPullRequest(ctx, "acme", "app", refreshRequest())
			return err
		}},
	}
}

func openFields() (item, version map[string]any) {
	item, version = pullFields(false)
	item["description"] = openRequest().Description
	return item, version
}

func TestOpenRefreshRequests(t *testing.T) {
	item, _ := openFields()
	reply := checkJSON(t, item)
	for _, call := range openRefreshCalls() {
		path := pullsPath
		body := `{"title":"Search","description":"Look \u003c\u0026\u003e\n","source_ref":"refs/heads/topic","target_ref":"refs/heads/main"}`
		var saved []byte
		var err error
		if call.name == "open" {
			saved, err = CheckOpen("acme", "app", openRequest())
		} else {
			path += "/" + pullID + "/versions"
			body = `{"version_id":"` + activeA + `"}`
			saved, err = CheckRefresh("acme", "app", refreshRequest())
		}
		if err != nil || string(saved) != body {
			t.Fatalf("checked %s, %v, want %s", saved, err, body)
		}
		sends := 0
		f := forgeWith(t, func(r *http.Request) (*http.Response, error) {
			sends++
			b, err := io.ReadAll(r.Body)
			if err != nil || !bytes.Equal(b, saved) || r.Method != http.MethodPost || r.URL.RequestURI() != path || r.GetBody != nil {
				t.Errorf("%s %s body %s, %v", r.Method, r.URL, b, err)
			}
			if r.Header.Get("Authorization") != "Bearer "+forgeToken || r.Header.Get("Content-Type") != "application/json" ||
				r.Header.Get("Idempotency-Key") != call.name || r.Header.Get("Margit-Write-Intent") != checkedValue {
				t.Error("wrong write headers")
			}
			resp := pullResponse(reply)
			resp.StatusCode = http.StatusCreated
			return resp, nil
		})
		if err := call.send(t.Context(), f); err != nil || sends != 1 {
			t.Errorf("%s: %v, %d sends", call.name, err, sends)
		}
	}
	r := openRequest()
	r.Description = ""
	if b, err := CheckOpen("acme", "app", r); err != nil || bytes.Contains(b, []byte("description")) {
		t.Errorf("empty description: %s, %v", b, err)
	}
}

func TestOpenRefreshInvalid(t *testing.T) {
	f := forgeWith(t, func(*http.Request) (*http.Response, error) { t.Fatal("sent invalid request"); return nil, nil })
	check := func(org string, r OpenRequest, want error) {
		t.Helper()
		if b, err := CheckOpen(org, "app", r); b != nil || !errors.Is(err, want) {
			t.Errorf("open preflight got bytes or error %v", err)
		}
		if p, err := f.OpenPullRequest(t.Context(), org, "app", r); p != nil || !errors.Is(err, want) || errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("open got result or error %v", err)
		}
	}
	check("api", openRequest(), ErrName)
	for _, change := range []func(*OpenRequest){
		func(r *OpenRequest) { r.RepositoryID = "" },
		func(r *OpenRequest) { r.Title = "" },
		func(r *OpenRequest) { r.Title = "a\x00" },
		func(r *OpenRequest) { r.Title = "\xff" },
		func(r *OpenRequest) { r.Title = strings.Repeat("ø", 257) },
		func(r *OpenRequest) { r.Description = "x\x00" },
		func(r *OpenRequest) { r.Description = "\xff" },
		func(r *OpenRequest) { r.SourceRef = r.TargetRef },
		func(r *OpenRequest) { r.TargetRef = "refs/tags/main" },
		func(r *OpenRequest) { r.Intent = checkedValue[:63] + "=" },
		func(r *OpenRequest) { r.IdempotencyKey = "a b" },
	} {
		r := openRequest()
		change(&r)
		check("acme", r, ErrForgeRequest)
	}
	for _, suffix := range []string{"", "a\x00", "\xff", "a/../b", "x.lock", "a b", "a//b", "x@{y", strings.Repeat("ø", 495)} {
		r := openRequest()
		r.SourceRef = branchPrefix + suffix
		check("acme", r, ErrForgeRequest)
	}
	r := openRequest()
	r.Title = strings.Repeat("🦊", 256)
	r.TargetRef = branchPrefix + strings.Repeat("ø", 494) + "z"
	b, err := CheckOpen("acme", "app", r)
	if err != nil || len(r.TargetRef) != 1000 {
		t.Fatal("valid multibyte title or ref rejected", err)
	}
	r.Description += strings.Repeat("x", (16<<10)-len(b)-6) + "&"
	if b, err := CheckOpen("acme", "app", r); err != nil || len(b) != 16<<10 {
		t.Fatalf("limit: %d bytes, %v", len(b), err)
	}
	r.Description += "x"
	check("acme", r, ErrForgeRequest)

	for _, change := range []func(*RefreshRequest){
		func(r *RefreshRequest) { r.RepositoryID = "" },
		func(r *RefreshRequest) { r.PullRequestID = "../" + pullID },
		func(r *RefreshRequest) { r.VersionID = "8" + activeA[1:] },
		func(r *RefreshRequest) { r.Intent = "" },
		func(r *RefreshRequest) { r.IdempotencyKey = strings.Repeat("x", 256) },
	} {
		r := refreshRequest()
		change(&r)
		if b, err := CheckRefresh("acme", "app", r); b != nil || !errors.Is(err, ErrForgeRequest) {
			t.Errorf("refresh preflight got bytes or error %v", err)
		}
		if p, err := f.RefreshPullRequest(t.Context(), "acme", "app", r); p != nil || !errors.Is(err, ErrForgeRequest) || errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("refresh got result or error %v", err)
		}
	}
}

func TestOpenRefreshOutcomes(t *testing.T) {
	const refused = `{"message":"storage refused to register the version, so a new request needs a new Idempotency-Key"}`
	const login = `{"message":"another login of this account started the request, and only that login can finish it"}`
	const superseded = `{"message":"the pull request was closed, merged or refreshed before the new version was published"}`
	item, _ := openFields()
	for _, tt := range []struct {
		status              int
		reply               string
		openErr, refreshErr error
	}{
		{409, refused, ErrRegistrationRefused, ErrRegistrationRefused},
		{409, login, ErrOriginalLoginRequired, ErrOriginalLoginRequired},
		{409, superseded, ErrOutcomeUnknown, ErrRefreshSuperseded},
		{409, `{"message":"intent value is stale"}`, ErrWriteIntentStale, ErrWriteIntentStale},
		{409, `{"message":"the Idempotency-Key was used for another request"}`, ErrIdempotencyKeyReused, ErrIdempotencyKeyReused},
		{409, `{"message":"the pull request is already closed"}`, ErrOutcomeUnknown, ErrPullClosed},
		{409, `{"message":"the pull request is already merged"}`, ErrOutcomeUnknown, ErrPullMerged},
		{409, `{"message":"version_id is not the current version of the pull request"}`, ErrOutcomeUnknown, ErrVersionChanged},
		{409, `{"message":"a merge of the pull request is pending"}`, ErrOutcomeUnknown, ErrMergePending},
		{409, `{"message":"the pull request is closed"}`, ErrOutcomeUnknown, ErrOutcomeUnknown},
		{409, `{"extra":true,` + refused[1:], ErrOutcomeUnknown, ErrOutcomeUnknown},
		{409, `{"message":"other",` + superseded[1:], ErrOutcomeUnknown, ErrOutcomeUnknown},
		{409, login + "{}", ErrOutcomeUnknown, ErrOutcomeUnknown},
		{422, refused, ErrOutcomeUnknown, ErrOutcomeUnknown},
		{422, `{"message":"no common ancestor"}`, ErrOutcomeUnknown, ErrOutcomeUnknown},
		{503, login, ErrOutcomeUnknown, ErrOutcomeUnknown},
		{403, `{"message":"` + forgeToken + `"}`, ErrOutcomeUnknown, ErrOutcomeUnknown},
		{200, checkJSON(t, item), ErrOutcomeUnknown, ErrOutcomeUnknown},
	} {
		for _, call := range openRefreshCalls() {
			want := tt.openErr
			if call.name == "refresh" {
				want = tt.refreshErr
			}
			f := forgeWith(t, func(*http.Request) (*http.Response, error) {
				resp := pullResponse(tt.reply)
				resp.StatusCode = tt.status
				resp.Header.Set("X-Request-Id", activeA)
				return resp, nil
			})
			err := call.send(t.Context(), f)
			e, ok := errors.AsType[*Error](err)
			pending := errors.Is(want, ErrOriginalLoginRequired) || errors.Is(want, ErrMergePending)
			if !errors.Is(err, want) || errors.Is(err, ErrOutcomeUnknown) != (pending || errors.Is(want, ErrOutcomeUnknown)) ||
				errors.Is(err, ErrOriginalLoginRequired) != errors.Is(want, ErrOriginalLoginRequired) || errors.Is(err, ErrMergePending) != errors.Is(want, ErrMergePending) ||
				!ok || *e != (Error{StatusCode: tt.status, Message: http.StatusText(tt.status)}) || strings.Contains(err.Error(), forgeToken) {
				t.Errorf("%s %d %q: %v, want %v", call.name, tt.status, tt.reply, err, want)
			}
		}
	}
}

func TestOpenRefreshReplies(t *testing.T) {
	check := func(reply string, openOK, refreshOK bool) {
		t.Helper()
		verify := func(name string, ok bool, p *PullRequest, err error) {
			t.Helper()
			if (p != nil) != ok || (err == nil) != ok || errors.Is(err, ErrOutcomeUnknown) == ok {
				t.Errorf("%s %.120q: got %+v, %v, want success %t", name, reply, p, err, ok)
			}
		}
		p, err := openAnswer(201, []byte(reply), openRequest())
		verify("open", openOK, p, err)
		p, err = refreshAnswer(201, []byte(reply), refreshRequest())
		verify("refresh", refreshOK, p, err)
	}
	for key, value := range map[string]any{"state": "closed", "repository_id": activeA, "extra": false, "description": nil, "id": "bad"} {
		item, _ := openFields()
		item[key] = value
		check(checkJSON(t, item), false, false)
	}
	item, v := openFields()
	b := checkJSON(t, item)
	check(b, true, true)
	check(b+strings.Repeat(" ", pullViewLimit+1-len(b)), false, false)
	v["outdated"] = nil
	check(checkJSON(t, item), false, false)
	delete(v, "outdated")
	v["id"] = activeA
	check(checkJSON(t, item), true, false)
	v["id"] = activeB
	item["id"] = pullOlder
	check(checkJSON(t, item), true, false)
	for key, value := range map[string]any{"title": "other", "description": "", "source_ref": "refs/heads/new", "target_ref": "refs/heads/new"} {
		item, v := openFields()
		if strings.HasSuffix(key, "_ref") {
			v[key] = value
		} else {
			item[key] = value
		}
		check(checkJSON(t, item), false, true)
	}
	item, v = changedFields()
	item["state"] = "open"
	check(checkJSON(t, item), true, true)
	v["source_ref"] = "refs/heads/bad..name"
	check(checkJSON(t, item), false, false)
}

func FuzzOpenRefreshAnswer(f *testing.F) {
	item, _ := openFields()
	f.Add(201, checkJSON(f, item))
	f.Add(201, `{"version":null}`)
	f.Add(409, `{"message":"storage refused to register the version, so a new request needs a new Idempotency-Key"}`)
	f.Fuzz(func(t *testing.T, status int, body string) {
		for _, refresh := range []bool{false, true} {
			var p *PullRequest
			var err error
			if refresh {
				p, err = refreshAnswer(status, []byte(body), refreshRequest())
			} else {
				p, err = openAnswer(status, []byte(body), openRequest())
			}
			if err != nil {
				if p != nil || strings.Contains(err.Error(), forgeToken) {
					t.Error("exposed data on error")
				}
				continue
			}
			if status != 201 || p == nil || p.RepositoryID != activeRepo || p.Description == nil || p.State != "open" || p.Version.Outdated != nil || p.Version.PullComparison != nil ||
				refresh && (p.ID != pullID || p.Version.ID == activeA) || !refresh && (p.Title != openRequest().Title || p.Version.SourceRef != openRequest().SourceRef || p.Version.TargetRef != openRequest().TargetRef) {
				t.Error("accepted a malformed publication")
			}
		}
	})
}
