package oidc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/authn/token"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const publicURL = "https://git.example.com"

type browserEnv struct {
	is      *issuer
	keys    token.Keys
	cfg     HandlerConfig
	handler http.Handler
	log     bytes.Buffer
	at      atomic.Pointer[time.Time]
	// provider is the handler's, so a test can set its account policy.
	provider *Provider
	// issued counts the calls to Issue.
	issued int
	// idClaims are the claims of the ID token the IdP returns for a code.
	idClaims map[string]any
	// challenge is the PKCE challenge of the last login.
	challenge string
	posts     atomic.Int32
	// issueErr, when set, is what Issue returns.
	issueErr error
	// sealErr, when set, is what SealLogin and SealApprovalLogin return.
	sealErr error
}

func newBrowser(t *testing.T, scopeMap ScopeMap) *browserEnv {
	t.Helper()
	e := &browserEnv{is: newIssuer(t)}
	e.at.Store(&now)
	k, err := token.NewKey(bytes.Repeat([]byte{7}, 48))
	if err != nil {
		t.Fatal(err)
	}
	e.keys = token.Keys{k.ID: k}
	e.idClaims = e.is.claimsFor()
	e.idClaims["aud"] = "web"
	e.is.token = e.tokenEndpoint(t)
	cfg := e.is.config(t)
	if scopeMap != nil {
		cfg.ScopeMap = scopeMap
	}
	e.provider = e.is.provider(t, cfg)
	e.cfg = HandlerConfig{
		Provider:     e.provider,
		WebClientID:  "web",
		ClientSecret: "secret",
		CLIClientID:  "cli",
		Scopes:       []string{"openid", "groups"},
		PublicURL:    publicURL,
		Issue: func(_ context.Context, c Claims) (string, string, error) {
			e.issued++
			if e.issueErr != nil {
				return "", "", e.issueErr
			}
			tok, id, err := token.Issue(k, token.Claims{Subject: c.Subject, Groups: c.Groups, Scopes: c.Scopes}, now, TokenLifetime)
			if err != nil {
				return "", "", fmt.Errorf("%w: %w", ErrInvalid, err)
			}
			return tok, id, nil
		},
		SealLogin: func(ls *margitv1.LoginState) (string, error) {
			if e.sealErr != nil {
				return "", e.sealErr
			}
			return token.SealLogin(k, ls)
		},
		OpenLogin: func(s string) (*margitv1.LoginState, error) { return token.OpenLogin(e.keys, s, *e.at.Load()) },
		SealApprovalLogin: func(ls *margitv1.LoginState) (string, error) {
			if e.sealErr != nil {
				return "", e.sealErr
			}
			return token.SealApprovalLogin(k, ls)
		},
		SealMergeLogin: func(ls *margitv1.LoginState) (string, error) {
			if e.sealErr != nil {
				return "", e.sealErr
			}
			return token.SealMergeLogin(k, ls, now)
		},
		Now: clock,
		Log: slog.New(slog.NewTextHandler(&e.log, nil)),
	}
	e.handler = NewHandler(e.cfg)
	return e
}

// tokenEndpoint redeems code c1 when the client secret and the PKCE
// verifier match, as an IdP does.
func (e *browserEnv) tokenEndpoint(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		e.posts.Add(1)
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		id, secret, ok := r.BasicAuth()
		if !ok {
			id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
		}
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if id != "web" || secret != "secret" || r.PostForm.Get("code") != "c1" ||
			base64.RawURLEncoding.EncodeToString(sum[:]) != e.challenge ||
			r.PostForm.Get("redirect_uri") != publicURL+"/-/auth/callback" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "token_type": "Bearer", "id_token": sign(t, keys[0], "", e.idClaims)})
	}
}

// login runs /-/auth/login and returns the cookie and the state.
func (e *browserEnv) login(t *testing.T) (*http.Cookie, url.Values) {
	t.Helper()
	w := httptest.NewRecorder()
	e.handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/-/auth/login", nil))
	return e.started(t, w)
}

// started checks the redirect to the IdP in w, has the IdP expect its login, and
// returns the cookie and the redirect's query.
func (e *browserEnv) started(t *testing.T, w *httptest.ResponseRecorder) (*http.Cookie, url.Values) {
	t.Helper()
	if w.Code != http.StatusFound || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("login: %d, Cache-Control %q", w.Code, w.Header().Get("Cache-Control"))
	}
	u, err := url.Parse(w.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	e.challenge = q.Get("code_challenge")
	e.idClaims["nonce"] = q.Get("nonce")
	cookies := w.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("cookies %v", cookies)
	}
	return cookies[0], q
}

func (e *browserEnv) callback(t *testing.T, c *http.Cookie, query string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/-/auth/callback?"+query, nil)
	if c != nil {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	e.handler.ServeHTTP(w, r)
	pageHeaders(t, w)
	return w
}

// pageHeaders checks the six headers every HTML page sets.
func pageHeaders(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	h := w.Header()
	for k, v := range map[string]string{
		"Content-Type": "text/html; charset=utf-8", "Cache-Control": "no-store", "Referrer-Policy": "no-referrer",
		"X-Content-Type-Options": "nosniff", "X-Frame-Options": "DENY",
		"Content-Security-Policy": "default-src 'none'; frame-ancestors 'none'",
	} {
		if h.Get(k) != v {
			t.Errorf("%s: %q, want %q", k, h.Get(k), v)
		}
	}
}

func cleared(w *httptest.ResponseRecorder) bool {
	for _, c := range w.Result().Cookies() {
		if c.Name == loginCookie && c.Value == "" && c.MaxAge < 0 && c.Path == "/" && c.Secure && c.HttpOnly && c.SameSite == http.SameSiteLaxMode {
			return true
		}
	}
	return false
}

func TestBrowserLogin(t *testing.T) {
	e := newBrowser(t, nil)
	c, q := e.login(t)
	if c.Name != loginCookie || c.Path != "/" || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.MaxAge != 600 {
		t.Errorf("cookie %+v", c)
	}
	for k, v := range map[string]string{
		"client_id": "web", "redirect_uri": publicURL + "/-/auth/callback", "response_type": "code",
		"code_challenge_method": "S256", "scope": "openid groups",
	} {
		if q.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, q.Get(k), v)
		}
	}
	if q.Get("state") == "" || q.Get("nonce") == "" || q.Get("code_challenge") == "" {
		t.Errorf("query %v", q)
	}

	w := e.callback(t, c, "code=c1&state="+url.QueryEscape(q.Get("state")))
	if w.Code != http.StatusOK || !cleared(w) {
		t.Fatalf("callback: %d, cleared %v\n%s", w.Code, cleared(w), w.Body)
	}
	body := w.Body.String()
	start := strings.Index(body, token.Prefix)
	if start < 0 {
		t.Fatalf("no token in\n%s", body)
	}
	tok := body[start : start+strings.Index(body[start:], "<")]
	at, err := token.Verify(e.keys, tok, now)
	if err != nil {
		t.Fatal(err)
	}
	if at.GetSubject() != e.is.alice() {
		t.Errorf("subject %q", at.GetSubject())
	}
}

func TestBrowserRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		setup   func(e *browserEnv, c *http.Cookie, q url.Values) (*http.Cookie, string)
		status  int
		cleared bool
	}{
		"no cookie": {func(_ *browserEnv, _ *http.Cookie, q url.Values) (*http.Cookie, string) {
			return nil, "code=c1&state=" + q.Get("state")
		}, 400, false},
		"tampered cookie": {func(_ *browserEnv, c *http.Cookie, q url.Values) (*http.Cookie, string) {
			c.Value = "A" + c.Value[1:]
			return c, "code=c1&state=" + q.Get("state")
		}, 400, false},
		"access token as cookie": {func(e *browserEnv, c *http.Cookie, q url.Values) (*http.Cookie, string) {
			k := e.keys[func() string {
				for id := range e.keys {
					return id
				}
				return ""
			}()]
			tok, _, _ := token.Issue(k, token.Claims{Subject: "x"}, now, time.Hour)
			c.Value = strings.TrimPrefix(tok, token.Prefix)
			return c, "code=c1&state=" + q.Get("state")
		}, 400, false},
		"expired login": {func(e *browserEnv, c *http.Cookie, q url.Values) (*http.Cookie, string) {
			later := now.Add(10 * time.Minute)
			e.at.Store(&later)
			return c, "code=c1&state=" + q.Get("state")
		}, 400, false},
		"state mismatch": {func(_ *browserEnv, c *http.Cookie, _ url.Values) (*http.Cookie, string) {
			return c, "code=c1&state=other"
		}, 400, false},
		"IdP error": {func(_ *browserEnv, c *http.Cookie, q url.Values) (*http.Cookie, string) {
			return c, "error=access_denied&code=c1&state=" + q.Get("state")
		}, 400, true},
		"no code": {func(_ *browserEnv, c *http.Cookie, q url.Values) (*http.Cookie, string) {
			return c, "state=" + q.Get("state")
		}, 400, true},
		"unknown code": {func(_ *browserEnv, c *http.Cookie, q url.Values) (*http.Cookie, string) {
			return c, "code=c2&state=" + q.Get("state")
		}, 400, true},
		"wrong nonce": {func(e *browserEnv, c *http.Cookie, q url.Values) (*http.Cookie, string) {
			e.idClaims["nonce"] = "other"
			return c, "code=c1&state=" + q.Get("state")
		}, 400, true},
		"CLI audience": {func(e *browserEnv, c *http.Cookie, q url.Values) (*http.Cookie, string) {
			e.idClaims["aud"] = "cli"
			return c, "code=c1&state=" + q.Get("state")
		}, 400, true},
		"token endpoint down": {func(e *browserEnv, c *http.Cookie, q url.Values) (*http.Cookie, string) {
			e.is.token = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }
			return c, "code=c1&state=" + q.Get("state")
		}, 400, true},
		"JWKS down": {func(e *browserEnv, c *http.Cookie, q url.Values) (*http.Cookie, string) {
			e.is.failing.Store(true)
			return c, "code=c1&state=" + q.Get("state")
		}, 500, true},
		"no ID token": {func(e *browserEnv, c *http.Cookie, q url.Values) (*http.Cookie, string) {
			e.is.token = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"access_token":"at","token_type":"Bearer"}`))
			}
			return c, "code=c1&state=" + q.Get("state")
		}, 400, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newBrowser(t, nil)
			c, q := e.login(t)
			c, query := tc.setup(e, c, q)
			w := e.callback(t, c, query)
			if w.Code != tc.status || cleared(w) != tc.cleared {
				t.Errorf("%d, cleared %v, want %d, %v", w.Code, cleared(w), tc.status, tc.cleared)
			}
			if strings.Contains(w.Body.String(), token.Prefix) {
				t.Error("a refused login showed a token")
			}
		})
	}
}

// An IdP error, even an empty one, or a missing code ends the login without a token request.
func TestBrowserNoRedeem(t *testing.T) {
	for _, query := range []string{
		"error=access_denied&code=c1&state=", "error=&code=c1&state=", "error&code=c1&state=", "code=&state=",
	} {
		eachSignIn(t, func(t *testing.T, e *browserEnv, c *http.Cookie, q url.Values) *httptest.ResponseRecorder {
			t.Helper()
			w := e.callback(t, c, query+q.Get("state"))
			if w.Code != http.StatusBadRequest || !cleared(w) {
				t.Errorf("%s: %d, cleared %v, want 400 and cleared", query, w.Code, cleared(w))
			}
			if e.posts.Load() != 0 || e.issued != 0 {
				t.Errorf("%s: %d token requests and %d issued tokens, want none", query, e.posts.Load(), e.issued)
			}
			return w
		})
	}
}

// A malformed query never redeems a code. It clears the cookie only when the
// state still matches, and its text reaches neither the log nor the page.
func TestBrowserMalformedQuery(t *testing.T) {
	for name, tc := range map[string]struct {
		query   string // STATE stands for the login's state
		cleared bool
	}{
		"bad escape after":  {"code=c1&state=STATE&x=SENTINEL%zz", true},
		"bad escape before": {"x=SENTINEL%zz&code=c1&state=STATE", true},
		"bad error value":   {"error=SENTINEL%zz&code=c1&state=STATE", true},
		"semicolon":         {"code=c1&state=STATE&error=SENTINEL;x=1", true},
		"bad state":         {"code=c1&state=STATE%zz", false},
		"other state":       {"code=c1&state=other&x=SENTINEL%zz", false},
	} {
		t.Run(name, func(t *testing.T) {
			eachSignIn(t, func(t *testing.T, e *browserEnv, c *http.Cookie, q url.Values) *httptest.ResponseRecorder {
				t.Helper()
				w := e.callback(t, c, strings.Replace(tc.query, "STATE", q.Get("state"), 1))
				if w.Code != http.StatusBadRequest || cleared(w) != tc.cleared {
					t.Errorf("%d, cleared %v, want 400, %v", w.Code, cleared(w), tc.cleared)
				}
				if e.posts.Load() != 0 || e.issued != 0 {
					t.Errorf("%d token requests and %d issued tokens, want none", e.posts.Load(), e.issued)
				}
				for where, text := range map[string]string{"log": e.log.String(), "page": w.Body.String()} {
					if strings.Contains(text, "SENTINEL") || strings.Contains(text, "%zz") || strings.Contains(text, "invalid URL escape") {
						t.Errorf("%s shows query text\n%s", where, text)
					}
				}
				return w
			})
		})
	}
}

// A failed code exchange logs a fixed reason. Neither the log nor the page
// holds text from the token endpoint.
func TestBrowserExchangeNoLeaks(t *testing.T) {
	const (
		sentinel = "SENTINEL"
		failed   = "oidc: code exchange failed"
	)
	for name, tc := range map[string]struct {
		status      int
		contentType string
		body        string
		reason      string
	}{
		"error fields":       {400, "application/json", `{"error":"SENTINEL","error_description":"SENTINEL","error_uri":"SENTINEL"}`, failed},
		"error body":         {403, "text/html", "<p>SENTINEL</p>", failed},
		"error with 200":     {200, "application/json", `{"error":"SENTINEL","id_token":"SENTINEL"}`, failed},
		"malformed response": {200, "application/json", `{"access_token":"SENTINEL","expires_in":"SENTINEL"}`, failed},
		"redirect":           {302, "", "", failed},
		"truncated body":     {200, "application/json", `{"access_token":"SENTINEL"`, failed},
		"server error":       {503, "text/plain", "SENTINEL", ErrUnavailable.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			eachSignIn(t, func(t *testing.T, e *browserEnv, c *http.Cookie, q url.Values) *httptest.ResponseRecorder {
				t.Helper()
				e.is.token = func(w http.ResponseWriter, _ *http.Request) {
					if tc.status == http.StatusFound {
						w.Header().Set("Location", "/"+sentinel)
					}
					if name == "truncated body" {
						w.Header().Set("Content-Length", "1000")
					}
					w.Header().Set("Content-Type", tc.contentType)
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				}
				w := e.callback(t, c, "code=c1&state="+q.Get("state"))
				if w.Code != http.StatusBadRequest || !cleared(w) || e.issued != 0 {
					t.Errorf("%d, cleared %v, %d issued tokens, want 400, cleared and none", w.Code, cleared(w), e.issued)
				}
				if log := e.log.String(); strings.Contains(log, sentinel) || !strings.Contains(log, `reason="`+tc.reason+`"`) {
					t.Errorf("log %q, want reason %q and no upstream text", log, tc.reason)
				}
				if strings.Contains(w.Body.String(), sentinel) {
					t.Errorf("page shows upstream text\n%s", w.Body)
				}
				return w
			})
		})
	}
}

// roundTripper is a function that serves as an http.RoundTripper.
type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A token endpoint that sends no headers before the client's timeout is
// unavailable, although http.Client drops the transport's error then.
func TestBrowserExchangeTimeout(t *testing.T) {
	eachSignIn(t, func(t *testing.T, e *browserEnv, c *http.Cookie, q url.Values) *httptest.ResponseRecorder {
		t.Helper()
		var w *httptest.ResponseRecorder
		synctest.Test(t, func(t *testing.T) {
			e.provider.cfg.HTTPClient = clientFor(roundTripper(func(r *http.Request) (*http.Response, error) {
				<-r.Context().Done()
				// The client's timer fires at the same instant as the context. Let it
				// run first, so the client always sees its own timeout.
				synctest.Wait()
				return nil, r.Context().Err()
			}))
			w = e.callback(t, c, "code=c1&state="+q.Get("state"))
			if w.Code != http.StatusBadRequest || !cleared(w) || e.issued != 0 {
				t.Errorf("%d, cleared %v, %d issued tokens, want 400, cleared and none", w.Code, cleared(w), e.issued)
			}
			if log := e.log.String(); !strings.Contains(log, `reason="`+ErrUnavailable.Error()+`"`) {
				t.Errorf("log %q, want reason %q", log, ErrUnavailable)
			}
		})
		return w
	})
}

func approval() Approval {
	return Approval{
		Org: "acme", Repo: "app",
		RepoID:        "01JF0000000000000000000001",
		PullRequestID: "01JF0000000000000000000002",
		VersionID:     "01JF0000000000000000000003",
	}
}

func (e *browserEnv) startApproval(t *testing.T, a Approval) (*httptest.ResponseRecorder, error) {
	t.Helper()
	w := httptest.NewRecorder()
	err := StartApproval(e.cfg, w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil), a)
	return w, err
}

// The cookie holds exactly the version it was started for and the login that the
// IdP was asked for.
func TestStartApproval(t *testing.T) {
	e := newBrowser(t, nil)
	w, err := e.startApproval(t, approval())
	if err != nil {
		t.Fatal(err)
	}
	c, q := e.started(t, w)
	if c.Name != loginCookie || c.Path != "/" || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.MaxAge != 600 {
		t.Errorf("cookie %+v", c)
	}
	if q.Get("client_id") != "web" || q.Get("redirect_uri") != publicURL+"/-/auth/callback" || q.Get("code_challenge_method") != "S256" {
		t.Errorf("query %v", q)
	}

	ls, err := token.OpenApprovalLogin(e.keys, c.Value, now)
	if err != nil {
		t.Fatal(err)
	}
	got := Approval{Org: ls.GetOrg(), Repo: ls.GetRepo(), RepoID: ls.GetRepoId(), PullRequestID: ls.GetPullRequestId(), VersionID: ls.GetVersionId()}
	if got != approval() {
		t.Errorf("got %+v, want %+v", got, approval())
	}
	sum := sha256.Sum256([]byte(ls.GetCodeVerifier()))
	if ls.GetState() != q.Get("state") || ls.GetNonce() != q.Get("nonce") || base64.RawURLEncoding.EncodeToString(sum[:]) != q.Get("code_challenge") {
		t.Errorf("login state %v doesn't match the redirect %v", ls, q)
	}
	if !ls.GetExpiresAt().AsTime().Equal(now.Add(10 * time.Minute)) {
		t.Errorf("expires at %v", ls.GetExpiresAt().AsTime())
	}

	// A second sign-in shares nothing that the IdP or the callback checks.
	w, err = e.startApproval(t, approval())
	if err != nil {
		t.Fatal(err)
	}
	if _, again := e.started(t, w); again.Get("state") == q.Get("state") || again.Get("nonce") == q.Get("nonce") || again.Get("code_challenge") == q.Get("code_challenge") {
		t.Error("two sign-ins share a random value")
	}
}

// A sign-in that can't start sends no cookie and no redirect, so its caller can
// still choose the reply.
func TestStartApprovalRefused(t *testing.T) {
	failed := errors.New("failed")
	for name, tc := range map[string]struct {
		setup func(*browserEnv, *Approval)
		want  error
	}{
		"org":             {func(_ *browserEnv, a *Approval) { a.Org = "Acme" }, token.ErrInvalid},
		"repo":            {func(_ *browserEnv, a *Approval) { a.Repo = "" }, token.ErrInvalid},
		"repository ID":   {func(_ *browserEnv, a *Approval) { a.RepoID = "" }, token.ErrInvalid},
		"pull request ID": {func(_ *browserEnv, a *Approval) { a.PullRequestID = "1" }, token.ErrInvalid},
		"version ID":      {func(_ *browserEnv, a *Approval) { a.VersionID = "" }, token.ErrInvalid},
		"seal":            {func(e *browserEnv, _ *Approval) { e.sealErr = failed }, failed},
		"closed provider": {func(e *browserEnv, _ *Approval) { *e.provider = *Closed(failed) }, failed},
	} {
		e, a := newBrowser(t, nil), approval()
		tc.setup(e, &a)
		w, err := e.startApproval(t, a)
		if !errors.Is(err, tc.want) || len(w.Header()) != 0 || w.Body.Len() != 0 {
			t.Errorf("%s: %v, headers %v, want %v and no reply", name, err, w.Header(), tc.want)
		}
	}
}

// Without HandlerConfig.Approvals, a sign-in for an approval redeems no code and
// issues no token. An ordinary login still writes version 1.
func TestBrowserApprovalState(t *testing.T) {
	e := newBrowser(t, nil)
	c, _ := e.login(t)
	ls, err := token.OpenLogin(e.keys, c.Value, now)
	if err != nil {
		t.Fatal(err)
	}
	if ls.GetSchemaVersion() != 1 || ls.GetOrg() != "" || ls.GetRepo() != "" || ls.GetRepoId() != "" || ls.GetPullRequestId() != "" || ls.GetVersionId() != "" {
		t.Errorf("ordinary login state %v", ls)
	}

	w, err := e.startApproval(t, approval())
	if err != nil {
		t.Fatal(err)
	}
	c, q := e.started(t, w)
	w = e.callback(t, c, "code=c1&state="+q.Get("state"))
	if w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), token.Prefix) {
		t.Errorf("%d\n%s", w.Code, w.Body)
	}
	if e.posts.Load() != 0 || e.issued != 0 {
		t.Errorf("%d token requests and %d issued tokens, want none", e.posts.Load(), e.issued)
	}
}

// A login whose mapped scopes don't fit in a token is refused.
func TestBrowserTooLarge(t *testing.T) {
	scopes := make([]string, 0, 200)
	for i := range 200 {
		scopes = append(scopes, fmt.Sprintf("%s/r%d:read", strings.Repeat("a", 30), i))
	}
	e := newBrowser(t, ScopeMap{"ops": scopes})
	c, q := e.login(t)
	w := e.callback(t, c, "code=c1&state="+q.Get("state"))
	if w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), token.Prefix) {
		t.Errorf("%d\n%s", w.Code, w.Body)
	}
}

func TestBrowserIssueFails(t *testing.T) {
	for name, tt := range map[string]struct {
		err    error
		status int
	}{
		"invalid": {fmt.Errorf("%w: scopes", ErrInvalid), http.StatusBadRequest},
		"audit":   {errors.New("audit: write failed"), http.StatusInternalServerError},
	} {
		e := newBrowser(t, nil)
		e.issueErr = tt.err
		c, q := e.login(t)
		w := e.callback(t, c, "code=c1&state="+url.QueryEscape(q.Get("state")))
		if w.Code != tt.status || strings.Contains(w.Body.String(), token.Prefix) {
			t.Errorf("%s: %d, want %d and no token\n%s", name, w.Code, tt.status, w.Body)
		}
	}
}

// A login whose state can't be sealed gets the error page.
func TestBrowserLoginSealFails(t *testing.T) {
	e := newBrowser(t, nil)
	e.sealErr = errors.New("seal failed")
	w := httptest.NewRecorder()
	e.handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/-/auth/login", nil))
	if w.Code != http.StatusInternalServerError || len(w.Result().Cookies()) != 0 {
		t.Errorf("%d, cookies %v", w.Code, w.Result().Cookies())
	}
	pageHeaders(t, w)
}
