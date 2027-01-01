package main

import (
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const (
	policyRevision = "01JF0000000000000000000041"
	policyAccount  = "01JF0000000000000000000042"
)

func runRefPolicy(t *testing.T, status int, body string, flags ...string) (code int, stdout, stderr string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/-/api/v1/repos/acme/app/ref-policy" || r.Header.Get("Authorization") != "Bearer mgt_x" {
			t.Errorf("request %s %s, Authorization %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	args := append([]string{"repo", "ref-policy", "view", "acme/app"}, flags...)
	return runIn(t, t.TempDir(), map[string]string{"MARGIT_HOST": srv.URL, "MARGIT_TOKEN": "mgt_x"}, args...)
}

func TestRefPolicyView(t *testing.T) {
	raw := func(name string) string { return base64.StdEncoding.EncodeToString([]byte(name)) }
	fingerprint := "SHA256:" + strings.Repeat("A", 43)

	// The last two branches have the same ref. The control character in the first is
	// one that git allows in a name.
	full := `{"revision":"` + policyRevision + `","rules":[` +
		`{"ref":"refs/heads/a` + "\u009b" + `31m","ref_raw":"` + raw("refs/heads/a\u009b31m") + `","required_approvals":0},` +
		`{"ref":"refs/heads/main","ref_raw":"` + raw("refs/heads/main") + `","required_approvals":2,` +
		`"required_checks":[{"context":"build","reporter":"serviceaccount:ci"},{"context":"build","reporter":"serviceaccount:lint"}],` +
		`"required_ssh_signers":[{"account_id":"` + policyAccount + `","fingerprint":"` + fingerprint + `"}]},` +
		`{"ref":"refs/heads/x` + "\uFFFD" + `","ref_raw":"` + raw("refs/heads/x\uFFFD") + `","required_approvals":1},` +
		`{"ref":"refs/heads/x` + "\uFFFD" + `","ref_raw":"` + raw("refs/heads/x\xff") + `","required_approvals":1}` +
		`],"ssh_signers_version":1}`

	for name, tc := range map[string]struct{ body, want string }{
		"never set": {`{"revision":"","rules":[]}`, "revision:  none (never set)\nrules:     0\n"},
		"cleared":   {`{"revision":"` + policyRevision + `","rules":[]}`, "revision:  " + policyRevision + "\nrules:     0\n"},
		"full": {full, `revision:             ` + policyRevision + `
rules:                4
branch:               "refs/heads/a\u009b31m"
required approvals:   0
branch:               "refs/heads/main"
required approvals:   2
required check:       "build" from serviceaccount:ci
required check:       "build" from serviceaccount:lint
required SSH signer:  ` + policyAccount + " " + fingerprint + `
branch:               "refs/heads/x\ufffd"
required approvals:   1
branch:               "refs/heads/x\xff"
required approvals:   1
`},
	} {
		t.Run(name, func(t *testing.T) {
			if code, out, errs := runRefPolicy(t, http.StatusOK, tc.body); code != 0 || out != tc.want || errs != "" {
				t.Errorf("exit %d, stderr %q, stdout\n%s\nwant\n%s", code, errs, out, tc.want)
			}

			// The body is a valid PUT, so --json must keep all of it.
			if code, out, errs := runRefPolicy(t, http.StatusOK, tc.body, "--json"); code != 0 || out != tc.body+"\n" || errs != "" {
				t.Errorf("--json: exit %d, stderr %q, stdout\n%s\nwant\n%s", code, errs, out, tc.body)
			}
		})
	}
}

func TestRefPolicyViewErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		status     int
		body, want string
	}{
		"not found":    {http.StatusNotFound, `{"message":"not \u001b[2Jfound","request_id":"01N"}`, "margit: not [2Jfound (request 01N)\n"},
		"unauthorized": {http.StatusUnauthorized, `{"message":"log in","request_id":"01N"}`, "margit: log in (request 01N)\n"},
		"incomplete":   {http.StatusOK, `{"rules":[]}`, "ref policy without revision or rules"},
	} {
		for _, flags := range [][]string{nil, {"--json"}} {
			code, out, errs := runRefPolicy(t, tc.status, tc.body, flags...)
			if code != 1 || out != "" || !strings.Contains(errs, tc.want) {
				t.Errorf("%s %v: exit %d, stdout %q, stderr %q", name, flags, code, out, errs)
			}
		}
	}
}
