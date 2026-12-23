package main

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeIdP serves OIDC discovery, device authorization and a token endpoint
// over TLS.
type fakeIdP struct {
	srv *httptest.Server

	mu sync.Mutex
	// issuer, verificationURI, tokenEndpoint and deviceEndpoint replace the
	// defaults.
	issuer, verificationURI, tokenEndpoint, deviceEndpoint string
	// deviceErrors are answered, in order, to device-code polls before a
	// token.
	deviceErrors     []string
	noRefreshToken   bool
	refreshNoIDToken bool
	loginNoIDToken   bool
	refreshToken     string
	refreshes        int
	scopes           string
}

func newFakeIdP(t *testing.T) *fakeIdP {
	t.Helper()
	f := &fakeIdP{}
	f.srv = httptest.NewTLSServer(f)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeIdP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = r.ParseForm()
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		writeTestJSON(w, map[string]string{
			"issuer":                        or(f.issuer, f.srv.URL),
			"device_authorization_endpoint": or(f.deviceEndpoint, f.srv.URL+"/device"),
			"token_endpoint":                or(f.tokenEndpoint, f.srv.URL+"/token"),
		})
	case "/redirect/.well-known/openid-configuration":
		http.Redirect(w, r, "/.well-known/openid-configuration", http.StatusFound)
	case "/device":
		f.scopes = r.PostForm.Get("scope")
		writeTestJSON(w, map[string]any{
			"device_code": "dc", "user_code": "ABCD-\x1b[2J", "expires_in": 600, "interval": 1,
			"verification_uri": or(f.verificationURI, f.srv.URL+"/verify"),
		})
	case "/token":
		f.token(w, r)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeIdP) token(w http.ResponseWriter, r *http.Request) {
	fail := func(code string) {
		w.WriteHeader(http.StatusBadRequest)
		writeTestJSON(w, map[string]string{"error": code, "error_description": "\x1b[2Jsecret detail"})
	}
	resp := map[string]any{"access_token": "at", "token_type": "Bearer", "expires_in": 300}
	switch r.PostForm.Get("grant_type") {
	case "urn:ietf:params:oauth:grant-type:device_code":
		if len(f.deviceErrors) > 0 {
			code := f.deviceErrors[0]
			f.deviceErrors = f.deviceErrors[1:]
			fail(code)
			return
		}
		if !f.loginNoIDToken {
			resp["id_token"] = "idt-login"
		}
		if !f.noRefreshToken {
			f.refreshToken = "r1"
			resp["refresh_token"] = f.refreshToken
		}
	case "refresh_token":
		f.refreshes++
		if r.PostForm.Get("refresh_token") != f.refreshToken || f.refreshToken == "" {
			fail("invalid_grant")
			return
		}
		f.refreshToken = fmt.Sprintf("r%d", f.refreshes+1)
		resp["refresh_token"] = f.refreshToken
		if !f.refreshNoIDToken {
			resp["id_token"] = "idt-refresh"
		}
	default:
		fail("unsupported_grant_type")
		return
	}
	writeTestJSON(w, resp)
}

// fakeAuth is a margit host's auth endpoints and one API route.
type fakeAuth struct {
	t   *testing.T
	idp *fakeIdP
	srv *httptest.Server

	mu sync.Mutex
	// issuer replaces the IdP's URL in the config.
	issuer       string
	noClientID   bool
	lifetime     time.Duration
	failExchange bool
	// denyExchange refuses the person, as storage's account checks do.
	denyExchange bool
	// badToken replaces the exchanged token.
	badToken string
	// redirect sends /-/auth/config to a copy of itself.
	redirect   bool
	configHits int
	exchanged  []string
	apiAuth    []string
}

func newFakeAuth(t *testing.T, idp *fakeIdP) *fakeAuth {
	t.Helper()
	a := &fakeAuth{t: t, idp: idp, lifetime: 8 * time.Hour}
	a.srv = httptest.NewServer(a)
	t.Cleanup(a.srv.Close)
	return a
}

func (a *fakeAuth) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/-/auth/config", "/-/auth/config2":
		if a.redirect && r.URL.Path == "/-/auth/config" {
			http.Redirect(w, r, "/-/auth/config2", http.StatusFound)
			return
		}
		a.configHits++
		clientID := "margit-cli"
		if a.noClientID {
			clientID = ""
		}
		writeTestJSON(w, map[string]any{"issuer": or(a.issuer, a.idp.srv.URL), "client_id": clientID, "scopes": []string{"openid", "offline_access"}})
	case "/-/auth/token":
		_ = r.ParseForm()
		a.exchanged = append(a.exchanged, r.PostForm.Get("subject_token"))
		if a.failExchange || r.PostForm.Get("subject_token_type") != "urn:ietf:params:oauth:token-type:id_token" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
			return
		}
		if a.denyExchange {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":"access_denied"}`)
			return
		}
		writeTestJSON(w, map[string]any{"access_token": or(a.badToken, testToken(a.t, "user:alice", time.Now().Add(a.lifetime))), "token_type": "Bearer"})
	case "/-/api/v1/orgs/acme/repos":
		a.apiAuth = append(a.apiAuth, r.Header.Get("Authorization"))
		_, _ = io.WriteString(w, `{"repositories":[]}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func writeTestJSON(w io.Writer, v any) {
	_ = json.MarshalWrite(w, v)
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// loginEnv is a fake IdP, a fake host and a config directory.
type loginEnv struct {
	t    *testing.T
	idp  *fakeIdP
	host *fakeAuth
	dir  string
}

func newLoginEnv(t *testing.T) *loginEnv {
	t.Helper()
	idp := newFakeIdP(t)
	return &loginEnv{t, idp, newFakeAuth(t, idp), t.TempDir()}
}

func (l *loginEnv) run(args ...string) (code int, stdout, stderr string) {
	l.t.Helper()
	return runIdP(l.t, l.dir, l.idp.srv.Client().Transport, map[string]string{"MARGIT_HOST": l.host.srv.URL}, args...)
}

func (l *loginEnv) entry() *entry {
	l.t.Helper()
	return readHosts(l.t, l.dir)[l.host.srv.URL]
}

func (l *loginEnv) login() {
	l.t.Helper()
	if code, _, errs := l.run("auth", "login"); code != 0 {
		l.t.Fatalf("login: exit %d, %q", code, errs)
	}
}

func TestLogin(t *testing.T) {
	l := newLoginEnv(t)
	code, out, errs := l.run("auth", "login")
	want := "Open " + l.idp.srv.URL + "/verify and enter the code ABCD-[2J\nlogged in to " + l.host.srv.URL + " as user:alice\n"
	if code != 0 || out != "" || errs != want {
		t.Fatalf("exit %d\nstdout %q\nstderr %q\nwant   %q", code, out, errs, want)
	}
	e := l.entry()
	if e == nil || e.Issuer != l.idp.srv.URL || e.ClientID != "margit-cli" || e.TokenEndpoint != l.idp.srv.URL+"/token" ||
		!strings.HasPrefix(e.Token, tokenPrefix) || e.RefreshToken != "r1" || e.CredentialStore != "" {
		t.Fatalf("entry %+v", e)
	}
	if l.idp.scopes != "openid offline_access" || l.host.exchanged[0] != "idt-login" {
		t.Errorf("scopes %q, exchanged %q", l.idp.scopes, l.host.exchanged)
	}
	if code, _, _ := l.run("repo", "list", "acme"); code != 0 || l.host.apiAuth[0] != "Bearer "+e.Token {
		t.Errorf("repo list: exit %d, auth %q", code, l.host.apiAuth)
	}

	// A new login replaces the whole entry.
	l.idp.noRefreshToken = true
	l.login()
	if e := l.entry(); e.RefreshToken != "" {
		t.Errorf("a refresh token survived a new login: %+v", e)
	}
}

func TestLoginDeviceFlow(t *testing.T) {
	for _, tt := range []struct {
		errors []string
		code   int
	}{
		{[]string{"authorization_pending"}, 0},
		{[]string{"slow_down"}, 0},
		{[]string{"access_denied"}, 1},
		{[]string{"authorization_pending", "expired_token"}, 1},
	} {
		t.Run(strings.Join(tt.errors, ","), func(t *testing.T) {
			t.Parallel()
			l := newLoginEnv(t)
			l.idp.deviceErrors = tt.errors
			code, _, errs := l.run("auth", "login")
			if code != tt.code || strings.Contains(errs, "secret detail") {
				t.Errorf("exit %d, %q", code, errs)
			}
			if (l.entry() != nil) != (tt.code == 0) {
				t.Errorf("entry %+v", l.entry())
			}
		})
	}
}

// TestLoginRefuses checks the IdP and verification URLs a login trusts.
func TestLoginRefuses(t *testing.T) {
	for name, set := range map[string]func(*loginEnv){
		"http issuer":              func(l *loginEnv) { l.host.issuer = "http://127.0.0.1:1" },
		"issuer without host":      func(l *loginEnv) { l.host.issuer = "https:///x" },
		"discovery of another":     func(l *loginEnv) { l.idp.issuer = "https://idp.example" },
		"discovery redirect":       func(l *loginEnv) { l.host.issuer = l.idp.srv.URL + "/redirect"; l.idp.issuer = l.host.issuer },
		"http token endpoint":      func(l *loginEnv) { l.idp.tokenEndpoint = "http://127.0.0.1:1/token" },
		"http verification URI":    func(l *loginEnv) { l.idp.verificationURI = "http://idp.example/verify" },
		"escape in verification":   func(l *loginEnv) { l.idp.verificationURI = "https://idp.example/\x1b]0;pwned\a" },
		"failed exchange":          func(l *loginEnv) { l.host.failExchange = true },
		"host redirect":            func(l *loginEnv) { l.host.redirect = true },
		"newline in token":         func(l *loginEnv) { l.host.badToken = "mgt_x\nusername=attacker" },
		"verification URI no host": func(l *loginEnv) { l.idp.verificationURI = "https:/verify" },
		"token endpoint only port": func(l *loginEnv) { l.idp.tokenEndpoint = "https://:8443/token" },
		"empty client ID":          func(l *loginEnv) { l.host.noClientID = true },
		"no ID token":              func(l *loginEnv) { l.idp.loginNoIDToken = true },
		"http device endpoint": func(l *loginEnv) {
			// The same IdP over plain http, so only the scheme check refuses it.
			plain := httptest.NewServer(l.idp)
			l.t.Cleanup(plain.Close)
			l.idp.deviceEndpoint = plain.URL + "/device"
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLoginEnv(t)
			set(l)
			code, _, errs := l.run("auth", "login")
			if code != 1 || strings.ContainsAny(errs, "\x1b\a") {
				t.Errorf("exit %d, %q", code, errs)
			}
			if l.entry() != nil {
				t.Errorf("entry %+v", l.entry())
			}
		})
	}
}

// TestAccessDenied checks that a login and a refresh of a refused person name
// the refusal and store no new margit token.
func TestAccessDenied(t *testing.T) {
	const want = "token exchange: 403 Forbidden access_denied"
	l := newLoginEnv(t)
	l.host.denyExchange = true
	if code, _, errs := l.run("auth", "login"); code != 1 || !strings.Contains(errs, want) || l.entry() != nil {
		t.Errorf("login: exit %d, %q, entry %+v", code, errs, l.entry())
	}

	l = expiring(t)
	old := l.entry().Token
	l.host.denyExchange = true
	code, _, errs := l.run("repo", "list", "acme")
	if code != 1 || !strings.Contains(errs, want) || len(l.host.apiAuth) != 0 {
		t.Errorf("refresh: exit %d, %q, API requests %q", code, errs, l.host.apiAuth)
	}
	if e := l.entry(); e.Token != old || e.RefreshToken != "r2" {
		t.Errorf("refresh: entry %+v, want the old token and the rotated refresh token", e)
	}
}

// expiring logs in with a token inside the refresh margin.
func expiring(t *testing.T) *loginEnv {
	t.Helper()
	l := newLoginEnv(t)
	l.host.lifetime = time.Minute
	l.login()
	l.host.lifetime = 8 * time.Hour
	return l
}

func TestRefresh(t *testing.T) {
	l := expiring(t)
	old := l.entry().Token
	// A refresh never rereads the host's config.
	l.host.issuer = "https://evil.example"
	hits := l.host.configHits
	if code, _, errs := l.run("repo", "list", "acme"); code != 0 {
		t.Fatalf("exit %d, %q", code, errs)
	}
	e := l.entry()
	if l.idp.refreshes != 1 || e.RefreshToken != "r2" || e.Token == old || l.host.apiAuth[0] != "Bearer "+e.Token || l.host.configHits != hits {
		t.Errorf("refreshes %d, entry %+v, auth %q, config hits %d", l.idp.refreshes, e, l.host.apiAuth, l.host.configHits-hits)
	}
	if l.host.exchanged[len(l.host.exchanged)-1] != "idt-refresh" {
		t.Errorf("exchanged %q", l.host.exchanged)
	}
	// The new token is outside the margin.
	if code, _, _ := l.run("repo", "list", "acme"); code != 0 || l.idp.refreshes != 1 {
		t.Errorf("exit %d, refreshes %d", code, l.idp.refreshes)
	}
}

func TestRefreshStoredEndpoint(t *testing.T) {
	l := expiring(t)
	writeHosts(t, l.dir, map[string]*entry{l.host.srv.URL: {
		Issuer: l.idp.srv.URL, ClientID: "margit-cli", TokenEndpoint: "http://127.0.0.1:1/token",
		Token: l.entry().Token, RefreshToken: "r1",
	}})
	if code, _, errs := l.run("repo", "list", "acme"); code != 1 || !strings.Contains(errs, "not an https URL") {
		t.Errorf("exit %d, %q", code, errs)
	}
}

func TestRefreshRejected(t *testing.T) {
	l := expiring(t)
	l.idp.refreshToken = "spent elsewhere"
	code, _, errs := l.run("repo", "list", "acme")
	if code != 1 || !strings.Contains(errs, "run margit auth login") || strings.Contains(errs, "secret detail") {
		t.Errorf("exit %d, %q", code, errs)
	}
	if e := l.entry(); e.RefreshToken != "" || e.Token == "" {
		t.Errorf("entry %+v", e)
	}
	// Without a refresh token the old token is sent as it is.
	if code, _, _ := l.run("repo", "list", "acme"); code != 0 || l.idp.refreshes != 1 {
		t.Errorf("exit %d, refreshes %d", code, l.idp.refreshes)
	}
}

// TestRefreshConcurrent checks that processes refreshing at once spend the
// refresh token once.
func TestRefreshConcurrent(t *testing.T) {
	l := expiring(t)
	var wg sync.WaitGroup
	codes := make([]int, 4)
	for i := range codes {
		wg.Go(func() { codes[i], _, _ = l.run("repo", "list", "acme") })
	}
	wg.Wait()
	if l.idp.refreshes != 1 || fmt.Sprint(codes) != "[0 0 0 0]" {
		t.Errorf("refreshes %d, exit codes %v", l.idp.refreshes, codes)
	}
}

func TestRefreshUnwritable(t *testing.T) {
	l := expiring(t)
	dir := filepath.Join(l.dir, "margit")
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if code, _, errs := l.run("repo", "list", "acme"); code != 1 || l.idp.refreshes != 0 {
		t.Errorf("exit %d, refreshes %d, %q", code, l.idp.refreshes, errs)
	}
}

// TestRefreshKeepsRotated checks that a refresh token the IdP rotated is
// stored even when the rest of the refresh fails.
func TestRefreshKeepsRotated(t *testing.T) {
	for name, set := range map[string]func(*loginEnv){
		"failed exchange": func(l *loginEnv) { l.host.failExchange = true },
		"no ID token":     func(l *loginEnv) { l.idp.refreshNoIDToken = true },
	} {
		t.Run(name, func(t *testing.T) {
			l := expiring(t)
			set(l)
			if code, _, _ := l.run("repo", "list", "acme"); code != 1 {
				t.Errorf("exit %d", code)
			}
			if e := l.entry(); e.RefreshToken != "r2" || e.RefreshToken != l.idp.refreshToken {
				t.Errorf("entry %+v, IdP %q", e, l.idp.refreshToken)
			}
		})
	}
}

func TestLoginCredentialStore(t *testing.T) {
	secrets := useFakeHelper(t)
	l := newLoginEnv(t)
	if code, _, errs := l.run("auth", "login", "--credential-store", "test"); code != 0 {
		t.Fatalf("exit %d, %q", code, errs)
	}
	if e := l.entry(); e.CredentialStore != "test" || e.Token != "" || e.RefreshToken != "" || e.Issuer == "" {
		t.Errorf("entry %+v", e)
	}
	b, err := os.ReadFile(secrets)
	if err != nil || !strings.Contains(string(b), `\"refresh_token\":\"r1\"`) {
		t.Errorf("helper holds %s, %v", b, err)
	}

	// A refresh rotates the refresh token in the helper.
	l.host.lifetime = time.Minute
	l.login() // keeps --credential-store unset, so the file holds the tokens
	if e := l.entry(); e.CredentialStore != "" || e.RefreshToken != "r1" {
		t.Errorf("entry after a login to the file %+v", e)
	}
	if b, _ := os.ReadFile(secrets); strings.Contains(string(b), "margit-cli") {
		t.Errorf("the old helper still holds %s", b)
	}
	if code, _, errs := l.run("auth", "login", "--credential-store", "test"); code != 0 {
		t.Fatalf("exit %d, %q", code, errs)
	}
	l.host.lifetime = 8 * time.Hour
	if code, _, errs := l.run("repo", "list", "acme"); code != 0 || l.idp.refreshes != 1 {
		t.Fatalf("refresh: exit %d, %q", code, errs)
	}
	if b, _ := os.ReadFile(secrets); !strings.Contains(string(b), `\"refresh_token\":\"r2\"`) {
		t.Errorf("helper after refresh holds %s", b)
	}

	// A file that can't take the new login leaves the helper as it was.
	before, _ := os.ReadFile(secrets)
	dir := filepath.Join(l.dir, "margit")
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	code, _, _ := l.run("auth", "login", "--credential-store", "test")
	_ = os.Chmod(dir, 0o700)
	if after, _ := os.ReadFile(secrets); code != 1 || string(after) != string(before) {
		t.Errorf("unwritable file: exit %d, the helper changed", code)
	}

	// A failed store leaves the file without the host.
	other := newLoginEnv(t)
	other.dir = l.dir
	t.Setenv("FAKE_HELPER_FAIL", "store")
	if code, _, _ := other.run("auth", "login", "--credential-store", "test"); code != 1 || other.entry() != nil {
		t.Errorf("failed store: exit %d, entry %+v", code, other.entry())
	}
	if code, _, _ := l.run("auth", "login", "--credential-store", "../x"); code != 2 {
		t.Errorf("bad helper name: exit %d", code)
	}
}
