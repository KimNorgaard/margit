package client

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func mergeRequest() MergeRequest {
	return MergeRequest{RepositoryID: activeRepo, PullRequestID: pullID, VersionID: activeB, Intent: checkedValue, IdempotencyKey: "merge"}
}

func mergeCall() forgeCall {
	return forgeCall{name: "merge", method: http.MethodPost, send: func(ctx context.Context, f *Forge) error {
		_, err := f.MergePullRequest(ctx, "acme", "app", mergeRequest())
		return err
	}}
}

func mergedFields() (item, version map[string]any) {
	item, version = changedFields()
	item["state"], item["independent_review_eligible"] = "merged", true
	version["target_oid"] = version["merge_base_oid"]
	return item, version
}

func TestMergePullRequest(t *testing.T) {
	r := mergeRequest()
	saved, err := CheckMerge("acme", "app", r)
	if err != nil || string(saved) != `{"version_id":"`+activeB+`"}` {
		t.Fatalf("checked %s, %v", saved, err)
	}
	item, _ := mergedFields()
	sends := 0
	f := forgeWith(t, func(req *http.Request) (*http.Response, error) {
		sends++
		b, err := io.ReadAll(req.Body)
		if err != nil || !bytes.Equal(b, saved) || req.Method != http.MethodPost || req.URL.RequestURI() != pullsPath+"/"+pullID+"/merge" || req.GetBody != nil {
			t.Errorf("%s %s body %s, %v", req.Method, req.URL, b, err)
		}
		if req.Header.Get("Authorization") != "Bearer "+forgeToken || req.Header.Get("Content-Type") != "application/json" ||
			req.Header.Get("Idempotency-Key") != r.IdempotencyKey || req.Header.Get("Margit-Write-Intent") != r.Intent {
			t.Error("wrong write headers")
		}
		return pullResponse(checkJSON(t, item)), nil
	})
	p, err := f.MergePullRequest(t.Context(), "acme", "app", r)
	if err != nil || p == nil || sends != 1 {
		t.Fatalf("merge: %+v, %v after %d sends", p, err, sends)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(checkJSON(t, p)), &got); err != nil || !reflect.DeepEqual(got, item) {
		t.Errorf("output %+v, %v, want %+v", got, err, item)
	}
}

func TestMergeInvalid(t *testing.T) {
	f := forgeWith(t, func(*http.Request) (*http.Response, error) {
		t.Fatal("sent invalid request")
		return nil, nil
	})
	check := func(org, repo string, r MergeRequest, want error) {
		t.Helper()
		if b, err := CheckMerge(org, repo, r); b != nil || !errors.Is(err, want) {
			t.Errorf("preflight got bytes or error %v", err)
		}
		if p, err := f.MergePullRequest(t.Context(), org, repo, r); p != nil || !errors.Is(err, want) || errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("merge got result or error %v", err)
		}
	}
	check("api", "app", mergeRequest(), ErrName)
	check("acme", "../app", mergeRequest(), ErrName)
	for _, change := range []func(*MergeRequest){
		func(r *MergeRequest) { r.RepositoryID = "" },
		func(r *MergeRequest) { r.PullRequestID = "../" + pullID },
		func(r *MergeRequest) { r.VersionID = "8" + activeB[1:] },
		func(r *MergeRequest) { r.Intent = checkedValue[:63] + "=" },
		func(r *MergeRequest) { r.IdempotencyKey = "x y" },
		func(r *MergeRequest) { r.IdempotencyKey = strings.Repeat("x", 256) },
	} {
		r := mergeRequest()
		change(&r)
		check("acme", "app", r, ErrForgeRequest)
	}
}

const mergeCanceledJSON = `{"message":"the merge was canceled, so a new merge needs a new Idempotency-Key"}`

func TestMergeOutcomes(t *testing.T) {
	const pending = `{"message":"a merge of the pull request is pending"}`
	const unregistered = `{"message":"the version isn't registered in storage, so it can't be merged"}`
	const unconfirmed = `{"message":"storage doesn't confirm the registration of the version, so it can't be merged now"}`
	item, _ := mergedFields()
	for _, tt := range []struct {
		status int
		reply  string
		want   error
	}{
		{409, `{"message":"intent value is stale"}`, ErrWriteIntentStale},
		{409, `{"message":"the Idempotency-Key was used for another request"}`, ErrIdempotencyKeyReused},
		{409, `{"message":"the pull request is already closed"}`, ErrPullClosed},
		{409, `{"message":"the pull request is already merged"}`, ErrPullMerged},
		{409, `{"message":"version_id is not the current version of the pull request"}`, ErrVersionChanged},
		{409, pending, ErrOtherMergePending},
		{409, mergeCanceledJSON, ErrMergeCanceled},
		{409, unconfirmed, ErrRegistrationUnconfirmed},
		{422, unregistered, ErrVersionUnregistered},
		{422, `{"message":"the values of this merge are too large for storage"}`, ErrMergeTooLarge},
		{503, `{"message":"the merge is pending, so send the same request again later"}`, ErrOutcomeUnknown},
		{503, pending, ErrOutcomeUnknown},
		{409, unregistered, ErrOutcomeUnknown},
		{422, unconfirmed, ErrOutcomeUnknown},
		{422, mergeCanceledJSON, ErrOutcomeUnknown},
		{409, `{"message":"the pull request is closed"}`, ErrOutcomeUnknown},
		{409, `{"extra":true,` + mergeCanceledJSON[1:], ErrOutcomeUnknown},
		{409, `{"message":"other",` + mergeCanceledJSON[1:], ErrOutcomeUnknown},
		{409, mergeCanceledJSON + "{}", ErrOutcomeUnknown},
		{409, mergeCanceledJSON + strings.Repeat(" ", pullViewLimit), ErrOutcomeUnknown},
		{403, `{"message":"` + forgeToken + checkedValue + `"}`, ErrOutcomeUnknown},
		{404, "", ErrOutcomeUnknown},
		{201, checkJSON(t, item), ErrOutcomeUnknown},
	} {
		f := forgeWith(t, func(*http.Request) (*http.Response, error) {
			resp := pullResponse(tt.reply)
			resp.StatusCode = tt.status
			resp.Header.Set("X-Request-Id", activeA)
			return resp, nil
		})
		p, err := f.MergePullRequest(t.Context(), "acme", "app", mergeRequest())
		e, ok := errors.AsType[*Error](err)
		if p != nil || !errors.Is(err, tt.want) || errors.Is(err, ErrOutcomeUnknown) != errors.Is(tt.want, ErrOutcomeUnknown) || errors.Is(err, ErrMergePending) ||
			!ok || *e != (Error{StatusCode: tt.status, Message: http.StatusText(tt.status)}) || strings.Contains(err.Error(), forgeToken) {
			t.Errorf("%d %.120q: %v, want %v", tt.status, tt.reply, err, tt.want)
		}
	}
}

func TestMergeReplies(t *testing.T) {
	bad := func(reply string) {
		t.Helper()
		if p, err := mergeAnswer(200, []byte(reply), mergeRequest()); p != nil || !errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("accepted %.120q: %+v, %v", reply, p, err)
		}
	}
	for key, value := range map[string]any{"independent_review_eligible": false, "id": activeB, "repository_id": activeA, "description": nil, "extra": false} {
		item, _ := mergedFields()
		item[key] = value
		bad(checkJSON(t, item))
	}
	for _, state := range []string{"merging", "closed", "open"} {
		item, _ := mergedFields()
		item["state"] = state
		bad(checkJSON(t, item))
	}
	for key, value := range map[string]any{
		"id": activeA, "source_ref": "refs/heads/bad..name", "target_ref": "refs/heads/bad.lock",
		"source_oid": strings.Repeat("c", 40), "merge_base_oid": strings.Repeat("d", 40), "outdated": nil, "source_moved": false,
	} {
		item, v := mergedFields()
		v[key] = value
		bad(checkJSON(t, item))
	}
	item, _ := mergedFields()
	body := checkJSON(t, item)
	bad(body + "{}")
	bad(body + strings.Repeat(" ", pullViewLimit+1-len(body)))
}

func FuzzMergeAnswer(f *testing.F) {
	item, _ := mergedFields()
	f.Add(200, checkJSON(f, item))
	f.Add(409, mergeCanceledJSON)
	f.Add(503, `{"message":"the merge is pending, so send the same request again later"}`)
	f.Fuzz(func(t *testing.T, status int, body string) {
		r := mergeRequest()
		p, err := mergeAnswer(status, []byte(body), r)
		if err != nil {
			if p != nil || strings.Contains(err.Error(), forgeToken) || errors.Is(err, ErrMergePending) {
				t.Error("wrong merge refusal")
			}
			if errors.Is(err, ErrMergeCanceled) {
				var fields map[string]string
				if status != 409 || json.Unmarshal([]byte(body), &fields) != nil || len(fields) != 1 || fields["message"] != "the merge was canceled, so a new merge needs a new Idempotency-Key" {
					t.Error("recognized a malformed cancellation")
				}
			}
			return
		}
		if status != 200 || p == nil || p.RepositoryID != r.RepositoryID || p.ID != r.PullRequestID || p.Version.ID != r.VersionID ||
			p.State != "merged" || !p.IndependentReviewEligible || p.Version.TargetOID != p.Version.MergeBaseOID || p.Version.TargetOID == p.Version.SourceOID ||
			p.Description == nil || p.Version.Outdated != nil || p.Version.PullComparison != nil {
			t.Error("accepted a malformed merge")
		}
	})
}
