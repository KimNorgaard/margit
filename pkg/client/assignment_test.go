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

const assignedJSON = `{"handle":"private_reviewer-1"}`

func assignmentRequest() AssignmentRequest {
	return AssignmentRequest{PullRequestID: pullID, Handle: "private_reviewer-1", Intent: checkedValue, IdempotencyKey: "key-1"}
}

func assignmentCalls() []forgeCall {
	return []forgeCall{
		{"assign", http.MethodPost, http.StatusCreated, assignedJSON, func(ctx context.Context, f *Forge) error {
			_, err := f.AssignReviewer(ctx, "acme", "app", assignmentRequest())
			return err
		}},
		{"unassign", http.MethodDelete, http.StatusNoContent, "", func(ctx context.Context, f *Forge) error {
			return f.RemoveReviewer(ctx, "acme", "app", assignmentRequest())
		}},
	}
}

func TestAssignmentRequests(t *testing.T) {
	for _, handle := range []string{"-", assignmentRequest().Handle, strings.Repeat("_", 64)} {
		for _, status := range []int{200, 201, 204} {
			r := assignmentRequest()
			r.Handle = handle
			remove := status == 204
			path := pullsPath + "/" + pullID + "/reviewers"
			method, body := http.MethodPost, `{"handle":"`+handle+`"}`
			reply := body
			if remove {
				path += "/" + handle
				method, body, reply = http.MethodDelete, "{}", ""
			}
			saved, err := CheckAssignment("acme", "app", r, remove)
			if err != nil || string(saved) != body {
				t.Fatalf("checked body %s, %v, want %s", saved, err, body)
			}
			var req *http.Request
			f := forgeWith(t, func(request *http.Request) (*http.Response, error) {
				if req != nil {
					t.Fatal("sent more than once")
				}
				req = request
				resp := pullResponse(reply)
				resp.StatusCode = status
				return resp, nil
			})
			if remove {
				err = f.RemoveReviewer(t.Context(), "acme", "app", r)
			} else {
				var got *Assignment
				got, err = f.AssignReviewer(t.Context(), "acme", "app", r)
				if got == nil || got.Handle != handle || got.Created != (status == 201) {
					t.Errorf("status %d: %+v", status, got)
				}
			}
			if err != nil || req == nil {
				t.Fatalf("status %d: %v", status, err)
			}
			b, err := io.ReadAll(req.Body)
			if err != nil || !bytes.Equal(b, saved) || req.Method != method || req.URL.RequestURI() != path || req.GetBody != nil {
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
			if f.api.writeIntent != "" || f.api.writeKey != "" {
				t.Error("saved write headers on shared client")
			}
		}
	}
}

func TestAssignmentInvalid(t *testing.T) {
	f := forgeWith(t, func(*http.Request) (*http.Response, error) {
		t.Fatal("sent invalid request")
		return nil, nil
	})
	check := func(org, repo string, r AssignmentRequest, want error) {
		t.Helper()
		for _, remove := range []bool{false, true} {
			if b, err := CheckAssignment(org, repo, r, remove); b != nil || !errors.Is(err, want) {
				t.Errorf("preflight got bytes or error %v, want %v", err, want)
			}
		}
		if got, err := f.AssignReviewer(t.Context(), org, repo, r); got != nil || !errors.Is(err, want) || errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("assign got result or error %v, want %v", err, want)
		}
		if err := f.RemoveReviewer(t.Context(), org, repo, r); !errors.Is(err, want) || errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("remove got %v, want %v", err, want)
		}
	}
	check("api", "app", assignmentRequest(), ErrName)
	check("acme", "../app", assignmentRequest(), ErrName)
	for _, handle := range []string{"", "A", "@bob", "..", "a/b", "%2f", "b?", `"`, "a\n", "ä", "\xff", strings.Repeat("x", 65)} {
		r := assignmentRequest()
		r.Handle = handle
		check("acme", "app", r, ErrForgeRequest)
	}
	for _, change := range []func(*AssignmentRequest){
		func(r *AssignmentRequest) { r.PullRequestID = "../" + pullID },
		func(r *AssignmentRequest) { r.Intent = checkedValue[:63] + "=" },
		func(r *AssignmentRequest) { r.IdempotencyKey = "" },
		func(r *AssignmentRequest) { r.IdempotencyKey = "a b" },
		func(r *AssignmentRequest) { r.IdempotencyKey = strings.Repeat("k", 256) },
	} {
		r := assignmentRequest()
		change(&r)
		check("acme", "app", r, ErrForgeRequest)
	}
}

func TestAssignmentOutcomes(t *testing.T) {
	const pending = `{"message":"a merge of the pull request is pending"}`
	const unavailable = `{"message":"nobody with this handle can be assigned"}`
	for _, tt := range []struct {
		status int
		reply  string
		want   error
	}{
		{409, `{"message":"intent value is stale"}`, ErrWriteIntentStale},
		{409, `{"message":"the Idempotency-Key was used for another request"}`, ErrIdempotencyKeyReused},
		{409, `{"message":"the pull request is closed"}`, ErrPullClosed},
		{409, `{"message":"the pull request is already merged"}`, ErrPullMerged},
		{409, pending, ErrMergePending},
		{422, unavailable, ErrReviewerUnavailable},
		{409, unavailable, ErrOutcomeUnknown},
		{422, pending, ErrOutcomeUnknown},
		{409, `{"message":"the pull request is already closed"}`, ErrOutcomeUnknown},
		{409, `{"message":"another",` + pending[1:], ErrOutcomeUnknown},
		{409, `{"x":true,` + pending[1:], ErrOutcomeUnknown},
		{409, pending + "{}", ErrOutcomeUnknown},
		{409, pending + strings.Repeat(" ", pullViewLimit), ErrOutcomeUnknown},
		{404, `{"message":"reviewer not assigned"}`, ErrOutcomeUnknown},
		{403, `{"message":"` + forgeToken + checkedValue + `"}`, ErrOutcomeUnknown},
		{503, assignedJSON, ErrOutcomeUnknown},
		{204, " ", ErrOutcomeUnknown},
		{200, `{"handle":"another"}`, ErrOutcomeUnknown},
		{201, `{"handle":null}`, ErrOutcomeUnknown},
		{201, `{}`, ErrOutcomeUnknown},
		{201, `{"handle":"other",` + assignedJSON[1:], ErrOutcomeUnknown},
		{201, `{"created":true,` + assignedJSON[1:], ErrOutcomeUnknown},
		{201, assignedJSON + "{}", ErrOutcomeUnknown},
		{201, assignedJSON + strings.Repeat(" ", pullViewLimit), ErrOutcomeUnknown},
	} {
		for _, call := range assignmentCalls() {
			want := tt.want
			if call.method == http.MethodDelete && errors.Is(want, ErrReviewerUnavailable) {
				want = ErrOutcomeUnknown
			}
			f := forgeWith(t, func(*http.Request) (*http.Response, error) {
				resp := pullResponse(tt.reply)
				resp.StatusCode = tt.status
				resp.Header.Set("X-Request-Id", activeA)
				return resp, nil
			})
			err := call.send(t.Context(), f)
			e, ok := errors.AsType[*Error](err)
			unknown := errors.Is(want, ErrMergePending) || errors.Is(want, ErrOutcomeUnknown)
			if !errors.Is(err, want) || errors.Is(err, ErrOutcomeUnknown) != unknown || errors.Is(err, ErrMergePending) != errors.Is(want, ErrMergePending) ||
				!ok || *e != (Error{StatusCode: tt.status, Message: http.StatusText(tt.status)}) ||
				strings.Contains(err.Error(), forgeToken) || strings.Contains(err.Error(), assignmentRequest().Handle) {
				t.Errorf("%s %d with %.80q: got %v, want %v", call.name, tt.status, tt.reply, err, want)
			}
		}
	}
}

func FuzzAssignmentAnswer(f *testing.F) {
	f.Add(201, assignedJSON)
	f.Add(204, " ")
	f.Add(201, `{"handle":"wrong"}`)
	f.Add(200, assignedJSON)
	f.Add(204, "")
	f.Add(409, `{"message":"the pull request is closed"}`)
	f.Add(422, `{"message":"nobody with this handle can be assigned"}`)
	f.Fuzz(func(t *testing.T, status int, body string) {
		handle := assignmentRequest().Handle
		for _, remove := range []bool{false, true} {
			got, err := assignmentAnswer(status, []byte(body), handle, remove)
			if err != nil {
				if got != nil || strings.Contains(err.Error(), handle) {
					t.Error("exposed data on error")
				}
				continue
			}
			if remove {
				if got != nil || status != 204 || body != "" {
					t.Error("accepted a malformed removal")
				}
				continue
			}
			var fields map[string]string
			if status != 200 && status != 201 || got == nil || got.Handle != handle || got.Created != (status == 201) ||
				json.Unmarshal([]byte(body), &fields) != nil || len(fields) != 1 || fields["handle"] != handle {
				t.Error("accepted a malformed assignment")
			}
		}
	})
}
