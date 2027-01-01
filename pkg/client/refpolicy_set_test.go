package client

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	policyNext    = "01K00000000000000000000000"
	policyRequest = "01JF0000000000000000000099"
	policyV1      = `,"ssh_signers_version":1`
)

// parsePolicy returns the policy in body without any check.
func parsePolicy(tb testing.TB, body string) storageapiv1.RefPolicy {
	tb.Helper()
	var p storageapiv1.RefPolicy
	if err := json.Unmarshal([]byte(body), &p); err != nil {
		tb.Fatal(err)
	}
	return p
}

// policyAnswer is the answer to a request with the policy in body, which is in the order of
// a response.
func policyAnswer(body string) string {
	return strings.Replace(body, `"revision":"`+policyRevision+`"`, `"revision":"`+policyNext+`"`, 1)
}

func setPolicy(ctx context.Context, c *Client, p storageapiv1.RefPolicy) (*storageapiv1.RefPolicy, error) {
	return c.SetRefPolicy(ctx, "acme", "app", p)
}

// checkPolicyError checks that err is an unknown outcome exactly if unknown is set, and
// doesn't hold the token.
func checkPolicyError(t *testing.T, got *storageapiv1.RefPolicy, err error, unknown bool) {
	t.Helper()
	if got != nil || err == nil || errors.Is(err, ErrOutcomeUnknown) != unknown {
		t.Fatalf("got %+v, err %v, want an unknown outcome: %t", got, err, unknown)
	}
	if strings.Contains(err.Error(), "mgt_") {
		t.Errorf("err holds the token: %v", err)
	}
}

func TestSetRefPolicy(t *testing.T) {
	main := policyRule("refs/heads/main", `,"required_checks":[`+policyLint+`,`+policyCheck+`],"required_ssh_signers":[`+policyLowPin+`,`+policyPin+`]`)
	shuffled := `{"ref_raw":"cmVmcy9oZWFkcy9tYWlu","required_approvals":0,"required_checks":[` + policyCheck + `,` + policyLint + `],"required_ssh_signers":[` + policyPin + `,` + policyLowPin + `]}`
	dev, raw := policyRule("refs/heads/dev", ""), policyRule("refs/heads/\xff\xfe", "")
	html := policyRule("refs/heads/a<b>&c", `,"required_checks":[{"context":"<&>","reporter":"serviceaccount:ci"}]`)
	for name, tt := range map[string]struct{ in, sent, answer string }{
		"first policy": {
			`{"revision":"","rules":[` + dev + `]}`, `{"revision":"","rules":[` + dev + `]}`,
			`{"revision":"` + policyNext + `","rules":[` + dev + `]}`,
		},
		"any order": {
			policyJSON(policyV1, raw, shuffled, dev), policyJSON(policyV1, dev, main, raw),
			policyAnswer(policyJSON(policyV1, dev, main, raw)),
		},

		// The version stays in the request, and the answer without pins has none.
		"last pin removed": {policyJSON(policyV1, dev), policyJSON(policyV1, dev), policyAnswer(policyJSON("", dev))},
		"all rules removed": {
			policyJSON(policyV1), policyJSON(policyV1), policyAnswer(policyJSON("")),
		},

		// Without a stored policy, a stale revision with empty rules writes nothing.
		"never set":       {policyJSON(""), policyJSON(""), `{"revision":"","rules":[]}`},
		"no HTML escapes": {policyJSON("", html), policyJSON("", html), policyAnswer(policyJSON("", html))},
	} {
		t.Run(name, func(t *testing.T) {
			c, rec, n := serve(t, http.StatusOK, tt.answer, nil)
			in := parsePolicy(t, tt.in)
			got, err := setPolicy(t.Context(), c, in)
			if want := parsePolicy(t, tt.answer); err != nil || !reflect.DeepEqual(got, &want) {
				t.Fatalf("got %+v, %v, want %+v", got, err, want)
			}
			if n.Load() != 1 || rec.method != http.MethodPut || rec.path != policyPath || rec.auth != "Bearer mgt_x" || rec.ctype != "application/json" {
				t.Errorf("%d requests, last %+v", n.Load(), rec)
			}
			if rec.body != tt.sent {
				t.Errorf("sent %s\nwant %s", rec.body, tt.sent)
			}
			if !reflect.DeepEqual(in, parsePolicy(t, tt.in)) {
				t.Errorf("the caller's policy changed to %+v", in)
			}
		})
	}
}

// What GetRefPolicy returns can go back unchanged, which renews the revision.
func TestSetRefPolicyRenew(t *testing.T) {
	body := policyJSON(policyV1, policyRule("refs/heads/main", `,"required_ssh_signers":[`+policyPin+`]`))
	c, _, _ := serve(t, http.StatusOK, body, nil)
	p, err := c.GetRefPolicy(t.Context(), "acme", "app")
	if err != nil {
		t.Fatal(err)
	}
	c, rec, _ := serve(t, http.StatusOK, policyAnswer(body), nil)
	got, err := setPolicy(t.Context(), c, *p)
	if err != nil || *got.Revision != policyNext || rec.body != body {
		t.Errorf("got %+v, %v after sending %s", got, err, rec.body)
	}
}

func TestSetRefPolicyNotSent(t *testing.T) {
	const branch = "refs/heads/main"
	main := policyRule(branch, "")
	checks := func(list string) string { return policyJSON("", policyRule(branch, `,"required_checks":[`+list+`]`)) }
	pins := func(list string) string {
		return policyJSON(policyV1, policyRule(branch, `,"required_ssh_signers":[`+list+`]`))
	}

	// spread returns 6 rules with n distinct items in the list member.
	spread := func(n int, member string, item func(int) string) []string {
		lists := make([][]string, 6)
		for i := range n {
			lists[i%6] = append(lists[i%6], item(i))
		}
		rules := make([]string, 6)
		for i, list := range lists {
			rules[i] = policyRule(fmt.Sprintf("refs/heads/%d", i), `,"`+member+`":[`+strings.Join(list, ",")+`]`)
		}
		return rules
	}
	check := func(i int) string { return fmt.Sprintf(`{"context":"%03d","reporter":"serviceaccount:ci"}`, i) }
	pin := func(i int) string {
		return fmt.Sprintf(`{"account_id":"%s","fingerprint":"SHA256:%03d%s"}`, policyAccount, i, strings.Repeat("A", 40))
	}
	many := make([]string, maxPolicyRules+1)
	for i := range many {
		many[i] = policyRule(fmt.Sprintf("refs/heads/%03d", i), "")
	}

	// The same builders make valid policies, so each case below fails for its own reason.
	for _, body := range []string{
		policyJSON("", many[1:]...), checks(policyCheck), pins(policyPin),
		policyJSON("", spread(maxPolicyChecks, "required_checks", check)...),
		policyJSON(policyV1, spread(maxPolicySigners, "required_ssh_signers", pin)...),
	} {
		p := parsePolicy(t, body)
		if _, err := canonicalRefPolicy(&p); err != nil {
			t.Fatalf("valid policy %s: %v", body, err)
		}
	}

	otherOwner := strings.Replace(policyPin, policyAccount, "01JBBBBBBBBBBBBBBBBBBBBBBB", 1)
	c, _, n := serve(t, http.StatusOK, policyAnswer(policyJSON("", main)), nil)
	for name, body := range map[string]string{
		"no revision":          `{"rules":[]}`,
		"malformed revision":   `{"revision":"1","rules":[]}`,
		"no rules":             `{"revision":""}`,
		"too many rules":       policyJSON("", many...),
		"no ref_raw":           policyJSON("", `{"ref":"refs/heads/main","required_approvals":1}`),
		"tag":                  policyJSON("", policyRule("refs/tags/v1", "")),
		"ref of another":       policyJSON("", strings.Replace(main, `"ref":"refs/heads/main"`, `"ref":"refs/heads/dev"`, 1)),
		"no approvals":         policyJSON("", `{"ref_raw":"cmVmcy9oZWFkcy9tYWlu"}`),
		"too many approvals":   policyJSON("", `{"ref_raw":"cmVmcy9oZWFkcy9tYWlu","required_approvals":101}`),
		"branch twice":         policyJSON("", main, policyRule("refs/heads/dev", ""), main),
		"empty checks":         checks(""),
		"check twice":          checks(policyCheck + "," + policyLint + "," + policyCheck),
		"human reporter":       checks(`{"context":"ci","reporter":"oidc:alice"}`),
		"too many checks":      policyJSON("", spread(maxPolicyChecks+1, "required_checks", check)...),
		"empty pins":           pins(""),
		"pin twice":            pins(policyPin + "," + policyLowPin + "," + policyPin),
		"malformed pin":        pins(strings.Replace(policyPin, "SHA256:", "MD5:", 1)),
		"key with two owners":  pins(policyPin + "," + otherOwner),
		"too many pins":        policyJSON(policyV1, spread(maxPolicySigners+1, "required_ssh_signers", pin)...),
		"pins without version": policyJSON("", policyRule(branch, `,"required_ssh_signers":[`+policyPin+`]`)),
		"unsupported version":  policyJSON(`,"ssh_signers_version":2`, main),
	} {
		t.Run(name, func(t *testing.T) {
			got, err := setPolicy(t.Context(), c, parsePolicy(t, body))
			checkPolicyError(t, got, err, false)
			if !errors.Is(err, ErrRefPolicyRequest) {
				t.Errorf("err %v, want ErrRefPolicyRequest", err)
			}
		})
	}

	valid := parsePolicy(t, policyJSON("", main))
	for _, name := range [][2]string{{"", "app"}, {"acme", ".."}, {"acme", "a/b"}} {
		if got, err := c.SetRefPolicy(t.Context(), name[0], name[1], valid); got != nil || !errors.Is(err, ErrName) {
			t.Errorf("name %q: got %+v, %v, want ErrName", name, got, err)
		}
	}
	c.token = static("mgt_x\n")
	got, err := setPolicy(t.Context(), c, valid)
	checkPolicyError(t, got, err, false)
	if !errors.Is(err, ErrRefPolicyRequest) {
		t.Errorf("token: err %v, want ErrRefPolicyRequest", err)
	}
	c.token = func(context.Context) (string, error) { return "", fmt.Errorf("mgt_x: %w", ErrOutcomeUnknown) }
	got, err = setPolicy(t.Context(), c, valid)
	checkPolicyError(t, got, err, false)
	if n.Load() != 0 {
		t.Errorf("%d requests, want none", n.Load())
	}
}

// A policy far over a limit is refused before its lists and names are copied or decoded.
func TestSetRefPolicyOversized(t *testing.T) {
	const huge = 8 << 20
	rule := func(ref string) storageapiv1.RefPolicyRule {
		return storageapiv1.RefPolicyRule{RefRaw: []byte(ref), RequiredApprovals: new(uint64(0))}
	}
	checks, pins, keys := rule("refs/heads/main"), rule("refs/heads/main"), rule("refs/heads/main")
	checks.RequiredChecks = new(make([]storageapiv1.RequiredCheck, huge/32))
	pins.RequiredSshSigners = new(make([]storageapiv1.RequiredSSHSigner, huge/32))
	key := "SHA256:" + strings.Repeat("A", huge)
	keys.RequiredSshSigners = &[]storageapiv1.RequiredSSHSigner{
		{AccountId: policyAccount, Fingerprint: key}, {AccountId: policyAccount, Fingerprint: key},
	}

	// Each name fits on its own.
	names := make([]storageapiv1.RefPolicyRule, maxPolicyRules)
	for i := range names {
		names[i] = rule(fmt.Sprintf("refs/heads/%03d%s", i, strings.Repeat("a", maxPolicyJSON/2)))
	}

	c, _, n := serve(t, http.StatusOK, policyAnswer(policyJSON("")), nil)
	for name, rules := range map[string][]storageapiv1.RefPolicyRule{
		"checks":      {checks},
		"pins":        {pins},
		"fingerprint": {keys},
		"name":        {rule("refs/heads/" + strings.Repeat("a", huge))},
		"all names":   names,
	} {
		t.Run(name, func(t *testing.T) {
			p := storageapiv1.RefPolicy{Revision: new(policyRevision), SshSignersVersion: new(int64(signersVersion)), Rules: rules}
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			got, err := setPolicy(t.Context(), c, p)
			runtime.ReadMemStats(&after)
			checkPolicyError(t, got, err, false)
			if !errors.Is(err, ErrRefPolicyRequest) || n.Load() != 0 {
				t.Errorf("err %v after %d requests, want ErrRefPolicyRequest and none", err, n.Load())
			}
			if size := after.TotalAlloc - before.TotalAlloc; size > 1<<20 {
				t.Errorf("allocated %d bytes", size)
			}
		})
	}
}

// Rules of exactly 60 KiB fit, also with characters that HTML escaping would make longer.
func TestSetRefPolicyLimit(t *testing.T) {
	policy := func(name, pad int) storageapiv1.RefPolicy {
		return parsePolicy(t, policyJSON("", policyRule("refs/heads/"+strings.Repeat("<", name), ""), policyRule("refs/heads/a",
			fmt.Sprintf(`,"required_checks":[{"context":%q,"reporter":"serviceaccount:ci"}]`, strings.Repeat("&", pad)))))
	}
	size := func(p storageapiv1.RefPolicy) int {
		b, err := encodePolicyJSON(p.Rules)
		if err != nil {
			t.Fatal(err)
		}
		return len(b)
	}

	// 3 more bytes of a name are 3 in ref and 4 in ref_raw, so the context takes up the rest.
	name := 26000
	for size(policy(name+3, 1)) <= maxPolicyJSON {
		name += 3
	}
	pad := 1 + maxPolicyJSON - size(policy(name, 1))
	fit := policy(name, pad)
	if size(fit) != maxPolicyJSON {
		t.Fatalf("rules have %d bytes", size(fit))
	}

	answer := parsePolicy(t, policyJSON(""))
	canonical, err := canonicalRefPolicy(&fit)
	if err != nil {
		t.Fatal(err)
	}
	answer.Revision, answer.Rules = ptr(policyNext), canonical.Rules
	c, rec, n := serve(t, http.StatusOK, checkJSON(t, answer), nil)
	if _, err := setPolicy(t.Context(), c, fit); err != nil || len(rec.body) > 64<<10 {
		t.Errorf("at the limit: %v with a body of %d bytes", err, len(rec.body))
	}
	got, err := setPolicy(t.Context(), c, policy(name, pad+1))
	checkPolicyError(t, got, err, false)
	if !errors.Is(err, ErrRefPolicyRequest) || n.Load() != 1 {
		t.Errorf("over the limit: %v after %d requests", err, n.Load())
	}
}

func TestSetRefPolicyOutcomes(t *testing.T) {
	body := func(code, message string) string {
		if code != "" {
			code = fmt.Sprintf(`"code":%q,`, code)
		}
		return fmt.Sprintf(`{%s"message":%q,"request_id":%q}`, code, message, policyRequest)
	}
	plain := body("", "no")
	for _, tt := range []struct {
		name    string
		status  int
		body    string
		code    string
		unknown bool
	}{
		{"conflict", 409, plain, "", false},
		{"no room", 409, body(CodeManifestTooLarge, "no"), CodeManifestTooLarge, false},
		{"400", 400, plain, "", false},
		{"401", 401, plain, "", false},
		{"403", 403, plain, "", false},
		{"404", 404, plain, "", false},
		{"413", 413, plain, "", false},
		{"422", 422, plain, "", false},

		{"503", 503, body("", "the outcome is unknown, send the same request again"), "", true},
		{"503 as a 409", 409, body("", "the outcome is unknown, send the same request again"), "", true},
		{"500", 500, plain, "", true},
		{"502", 502, "<html>", "", true},
		{"409 with another code", 409, body(CodeCheckConflict, "no"), "", true},
		{"no room with another status", 503, body(CodeManifestTooLarge, "no"), "", true},
		{"403 with a code", 403, body(CodeManifestTooLarge, "no"), "", true},
		{"409 with a null code", 409, `{"code":null,"message":"no","request_id":"` + policyRequest + `"}`, "", true},
		{"409 without a request ID", 409, `{"message":"no"}`, "", true},
		{"409 without a message", 409, body("", ""), "", true},
		{"409 cut off", 409, plain[:20], "", true},
		{"409 too large", 409, plain + strings.Repeat(" ", errorBodyLimit), "", true},
		{"403 from a proxy", 403, "<html>", "", true},
		{"403 with the token", 403, body("", "Bearer mgt_x"), "", true},
		{"redirect", 307, "", "", true},
		{"201", 201, policyAnswer(policyJSON("")), "", true},
		{"204", 204, "", "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _, n := serve(t, tt.status, tt.body, http.Header{"Location": {"/elsewhere"}})
			got, err := setPolicy(t.Context(), c, parsePolicy(t, policyJSON("")))
			checkPolicyError(t, got, err, tt.unknown)
			e, ok := errors.AsType[*Error](err)
			if !ok || e.StatusCode != tt.status || e.Code != tt.code {
				t.Fatalf("err %+v, want status %d and code %q", e, tt.status, tt.code)
			}
			if !tt.unknown && (e.Message != "no" || e.RequestID != policyRequest) {
				t.Errorf("got %+v, want the message and the request ID", e)
			}
			if n.Load() != 1 {
				t.Errorf("%d requests, want 1", n.Load())
			}
		})
	}
}

// A 200 with anything but the requested rules under another revision settles nothing.
func TestSetRefPolicyMalformed(t *testing.T) {
	const branch = "refs/heads/main"
	pinned := `,"required_checks":[` + policyCheck + `],"required_ssh_signers":[` + policyPin + `]`
	request := policyJSON(policyV1, policyRule(branch, pinned))
	valid := policyAnswer(request)
	for name, body := range map[string]string{
		"empty":             "",
		"null":              "null",
		"cut off":           valid[:len(valid)-1],
		"trailing data":     valid + "{}",
		"unknown member":    policyAnswer(policyJSON(policyV1+`,"x":1`, policyRule(branch, pinned))),
		"null member":       policyAnswer(policyJSON(policyV1, policyRule(branch, pinned+`,"ref":null`))),
		"same revision":     request,
		"no revision":       strings.Replace(valid, `"revision":"`+policyNext+`",`, "", 1),
		"no rules":          policyAnswer(policyJSON("")),
		"another rule":      policyAnswer(policyJSON(policyV1, policyRule("refs/heads/dev", ""), policyRule(branch, pinned))),
		"another branch":    policyAnswer(policyJSON(policyV1, policyRule("refs/heads/dev", pinned))),
		"another approvals": strings.Replace(valid, `"required_approvals":0`, `"required_approvals":1`, 1),
		"another check":     strings.Replace(valid, policyCheck, policyLint, 1),
		"another pin":       strings.Replace(valid, policyPin, policyLowPin, 1),
		"pins lost":         policyAnswer(policyJSON("", policyRule(branch, `,"required_checks":[`+policyCheck+`]`))),
		"version lost":      strings.Replace(valid, policyV1, "", 1),
		"too large":         valid + strings.Repeat(" ", refPolicyLimit),
	} {
		t.Run(name, func(t *testing.T) {
			c, _, _ := serve(t, http.StatusOK, body, nil)
			got, err := setPolicy(t.Context(), c, parsePolicy(t, request))
			checkPolicyError(t, got, err, true)
			if e, ok := errors.AsType[*Error](err); !ok || e.StatusCode != http.StatusOK {
				t.Errorf("err %v, want the status", err)
			}
			if errors.Is(err, ErrTooLarge) != (name == "too large") {
				t.Errorf("err %v, want ErrTooLarge only for the size", err)
			}
		})
	}
}

// After a lost reply, the caller sends the same policy again, and the second request is byte
// for byte the first, with the version that removing the last pin needs. The client doesn't
// do it on its own.
func TestSetRefPolicyLostReply(t *testing.T) {
	request := policyJSON(policyV1, policyRule("refs/heads/main", ""))
	answer := policyAnswer(policyJSON("", policyRule("refs/heads/main", "")))
	var bodies []string
	c := New("https://git.example", static("mgt_x"), &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		if bodies = append(bodies, string(b)); len(bodies) == 1 {
			return nil, fmt.Errorf("mgt_x: %w", io.ErrUnexpectedEOF)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(answer))}, nil
	})})
	p := parsePolicy(t, request)
	got, err := setPolicy(t.Context(), c, p)
	checkPolicyError(t, got, err, true)
	if _, ok := errors.AsType[*Error](err); ok || len(bodies) != 1 {
		t.Errorf("err %v after %d requests, want no *Error after 1", err, len(bodies))
	}
	if got, err := setPolicy(t.Context(), c, p); err != nil || *got.Revision != policyNext {
		t.Errorf("again: got %+v, %v", got, err)
	}
	if len(bodies) != 2 || bodies[0] != request || bodies[1] != request {
		t.Errorf("bodies %q, want %s twice", bodies, request)
	}

	// HTTP/2 lets a server refuse a stream, and http.Transport would then send it again.
	c, n := refuseHTTP2(t, []byte{0, 0, 4, 3, 0, 0, 0, 0, 1, 0, 0, 0, 7})
	got, err = setPolicy(t.Context(), c, p)
	checkPolicyError(t, got, err, true)
	if n.Load() != 1 {
		t.Errorf("HTTP/2: %d requests, want 1", n.Load())
	}
}

func TestSetRefPolicyBrokenAnswer(t *testing.T) {
	p := parsePolicy(t, policyJSON(""))
	for _, status := range []int{http.StatusOK, http.StatusConflict} {
		c := New("https://git.example", static("mgt_x"), &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
			body := io.MultiReader(strings.NewReader("{"), iotest.ErrReader(errors.New("mgt_x")))
			return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(body)}, nil
		})})
		got, err := setPolicy(t.Context(), c, p)
		checkPolicyError(t, got, err, true)
		if e, ok := errors.AsType[*Error](err); !ok || e.StatusCode != status {
			t.Errorf("err %v, want status %d", err, status)
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	c := New("https://git.example", static("mgt_x"), &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		cancel()
		return nil, errors.New("mgt_x")
	})})
	got, err := setPolicy(ctx, c, p)
	checkPolicyError(t, got, err, true)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err %v, want context.Canceled", err)
	}
}

// FuzzMatchRefPolicy checks that an accepted answer has exactly the requested rules and
// another revision.
func FuzzMatchRefPolicy(f *testing.F) {
	pinned := policyRule("refs/heads/main", `,"required_checks":[`+policyLint+`,`+policyCheck+`],"required_ssh_signers":[`+policyLowPin+`,`+policyPin+`]`)
	raw := policyRule("refs/heads/\xff", "")
	requests := []string{policyJSON(""), policyJSON("", raw), policyJSON(policyV1, pinned, raw)}
	for _, request := range requests {
		f.Add([]byte(request))
		f.Add([]byte(policyAnswer(request)))
		f.Add([]byte(policyAnswer(request) + "{}"))
	}
	f.Add([]byte("null"))
	f.Add([]byte(`{"revision":"","rules":[]}`))
	f.Add([]byte(policyAnswer(policyJSON(`,"ssh_signers_version":null`, raw))))
	f.Add([]byte(policyAnswer(policyJSON(policyV1, raw, pinned))))
	f.Fuzz(func(t *testing.T, b []byte) {
		for _, request := range requests {
			want := parsePolicy(t, request)
			rules, err := encodePolicyJSON(want.Rules)
			if err != nil {
				t.Fatal(err)
			}
			got, err := matchRefPolicy(b, *want.Revision, rules)
			if err != nil {
				if got != nil {
					t.Fatalf("got %+v with %v", got, err)
				}
				continue
			}
			if answer := parsePolicy(t, string(b)); !reflect.DeepEqual(*got, answer) {
				t.Fatalf("got %+v for %s", got, b)
			}
			if *got.Revision == *want.Revision || *got.Revision == "" && len(want.Rules) != 0 {
				t.Fatalf("accepted revision %q", *got.Revision)
			}
			if !reflect.DeepEqual(got.Rules, want.Rules) || !reflect.DeepEqual(got.SshSignersVersion, want.SshSignersVersion) {
				t.Fatalf("accepted %+v for %s", got, request)
			}
		}
	})
}

// FuzzRefPolicyError checks that only a whole error body with a fitting status and code is a
// refusal, and that no error holds a token.
func FuzzRefPolicyError(f *testing.F) {
	body := func(code, message string) []byte {
		return fmt.Appendf(nil, `{%s"message":%q,"request_id":%q}`, code, message, policyRequest)
	}
	const noRoom = `"code":"` + CodeManifestTooLarge + `",`
	for _, status := range []int{http.StatusForbidden, http.StatusConflict, http.StatusServiceUnavailable} {
		f.Add(status, body("", "no"))
		f.Add(status, body(noRoom, "no"))
	}
	f.Add(http.StatusConflict, body(`"code":null,`, "no"))
	f.Add(http.StatusConflict, body(`"code":"",`, "no"))
	f.Add(http.StatusConflict, body("", "the outcome is unknown"))
	f.Add(http.StatusForbidden, body("", "Bearer mgt_x"))
	f.Add(http.StatusForbidden, body("", "secret-token"))
	f.Add(http.StatusBadGateway, []byte("<html>"))
	f.Fuzz(func(t *testing.T, status int, b []byte) {
		err := refPolicyError(status, http.Header{}, b, "secret-token")
		e, ok := errors.AsType[*Error](err)
		if !ok || e.StatusCode != status {
			t.Fatalf("got %v for status %d", err, status)
		}
		if s := err.Error(); strings.Contains(s, "mgt_") || strings.Contains(s, "secret-token") {
			t.Fatalf("err holds a token: %q", s)
		}
		if errors.Is(err, ErrOutcomeUnknown) {
			if e.Code != "" {
				t.Fatalf("code %q with an unknown outcome", e.Code)
			}
			return
		}

		// Raw values tell a null code from a missing one.
		var raw map[string]jsontext.Value
		var body storageapiv1.Error
		if len(b) > errorBodyLimit || json.Unmarshal(b, &raw) != nil || json.Unmarshal(b, &body) != nil {
			t.Fatalf("refusal for body %q", b)
		}
		if body.Message == "" || e.Message != body.Message || strings.Contains(body.Message, "the outcome is unknown") ||
			!ulidForm.MatchString(body.RequestId) || e.RequestID != body.RequestId {
			t.Fatalf("got %+v for body %q", e, b)
		}
		if _, coded := raw["code"]; coded {
			if status != http.StatusConflict || body.Code == nil || *body.Code != CodeManifestTooLarge || e.Code != CodeManifestTooLarge {
				t.Fatalf("got %+v for body %q", e, b)
			}
		} else if e.Code != "" || status != http.StatusConflict && !slices.Contains(accountRefusals, status) {
			t.Fatalf("got %+v for body %q", e, b)
		}
	})
}

// The token source runs after the policy was checked, and can't change it.
func TestSetRefPolicyValuesCopied(t *testing.T) {
	request := policyJSON(policyV1, policyRule("refs/heads/main", `,"required_checks":[`+policyCheck+`],"required_ssh_signers":[`+policyPin+`]`))
	c, rec, _ := serve(t, http.StatusOK, policyAnswer(request), nil)
	p := parsePolicy(t, request)
	c.token = func(context.Context) (string, error) {
		r := &p.Rules[0]
		*p.Revision, *p.SshSignersVersion, *r.Ref, *r.RequiredApprovals = "", 2, "other", 9
		r.RefRaw[0], (*r.RequiredChecks)[0].Context, (*r.RequiredSshSigners)[0].AccountId = 'x', "other", "other"
		return "mgt_x", nil
	}
	if _, err := setPolicy(t.Context(), c, p); err != nil || rec.body != request {
		t.Errorf("err %v after sending %s", err, rec.body)
	}
}
