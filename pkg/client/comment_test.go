package client

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

const commentAnswerJSON = `{"id":"` + activeA + `","body":"Why?","created_at":"` + forgeExpires + `"}`

func commentRequest() CommentRequest {
	return CommentRequest{
		PullRequestID: pullID, VersionID: activeB, Body: "Why?",
		Intent: checkedValue, IdempotencyKey: "key-1",
	}
}

func commentCall() forgeCall {
	return forgeCall{"comment", http.MethodPost, http.StatusCreated, commentAnswerJSON, func(ctx context.Context, f *Forge) error {
		_, err := f.AddComment(ctx, "acme", "app", commentRequest())
		return err
	}}
}

func TestAddComment(t *testing.T) {
	for _, parent := range []string{"", pullOlder} {
		r := commentRequest()
		r.ParentID, r.IdempotencyKey = parent, strings.Repeat("x", 255)
		r.Body = "見て <&>\r\n"
		body := `{"version_id":"` + activeB + `","body":"見て \u003c\u0026\u003e\r\n"`
		if parent != "" {
			body += `,"parent_id":"` + parent + `"`
		}
		body += "}"
		saved, err := CheckComment("acme", "app", r)
		if err != nil || string(saved) != body {
			t.Fatalf("checked body %s, %v, want %s", saved, err, body)
		}

		want := Comment{ID: activeA, CreatedAt: forgeExpires, Body: r.Body, ParentID: parent}
		reply, err := json.Marshal(want)
		if err != nil {
			t.Fatal(err)
		}
		c, reqs := serveActive(t, http.StatusCreated, string(reply))
		f := forgeOf(t, c)
		got, err := f.AddComment(t.Context(), "acme", "app", r)
		if err != nil || got == nil || *got != want || len(*reqs) != 1 {
			t.Fatalf("comment %+v, %v, %d sends", got, err, len(*reqs))
		}
		req := (*reqs)[0]
		b, err := io.ReadAll(req.Body)
		if err != nil || !bytes.Equal(b, saved) || req.Method != http.MethodPost || req.URL.RequestURI() != pullsPath+"/"+pullID+"/comments" {
			t.Errorf("%s %s body %s, %v", req.Method, req.URL, b, err)
		}
		for name, value := range map[string]string{
			"Authorization": "Bearer " + forgeToken, "Content-Type": "application/json", "Accept": "application/json",
			"Idempotency-Key": r.IdempotencyKey, "Margit-Write-Intent": r.Intent,
		} {
			if !slices.Equal(req.Header.Values(name), []string{value}) {
				t.Errorf("wrong %s", name)
			}
		}
		for _, name := range []string{"Cookie", "Margit-Expected-Account-ID", "Margit-Expected-Repository-ID", "Margit-Reviewer-Consent", "Margit-Reviewer-Client", "Margit-Forge-Client"} {
			if len(req.Header.Values(name)) != 0 {
				t.Errorf("unexpected %s", name)
			}
		}
	}
}

func TestCommentInvalid(t *testing.T) {
	f := forgeWith(t, func(*http.Request) (*http.Response, error) {
		t.Fatal("sent invalid request")
		return nil, nil
	})
	check := func(org, repo string, r CommentRequest, want error) {
		t.Helper()
		if b, err := CheckComment(org, repo, r); b != nil || !errors.Is(err, want) {
			t.Errorf("preflight got bytes or error %v, want %v", err, want)
		}
		if got, err := f.AddComment(t.Context(), org, repo, r); got != nil || !errors.Is(err, want) || errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("send got comment or error %v, want %v", err, want)
		}
	}
	check("api", "app", commentRequest(), ErrName)
	check("acme", "../app", commentRequest(), ErrName)
	for _, change := range []func(*CommentRequest){
		func(r *CommentRequest) { r.PullRequestID = "../" + pullID },
		func(r *CommentRequest) { r.VersionID = strings.ToLower(activeB) },
		func(r *CommentRequest) { r.ParentID = "8" + activeA[1:] },
		func(r *CommentRequest) { r.Body = "" },
		func(r *CommentRequest) { r.Body = "x\x00" },
		func(r *CommentRequest) { r.Body = "\xff" },
		func(r *CommentRequest) { r.Intent = checkedValue[:63] + "=" },
		func(r *CommentRequest) { r.IdempotencyKey = "" },
		func(r *CommentRequest) { r.IdempotencyKey = "a b" },
		func(r *CommentRequest) { r.IdempotencyKey = strings.Repeat("k", 256) },
	} {
		r := commentRequest()
		change(&r)
		check("acme", "app", r, ErrForgeRequest)
	}
	r := commentRequest()
	b, err := CheckComment("acme", "app", r)
	if err != nil {
		t.Fatal(err)
	}
	r.Body += strings.Repeat("x", (16<<10)-len(b)-2) + "\n"
	if b, err := CheckComment("acme", "app", r); err != nil || len(b) != 16<<10 {
		t.Fatalf("limit: %d bytes, %v", len(b), err)
	}
	r.Body += "x"
	check("acme", "app", r, ErrForgeRequest)
}

func TestCommentOutcomes(t *testing.T) {
	const stale = `{"message":"intent value is stale"}`
	const reused = `{"message":"the Idempotency-Key was used for another request"}`
	for _, tt := range []struct {
		status int
		reply  string
		want   error
	}{
		{409, stale, ErrWriteIntentStale},
		{409, reused, ErrIdempotencyKeyReused},
		{409, `{"message":"the pull request is already closed"}`, ErrOutcomeUnknown},
		{409, `{"message":"intent value is stale "}`, ErrOutcomeUnknown},
		{409, `{"message":"other",` + stale[1:], ErrOutcomeUnknown},
		{409, `{"extra":false,` + stale[1:], ErrOutcomeUnknown},
		{409, stale + "{}", ErrOutcomeUnknown},
		{409, stale + strings.Repeat(" ", pullViewLimit), ErrOutcomeUnknown},
		{401, stale, ErrOutcomeUnknown},
		{403, reused, ErrOutcomeUnknown},
		{404, `{"message":"pull request or version not found"}`, ErrOutcomeUnknown},
		{422, stale, ErrOutcomeUnknown},
		{429, "", ErrOutcomeUnknown},
		{503, `{"message":"` + forgeToken + checkedValue + `"}`, ErrOutcomeUnknown},
		{200, commentAnswerJSON, ErrOutcomeUnknown},
		{201, commentAnswerJSON + "{}", ErrOutcomeUnknown},
		{201, `{"id":"` + activeA + `","created_at":"` + forgeExpires + `"}`, ErrOutcomeUnknown},
		{201, strings.Replace(commentAnswerJSON, `"Why?"`, "null", 1), ErrOutcomeUnknown},
		{201, `{"body":"Why?",` + commentAnswerJSON[1:], ErrOutcomeUnknown},
		{201, `{"parent_id":null,` + commentAnswerJSON[1:], ErrOutcomeUnknown},
		{201, `{"parent_id":"",` + commentAnswerJSON[1:], ErrOutcomeUnknown},
		{201, `{"account_id":"` + activeA + `",` + commentAnswerJSON[1:], ErrOutcomeUnknown},
		{201, strings.Replace(commentAnswerJSON, activeA, "invalid", 1), ErrOutcomeUnknown},
		{201, strings.Replace(commentAnswerJSON, forgeExpires, "tomorrow", 1), ErrOutcomeUnknown},
		{201, strings.Replace(commentAnswerJSON, "Why?", forgeToken, 1), ErrOutcomeUnknown},
		{201, commentAnswerJSON + strings.Repeat(" ", pullViewLimit+1-len(commentAnswerJSON)), ErrOutcomeUnknown},
	} {
		calls := 0
		f := forgeWith(t, func(*http.Request) (*http.Response, error) {
			calls++
			resp := pullResponse(tt.reply)
			resp.StatusCode = tt.status
			resp.Header.Set("X-Request-Id", activeA)
			return resp, nil
		})
		got, err := f.AddComment(t.Context(), "acme", "app", commentRequest())
		e, ok := errors.AsType[*Error](err)
		if got != nil || calls != 1 || !errors.Is(err, tt.want) || errors.Is(err, ErrOutcomeUnknown) != errors.Is(tt.want, ErrOutcomeUnknown) ||
			!ok || *e != (Error{StatusCode: tt.status, Message: http.StatusText(tt.status)}) || strings.Contains(err.Error(), forgeToken) {
			t.Errorf("status %d with %.80q: got %+v, %v, want only %v", tt.status, tt.reply, got, err, tt.want)
		}
	}
}

func TestCommentAnswer(t *testing.T) {
	r := commentRequest()
	if _, err := commentAnswer(201, []byte(commentAnswerJSON+strings.Repeat(" ", pullViewLimit-len(commentAnswerJSON))), r); err != nil {
		t.Fatal(err)
	}
	r.ParentID = pullOlder
	for _, reply := range []string{commentAnswerJSON, `{"parent_id":"` + activeB + `",` + commentAnswerJSON[1:]} {
		if got, err := commentAnswer(201, []byte(reply), r); got != nil || !errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("wrong parent: got %+v, %v", got, err)
		}
	}
}

func FuzzCommentAnswer(f *testing.F) {
	f.Add(201, commentAnswerJSON)
	f.Add(409, `{"message":"intent value is stale"}`)
	f.Add(409, `{"message":"the Idempotency-Key was used for another request"}`)
	f.Add(409, `{"message":"`+forgeToken+`"}`)
	f.Fuzz(func(t *testing.T, status int, body string) {
		r := commentRequest()
		got, err := commentAnswer(status, []byte(body), r)
		if err == nil {
			if status != 201 || got == nil || got.Body != r.Body || got.ParentID != "" || !ulidForm.MatchString(got.ID) || !pullTime(got.CreatedAt) {
				t.Error("accepted a malformed comment")
			}
			return
		}
		if got != nil || strings.Contains(err.Error(), forgeToken) {
			t.Error("exposed data on error")
		}
		if !errors.Is(err, ErrOutcomeUnknown) {
			var m map[string]string
			if status != 409 || json.Unmarshal([]byte(body), &m) != nil || len(m) != 1 {
				t.Fatal("recognized a malformed refusal")
			}
			stale := errors.Is(err, ErrWriteIntentStale) && m["message"] == "intent value is stale"
			reused := errors.Is(err, ErrIdempotencyKeyReused) && m["message"] == reusedMessage
			if !stale && !reused {
				t.Error("recognized a different refusal")
			}
		}
	})
}
