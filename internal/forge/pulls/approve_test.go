package pulls

import (
	"encoding/json/v2"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

const approvalJSON = `{
	"latest_withdrawal_seq":0,
	"repository_id":"01JR0000000000000000000000",
	"version_id":"01JV0000000000000000000000",
	"marker":"initial-01JM0000000000000000000000",
	"source_ref_raw":"cmVmcy9oZWFkcy9jYWbpWA==",
	"target_ref_raw":"cmVmcy9oZWFkcy9tYWluWA==",
	"source_oid":"1111111111111111111111111111111111111111",
	"target_oid":"2222222222222222222222222222222222222222",
	"merge_base":"3333333333333333333333333333333333333333"
}`

func approvalPost(t *testing.T, body string) *http.Request {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(body))
	r.SetPathValue("org", "acme")
	r.SetPathValue("repo", "app")
	r.SetPathValue("id", "01JP0000000000000000000000")
	r.Header.Set("Authorization", "Bearer mgt_Yg")
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Idempotency-Key", "first")
	return r
}

func TestReadApproval(t *testing.T) {
	change := func(from, to string) string { return strings.Replace(approvalJSON, from, to, 1) }
	for _, seq := range []uint64{0, math.MaxUint64} {
		body := change(`"latest_withdrawal_seq":0`, `"latest_withdrawal_seq":`+seqText(seq))
		key, a, err := readApproval(approvalPost(t, body))
		if err != nil || key != "first" || a.Request.LatestWithdrawalSeq == nil || *a.Request.LatestWithdrawalSeq != seq ||
			string(a.Request.SourceRefRaw) != "refs/heads/caf\xe9X" || string(a.Request.TargetRefRaw) != "refs/heads/mainX" ||
			a.Request.OperationId != "" || a.ReviewerAccountID != "" {
			t.Fatalf("readApproval: got %q, %+v, %v", key, a, err)
		}
	}
	for name, tt := range map[string]struct {
		body string
		want int
	}{
		"operation": {change("{", `{"operation_id":null,`), http.StatusBadRequest},
		"reviewer":  {change("{", `{"reviewer_account_id":"01JR0000000000000000000000",`), http.StatusBadRequest},
		"duplicate": {change("{", `{"latest_withdrawal_seq":0,`), http.StatusBadRequest},
		"quoted":    {change(":0", `:"0"`), http.StatusBadRequest},
		"negative":  {change(":0", ":-1"), http.StatusBadRequest},
		"fraction":  {change(":0", ":2.0"), http.StatusBadRequest},
		"overflow":  {change(":0", ":18446744073709551616"), http.StatusBadRequest},
		"missing":   {change(`"latest_withdrawal_seq":0,`, ""), http.StatusUnprocessableEntity},
		"null":      {change(":0", ":null"), http.StatusUnprocessableEntity},
		"one":       {change(":0", ":1"), http.StatusUnprocessableEntity},
		"marker":    {change("initial-", "restored-"), http.StatusUnprocessableEntity},
		"zero oid":  {change(strings.Repeat("3", 40), strings.Repeat("0", 40)), http.StatusUnprocessableEntity},
		"version":   {change("01JV", "81JV"), http.StatusUnprocessableEntity},
		"padding":   {change("WA==", "WA"), http.StatusUnprocessableEntity},
		"pad bits":  {change("WA==", "WB=="), http.StatusUnprocessableEntity},
		"newline":   {change("luWA==", `luWA==\n`), http.StatusUnprocessableEntity},
		"too large": {approvalJSON + strings.Repeat(" ", maxBody), http.StatusRequestEntityTooLarge},
	} {
		_, _, err := readApproval(approvalPost(t, tt.body))
		if ref, ok := errors.AsType[*refusal](err); !ok || ref.status != tt.want {
			t.Errorf("%s: got %#v, want %d", name, err, tt.want)
		}
	}
}

func TestReadApprovalKeyAndPath(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*http.Request)
		want   int
	}{
		"key":          {func(r *http.Request) { r.Header.Set("Idempotency-Key", "bad key") }, http.StatusUnprocessableEntity},
		"repository":   {func(r *http.Request) { r.SetPathValue("repo", "app.git") }, http.StatusNotFound},
		"pull request": {func(r *http.Request) { r.SetPathValue("id", "invalid") }, http.StatusNotFound},
	} {
		r := approvalPost(t, approvalJSON)
		tt.change(r)
		_, _, err := readApproval(r)
		if ref, ok := errors.AsType[*refusal](err); !ok || ref.status != tt.want {
			t.Errorf("%s: got %#v, want %d", name, err, tt.want)
		}
	}
}

// A successful decode must preserve every supplied value and add no identity.
func FuzzReadApproval(f *testing.F) {
	for _, body := range []string{
		approvalJSON, "{}", "null", approvalJSON + "{}", strings.Replace(approvalJSON, ":0", ":null", 1),
		strings.Replace(approvalJSON, ":0", ":18446744073709551615", 1),
		strings.Replace(approvalJSON, "WA==", "WB==", 1),
		strings.Replace(approvalJSON, "{", `{"operation_id":"x",`, 1),
	} {
		f.Add(body)
	}
	f.Fuzz(func(t *testing.T, body string) {
		r := approvalPost(t, body)
		key, a, err := readApproval(r)
		if err != nil {
			ref, ok := errors.AsType[*refusal](err)
			if !ok || !utf8.ValidString(ref.message) || ref.status != http.StatusBadRequest &&
				ref.status != http.StatusUnprocessableEntity && ref.status != http.StatusRequestEntityTooLarge {
				t.Fatalf("error %#v", err)
			}
			return
		}
		var sent struct {
			VersionID string `json:"version_id"`
			storageapiv1.ApproveRequest
		}
		if err := json.Unmarshal([]byte(body), &sent, json.RejectUnknownMembers(true)); err != nil || sent.LatestWithdrawalSeq == nil {
			t.Fatalf("accepted %q: %v", body, err)
		}
		want := client.Approval{PullRequestID: r.PathValue("id"), VersionID: sent.VersionID, Request: sent.ApproveRequest}
		if len(body) > maxBody || key != "first" || a.Request.OperationId != "" || !reflect.DeepEqual(a, want) {
			t.Fatalf("got %q, %+v from %q", key, a, body)
		}
	})
}
