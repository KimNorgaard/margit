package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// fakeAPI answers the Storage API routes the CLI calls with fixed bodies,
// and records the last request.
type fakeAPI struct {
	method, path, auth, body string
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	f.method, f.path, f.auth, f.body = r.Method, r.URL.Path, r.Header.Get("Authorization"), string(b)
	repo := `{"id":"01K","org":"acme","name":"app","visibility":"private","default_branch":"refs/heads/main"}`
	switch {
	case r.URL.Path == "/-/api/v1/orgs" || r.URL.Path == "/-/api/v1/orgs/acme":
		_, _ = io.WriteString(w, `{"id":"01J","name":"acme"}`)
	case r.URL.Path == "/-/api/v1/orgs/acme/repos" && r.Method == http.MethodGet:
		_, _ = io.WriteString(w, `{"repositories":[`+repo+`,{"id":"01M","org":"acme","name":"web\u001b[31m","visibility":"public","default_branch":"refs/heads/dev"}]}`)
	case r.URL.Path == "/-/api/v1/orgs/acme/repos", r.URL.Path == "/-/api/v1/repos/acme/app":
		_, _ = io.WriteString(w, repo)
	case r.URL.Path == "/-/api/v1/tokens":
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"token":"mgt_new\u001b]0;x\u0007","id":"01T","expires":"2026-12-15T00:00:00Z"}`)
	case r.URL.Path == "/-/api/v1/revocations" && strings.Contains(string(b), "subject"):
		_, _ = io.WriteString(w, `{"token_id":"","subject":"serviceaccount:ci","before":"2026-12-14T12:01:00Z"}`)
	case r.URL.Path == "/-/api/v1/revocations":
		_, _ = io.WriteString(w, `{"token_id":"01T","subject":"","before":null}`)
	case r.URL.Path == "/-/api/v1/repos/acme/app/verify" && r.URL.Query().Get("git") == "true":
		_, _ = io.WriteString(w, `{"seq":2,"entries":2,"checkpoints":0,"packs":1,"bytes":100,"problems":[],"git_checked":true}`)
	case r.URL.Path == "/-/api/v1/repos/acme/failed/verify":
		_, _ = io.WriteString(w, `{"seq":2,"entries":2,"checkpoints":0,"packs":1,"bytes":100,"problems":[],"git_error":"no \u001b[2Jspace"}`)
	case r.URL.Path == "/-/api/v1/repos/acme/app/verify":
		_, _ = io.WriteString(w, `{"seq":2,"entries":2,"checkpoints":0,"packs":1,"bytes":100,"problems":[]}`)
	case r.URL.Path == "/-/api/v1/repos/acme/old/verify":
		_, _ = io.WriteString(w, `{"seq":7,"entries":7,"checkpoints":0,"packs":1,"bytes":100,"problems":[],"replay_stopped_at":5}`)
	case r.URL.Path == "/-/api/v1/repos/acme/bad/verify":
		_, _ = io.WriteString(w, `{"seq":2,"entries":2,"checkpoints":0,"packs":1,"bytes":100,"problems":[{"key":"repos/x/packs/p","message":"hash \u001b[2Jmismatch"}]}`)
	case r.URL.Path == "/-/api/v1/repos/acme/app/usage":
		_, _ = io.WriteString(w, `{"seq":2,"refs":1,"packs":1,"pack_bytes":90,"index_bytes":10,"pending_entries":2,"checkpointed":false}`)
	case r.URL.Path == "/-/api/v1/orgs/evil":
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"message":"no \u001b]0;pwned\u0007access","request_id":"01R"}`)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"message":"not found","request_id":"01N"}`)
	}
}

// cli runs margit with args against api, with the environment in vars.
func cli(t *testing.T, api *fakeAPI, vars map[string]string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	all := map[string]string{"MARGIT_HOST": srv.URL, "MARGIT_TOKEN": "mgt_x"}
	for k, v := range vars {
		all[k] = v
	}
	return runIn(t, t.TempDir(), all, args...)
}

// runIn runs margit with args, the environment in vars and the user config
// directory dir.
func runIn(t *testing.T, dir string, vars map[string]string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	return runIdP(t, dir, nil, vars, args...)
}

// runIdP is runIn with a transport for requests to the IdP.
func runIdP(t *testing.T, dir string, idp http.RoundTripper, vars map[string]string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	return invoke(t, invocation{dir: dir, idp: idp, vars: vars}, args...)
}

// invocation is what a test passes to margit besides its arguments.
type invocation struct {
	dir   string
	idp   http.RoundTripper
	stdin string
	vars  map[string]string
}

func invoke(t *testing.T, in invocation, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errb bytes.Buffer
	e := env{strings.NewReader(in.stdin), &out, &errb, func(k string) string { return in.vars[k] }, func() (string, error) { return in.dir, nil }, in.idp, nil}
	code = run(context.Background(), args, e)
	return code, out.String(), errb.String()
}

func TestCommands(t *testing.T) {
	tests := []struct {
		args               []string
		method, path, body string
		want               string
	}{
		{[]string{"org", "create", "acme"}, "POST", "/-/api/v1/orgs", `{"name":"acme"}`, "name:  acme\nid:    01J\n"},
		{[]string{"org", "view", "acme"}, "GET", "/-/api/v1/orgs/acme", "", "name:  acme\nid:    01J\n"},
		{[]string{"repo", "create", "acme/app"}, "POST", "/-/api/v1/orgs/acme/repos", `{"name":"app"}`, "name:            acme/app\nid:              01K\nvisibility:      private\ndefault branch:  refs/heads/main\n"},
		{[]string{"repo", "create", "acme/app", "--default-branch", "refs/heads/dev"}, "POST", "/-/api/v1/orgs/acme/repos", `{"default_branch":"refs/heads/dev","name":"app"}`, ""},
		{[]string{"repo", "create", "acme/app", "--default-branch", ""}, "POST", "/-/api/v1/orgs/acme/repos", `{"default_branch":"","name":"app"}`, ""},
		{[]string{"repo", "view", "acme/app"}, "GET", "/-/api/v1/repos/acme/app", "", "name:            acme/app\nid:              01K\nvisibility:      private\ndefault branch:  refs/heads/main\n"},
		{[]string{"repo", "edit", "acme/app", "--visibility", "public"}, "PATCH", "/-/api/v1/repos/acme/app", `{"visibility":"public"}`, ""},
		{[]string{"repo", "edit", "acme/app", "--default-branch", ""}, "PATCH", "/-/api/v1/repos/acme/app", `{"default_branch":""}`, ""},
		{[]string{"repo", "list", "acme"}, "GET", "/-/api/v1/orgs/acme/repos", "", "NAME          VISIBILITY  DEFAULT BRANCH\nacme/app      private     refs/heads/main\nacme/web[31m  public      refs/heads/dev\n"},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			api := &fakeAPI{}
			code, out, errs := cli(t, api, nil, tt.args...)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, errs)
			}
			if api.method != tt.method || api.path != tt.path || api.body != tt.body || api.auth != "Bearer mgt_x" {
				t.Errorf("request %s %s %q auth %q", api.method, api.path, api.body, api.auth)
			}
			if tt.want != "" && out != tt.want {
				t.Errorf("stdout\n%q\nwant\n%q", out, tt.want)
			}
		})
	}
}

func TestJSON(t *testing.T) {
	code, out, _ := cli(t, &fakeAPI{}, nil, "repo", "view", "acme/app", "--json")
	var r storageapiv1.Repository
	if err := json.Unmarshal([]byte(out), &r); code != 0 || err != nil || r.Name != "app" || r.DefaultBranch != "refs/heads/main" {
		t.Fatalf("exit %d, %v: %s", code, err, out)
	}
	code, out, _ = cli(t, &fakeAPI{}, nil, "repo", "list", "acme", "--json")
	var list []storageapiv1.Repository
	if err := json.Unmarshal([]byte(out), &list); code != 0 || err != nil || len(list) != 2 || list[1].Name != "web\x1b[31m" {
		t.Fatalf("exit %d, %v: %s", code, err, out)
	}
	code, out, _ = cli(t, &fakeAPI{}, nil, "org", "view", "acme", "--json")
	var o storageapiv1.Organization
	if err := json.Unmarshal([]byte(out), &o); code != 0 || err != nil || o.Id != "01J" {
		t.Fatalf("exit %d, %v: %s", code, err, out)
	}
}

func TestErrors(t *testing.T) {
	code, out, errs := cli(t, &fakeAPI{}, nil, "org", "view", "evil")
	if code != 1 || out != "" || errs != "margit: no ]0;pwnedaccess (request 01R)\n" {
		t.Errorf("exit %d, stderr %q", code, errs)
	}
	if code, _, _ := cli(t, &fakeAPI{}, nil, "org", "view", ".."); code != 1 {
		t.Errorf("name ..: exit %d, want 1", code)
	}
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{
		{"bogus"},
		{"repo", "bogus"},
		{"org", "view"},
		{"org", "view", "a", "b"},
		{"org", "view", "acme", "--nope"},
		{"repo", "view", "acme"},
		{"repo", "view", "acme/app/x"},
		{"repo", "view", "/app"},
		{"repo", "create", "acme/"},
		{"repo", "edit", "acme/app"},
		{"repo", "ref-policy", "bogus"},
		{"repo", "ref-policy", "view"},
		{"repo", "ref-policy", "view", "acme"},
		{"repo", "ref-policy", "replace", "--repo-id", "01K", "--file", "policy.json", "--apply"},
		{"repo", "ref-policy", "replace", "acme", "--repo-id", "01K", "--file", "policy.json", "--apply"},
		{"repo", "ref-policy", "replace", "acme/app", "--repo-id", "01K", "--apply"},
		{"repo", "ref-policy", "replace", "acme/app", "--repo-id", "01K", "--file=", "--apply"},
		{"repo", "ref-policy", "replace", "acme/app", "--file", "policy.json", "--apply"},
		{"repo", "ref-policy", "replace", "acme/app", "--repo-id=", "--file", "policy.json", "--apply"},
		{"repo", "ref-policy", "replace", "acme/app", "--repo-id", "01K", "--file", "policy.json", "--dry-run", "--json"},
		{"status", "acme/app"},
		{"status", "acme", strings.Repeat("a", 40)},
		{"status", "acme/app", "abcdef"},
		{"status", "acme/app", strings.Repeat("A", 40)},
		{"status", "acme/app", strings.Repeat("0", 40)},
		{"approve"},
		{"approve", "acme/app", "pr", "version"},
		{"approve", "--retry="},
		{"approve", "--retry", "../op"},
		{"approve", "--retry", strings.Repeat("0", 26), "--marker="},
		{"approve", "--retry", strings.Repeat("0", 26), "acme/app"},
		{"version", "x"},
	} {
		api := &fakeAPI{}
		code, _, errs := cli(t, api, nil, args...)
		if code != 2 || !strings.HasPrefix(errs, "margit: ") {
			t.Errorf("%v: exit %d, stderr %q", args, code, errs)
		}
		if api.method != "" {
			t.Errorf("%v: sent a request", args)
		}
	}
}

func TestHelpAndVersion(t *testing.T) {
	for _, args := range [][]string{nil, {"repo"}, {"org"}, {"--help"}, {"version"}, {"--version"}} {
		code, out, _ := cli(t, &fakeAPI{}, nil, args...)
		if code != 0 || out == "" {
			t.Errorf("%v: exit %d, stdout %q", args, code, out)
		}
	}
}

func TestTarget(t *testing.T) {
	tests := []struct {
		name, flag, envHost, envToken string
		host, token                   string
		usage                         bool
	}{
		{"env host and token", "", "Git.Example.com", "t", "https://git.example.com", "t", false},
		{"flag wins", "other.example", "git.example.com", "", "https://other.example", "", false},
		{"token stays with its host", "other.example", "git.example.com", "t", "https://other.example", "", false},
		{"same host in another form", "https://GIT.example.com:443/", "git.example.com", "t", "https://git.example.com", "t", false},
		{"token without host", "git.example.com", "", "t", "", "", true},
		{"no host", "", "", "", "", "", true},
		{"bad flag host", "http://git.example.com", "", "", "", "", true},
		{"bad env host", "git.example.com", "http://evil.example", "t", "", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vars := map[string]string{"MARGIT_HOST": tt.envHost, "MARGIT_TOKEN": tt.envToken}
			dir := t.TempDir()
			g := &globals{env: env{getenv: func(k string) string { return vars[k] }, configDir: func() (string, error) { return dir, nil }}, host: tt.flag}
			c, err := g.target(context.Background())
			host, token := c.host, c.token
			if tt.usage {
				if !isUsage(err) {
					t.Fatalf("err %v, want a usage error", err)
				}
				return
			}
			if err != nil || host != tt.host || token != tt.token {
				t.Errorf("got %q %q %v, want %q %q", host, token, err, tt.host, tt.token)
			}
		})
	}
}

func TestTokenNeedsHost(t *testing.T) {
	code, _, errs := cli(t, &fakeAPI{}, map[string]string{"MARGIT_HOST": ""}, "org", "view", "acme", "--host", "git.example.com")
	if code != 2 || errs != "margit: usage: MARGIT_TOKEN needs MARGIT_HOST\n" {
		t.Errorf("exit %d, stderr %q", code, errs)
	}
}

func TestNoTokenForOtherHost(t *testing.T) {
	api := &fakeAPI{}
	srv := httptest.NewServer(api)
	defer srv.Close()
	code, _, errs := cli(t, api, map[string]string{"MARGIT_HOST": "https://git.example.com"}, "org", "view", "acme", "--host", srv.URL)
	if code != 0 || api.auth != "" {
		t.Errorf("exit %d %s, Authorization %q, want none", code, errs, api.auth)
	}
}

func TestNormalizeHost(t *testing.T) {
	good := map[string]string{
		"git.example.com":             "https://git.example.com",
		"GIT.Example.COM":             "https://git.example.com",
		"git.example.com:8443":        "https://git.example.com:8443",
		"https://git.example.com:443": "https://git.example.com",
		"https://git.example.com/":    "https://git.example.com",
		"http://127.0.0.1:8080":       "http://127.0.0.1:8080",
		"http://localhost":            "http://localhost",
		"http://localhost:80":         "http://localhost",
		"http://[::1]:9000":           "http://[::1]:9000",
		"https://[::1]":               "https://[::1]",
		"https://[::1]:443":           "https://[::1]",
	}
	for in, want := range good {
		if got, err := normalizeHost(in); err != nil || got != want {
			t.Errorf("normalizeHost(%q) = %q, %v, want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"", "http://git.example.com", "http://10.0.0.1", "ftp://git.example.com", "https://user@git.example.com",
		"https://git.example.com/path", "https://git.example.com?q", "https://git.example.com?", "https://git.example.com#f",
		"https://", "https://:443", "git example", "mailto:x@example.com", "https://[fe80::1%25en0]", "foo%25bar",
	} {
		if got, err := normalizeHost(in); !isUsage(err) {
			t.Errorf("normalizeHost(%q) = %q, %v, want a usage error", in, got, err)
		}
	}
}

func TestWriteError(t *testing.T) {
	w := failWriter{}
	if writeTable(w, []string{"NAME"}, nil) == nil || writeFields(w, "a", "b") == nil {
		t.Error("a failed write was lost")
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestSanitize(t *testing.T) {
	if got := sanitize("a\x1b[31mb\x07c\u009bd\ne\tf"); got != "a[31mbcdef" {
		t.Errorf("sanitize = %q", got)
	}
}

func isUsage(err error) bool {
	return errors.Is(err, errUsage)
}

// A refresh contacts storage, so a retry must compare origins even before
// it refreshes a stored login.
func TestApprovalTargetBeforeRefresh(t *testing.T) {
	dir := t.TempDir()
	writeHosts(t, dir, map[string]*entry{"https://other.example": {RefreshToken: "refresh"}})
	g := &globals{env: env{getenv: func(string) string { return "" }, configDir: func() (string, error) { return dir, nil }}}
	if _, err := g.targetFor(t.Context(), "https://git.example"); !errors.Is(err, errDifferentHost) {
		t.Errorf("got %v, want a different host before refresh", err)
	}
}

func TestApprovalRefreshWriteFailure(t *testing.T) {
	const host = "https://git.example"
	dir := t.TempDir()
	secrets := useFakeHelper(t)
	seedHelper(t, secrets, host, secret{RefreshToken: "r1"})
	idp := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Fail the save after the IdP rotates the token, not the initial
		// test of whether the helper can still write.
		t.Setenv("FAKE_HELPER_FAIL", "store")
		w.Header().Set("Content-Type", "application/json")
		writeTestJSON(w, map[string]string{"access_token": "at", "refresh_token": "rotated", "id_token": "idt"})
	}))
	t.Cleanup(idp.Close)
	writeHosts(t, dir, map[string]*entry{host: {CredentialStore: "test", TokenEndpoint: idp.URL, ClientID: "cli"}})
	code, _, errs := runIdP(t, dir, idp.Client().Transport, nil, append([]string{"approve"}, approveArgs()...)...)
	if code != 1 || !strings.Contains(errs, "could not save the storage login") || strings.Contains(errs, "boom") || strings.Contains(errs, "rotated") {
		t.Errorf("exit %d, stderr %q", code, errs)
	}
}

func TestApprovalLoginErrors(t *testing.T) {
	args := append([]string{"approve"}, approveArgs()...)
	for _, tc := range []struct {
		host string
		code int
		want string
	}{
		{"https://user:secret@git.example", 2, "MARGIT_HOST"},
		{"https://git.example", 1, "run margit auth login"},
	} {
		code, _, errs := runIn(t, t.TempDir(), map[string]string{"MARGIT_HOST": tc.host}, args...)
		if code != tc.code || !strings.Contains(errs, tc.want) || strings.Contains(errs, "secret") {
			t.Errorf("exit %d, stderr %q", code, errs)
		}
	}
}
