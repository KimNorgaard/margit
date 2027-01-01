package client

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	policyPath     = "/-/api/v1/repos/acme/app/ref-policy"
	policyRevision = "01JZZZZZZZZZZZZZZZZZZZZZZZ"
	policyAccount  = "01JAAAAAAAAAAAAAAAAAAAAAAA"
	policyKey      = "SHA256:++++/////wAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	policyPin      = `{"account_id":"` + policyAccount + `","fingerprint":"` + policyKey + `"}`
	policyCheck    = `{"context":"ci/build","reporter":"serviceaccount:tekton"}`
	policyLint     = `{"context":"ci/build","reporter":"serviceaccount:lint"}`
)

// policyLowPin is before policyPin by the bytes of the key, and after it by the text.
var policyLowPin = strings.Replace(policyPin, policyKey, "SHA256:"+strings.Repeat("A", 43), 1)

// policyRule returns a rule without approvals for the branch ref, with the members extra.
func policyRule(ref, extra string) string {
	return fmt.Sprintf(`{"ref":%q,"ref_raw":%q,"required_approvals":0%s}`,
		strings.ToValidUTF8(ref, "\uFFFD"), base64.StdEncoding.EncodeToString([]byte(ref)), extra)
}

// policyJSON returns a policy with a revision and the members extra.
func policyJSON(extra string, rules ...string) string {
	return `{"revision":"` + policyRevision + `","rules":[` + strings.Join(rules, ",") + `]` + extra + `}`
}

func TestGetRefPolicy(t *testing.T) {
	const raw = "refs/heads/\xff\xfe"
	for name, tt := range map[string]struct {
		body string
		want storageapiv1.RefPolicy
	}{
		"never set": {
			`{"revision":"","rules":[]}`,
			storageapiv1.RefPolicy{Revision: new(""), Rules: []storageapiv1.RefPolicyRule{}},
		},
		"rules removed": {
			policyJSON(""),
			storageapiv1.RefPolicy{Revision: new(policyRevision), Rules: []storageapiv1.RefPolicyRule{}},
		},
		"full": {
			policyJSON(`,"ssh_signers_version":1`,
				`{"ref":"refs/heads/main","ref_raw":"cmVmcy9oZWFkcy9tYWlu","required_approvals":2,"required_checks":[`+policyCheck+`],"required_ssh_signers":[`+policyPin+`]}`,
				policyRule(raw, "")),
			storageapiv1.RefPolicy{
				Revision: new(policyRevision), SshSignersVersion: new(int64(1)),
				Rules: []storageapiv1.RefPolicyRule{
					{
						Ref: new("refs/heads/main"), RefRaw: []byte("refs/heads/main"), RequiredApprovals: new(uint64(2)),
						RequiredChecks:     &[]storageapiv1.RequiredCheck{{Context: "ci/build", Reporter: "serviceaccount:tekton"}},
						RequiredSshSigners: &[]storageapiv1.RequiredSSHSigner{{AccountId: policyAccount, Fingerprint: policyKey}},
					},
					{Ref: new("refs/heads/\uFFFD"), RefRaw: []byte(raw), RequiredApprovals: new(uint64(0))},
				},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, rec, n := serve(t, http.StatusOK, tt.body, nil)
			got, err := c.GetRefPolicy(t.Context(), "acme", "app")
			if err != nil || !reflect.DeepEqual(got, &tt.want) {
				t.Errorf("got %+v, %v, want %+v", got, err, tt.want)
			}
			if n.Load() != 1 || rec.method != http.MethodGet || rec.path != policyPath || rec.auth != "Bearer mgt_x" || rec.body != "" {
				t.Errorf("%d requests, last %+v", n.Load(), rec)
			}
		})
	}
}

func TestGetRefPolicyMalformed(t *testing.T) {
	const (
		branch = "refs/heads/main"
		raw    = `"ref_raw":"cmVmcy9oZWFkcy9tYWlu"`
		v1     = `,"ssh_signers_version":1`
	)
	main := policyRule(branch, "")
	checks := func(list string) string { return policyJSON("", policyRule(branch, `,"required_checks":`+list)) }
	pins := func(list string) string {
		return policyJSON(v1, policyRule(branch, `,"required_ssh_signers":`+list))
	}
	many := make([]string, maxPolicyRules+1)
	for i := range many {
		many[i] = policyRule(fmt.Sprintf("refs/heads/%03d", i), "")
	}
	manyChecks := make([]string, maxRuleChecks+1)
	for i := range manyChecks {
		manyChecks[i] = fmt.Sprintf(`{"context":"ci/%03d","reporter":"serviceaccount:tekton"}`, i)
	}
	manyPins := make([]string, maxRuleSigners+1)
	for i := range manyPins {
		manyPins[i] = fmt.Sprintf(`{"account_id":"01J%023d","fingerprint":%q}`, i, policyKey)
	}
	list := func(items ...string) string { return "[" + strings.Join(items, ",") + "]" }
	laterCheck := strings.Replace(policyLint, "ci/build", "ci/test", 1)
	laterAccount := strings.Replace(policyLowPin, policyAccount, "01JBBBBBBBBBBBBBBBBBBBBBBB", 1)

	// The same builders make valid policies, so each case below fails for its own reason.
	for _, body := range []string{
		policyJSON("", many[1:]...),
		checks(list(manyChecks[1:]...)), checks(list(policyLint, policyCheck, laterCheck)),
		pins(list(manyPins[1:]...)), pins(list(policyLowPin, policyPin, laterAccount)),
	} {
		c, _, _ := serve(t, http.StatusOK, body, nil)
		if _, err := c.GetRefPolicy(t.Context(), "acme", "app"); err != nil {
			t.Fatalf("valid policy %s: %v", body, err)
		}
	}

	for name, body := range map[string]string{
		"empty body":            "",
		"not JSON":              "<html>",
		"null":                  "null",
		"cut off":               `{"revision":"","rules":[`,
		"trailing data":         policyJSON("") + "{}",
		"no revision":           `{"rules":[]}`,
		"null revision":         `{"revision":null,"rules":[]}`,
		"malformed revision":    `{"revision":"1","rules":[]}`,
		"rules and no revision": `{"revision":"","rules":[` + main + `]}`,
		"no rules":              `{"revision":""}`,
		"null rules":            `{"revision":"","rules":null}`,
		"too many rules":        policyJSON("", many...),
		"unknown member":        policyJSON(`,"rulesets":[]`),
		"duplicate member":      policyJSON(`,"rules":[]`, main),

		"null rule":              policyJSON("", "null"),
		"unknown rule member":    policyJSON("", policyRule(branch, `,"required_teams":["x"]`)),
		"no ref_raw":             policyJSON("", `{"ref":"refs/heads/main","required_approvals":1}`),
		"ref_raw isn't base64":   policyJSON("", `{"ref":"refs/heads/main","ref_raw":"refs/heads/main","required_approvals":1}`),
		"tag":                    policyJSON("", policyRule("refs/tags/v1", "")),
		"branch without a name":  policyJSON("", policyRule("refs/heads/", "")),
		"malformed branch":       policyJSON("", policyRule("refs/heads/a..b", "")),
		"no ref":                 policyJSON("", `{`+raw+`,"required_approvals":1}`),
		"ref of another branch":  policyJSON("", `{"ref":"refs/heads/dev",`+raw+`,"required_approvals":1}`),
		"no approvals":           policyJSON("", `{"ref":"refs/heads/main",`+raw+`}`),
		"null approvals":         policyJSON("", `{"ref":"refs/heads/main",`+raw+`,"required_approvals":null}`),
		"negative approvals":     policyJSON("", `{"ref":"refs/heads/main",`+raw+`,"required_approvals":-1}`),
		"too many approvals":     policyJSON("", `{"ref":"refs/heads/main",`+raw+`,"required_approvals":101}`),
		"two rules for a branch": policyJSON("", main, main),
		"rules out of order":     policyJSON("", main, policyRule("refs/heads/dev", "")),

		"null checks":          checks("null"),
		"empty checks":         checks("[]"),
		"null check":           checks("[null]"),
		"check, no reporter":   checks(`[{"context":"ci"}]`),
		"check, no context":    checks(`[{"reporter":"serviceaccount:tekton"}]`),
		"check, human":         checks(`[{"context":"ci","reporter":"oidc:alice"}]`),
		"check, unknown field": checks(`[{"context":"ci","reporter":"serviceaccount:tekton","app":1}]`),
		"too many checks":      checks(list(manyChecks...)),
		"check twice":          checks(list(policyCheck, policyCheck)),
		"contexts reversed":    checks(list(laterCheck, policyCheck)),
		"reporters reversed":   checks(list(policyCheck, policyLint)),

		"null pins":             pins("null"),
		"empty pins":            pins("[]"),
		"null pin":              pins("[null]"),
		"pin, no account":       pins(`[{"fingerprint":"` + policyKey + `"}]`),
		"pin, no fingerprint":   pins(`[{"account_id":"` + policyAccount + `"}]`),
		"pin, short key":        pins("[" + strings.Replace(policyPin, "AAA\"}", "\"}", 1) + "]"),
		"pin, noncanonical key": pins("[" + strings.Replace(policyPin, "A\"}", "B\"}", 1) + "]"),
		"pin, unknown field":    pins("[" + strings.Replace(policyPin, "{", `{"algorithm":"x",`, 1) + "]"),
		"too many pins":         pins(list(manyPins...)),
		"pin twice":             pins(list(policyPin, policyPin)),
		"accounts reversed":     pins(list(laterAccount, policyPin)),
		"keys reversed":         pins(list(policyPin, policyLowPin)),

		"pins without a version": policyJSON("", policyRule(branch, `,"required_ssh_signers":[`+policyPin+`]`)),
		"version without pins":   policyJSON(v1, main),
		"null version":           policyJSON(`,"ssh_signers_version":null`, main),
		"version isn't a number": policyJSON(`,"ssh_signers_version":"1"`, main),
	} {
		t.Run(name, func(t *testing.T) {
			c, _, _ := serve(t, http.StatusOK, body, nil)
			got, err := c.GetRefPolicy(t.Context(), "acme", "app")
			if _, ok := errors.AsType[*Error](err); got != nil || err == nil || ok || errors.Is(err, ErrTooLarge) {
				t.Errorf("got %+v, %v, want an error about the response", got, err)
			}
		})
	}
}

func TestGetRefPolicyUnsupportedPins(t *testing.T) {
	rule := policyRule("refs/heads/main", `,"required_ssh_signers":[`+policyPin+`]`)
	for _, version := range []string{"0", "2"} {
		c, _, _ := serve(t, http.StatusOK, policyJSON(`,"ssh_signers_version":`+version, rule), nil)
		got, err := c.GetRefPolicy(t.Context(), "acme", "app")
		if got != nil || err == nil || !strings.Contains(err.Error(), "unsupported ssh_signers_version "+version) {
			t.Errorf("version %s: got %+v, %v", version, got, err)
		}
	}
}

func TestGetRefPolicyLimit(t *testing.T) {
	fit := policyJSON("") + strings.Repeat(" ", refPolicyLimit-len(policyJSON("")))
	for name, tt := range map[string]struct {
		body     string
		declared bool
		want     error
	}{
		"declared at limit":     {fit, true, nil},
		"undeclared at limit":   {fit, false, nil},
		"declared over limit":   {fit + " ", true, ErrTooLarge},
		"undeclared over limit": {fit + " ", false, ErrTooLarge},
	} {
		t.Run(name, func(t *testing.T) {
			c := New("https://git.example", nil, &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
				n := int64(-1)
				if tt.declared {
					n = int64(len(tt.body))
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tt.body)), ContentLength: n, Request: r}, nil
			})})
			if got, err := c.GetRefPolicy(t.Context(), "acme", "app"); !errors.Is(err, tt.want) || (got == nil) != (tt.want != nil) {
				t.Errorf("got %+v, %v, want error %v", got, err, tt.want)
			}
		})
	}
}

func TestGetRefPolicyRefused(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusInternalServerError, http.StatusServiceUnavailable} {
		c, _, n := serve(t, status, `{"message":"no","request_id":"r1"}`, nil)
		got, err := c.GetRefPolicy(t.Context(), "acme", "app")
		if e, ok := errors.AsType[*Error](err); got != nil || !ok || e.StatusCode != status || e.Message != "no" || e.RequestID != "r1" || n.Load() != 1 {
			t.Errorf("status %d: got %+v, %v after %d requests", status, got, err, n.Load())
		}
	}

	c, _, n := serve(t, http.StatusOK, policyJSON(""), nil)
	for _, name := range [][2]string{{"", "app"}, {"acme", ".."}, {"acme", "a/b"}} {
		if got, err := c.GetRefPolicy(t.Context(), name[0], name[1]); got != nil || !errors.Is(err, ErrName) {
			t.Errorf("name %q: got %+v, %v, want ErrName", name, got, err)
		}
	}
	if n.Load() != 0 {
		t.Errorf("%d requests, want none for an invalid name", n.Load())
	}

	// An anonymous caller sends no credential, and a lost connection isn't an empty policy.
	down := errors.New("connection refused")
	c = New("https://git.example", nil, &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "" {
			t.Error("anonymous request with a credential")
		}
		return nil, down
	})})
	if got, err := c.GetRefPolicy(t.Context(), "acme", "app"); got != nil || !errors.Is(err, down) {
		t.Errorf("got %+v, %v, want %v", got, err, down)
	}
}

// FuzzRefPolicy checks that a policy is accepted only if it is complete, within the limits
// of each rule, and has its rules, checks and pins in strict order.
func FuzzRefPolicy(f *testing.F) {
	rule := func(checks, pins string) string {
		return policyJSON(`,"ssh_signers_version":1`,
			policyRule("refs/heads/main", `,"required_checks":[`+checks+`],"required_ssh_signers":[`+pins+`]`))
	}
	for _, seed := range []string{
		`{"revision":"","rules":[]}`,
		policyJSON("", policyRule("refs/heads/main", ""), policyRule("refs/heads/\xff", "")),
		policyJSON("", policyRule("refs/heads/main", ""), policyRule("refs/heads/dev", "")),
		rule(policyLint+","+policyCheck, policyLowPin+","+policyPin),
		rule(policyCheck+","+policyLint, policyPin),
		rule(policyCheck+","+policyCheck, policyPin),
		rule(policyCheck, policyPin+","+policyLowPin),
		rule(policyCheck, policyPin+","+policyPin),
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		c := New("https://git.example", nil, &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(b)), ContentLength: -1, Request: r}, nil
		})})
		p, err := c.GetRefPolicy(t.Context(), "acme", "app")
		if err != nil {
			return
		}
		if p.Revision == nil || p.Rules == nil || *p.Revision == "" && len(p.Rules) != 0 || len(p.Rules) > maxPolicyRules {
			t.Fatalf("accepted %+v", p)
		}
		var refs []string
		for _, r := range p.Rules {
			if r.Ref == nil || r.RequiredApprovals == nil || *r.RequiredApprovals > maxRequiredApprovals {
				t.Fatalf("accepted %+v", r)
			}
			refs = append(refs, string(r.RefRaw))
			if r.RequiredChecks != nil {
				var pairs []string
				for _, check := range *r.RequiredChecks {
					// No context has a NUL, so the joined text sorts like the pair.
					pairs = append(pairs, check.Context+"\x00"+check.Reporter)
				}
				if len(pairs) == 0 || len(pairs) > maxRuleChecks || !increasing(pairs) {
					t.Fatalf("accepted checks %q", pairs)
				}
			}
			if r.RequiredSshSigners != nil {
				var pairs []string
				for _, pin := range *r.RequiredSshSigners {
					key, err := base64.RawStdEncoding.Strict().DecodeString(strings.TrimPrefix(pin.Fingerprint, "SHA256:"))
					if err != nil || len(key) != 32 || len(pin.AccountId) != 26 {
						t.Fatalf("accepted pin %+v", pin)
					}
					pairs = append(pairs, pin.AccountId+string(key))
				}
				if p.SshSignersVersion == nil || len(pairs) == 0 || len(pairs) > maxRuleSigners || !increasing(pairs) {
					t.Fatalf("accepted pins %q", pairs)
				}
			}
		}
		if !increasing(refs) {
			t.Fatalf("accepted refs %q", refs)
		}
	})
}

// increasing reports whether every value of s is after the one before it.
func increasing(s []string) bool {
	return slices.IsSorted(s) && len(slices.Compact(slices.Clone(s))) == len(s)
}
