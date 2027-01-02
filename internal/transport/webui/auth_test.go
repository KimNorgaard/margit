package webui_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/transport/webui"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	loginCookie   = "__Host-margit-forge-login"
	sessionCookie = "__Host-margit-forge-session"
	forgeOrigin   = "https://forge.example.com"
	forgeSecret   = "forge-client-secret"
)

// sessionStore is a Storage API with the session routes of ADR 0075. A
// request with a token of a session reads private, and one without credentials
// reads public.
type sessionStore struct {
	public, private *storage

	mu       sync.Mutex
	now      time.Time
	lifetime time.Duration

	// digests maps a session's ID to the digest it was created with, and ended
	// has the IDs of ended sessions.
	digests map[string]string
	ended   map[string]bool

	// calls has the path of every session request.
	calls []string

	// status, when set, answers every session request, with message if that is
	// set too. badToken answers an exchange with an empty token, and
	// tokenRevoked refuses issued tokens.
	status                 int
	message                string
	badToken, tokenRevoked bool

	// exchangeStatus, when set, answers every exchange, and caller answers the
	// caller route for a session's token. memberships, when set, answers the
	// memberships route, which an older server doesn't have.
	exchangeStatus      int
	caller, memberships http.HandlerFunc

	// advertised has the Margit-Memberships headers of a successful exchange, which
	// an older server doesn't send.
	advertised []string

	// writable has the IDs of sessions created with write. writeAccess, when set,
	// answers the write access route, and active the active accounts route.
	writable            map[string]bool
	writeAccess, active http.HandlerFunc
}

func (s *sessionStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.HasPrefix(r.URL.Path, "/-/sessions") {
		s.session(w, r)
		return
	}
	auth := r.Header.Get("Authorization")
	id, ok := strings.CutPrefix(auth, "Bearer mgt_")
	switch {
	case auth == "":
		s.public.ServeHTTP(w, r)
	case ok && s.digests[id] != "" && !s.tokenRevoked:
		if s.caller != nil && r.Method == http.MethodGet && r.URL.Path == "/-/api/v1/caller" {
			s.caller(w, r)
			return
		}
		if s.memberships != nil && r.Method == http.MethodGet && r.URL.Path == "/-/api/v1/caller/memberships" {
			s.memberships(w, r)
			return
		}
		s.private.ServeHTTP(w, r)
	default:
		s.public.error(w, http.StatusUnauthorized)
	}
}

// tokens returns the access token of every session. Checks for leaks look for
// these, because random base64url text can hold the bare prefix.
func (s *sessionStore) tokens() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	tokens := make([]string, 0, len(s.digests))
	for id := range s.digests {
		tokens = append(tokens, accessToken(id))
	}
	return tokens
}

func accessToken(id string) string { return "mgt_" + id }

func (s *sessionStore) session(w http.ResponseWriter, r *http.Request) {
	s.calls = append(s.calls, r.URL.Path)
	var in struct {
		IDToken string `json:"id_token"`
		Nonce   string `json:"nonce"`
		ID      string `json:"id"`
		Digest  string `json:"digest"`
		Write   bool   `json:"write"`

		AccountIDs []string `json:"account_ids"`
	}
	switch {
	case r.Header.Get("Authorization") != "Bearer "+forgeSecret || r.Header.Get("Cookie") != "":
		s.public.error(w, http.StatusUnauthorized)
		return
	case s.status != 0 && s.message != "":
		w.WriteHeader(s.status)
		s.public.write(w, storageapiv1.Error{Message: s.message, RequestId: "01R"})
		return
	case s.status != 0:
		s.public.error(w, s.status)
		return
	case r.Method != http.MethodPost || json.UnmarshalRead(r.Body, &in) != nil || len(in.Digest) != 43:
		s.public.error(w, http.StatusBadRequest)
		return
	}
	switch r.URL.Path {
	case "/-/sessions":
		if in.IDToken != "id-token-"+in.Nonce {
			s.public.error(w, http.StatusUnauthorized)
			return
		}
		id := fmt.Sprintf("01J%023d", len(s.digests))
		s.digests[id], s.writable[id] = in.Digest, in.Write
		s.public.write(w, map[string]any{"id": id, "expires_at": s.now.Add(s.lifetime)})
	case "/-/sessions/token":
		if s.exchangeStatus != 0 {
			s.public.error(w, s.exchangeStatus)
			return
		}
		if s.digests[in.ID] != in.Digest || s.ended[in.ID] {
			s.public.error(w, http.StatusUnauthorized)
			return
		}
		tok := accessToken(in.ID)
		if s.badToken {
			tok = ""
		}
		w.Header()["Margit-Memberships"] = s.advertised
		s.public.write(w, map[string]string{"token": tok})
	case "/-/sessions/write-access":
		switch {
		case s.writeAccess != nil:
			s.writeAccess(w, r)
		case s.digests[in.ID] != in.Digest || s.ended[in.ID]:
			s.public.error(w, http.StatusUnauthorized)
		case !s.writable[in.ID]:
			writeDenied(w, r)
		default:
			s.public.write(w, map[string]string{"repository_id": testRepository})
		}
	case "/-/sessions/active-accounts":
		switch {
		case r.Header.Get("Margit-Reviewer-Client") != reviewerSecret:
			s.public.error(w, http.StatusForbidden)
		case s.active != nil:
			s.active(w, r)
		case s.digests[in.ID] != in.Digest || s.ended[in.ID]:
			s.public.error(w, http.StatusUnauthorized)
		case !s.writable[in.ID]:
			writeDenied(w, r)
		default:
			s.public.write(w, map[string]any{"repository_id": testRepository, "account_ids": in.AccountIDs})
		}
	case "/-/sessions/end":
		if s.digests[in.ID] != in.Digest {
			s.public.error(w, http.StatusUnauthorized)
			return
		}
		s.ended[in.ID] = true
		w.WriteHeader(http.StatusNoContent)
	}
}

// loginRequest is what an authorization request carries.
type loginRequest struct{ nonce, verifier string }

// idp is an identity provider behind the callbacks of webui.Auth. Each code
// works once.
type idp struct {
	pending, codes map[string]loginRequest

	// err, when set, is what Redeem returns.
	err error
}

func (p *idp) authCodeURL(state, nonce, verifier string) string {
	p.pending[state] = loginRequest{nonce, verifier}
	return "https://idp.example.com/auth?" + url.Values{"state": {state}}.Encode()
}

func (p *idp) redeem(_ context.Context, code, nonce, verifier string) (string, webui.Identity, error) {
	if p.err != nil {
		return "", webui.Identity{}, p.err
	}
	req, ok := p.codes[code]
	delete(p.codes, code)
	if !ok || req.nonce != nonce || req.verifier != verifier {
		return "", webui.Identity{}, fmt.Errorf("%w: code", webui.ErrSignInRefused)
	}
	id := webui.Identity{Subject: "idp-subject", Claims: map[string]any{"email": "person@example.com", "email_verified": true}}
	return "id-token-" + nonce, id, nil
}

type authEnv struct {
	formatter webui.Formatter // set before pod
	store     *sessionStore
	idp       *idp
	auth      webui.Auth
	api       *client.Client
	logs      bytes.Buffer
	now       time.Time

	// pods are two forge processes with the same configuration.
	pods [2]http.Handler
}

func newAuthEnv(t *testing.T) *authEnv {
	t.Helper()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	private := newStorage()
	private.signedIn = true
	key := "acme/secret " + mainRef + " "
	private.trees[key] = storageapiv1.Tree{Entries: []storageapiv1.TreeEntry{dir("hidden"), file("plan.txt", "100644", 5)}}
	private.trees[key+"hidden"] = storageapiv1.Tree{Entries: []storageapiv1.TreeEntry{file("deep.txt", "100644", 5)}}
	private.blobs[key+"plan.txt"] = "PLAN\n"
	private.heads["acme/secret "+mainRef] = oid(1)
	private.logs["acme/secret "+oid(1)+" "] = private.logs["acme/app "+oid(1)+" "]
	private.refs["acme/secret"] = []string{mainRef, "refs/tags/private-tag"}
	private.paths = map[string][]string{"acme/secret " + mainRef: {"plan.txt"}}

	e := &authEnv{
		store: &sessionStore{public: newStorage(), private: private, now: now, lifetime: 8 * time.Hour, digests: map[string]string{}, ended: map[string]bool{}, writable: map[string]bool{}},
		idp:   &idp{pending: map[string]loginRequest{}, codes: map[string]loginRequest{}},
		now:   now,
	}
	srv := httptest.NewTLSServer(e.store)
	t.Cleanup(srv.Close)
	e.api = client.New(srv.URL, nil, srv.Client())
	e.auth = webui.Auth{
		Origin:      forgeOrigin,
		AuthCodeURL: e.idp.authCodeURL,
		Redeem:      e.idp.redeem,
		Sessions:    client.NewSessions(srv.URL, forgeSecret, srv.Client()),
		LoginKey:    [32]byte{1},
		CSRFKey:     [32]byte{2},
		Now:         func() time.Time { return e.now },
	}
	for i := range e.pods {
		e.pods[i] = e.pod(e.auth)
	}
	return e
}

func (e *authEnv) pod(auth webui.Auth) http.Handler {
	return webui.New(e.api, &auth, e.formatter, "", slog.New(slog.NewJSONHandler(&e.logs, nil)))
}

// browser keeps cookies by name, as a browser does for one site.
type browser map[string]string

func (b browser) do(t *testing.T, h http.Handler, r *http.Request) (*httptest.ResponseRecorder, string) {
	t.Helper()
	for name, value := range b {
		r.AddCookie(&http.Cookie{Name: name, Value: value})
	}
	w, body := do(t, h, r)
	for _, c := range w.Result().Cookies() {
		if c.Path != "/" || c.Domain != "" || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode {
			t.Errorf("%s: cookie attributes %+v", r.URL.Path, c)
		}
		if c.MaxAge < 0 {
			delete(b, c.Name)
		} else {
			b[c.Name] = c.Value
		}
	}
	return w, body
}

func (b browser) get(t *testing.T, h http.Handler, target string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	return b.do(t, h, httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil))
}

// begin starts a login on h and returns the callback query of an approval.
func (e *authEnv) begin(t *testing.T, b browser, h http.Handler) url.Values {
	t.Helper()
	w, _ := b.get(t, h, "/-/login")
	u, err := url.Parse(w.Header().Get("Location"))
	if err != nil || w.Code != http.StatusSeeOther || u.Host != "idp.example.com" || b[loginCookie] == "" {
		t.Fatalf("login: status %d, Location %q, cookies %v", w.Code, w.Header().Get("Location"), b)
	}
	state := u.Query().Get("state")
	code := fmt.Sprintf("code-%d", len(e.idp.pending))
	e.idp.codes[code] = e.idp.pending[state]
	return url.Values{"state": {state}, "code": {code}}
}

func (e *authEnv) signIn(t *testing.T, b browser) {
	t.Helper()
	q := e.begin(t, b, e.pods[0])
	w, body := b.get(t, e.pods[1], "/-/callback?"+q.Encode())
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" || b[sessionCookie] == "" || b[loginCookie] != "" {
		t.Fatalf("callback: status %d, Location %q, cookies %v\n%s", w.Code, w.Header().Get("Location"), b, body)
	}
}

var csrfField = regexp.MustCompile(`<input type="hidden" name="csrf" value="([^"]+)">`)

func csrf(t *testing.T, body string) string {
	t.Helper()
	m := csrfField.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no sign-out form in:\n%s", body)
	}
	return m[1]
}

// logoutRequest is the request of the page's form, which has a null Origin
// because of the page's referrer policy.
func logoutRequest(t *testing.T, form url.Values) *http.Request {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/-/logout", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "null")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	return r
}

// TestSessionAcrossPods signs in, reads a private repository and signs out,
// with each step on another pod than the one before.
func TestSessionAcrossPods(t *testing.T) {
	e := newAuthEnv(t)
	b := browser{}
	_, body := b.get(t, e.pods[0], "/acme")
	contains(t, body, `<a class="account" href="/-/login?to=%2Facme">Sign in</a>`, "Public repositories")
	if strings.Contains(body, "secret") {
		t.Errorf("an anonymous visitor sees the private repository:\n%s", body)
	}

	e.signIn(t, b)
	_, body = b.get(t, e.pods[0], "/acme")
	contains(t, body, `<a href="/acme/secret">secret <span class="tag">Private</span></a>`, "Repositories you can read")
	if strings.Contains(body, "/-/login") {
		t.Errorf("a signed-in page offers sign-in:\n%s", body)
	}
	old := browser{sessionCookie: b[sessionCookie]}

	w, body := b.do(t, e.pods[1], logoutRequest(t, url.Values{"csrf": {csrf(t, body)}}))
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" || len(b) != 0 {
		t.Fatalf("logout: status %d, Location %q, cookies %v\n%s", w.Code, w.Header().Get("Location"), b, body)
	}

	for i, pod := range e.pods {
		if w, body := old.get(t, pod, "/acme/secret"); w.Code != http.StatusUnauthorized || strings.Contains(body, "plan.txt") {
			t.Errorf("pod %d: the old cookie gets status %d\n%s", i, w.Code, body)
		}
		if w, body := old.get(t, pod, "/acme/secret/find?q=plan"); w.Code != http.StatusUnauthorized || strings.Contains(body, "plan.txt") {
			t.Errorf("the search with a session that ended: status %d\n%s", w.Code, body)
		}
		if w, _ := b.get(t, pod, "/acme/secret"); w.Code != http.StatusNotFound {
			t.Errorf("pod %d: signed out, status %d", i, w.Code)
		}
	}
}

func TestCookieLifetimes(t *testing.T) {
	e := newAuthEnv(t)
	b := browser{}
	w, _ := b.get(t, e.pods[0], "/-/login")
	if c := w.Result().Cookies(); len(c) != 1 || c[0].Name != loginCookie || c[0].MaxAge != 600 {
		t.Errorf("login cookies %v", c)
	}
	q := e.begin(t, b, e.pods[0])
	w, _ = b.get(t, e.pods[0], "/-/callback?"+q.Encode())
	found := false
	for _, c := range w.Result().Cookies() {
		if c.Name == sessionCookie {
			found = c.MaxAge == int((8 * time.Hour).Seconds())
		}
	}
	if !found {
		t.Errorf("callback cookies %v", w.Result().Cookies())
	}
}

// TestPrivateNavigation opens each kind of page of a private repository. Each
// page exchanges the session once and makes no anonymous request.
func TestPrivateNavigation(t *testing.T) {
	e := newAuthEnv(t)
	b := browser{}
	e.signIn(t, b)
	e.store.calls = nil
	pages := map[string]string{
		"/acme/secret":                  "plan.txt",
		"/acme/secret/tree/hidden":      "deep.txt",
		"/acme/secret/blob/plan.txt":    "PLAN",
		"/acme/secret/commits/":         "first commit",
		"/acme/secret/branches/":        "<bdi>main</bdi>",
		"/acme/secret/tags/":            "private-tag",
		"/acme/secret/find?q=plan":      "<bdi>plan.txt</bdi>",
		"/acme/secret/commit/" + oid(5): "new mode 100755",
	}
	for target, want := range pages {
		w, body := b.get(t, e.pods[0], target)
		if w.Code != http.StatusOK {
			t.Errorf("%s: status %d", target, w.Code)
		}
		contains(t, body, want, `action="/-/logout"`)

		if w, body := (browser{}).get(t, e.pods[0], target); w.Code != http.StatusNotFound || strings.Contains(body, want) {
			t.Errorf("%s: anonymous status %d\n%s", target, w.Code, body)
		}
	}
	if len(e.store.calls) != len(pages) {
		t.Errorf("%d session requests for %d pages", len(e.store.calls), len(pages))
	}
	for _, r := range e.store.private.requests {
		if r.Header.Get("Cookie") != "" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer mgt_") {
			t.Errorf("%s: headers %v", r.URL, r.Header)
		}
	}

	w, body := b.get(t, e.pods[0], "/acme/missing")
	if w.Code != http.StatusNotFound {
		t.Errorf("a repository without access: status %d", w.Code)
	}
	contains(t, body, "you don&#39;t have access to it")
}

func TestCallbackRefused(t *testing.T) {
	for name, tt := range map[string]struct {
		change  func(e *authEnv, b browser, q url.Values)
		status  int
		cleared bool
		creates int
	}{
		"no cookie": {func(_ *authEnv, b browser, _ url.Values) { delete(b, loginCookie) }, 400, true, 0},
		"tampered cookie": {func(_ *authEnv, b browser, _ url.Values) {
			c := []byte(b[loginCookie])
			c[20] ^= 1
			b[loginCookie] = string(c)
		}, 400, false, 0},
		"oversized cookie": {func(_ *authEnv, b browser, _ url.Values) { b[loginCookie] = strings.Repeat("A", 1028) }, 400, false, 0},
		"expired login":    {func(e *authEnv, _ browser, _ url.Values) { e.now = e.now.Add(10 * time.Minute) }, 400, false, 0},
		"other state":      {func(_ *authEnv, _ browser, q url.Values) { q.Set("state", "other") }, 400, false, 0},
		"no state":         {func(_ *authEnv, _ browser, q url.Values) { q.Del("state") }, 400, false, 0},
		"IdP error":        {func(_ *authEnv, _ browser, q url.Values) { q.Set("error", "access_denied") }, 400, true, 0},
		"no code":          {func(_ *authEnv, _ browser, q url.Values) { q.Del("code") }, 400, true, 0},
		"unknown code":     {func(_ *authEnv, _ browser, q url.Values) { q.Set("code", "other") }, 400, true, 0},
		"code of another login": {func(e *authEnv, _ browser, q url.Values) {
			e.idp.codes[q.Get("code")] = loginRequest{"other nonce", "other verifier"}
		}, 400, true, 0},
		"IdP down":          {func(e *authEnv, _ browser, _ url.Values) { e.idp.err = errors.New("down") }, 503, true, 0},
		"storage refuses":   {func(e *authEnv, _ browser, _ url.Values) { e.store.status = 401 }, 400, true, 1},
		"storage malformed": {func(e *authEnv, _ browser, _ url.Values) { e.store.status = 400 }, 503, true, 1},
		"storage down":      {func(e *authEnv, _ browser, _ url.Values) { e.store.status = 503 }, 503, true, 1},
		"routes disabled":   {func(e *authEnv, _ browser, _ url.Values) { e.store.status = 404 }, 503, true, 1},
		"expired session":   {func(e *authEnv, _ browser, _ url.Values) { e.store.lifetime = 0 }, 503, true, 1},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAuthEnv(t)
			b := browser{}
			q := e.begin(t, b, e.pods[0])
			tt.change(e, b, q)
			w, body := b.get(t, e.pods[1], "/-/callback?"+q.Encode())
			if w.Code != tt.status || (b[loginCookie] == "") != tt.cleared {
				t.Errorf("status %d, cookies %v, want %d, cleared %v", w.Code, b, tt.status, tt.cleared)
			}
			if b[sessionCookie] != "" || w.Header().Get("Location") != "" {
				t.Errorf("a refused login has cookies %v, Location %q", b, w.Header().Get("Location"))
			}
			if len(e.store.calls) != tt.creates {
				t.Errorf("session requests %v, want %d", e.store.calls, tt.creates)
			}
			if strings.Contains(body, "storage detail") {
				t.Errorf("storage's message in:\n%s", body)
			}
		})
	}
}

// TestCallbackForbidden checks that a person whom storage refuses gets a
// refusal, and that a fault of the forge's own secret stays an outage.
func TestCallbackForbidden(t *testing.T) {
	for name, tt := range map[string]struct {
		message    string
		status     int
		title      string
		retryAfter string
	}{
		"refused person":     {"sign-in refused", http.StatusForbidden, "Access refused", ""},
		"wrong forge secret": {"invalid client credentials", http.StatusServiceUnavailable, "Sign-in unavailable", "10"},
		"unknown message":    {"proxy detail", http.StatusServiceUnavailable, "Sign-in unavailable", "10"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAuthEnv(t)
			b := browser{}
			q := e.begin(t, b, e.pods[0])
			e.store.status, e.store.message = http.StatusForbidden, tt.message
			w, body := b.get(t, e.pods[1], "/-/callback?"+q.Encode())
			if w.Code != tt.status || w.Header().Get("Retry-After") != tt.retryAfter {
				t.Errorf("status %d, Retry-After %q, want %d, %q", w.Code, w.Header().Get("Retry-After"), tt.status, tt.retryAfter)
			}
			contains(t, body, "<h1>"+tt.title+"</h1>")
			if len(b) != 0 || w.Header().Get("Location") != "" || len(e.store.calls) != 1 {
				t.Errorf("cookies %v, Location %q, session requests %v", b, w.Header().Get("Location"), e.store.calls)
			}
			if strings.Contains(body, tt.message) || strings.Contains(e.logs.String(), tt.message) {
				t.Errorf("storage's message in the page or the log:\n%s\n%s", body, e.logs.String())
			}
		})
	}
}

// TestCallbackReplay repeats a finished callback with the old login cookie.
func TestCallbackReplay(t *testing.T) {
	e := newAuthEnv(t)
	b := browser{}
	q := e.begin(t, b, e.pods[0])
	stolen := browser{loginCookie: b[loginCookie]}
	if w, _ := b.get(t, e.pods[0], "/-/callback?"+q.Encode()); w.Code != http.StatusSeeOther {
		t.Fatalf("callback: status %d", w.Code)
	}
	if w, _ := stolen.get(t, e.pods[1], "/-/callback?"+q.Encode()); w.Code != http.StatusBadRequest || stolen[sessionCookie] != "" {
		t.Errorf("replay: status %d, cookies %v", w.Code, stolen)
	}
	if len(e.store.digests) != 1 {
		t.Errorf("%d sessions, want 1", len(e.store.digests))
	}
}

// TestLoginKey checks that a pod with another key refuses the login, and that
// two logins share no value.
func TestLoginKey(t *testing.T) {
	e := newAuthEnv(t)
	b := browser{}
	q := e.begin(t, b, e.pods[0])
	first := b[loginCookie]
	other := e.auth
	other.LoginKey = [32]byte{9}
	if w, _ := b.get(t, e.pod(other), "/-/callback?"+q.Encode()); w.Code != http.StatusBadRequest {
		t.Errorf("another key: status %d", w.Code)
	}
	again := e.begin(t, b, e.pods[0])
	if again.Get("state") == q.Get("state") || b[loginCookie] == first {
		t.Error("two logins share their state or cookie")
	}
	seen := map[string]bool{}
	for state, req := range e.idp.pending {
		for _, v := range []string{state, req.nonce, req.verifier} {
			if len(v) != 43 || seen[v] {
				t.Errorf("value %q is repeated or isn't 32 bytes", v)
			}
			seen[v] = true
		}
	}
}

// TestInvalidSession checks that a request with a bad session never reads
// anything as an anonymous visitor, not even a public repository.
func TestInvalidSession(t *testing.T) {
	const id = "01J00000000000000000000000"
	secret := strings.Repeat("A", 43)
	for name, tt := range map[string]struct {
		cookie string // Empty means the valid one.
		change func(e *authEnv)
		status int
	}{
		"empty":             {cookie: ".", status: 401},
		"no secret":         {cookie: id, status: 401},
		"short secret":      {cookie: id + ".AAAA", status: 401},
		"non-canonical":     {cookie: id + "." + strings.Repeat("A", 42) + "B", status: 401},
		"bad ID":            {cookie: "../../x." + secret, status: 401},
		"lower-case ID":     {cookie: strings.ToLower(id) + "." + secret, status: 401},
		"unknown session":   {cookie: "01J99999999999999999999999." + secret, status: 401},
		"wrong secret":      {cookie: id + "." + secret, status: 401},
		"token refused":     {change: func(e *authEnv) { e.store.tokenRevoked = true }, status: 401},
		"storage down":      {change: func(e *authEnv) { e.store.status = 503 }, status: 503},
		"storage error":     {change: func(e *authEnv) { e.store.status = 500 }, status: 503},
		"malformed request": {change: func(e *authEnv) { e.store.status = 400 }, status: 503},
		"routes disabled":   {change: func(e *authEnv) { e.store.status = 404 }, status: 503},
		"redirect":          {change: func(e *authEnv) { e.store.status = 302 }, status: 503},
		"empty token":       {change: func(e *authEnv) { e.store.badToken = true }, status: 503},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAuthEnv(t)
			b := browser{}
			e.signIn(t, b)
			if tt.cookie != "" {
				b[sessionCookie] = tt.cookie
			}
			if tt.change != nil {
				tt.change(e)
			}
			before := b[sessionCookie]
			for _, target := range []string{"/acme", "/acme/app", "/acme/secret"} {
				w, body := b.get(t, e.pods[0], target)
				if w.Code != tt.status {
					t.Errorf("%s: status %d, want %d", target, w.Code, tt.status)
				}
				if strings.Contains(body, "README.md") || strings.Contains(body, "/acme/app") || strings.Contains(body, "storage detail") {
					t.Errorf("%s: content in:\n%s", target, body)
				}
				if tt.status == http.StatusUnauthorized {
					contains(t, body, `<a href="/-/login?to=`+url.QueryEscape(target)+`">Sign in again</a>`)
				}
			}
			if b[sessionCookie] != before {
				t.Error("the session cookie changed")
			}
			if n := len(e.store.public.requests); n != 0 {
				t.Errorf("%d anonymous requests", n)
			}
		})
	}
}

// badCookieHeaders returns Cookie headers in which the named cookie is repeated
// or malformed. The value is a valid one.
func badCookieHeaders(name, value string) map[string][]string {
	good := name + "=" + value
	bad := name + `="` + value // The quote has no match, so net/http drops the cookie.
	return map[string][]string{
		"valid twice":                    {good + "; " + good},
		"valid twice, two headers":       {good, good},
		"malformed first":                {bad + "; " + good},
		"malformed last":                 {good + "; " + bad},
		"malformed first, two headers":   {bad, good},
		"malformed last, two headers":    {good, bad},
		"malformed between other values": {"a=b; " + bad + "; c=d", "e=f; " + good},
		"no value first":                 {name + "; " + good},
		"space before the equals sign":   {name + ` ="x; ` + good},
		"malformed alone":                {bad},
		"malformed twice":                {bad + "; " + bad},
		"too many cookies":               {strings.Repeat("a=b; ", 3000) + good},
	}
}

// goodCookieHeaders returns Cookie headers with the named cookie once, next to
// other cookies that don't matter.
func goodCookieHeaders(name, value string) map[string][]string {
	good := name + "=" + value
	return map[string][]string{
		"alone":                 {good},
		"other malformed first": {`other="x; ` + good},
		"other malformed last":  {good + `; other="x`},
		"other in two headers":  {`other="x`, good},
		"longer name":           {name + "x=y; " + good},
	}
}

func TestDuplicateSessionCookie(t *testing.T) {
	e := newAuthEnv(t)
	b := browser{}
	e.signIn(t, b)
	e.store.caller = callerAnswer("human", profileSubject, profileAccount)
	lookups := 0
	pod := e.lookupPod(t, func(context.Context, string) (string, error) {
		lookups++
		return "kn_netic_dk", nil
	})
	get := func(t *testing.T, target string, headers []string, want int) {
		t.Helper()
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
		r.Header["Cookie"] = headers
		if w, body := (browser{}).do(t, pod, r); w.Code != want {
			t.Errorf("%s: status %d, want %d\n%s", target, w.Code, want, body)
		}
	}

	e.store.calls = nil
	for name, headers := range badCookieHeaders(sessionCookie, b[sessionCookie]) {
		t.Run(name, func(t *testing.T) {
			for _, target := range []string{"/-/profile", "/acme/app", "/acme/secret"} {
				get(t, target, headers, http.StatusUnauthorized)
			}
			r := logoutRequest(t, nil)
			r.Header["Cookie"] = headers
			if w, _ := (browser{}).do(t, pod, r); w.Code != http.StatusForbidden {
				t.Errorf("logout: status %d, want 403", w.Code)
			}
		})
	}
	if len(e.store.calls) != 0 || len(e.store.public.requests) != 0 || lookups != 0 {
		t.Errorf("session requests %v, %d anonymous requests, %d lookups, want none", e.store.calls, len(e.store.public.requests), lookups)
	}

	for name, headers := range goodCookieHeaders(sessionCookie, b[sessionCookie]) {
		t.Run(name, func(t *testing.T) {
			for _, target := range []string{"/-/profile", "/acme/secret"} {
				get(t, target, headers, http.StatusOK)
			}
		})
	}
}

func TestDuplicateLoginCookie(t *testing.T) {
	callback := func(t *testing.T, headers func(name, value string) []string) (*authEnv, *httptest.ResponseRecorder) {
		t.Helper()
		e := newAuthEnv(t)
		b := browser{}
		q := e.begin(t, b, e.pods[0])
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/-/callback?"+q.Encode(), nil)
		r.Header["Cookie"] = headers(loginCookie, b[loginCookie])
		w, _ := (browser{}).do(t, e.pods[0], r)
		return e, w
	}
	for name := range badCookieHeaders("", "") {
		t.Run(name, func(t *testing.T) {
			e, w := callback(t, func(n, v string) []string { return badCookieHeaders(n, v)[name] })
			if w.Code != http.StatusBadRequest || len(w.Result().Cookies()) != 0 || len(e.store.calls) != 0 {
				t.Errorf("status %d, cookies %v, session requests %v", w.Code, w.Result().Cookies(), e.store.calls)
			}
		})
	}
	for name := range goodCookieHeaders("", "") {
		t.Run(name, func(t *testing.T) {
			if _, w := callback(t, func(n, v string) []string { return goodCookieHeaders(n, v)[name] }); w.Code != http.StatusSeeOther {
				t.Errorf("status %d, want 303", w.Code)
			}
		})
	}
}

func TestLogoutOrigin(t *testing.T) {
	for name, tt := range map[string]struct {
		origins, sites []string
		ok             bool
	}{
		"form under no-referrer":         {[]string{"null"}, []string{"same-origin"}, true},
		"exact origin and metadata":      {[]string{forgeOrigin}, []string{"same-origin"}, true},
		"metadata alone":                 {nil, []string{"same-origin"}, true},
		"exact origin alone":             {[]string{forgeOrigin}, nil, true},
		"null origin alone":              {[]string{"null"}, nil, false},
		"neither":                        {nil, nil, false},
		"sibling origin":                 {[]string{"https://git.example.com"}, []string{"same-site"}, false},
		"sibling without metadata":       {[]string{"https://git.example.com"}, nil, false},
		"conflicting origin":             {[]string{"https://evil.example"}, []string{"same-origin"}, false},
		"exact origin but same-site":     {[]string{forgeOrigin}, []string{"same-site"}, false},
		"null origin but cross-site":     {[]string{"null"}, []string{"cross-site"}, false},
		"direct navigation":              {[]string{forgeOrigin}, []string{"none"}, false},
		"origin with a suffix":           {[]string{forgeOrigin + ".evil.example"}, nil, false},
		"plain HTTP origin":              {[]string{"http://forge.example.com"}, nil, false},
		"empty origin":                   {[]string{""}, []string{"same-origin"}, false},
		"second origin conflicts":        {[]string{forgeOrigin, "https://evil.example"}, []string{"same-origin"}, false},
		"second fetch metadata conflict": {[]string{forgeOrigin}, []string{"same-origin", "cross-site"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAuthEnv(t)
			b := browser{}
			e.signIn(t, b)
			_, body := b.get(t, e.pods[0], "/")
			r := logoutRequest(t, url.Values{"csrf": {csrf(t, body)}})
			r.Header.Del("Origin")
			r.Header.Del("Sec-Fetch-Site")
			for _, v := range tt.origins {
				r.Header.Add("Origin", v)
			}
			for _, v := range tt.sites {
				r.Header.Add("Sec-Fetch-Site", v)
			}
			w, _ := b.do(t, e.pods[0], r)
			want := http.StatusForbidden
			if tt.ok {
				want = http.StatusSeeOther
			}
			if w.Code != want || (b[sessionCookie] == "") != tt.ok || (len(e.store.ended) == 1) != tt.ok {
				t.Errorf("status %d, want %d, cookies %v, ended %v", w.Code, want, b, e.store.ended)
			}
		})
	}
}

func TestLogoutToken(t *testing.T) {
	e := newAuthEnv(t)
	b, other := browser{}, browser{}
	e.signIn(t, b)
	e.signIn(t, other)
	_, body := b.get(t, e.pods[0], "/")
	tok := csrf(t, body)
	_, body = other.get(t, e.pods[0], "/")
	otherTok := csrf(t, body)
	otherKey := e.auth
	otherKey.CSRFKey = [32]byte{9}
	_, body = b.get(t, e.pod(otherKey), "/")
	forgedTok := csrf(t, body)

	inQuery := logoutRequest(t, nil)
	inQuery.URL.RawQuery = url.Values{"csrf": {tok}}.Encode()
	multipart := logoutRequest(t, url.Values{"csrf": {tok}})
	multipart.Header.Set("Content-Type", "text/plain")
	for name, r := range map[string]*http.Request{
		"no token":          logoutRequest(t, nil),
		"empty token":       logoutRequest(t, url.Values{"csrf": {""}}),
		"another session's": logoutRequest(t, url.Values{"csrf": {otherTok}}),
		"another key's":     logoutRequest(t, url.Values{"csrf": {forgedTok}}),
		"repeated token":    logoutRequest(t, url.Values{"csrf": {tok, tok}}),
		"oversized body":    logoutRequest(t, url.Values{"csrf": {tok}, "x": {strings.Repeat("x", 5000)}}),
		"in the query":      inQuery,
		"not a form":        multipart,
	} {
		if w, _ := b.do(t, e.pods[0], r); w.Code != http.StatusForbidden || b[sessionCookie] == "" {
			t.Errorf("%s: status %d, cookies %v", name, w.Code, b)
		}
	}
	if len(e.store.ended) != 0 {
		t.Errorf("ended sessions %v", e.store.ended)
	}
	if w, _ := b.get(t, e.pods[0], "/-/logout"); w.Code != http.StatusNotFound || len(e.store.ended) != 0 {
		t.Errorf("GET: status %d", w.Code)
	}

	// The refusals left the session usable, and its own token still works.
	if w, _ := b.do(t, e.pods[1], logoutRequest(t, url.Values{"csrf": {tok}})); w.Code != http.StatusSeeOther {
		t.Errorf("own token: status %d", w.Code)
	}
	if w, _ := b.do(t, e.pods[1], logoutRequest(t, nil)); w.Code != http.StatusSeeOther {
		t.Errorf("already signed out: status %d", w.Code)
	}
}

// TestLogoutUncertain checks that only a confirmed logout clears the cookie,
// and that the visitor can try again.
func TestLogoutUncertain(t *testing.T) {
	e := newAuthEnv(t)
	b := browser{}
	e.signIn(t, b)
	_, body := b.get(t, e.pods[0], "/")
	form := url.Values{"csrf": {csrf(t, body)}}
	for _, status := range []int{302, 400, 401, 404, 500, 503} {
		e.store.status = status
		w, body := b.do(t, e.pods[0], logoutRequest(t, form))
		if w.Code != http.StatusServiceUnavailable || b[sessionCookie] == "" {
			t.Errorf("storage %d: status %d, cookies %v", status, w.Code, b)
		}
		if status == http.StatusUnauthorized {
			contains(t, body, "Storage rejected this session", "Sign in again")
		}
		contains(t, body, "Sign-out not confirmed", `value="`+form.Get("csrf")+`"`)
	}
	e.store.status = 0
	if w, _ := b.do(t, e.pods[0], logoutRequest(t, form)); w.Code != http.StatusSeeOther || len(b) != 0 {
		t.Errorf("retry: status %d, cookies %v", w.Code, b)
	}
}

// TestPathsNotLogged checks that each log line of a refused or failed page names
// the route that matched, and nothing from the URL.
func TestPathsNotLogged(t *testing.T) {
	const marker = "private-7f3a"
	e := newAuthEnv(t)
	signedIn := browser{}
	e.signIn(t, signedIn)
	e.store.public.status = http.StatusInternalServerError
	e.store.exchangeStatus = http.StatusServiceUnavailable
	target := "/acme/" + marker + "/blob/" + marker + "%0Aforged?ref=refs/heads/" + marker
	for _, tc := range []struct {
		b      browser
		status int
		msg    string
	}{
		{browser{}, http.StatusBadGateway, "page failed"},
		{browser{sessionCookie: "malformed"}, http.StatusUnauthorized, "sign-in or session refused"},
		{signedIn, http.StatusServiceUnavailable, "sign-in or session failed"},
	} {
		e.logs.Reset()
		if w, _ := tc.b.get(t, e.pods[0], target); w.Code != tc.status {
			t.Errorf("%s: status %d, want %d", tc.msg, w.Code, tc.status)
		}
		got := e.logs.String()
		if want := `"msg":"` + tc.msg + `","route":"GET /{org}/{repo}/blob/{path...}"`; !strings.Contains(got, want) {
			t.Errorf("log %q, want %q", got, want)
		}
		if strings.Contains(got, marker) || strings.Contains(got, "forged") {
			t.Errorf("%s: the log holds the URL: %q", tc.msg, got)
		}
	}
}

// TestNoLeaks runs successful and failing requests and looks for credentials
// and identity data in the logs, the pages and the URLs that storage gets. It
// looks for identity data in the response headers too, which hold the cookies.
func TestNoLeaks(t *testing.T) {
	e := newAuthEnv(t)
	b := browser{}
	identity := []string{"idp-subject", "person@example.com", "email_verified"}
	var pages strings.Builder
	visit := func(r *http.Request) {
		w, _ := b.do(t, e.pods[0], r)
		pages.WriteString(w.Body.String()) // With the form for the theme, which has the URL of the page.
		for _, s := range identity {
			if headers := fmt.Sprint(w.Header()); strings.Contains(headers, s) {
				t.Errorf("%s: %q in the headers %s", r.URL.Path, s, headers)
			}
		}
	}
	get := func(target string) { visit(httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)) }

	secrets := make([]string, 0, 15+3*len(e.idp.pending))
	secrets = append(secrets, forgeSecret, "id-token-", "code-", "browser-token")
	secrets = append(secrets, identity...)
	for _, fail := range []func(){
		func() { e.idp.err = errors.New("down") },
		func() { e.idp.err = webui.ErrSignInRefused },
		func() { e.idp.err, e.store.status = nil, 503 },
		func() { e.store.status = 401 },
		func() { e.store.status = 0 },
	} {
		fail()
		q := e.begin(t, b, e.pods[0])
		secrets = append(secrets, b[loginCookie])
		get("/-/callback?" + q.Encode())
		get("/-/callback?" + q.Encode()) // Without its login cookie.
	}
	if b[sessionCookie] == "" {
		t.Fatal("not signed in")
	}
	id, secret, _ := strings.Cut(b[sessionCookie], ".")
	secrets = append(secrets, secret, e.store.digests[id])
	secrets = append(secrets, e.store.tokens()...)
	for state, req := range e.idp.pending {
		secrets = append(secrets, state, req.nonce, req.verifier)
	}

	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/acme/secret", nil)
	r.Header.Set("Authorization", "Bearer browser-token")
	visit(r)
	for _, status := range []int{500, 401} {
		e.store.status = status
		get("/acme/secret")
		visit(logoutRequest(t, nil))
	}
	e.store.status = 0
	e.store.private.status = 500
	get("/acme/secret")

	if !strings.Contains(e.logs.String(), `"route":"GET /-/callback"`) {
		t.Errorf("no callback in the logs:\n%s", e.logs.String())
	}
	var urls strings.Builder
	for _, r := range append(e.store.private.requests, e.store.public.requests...) {
		_, _ = fmt.Fprintln(&urls, r.URL)
	}
	for where, text := range map[string]string{"logs": e.logs.String(), "pages": pages.String(), "storage URLs": urls.String()} {
		for _, s := range secrets {
			if strings.Contains(text, s) {
				t.Errorf("%q in the %s:\n%s", s, where, text)
			}
		}
	}
}
