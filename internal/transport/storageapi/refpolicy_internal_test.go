package storageapi

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// FuzzRefPolicyBody reads the body of a PUT as the route does. An accepted body has every
// required value, no null, and names that match, and the rules and their checks are those
// of the body in the order of a manifest. Rules that a manifest takes survive a GET
// and another PUT.
func FuzzRefPolicyBody(f *testing.F) {
	const (
		revision = "01ARYZ6S41TSV4RRFFQ69G5FAV"
		rule     = `{"ref":"refs/heads/main","ref_raw":"cmVmcy9oZWFkcy9tYWlu","required_approvals":1}`
		other    = `{"ref_raw":"cmVmcy9oZWFkcy9h/w==","required_approvals":0,"required_checks":[]}`
		valid    = `{"revision":"` + revision + `","rules":[` + rule + `,` + other + `]}`
	)
	for _, s := range []string{
		valid, "", "{}", "null", "[]", valid + "{}", valid[:len(valid)-1], `{"revision":"","rules":[]}`,
		`{"revision":null,"rules":[]}`, `{"revision":"","rules":null}`, `{"revision":"","rules":[null]}`,
		strings.Replace(valid, `"refs/heads/main"`, `null`, 1), strings.Replace(valid, `"refs/heads/main"`, `"refs/heads/dev"`, 1),
		strings.Replace(valid, `"cmVmcy9oZWFkcy9tYWlu"`, `null`, 1), strings.Replace(valid, `"cmVmcy9oZWFkcy9tYWlu"`, `"!"`, 1),
		strings.Replace(valid, `:1}`, `:null}`, 1), strings.Replace(valid, `:1}`, `:-1}`, 1), strings.Replace(valid, `:1}`, `:101}`, 1),
		strings.Replace(valid, `:1}`, `:18446744073709551616}`, 1), strings.Replace(valid, `:1}`, `:1,"required_approvals":0}`, 1),
		strings.Replace(valid, `[]`, `null`, 1), strings.Replace(valid, `[]`, `[null]`, 1),
		strings.Replace(valid, `[]`, `[{"context":"ci","reporter":"serviceaccount:ci"}]`, 1),
		strings.Replace(valid, `[]`, `[{"context":"ci","reporter":"serviceaccount:b"},{"context":"ci","reporter":"serviceaccount:a"},{"context":"<b>","reporter":"serviceaccount:b"}]`, 1),
		strings.Replace(valid, `[]`, `[{"context":"ci"}]`, 1), strings.Replace(valid, `[]`, `[{"context":"ci","reporter":null}]`, 1),
		strings.Replace(valid, `"revision"`, `"Revision"`, 1), strings.Replace(valid, `"ref_raw"`, `"other"`, 1),
		strings.Replace(valid, other, rule, 1), strings.Replace(valid, "refs/heads/main", `refs\/heads\/\u006dain`, 1),
	} {
		f.Add([]byte(s))
	}

	h := &handler{Config: Config{Log: slog.New(slog.DiscardHandler)}}
	send := func(t *testing.T, body []byte) (string, []*margitv1.RefPolicyRule, bool, int) {
		t.Helper()
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/", bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := bodyRecorder{httptest.NewRecorder()}
		got, rules, ok := h.readRefPolicy(w, r)
		return got, rules, ok, w.Code
	}
	equal := func(a, b *margitv1.RefPolicyRule) bool { return proto.Equal(a, b) }

	f.Fuzz(func(t *testing.T, body []byte) {
		got, rules, ok, status := send(t, body)
		if !ok {
			if status != http.StatusBadRequest && status != http.StatusUnprocessableEntity && status != http.StatusRequestEntityTooLarge {
				t.Fatalf("status %d, want 400, 413 or 422", status)
			}
			return
		}

		// Another decoder reads the body, and keeps null apart from a missing value.
		var want struct {
			Revision *string
			Rules    []map[string]json.RawMessage
		}
		if err := json.Unmarshal(body, &want); err != nil || want.Revision == nil || want.Rules == nil || *want.Revision != got || len(want.Rules) != len(rules) {
			t.Fatalf("accepted %s as revision %q with %d rules: %v", body, got, len(rules), err)
		}
		wantRules := make([]*margitv1.RefPolicyRule, len(want.Rules))
		for i, r := range want.Rules {
			var raw, name string
			var approvals *uint64
			if json.Unmarshal(r["ref_raw"], &raw) != nil || json.Unmarshal(r["required_approvals"], &approvals) != nil || approvals == nil {
				t.Fatalf("accepted rule %d of %s", i, body)
			}
			ref, err := base64.StdEncoding.DecodeString(raw)
			if err != nil || len(ref) == 0 {
				t.Fatalf("accepted ref_raw %q: %v", raw, err)
			}
			if v, ok := r["ref"]; ok && (string(v) == "null" || json.Unmarshal(v, &name) != nil || name != strings.ToValidUTF8(string(ref), "\uFFFD")) {
				t.Fatalf("accepted ref %s for %q", v, ref)
			}
			var checks []map[string]*string
			if v, ok := r["required_checks"]; ok && (json.Unmarshal(v, &checks) != nil || checks == nil) {
				t.Fatalf("accepted required_checks %s", v)
			}
			wantRules[i] = &margitv1.RefPolicyRule{Ref: ref, RequiredApprovals: *approvals}
			for _, c := range checks {
				// A manifest refuses the empty string that a missing value becomes.
				check := &margitv1.RequiredCheck{}
				if v, ok := c["context"]; ok {
					check.Context = *v
				}
				if v, ok := c["reporter"]; ok {
					check.Reporter = *v
				}
				wantRules[i].RequiredChecks = append(wantRules[i].RequiredChecks, check)
			}
			slices.SortFunc(wantRules[i].GetRequiredChecks(), func(a, b *margitv1.RequiredCheck) int {
				return cmp.Or(strings.Compare(a.GetContext(), b.GetContext()), strings.Compare(a.GetReporter(), b.GetReporter()))
			})
		}
		slices.SortStableFunc(wantRules, func(a, b *margitv1.RefPolicyRule) int { return bytes.Compare(a.GetRef(), b.GetRef()) })
		policy := &margitv1.RefPolicy{Revision: revision, Rules: rules}
		if manifest.CheckRefPolicy(policy) != nil {
			// Two rules for one branch have no order.
			return
		}
		if !slices.EqualFunc(rules, wantRules, equal) {
			t.Fatalf("rules %v, want %v", rules, wantRules)
		}

		w := httptest.NewRecorder()
		h.write(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil), http.StatusOK, toRefPolicy(policy))
		var shown storageapiv1.RefPolicy
		if err := json.Unmarshal(w.Body.Bytes(), &shown); err != nil || *shown.Revision != revision {
			t.Fatalf("GET = %s, %v", w.Body, err)
		}
		again, back, ok, status := send(t, w.Body.Bytes())
		if !ok || again != revision || !slices.EqualFunc(back, rules, equal) {
			t.Fatalf("PUT of %s: status %d, revision %q, rules %v, want %v", w.Body, status, again, back, rules)
		}
	})
}
