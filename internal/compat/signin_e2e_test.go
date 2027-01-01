//go:build e2e

package compat

import (
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/audit"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// beforeApprovalSignIn is a commit whose LoginState has only version 1. No release is
// such a build with accounts, so the test builds it from the local repository.
const beforeApprovalSignIn = "c610b2b0437ecb0d9c5bbd3fc9370899bbbbdc9d"

// oldSignIn names the environment variable that turns on TestSignInAcrossUpgrade, which
// needs a clone that has beforeApprovalSignIn.
const oldSignIn = "MARGIT_TEST_OLD_SIGNIN"

const callbackPath = "/-/auth/callback"

// unknownLogin is how a pod logs that it refused a sign-in because it doesn't know the
// login state of an approval. A 400 alone can also mean that the cookie was missing.
const unknownLogin = `"reason":"token: invalid: login schema version 2"`

// TestSignInAcrossUpgrade starts each sign-in on a pod of the current code. The older
// pod completes an ordinary one and refuses one for an approval. The current code
// completes a new sign-in for the same approval. See docs/adr/0091-browser-approval.md and docs/releasing.md.
func TestSignInAcrossUpgrade(t *testing.T) {
	if os.Getenv(oldSignIn) == "" {
		t.Skip(oldSignIn + " is not set")
	}
	olderBin, currentBin := buildCommit(t, beforeApprovalSignIn), buildCurrent(t)
	setStoreEnv(t)
	x := newExternal(t)
	e := newEnv(t)

	// The marker file names the repository's ID, so the repository comes first.
	p := e.serve(currentBin)
	e.issueAdmin(currentBin)
	e.token = e.admin
	e.call(p, "POST", "/orgs", map[string]any{"name": "two"}, nil)
	e.call(p, "POST", "/orgs/two/repos", map[string]any{"name": "app"}, nil)
	e.push(p, "two")
	var r storageapiv1.Repository
	e.call(p, "GET", "/repos/two/app", nil, &r)
	p.stop(t)

	m := move{repoID: r.Id}
	flags := e.enroll(currentBin, x, &m)
	e.enableReview(currentBin, x, m)
	older := e.serve(olderBin, flags...)
	current := e.serve(currentBin, append(slices.Clone(flags), "-review-forge-url=https://forge.example.com")...)
	e.token = m.token
	e.propose(current, &m)
	e.open(current, x, &m)

	approve := "/-/review/approve?" + url.Values{
		"org": {"two"}, "repo": {"app"}, "repository_id": {m.repoID},
		"pull_request_id": {m.merge.PullRequestId}, "version_id": {m.merge.VersionId},
	}.Encode()
	for _, tc := range []struct {
		name, target string
		callback     *pod
		want         outcome
	}{
		{"ordinary on older", "/-/auth/login", older, outcome{status: http.StatusOK, path: callbackPath, token: true, redeemed: 1, events: 1}},
		{"approval on older", approve, older, outcome{status: http.StatusBadRequest, path: callbackPath, unknown: 1}},
		{"approval on current", approve, current, outcome{status: http.StatusOK, path: "/-/review/confirm", confirmation: true, redeemed: 1, events: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := e.signIn(t, x, current, tc.callback, tc.target); got != tc.want {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func (e *env) checkSSHLogin(x *external, p *pod) {
	e.Helper()
	// HTTP is ready before the pod has checked the registry epoch.
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	e.waitFor("the SSH login page", 30*time.Second, func() bool {
		req, err := http.NewRequestWithContext(e.Context(), http.MethodGet, "http://"+p.addr+"/-/ssh/keys", nil)
		if err != nil {
			e.Fatal(err)
		}
		res, err := client.Do(req)
		if err != nil {
			e.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		if res.StatusCode == http.StatusServiceUnavailable {
			return false
		}
		if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/-/ssh/login" {
			e.Fatalf("SSH login redirect: status %d", res.StatusCode)
		}
		return true
	})
	want := outcome{status: http.StatusOK, path: "/-/ssh/keys", ssh: true, redeemed: 1, events: 1}
	if got := e.signIn(e.T, x, p, p, "/-/ssh/login"); got != want {
		e.Fatalf("SSH login: got %+v, want %+v", got, want)
	}
}

// outcome is what a sign-in ended in. It holds no credential, so a test can print it.
type outcome struct {
	status int
	path   string

	// A browser can get an access token, an approval confirmation or an SSH confirmation.
	token, confirmation, ssh bool

	// redeemed is the number of codes that the identity provider exchanged, and events
	// that of new audit events.
	redeemed int64
	events   int

	// unknown is the number of times that the callback's pod logged unknownLogin.
	unknown int
}

// signIn opens target in a new browser and follows its redirects. A proxy on publicURL
// sends the callback to one pod and every other request to start, as a load balancer
// can during an upgrade.
func (e *env) signIn(t *testing.T, x *external, start, callback *pod, target string) outcome {
	t.Helper()
	edge := httptest.NewTLSServer(&httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		p := start
		if r.In.URL.Path == callbackPath {
			p = callback
		}
		r.SetURL(&url.URL{Scheme: "http", Host: p.addr})
		r.Out.Host = r.In.Host
	}})
	defer edge.Close()

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}

	// The edge's transport sends requests for publicURL to the edge. It also trusts x,
	// because httptest gives both the same certificate.
	browser := &http.Client{Transport: edge.Client().Transport, Jar: jar}
	// Collect both the login cookie and its replacement for the golden dump check.
	browser.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return http.ErrUseLastResponse
		}
		for _, c := range r.Response.Cookies() {
			if c.Value != "" {
				x.secrets = append(x.secrets, c.Value)
			}
		}
		return nil
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, publicURL+target, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	redeemed, events, unknown := x.redeemed.Load(), e.auditEvents(t), callback.unknownLogins(t)
	resp, err := browser.Do(req)
	if err != nil {
		// The error can quote the URL of the callback, which holds the code.
		t.Fatalf("the sign-in failed with a %T", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read the last page: %v", err)
	}
	got := outcome{
		status: resp.StatusCode, path: resp.Request.URL.Path, token: strings.Contains(string(body), "mgt_"),
		redeemed: x.redeemed.Load() - redeemed, events: e.auditEvents(t) - events,
		unknown: callback.unknownLogins(t) - unknown,
	}
	for _, c := range jar.Cookies(req.URL) {
		got.confirmation = got.confirmation || c.Name == "__Host-margit-review"
		got.ssh = got.ssh || c.Name == "__Host-margit-ssh"
	}
	return got
}

func (p *pod) unknownLogins(t *testing.T) int {
	t.Helper()
	return strings.Count(p.stderr(t), unknownLogin)
}

// auditEvents returns the number of audit events in the bucket.
func (e *env) auditEvents(t *testing.T) int {
	t.Helper()
	n := 0
	for _, err := range e.store.List(t.Context(), audit.Prefix, "") {
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
	return n
}

// buildCommit builds a commit of the local repository and returns its margit-store. It
// changes nothing in the repository and downloads no modules.
func buildCommit(t *testing.T, commit string) string {
	t.Helper()
	dir := t.TempDir()
	src, archive := filepath.Join(dir, "src"), filepath.Join(dir, "src.tar")
	if err := os.Mkdir(src, 0o700); err != nil {
		t.Fatal(err)
	}

	// In a subdirectory, git archive leaves out the rest of the tree.
	mustGit(t, filepath.Join("..", ".."), "archive", "--output="+archive, commit)
	if out, err := exec.CommandContext(t.Context(), "tar", "-xf", archive, "-C", src).CombinedOutput(); err != nil {
		t.Fatalf("tar: %v\n%s", err, out)
	}
	bin := filepath.Join(dir, "older", "margit-store")
	build(t, "GOPROXY=off", "build", "-C", src, "-race", "-o", bin, "./cmd/margit-store")
	return bin
}
