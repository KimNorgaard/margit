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

const (
	pinOwner = "01ARYZ6S41TSV4RRFFQ69G5FAW"
	firstPin = `{"account_id":"` + pinOwner + `","fingerprint":"SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}`
	pinRule  = `{"ref_raw":"cmVmcy9oZWFkcy9tYWlu","required_approvals":0,"required_ssh_signers":[` + firstPin + `]}`
	pinBody  = `{"revision":"","rules":[` + pinRule + `],"ssh_signers_version":1}`
)

func readPolicyUpdate(t *testing.T, h *handler, body []byte) (*refPolicyUpdate, int) {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/", bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := bodyRecorder{httptest.NewRecorder()}
	u := h.readRefPolicy(w, r)
	return u, w.Code
}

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
		valid, pinBody, strings.Replace(pinBody, firstPin, "", 1), strings.Replace(pinBody, "SHA256:", "", 1), "", "{}", "null", "[]", valid + "{}", valid[:len(valid)-1], `{"revision":"","rules":[]}`,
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
	equal := func(a, b *margitv1.RefPolicyRule) bool { return proto.Equal(a, b) }

	f.Fuzz(func(t *testing.T, body []byte) {
		u, status := readPolicyUpdate(t, h, body)
		if u == nil {
			if status != http.StatusBadRequest && status != http.StatusUnprocessableEntity && status != http.StatusRequestEntityTooLarge {
				t.Fatalf("status %d, want 400, 413 or 422", status)
			}
			return
		}

		if !u.validSignerVersion(nil) {
			return
		}
		got, rules := u.revision, u.rules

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
			if v, ok := r["required_ssh_signers"]; ok {
				var pins []storageapiv1.RequiredSSHSigner
				if json.Unmarshal(v, &pins) != nil || len(pins) == 0 {
					t.Fatalf("accepted required_ssh_signers %s", v)
				}
				for _, pin := range pins {
					b, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(pin.Fingerprint, "SHA256:"))
					if err != nil || len(b) != 32 || "SHA256:"+base64.RawStdEncoding.EncodeToString(b) != pin.Fingerprint {
						t.Fatalf("accepted fingerprint %q", pin.Fingerprint)
					}
					wantRules[i].RequiredSshSigners = append(wantRules[i].RequiredSshSigners, &margitv1.RequiredSSHSigner{AccountId: pin.AccountId, Fingerprint: b})
				}
				slices.SortFunc(wantRules[i].GetRequiredSshSigners(), func(a, b *margitv1.RequiredSSHSigner) int {
					return cmp.Or(strings.Compare(a.GetAccountId(), b.GetAccountId()), bytes.Compare(a.GetFingerprint(), b.GetFingerprint()))
				})
			}
		}
		slices.SortStableFunc(wantRules, func(a, b *margitv1.RefPolicyRule) int { return bytes.Compare(a.GetRef(), b.GetRef()) })
		policy := &margitv1.RefPolicy{Revision: revision, Rules: rules}
		if manifest.CheckRefPolicyRules(policy) != nil {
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
		again, status := readPolicyUpdate(t, h, w.Body.Bytes())
		if again == nil || !again.validSignerVersion(policy) || again.revision != revision || !slices.EqualFunc(again.rules, rules, equal) {
			t.Fatalf("PUT of %s: status %d, update %v, want %v", w.Body, status, again, rules)
		}
	})
}

// Until storage accepts pins, use the same validated policy in memory to
// check the read guard and the complete GET to PUT conversion.
func TestRefPolicySignerPins(t *testing.T) {
	h := &handler{Config: Config{Log: slog.New(slog.DiscardHandler)}}
	const revision = "01ARYZ6S41TSV4RRFFQ69G5FAV"
	const other = "01ARYZ6S41TSV4RRFFQ69G5FAX"
	p := &margitv1.RefPolicy{Revision: revision, Rules: []*margitv1.RefPolicyRule{
		{Ref: []byte("refs/heads/base")},
		{Ref: []byte("refs/heads/main"), RequiredSshSigners: []*margitv1.RequiredSSHSigner{
			{AccountId: pinOwner, Fingerprint: make([]byte, 32)},
			{AccountId: pinOwner, Fingerprint: bytes.Repeat([]byte{0xff}, 32)},
			{AccountId: other, Fingerprint: bytes.Repeat([]byte{1}, 32)},
		}},
	}}
	if err := manifest.CheckRefPolicyRules(p); err != nil {
		t.Fatal(err)
	}
	c := &call{snap: manifest.Snapshot{Manifest: &margitv1.Manifest{RefPolicy: p}}}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		w := httptest.NewRecorder()
		h.getRefPolicy(w, httptest.NewRequestWithContext(t.Context(), method, "/", nil), c)
		if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") == "" || strings.Contains(w.Body.String(), pinOwner) {
			t.Errorf("anonymous %s: %d %s", method, w.Code, w.Body)
		}
	}
	c.principal.Subject = "alice"
	w := httptest.NewRecorder()
	h.getRefPolicy(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil), c)
	var shown storageapiv1.RefPolicy
	if err := json.Unmarshal(w.Body.Bytes(), &shown); w.Code != http.StatusOK || err != nil || shown.SshSignersVersion == nil || *shown.SshSignersVersion != 1 || !strings.Contains(w.Body.String(), firstPin) {
		t.Fatalf("GET: %d %s", w.Code, w.Body)
	}
	// The zero fingerprint precedes 0xff in raw order but follows it in base64.
	slices.Reverse(*shown.Rules[1].RequiredSshSigners)
	body, err := json.Marshal(shown)
	if err != nil {
		t.Fatal(err)
	}
	u, status := readPolicyUpdate(t, h, body)
	if u == nil || !u.validSignerVersion(p) || !proto.Equal(p, &margitv1.RefPolicy{Revision: u.revision, Rules: u.rules}) {
		t.Fatalf("PUT: %d, got %+v, want %v", status, u, p)
	}
	// A second admission can find a pinned policy even if the request
	// omitted the entire rule. Stale and current revisions both need 1.
	for _, rev := range []string{"", revision} {
		remove := &refPolicyUpdate{revision: rev}
		if !remove.validSignerVersion(nil) || remove.validSignerVersion(p) {
			t.Error("missing version accepted after pins appeared")
		}
		remove.signerVersion = new(int64(1))
		if !remove.validSignerVersion(p) {
			t.Error("refused versioned removal")
		}
	}
}

func TestRefPolicySignerInput(t *testing.T) {
	h := &handler{Config: Config{Log: slog.New(slog.DiscardHandler)}}
	for _, body := range []string{
		strings.Replace(pinBody, "["+firstPin+"]", "null", 1),
		strings.Replace(pinBody, firstPin, "", 1),
		strings.Replace(pinBody, firstPin, "null", 1),
		strings.Replace(pinBody, firstPin, "{}", 1),
		strings.Replace(pinBody, `"`+pinOwner+`"`, "null", 1),
		strings.Replace(pinBody, "SHA256:", "", 1),
		strings.Replace(pinBody, "SHA256:", `SHA256:\n`, 1),
		strings.Replace(pinBody, `AAA"`, `AAB"`, 1),
		strings.Replace(pinBody, `AAA"`, `AAA="`, 1),
		strings.Replace(pinBody, `AAA"`, `AA"`, 1),
	} {
		if got, status := readPolicyUpdate(t, h, []byte(body)); got != nil || status != http.StatusUnprocessableEntity {
			t.Errorf("got %d for %s, want 422", status, body)
		}
	}
}
