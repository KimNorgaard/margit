package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn/oidc"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/transport/webui"
	"github.com/KimNorgaard/margit/internal/usecases/createorg"
	"github.com/KimNorgaard/margit/internal/usecases/createrepo"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/pkg/client"
)

const privatePage = "/acme/app/branches/"

const forgeSessionCookie = "__Host-margit-forge-session"

var csrfInput = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

// newBrowserStore returns a store with the private repository acme/app.
func newBrowserStore(t *testing.T) *fake.Store {
	t.Helper()
	st := newSessionStore(t)
	createApp(t, st)
	return st
}

// createApp creates the private repository acme/app in st and returns its ID.
func createApp(t *testing.T, st *fake.Store) string {
	t.Helper()
	if _, err := createorg.Create(t.Context(), st, audit.NewWriter(st, signingtest.Signer(), time.Now), wal.Actor{}, "acme"); err != nil {
		t.Fatal(err)
	}
	w := wal.NewWriter(st, wal.NewGuard(st, signingtest.Verifier(t, fake.New(nil))), signingtest.Signer(), time.Now)
	id, err := createrepo.Create(t.Context(), st, w, wal.Actor{}, "acme", "app", nil)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// The branches page requests commit details even for an empty repository.
func browserPod(t *testing.T, idp *forgeIdP, st *fake.Store) *httptest.Server {
	t.Helper()
	return storagePod(t, idp, st, func(c *storageapi.Config) {
		c.Cache, c.Git = cache.New(t.TempDir(), st, c.Guard, cache.Options{}), gitexectest.Runner()
	})
}

// storagePod serves the sign-in routes and the Storage API over st without
// account checks at sign-in. change edits the API's configuration.
func storagePod(t *testing.T, idp *forgeIdP, st *fake.Store, change ...func(*storageapi.Config)) *httptest.Server {
	t.Helper()
	return policyPod(t, idp, st, podOptions{log: slog.New(slog.DiscardHandler), change: change})
}

type podOptions struct {
	// accounts decides on sign-ins. Nil turns the checks off.
	accounts oidc.AccountPolicy
	log      *slog.Logger
	change   []func(*storageapi.Config)

	// forgeURL, if set, turns the approval page on.
	forgeURL string

	// setup, if set, edits the setup that every route uses.
	setup func(*authSetup)
}

// keep makes a pod with these options store its setup in f and its configuration in cfg.
// f is set ahead of every function in change, and cfg after those that are there now.
func (o *podOptions) keep(f **authSetup, cfg *storageapi.Config) {
	setup := o.setup
	o.setup = func(s *authSetup) {
		setup(s)
		*f = s
	}
	o.change = append(o.change, func(c *storageapi.Config) { *cfg = *c })
}

// policyPod is storagePod with options. All routes share one revocation cache,
// as in serve.
func policyPod(t *testing.T, idp *forgeIdP, st *fake.Store, o podOptions) *httptest.Server {
	t.Helper()
	args := set(oidcArgs(t, "http://127.0.0.1:1"), "oidc-issuer", idp.URL)
	args = append(args, "-oidc-forge-client-id=forge", "-session-secret-file="+writeFile(t, "secret", forgeSecret(1)))
	c, err := parseFlags(args, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := token.LoadKeys(tokenKeyDir)
	if err != nil {
		t.Fatal(err)
	}
	f, err := readOIDCFiles(c.oidc, keys)
	if err != nil {
		t.Fatal(err)
	}
	f.accounts = o.accounts
	if o.setup != nil {
		o.setup(&f)
	}
	revs := token.NewRevocationCache(st, time.Now)
	p, err := f.provider(t.Context(), revs, idp.Client())
	if err != nil {
		t.Fatal(err)
	}
	aw := audit.NewWriter(st, signingtest.Signer(), time.Now)
	f.repos = repoAccess{names.NewCache(st), wal.NewGuard(st, signingtest.Verifier(t, fake.New(nil))), builtin.New()}
	cfg := storageapi.Config{
		Store: st, Guard: f.repos.guard, Names: f.repos.names, Audit: aw,
		Authn: &token.Authenticator{Keys: keys, Revocations: revs, Accounts: f.checker, Now: time.Now}, Authz: builtin.New(),
		Accounts: f.lookup, AccountStates: f.checker, ReviewerSecrets: f.reviewerSecrets, AccountAdmin: f.admin, ActorAccounts: f.actors, SignerKeys: f.signerKeys, PublicURL: f.publicURL, Log: o.log, ReadSlots: make(chan struct{}, 1),
	}
	for _, f := range o.change {
		f(&cfg)
	}
	f.useRepos(repoAccess{cfg.Names, cfg.Guard, cfg.Authz}, o.forgeURL, revs, cfg.WAL)
	api, sessions, review, err := f.apiHandlers(p, st, revs, cfg)
	if err != nil {
		t.Fatal(err)
	}
	auth := f.authHandler(p, aw, revs, o.log)
	routes := withAPI(withReview(withSessions(withAuth(http.NotFoundHandler(), auth), sessions), review), api)
	srv := httptest.NewTLSServer(requestid.Middleware(f.withSSHPage(routes, p, aw, revs, o.log)))
	t.Cleanup(srv.Close)
	return srv
}

// forgePod returns the web UI on top of the storage pod srv. secret is what it
// authenticates to the session routes with.
func forgePod(srv *httptest.Server, auth webui.Auth, secret string) http.Handler {
	auth.Sessions = client.NewSessions(srv.URL, secret, srv.Client())
	return webui.New(client.New(srv.URL, nil, srv.Client()), &auth, nil, "", slog.New(slog.DiscardHandler))
}

// forgeAuth returns the sign-in configuration that forge pods share. Its
// callbacks stand in for the authorization and token endpoints of idp, which
// signs the ID token, and accept one login at a time.
func forgeAuth(t *testing.T, idp *forgeIdP) webui.Auth {
	t.Helper()
	var nonce, verifier string
	return webui.Auth{
		Origin: "https://forge.example.com",
		Issuer: idp.URL,
		AuthCodeURL: func(state, n, v string) string {
			nonce, verifier = n, v
			return idp.URL + "/auth?" + url.Values{"state": {state}}.Encode()
		},
		Redeem: func(_ context.Context, code, n, v string) (string, webui.Identity, error) {
			if code != "c1" || n != nonce || v != verifier {
				return "", webui.Identity{}, webui.ErrSignInRefused
			}
			raw, subject, err := idp.sign("forge", n)
			return raw, webui.Identity{Subject: subject}, err
		},
		LoginKey: [32]byte{1},
		CSRFKey:  [32]byte{2},
		Now:      time.Now,
	}
}

// browse requests target with cookies, and posts form when it isn't nil, as
// the sign-out form of a page does.
func browse(t *testing.T, h http.Handler, target string, form url.Values, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	if form != nil {
		r = httptest.NewRequestWithContext(t.Context(), http.MethodPost, target, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", "null")
		r.Header.Set("Sec-Fetch-Site", "same-origin")
	}
	for _, c := range cookies {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// signIn starts a login on one forge pod, finishes it on another and returns
// the session cookie.
func signIn(t *testing.T, start, finish http.Handler) *http.Cookie {
	t.Helper()
	target, cookies := startSignIn(t, start)
	return sessionCookie(t, browse(t, finish, target, nil, cookies...))
}

// startSignIn starts a login on a forge pod, and returns the callback's target
// and cookies.
func startSignIn(t *testing.T, pod http.Handler) (string, []*http.Cookie) {
	t.Helper()
	w := browse(t, pod, "/-/login", nil)
	loc, err := url.Parse(w.Header().Get("Location"))
	if err != nil || w.Code != http.StatusSeeOther {
		t.Fatalf("login: status %d, %v", w.Code, err)
	}
	q := url.Values{"state": {loc.Query().Get("state")}, "code": {"c1"}}
	return "/-/callback?" + q.Encode(), w.Result().Cookies()
}

// sessionCookie returns the session cookie in the reply to a callback.
func sessionCookie(t *testing.T, w *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	if w.Code != http.StatusSeeOther {
		t.Fatalf("callback: status %d\n%s", w.Code, w.Body)
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == forgeSessionCookie && c.MaxAge > 0 {
			return c
		}
	}
	t.Fatal("callback: no session cookie")
	return nil
}

// Two logouts race on two pods whose caches are warm. Once either is
// confirmed, the old cookie fails on the other pod at once.
func TestBrowserLogoutAcrossPods(t *testing.T) {
	idp, st := newForgeIdP(t), newBrowserStore(t)
	auth := forgeAuth(t, idp)
	pods := [2]http.Handler{
		forgePod(browserPod(t, idp, st), auth, forgeSecret(1)),
		forgePod(browserPod(t, idp, st), auth, forgeSecret(1)),
	}
	if w := browse(t, pods[1], privatePage, nil); w.Code != http.StatusNotFound {
		t.Errorf("anonymous: status %d, want 404", w.Code)
	}

	cookie := signIn(t, pods[0], pods[1])
	var form url.Values
	for i, pod := range pods {
		if w := browse(t, pod, "/acme", nil, cookie); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `href="/acme/app"`) {
			t.Fatalf("pod %d: status %d, want a list with the private repository\n%s", i, w.Code, w.Body)
		}
		w := browse(t, pod, privatePage, nil, cookie)
		m := csrfInput.FindStringSubmatch(w.Body.String())
		if w.Code != http.StatusOK || m == nil {
			t.Fatalf("pod %d: status %d, want the private page with a sign-out form\n%s", i, w.Code, w.Body)
		}
		form = url.Values{"csrf": {m[1]}}
	}

	// The delay lets both logouts find no marker before either writes it.
	st.Add(fake.Rule{Op: fake.OpPut, Key: "sessions/*/ended", Fault: fake.Delay(50 * time.Millisecond)})
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, pod := range pods {
		wg.Go(func() {
			<-start
			if w := browse(t, pod, "/-/logout", form, cookie); w.Code != http.StatusSeeOther {
				t.Errorf("logout on pod %d: status %d\n%s", i, w.Code, w.Body)
				return
			}
			if w := browse(t, pods[1-i], privatePage, nil, cookie); w.Code != http.StatusUnauthorized {
				t.Errorf("old cookie on pod %d after logout on pod %d: status %d, want 401", 1-i, i, w.Code)
			}
		})
	}
	close(start)
	wg.Wait()

	var keys []string
	for o, err := range st.List(t.Context(), "sessions/", "") {
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, o.Key)
	}
	id, _, _ := strings.Cut(cookie.Value, ".")
	if got, want := strings.Join(keys, " "), "sessions/"+id+"/ended sessions/"+id+"/record"; got != want {
		t.Errorf("session objects %q, want %q", got, want)
	}
}

// A wrong forge secret is a fault of the deployment and gets 403, so the web
// UI doesn't take it for an ended session, which gets 401.
func TestBrowserForgeSecret(t *testing.T) {
	idp, st := newForgeIdP(t), newBrowserStore(t)
	srv, auth := browserPod(t, idp, st), forgeAuth(t, idp)
	good := client.NewSessions(srv.URL, forgeSecret(1), srv.Client())
	bad := client.NewSessions(srv.URL, forgeSecret(9), srv.Client())
	ctx, digest := t.Context(), digestOf(string(bytes.Repeat([]byte{7}, 32)))
	id, _, err := good.Create(ctx, idp.idToken(t, "forge", "n1"), "n1", digest)
	if err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		sessions *client.Sessions
		digest   string
		want     int
	}{
		"wrong secret": {bad, digest, http.StatusForbidden},
		"wrong digest": {good, digestOf("other"), http.StatusUnauthorized},
	} {
		if _, err := tc.sessions.Token(ctx, id, tc.digest); status(err) != tc.want {
			t.Errorf("%s: token: %v, want %d", name, err, tc.want)
		}
		if err := tc.sessions.End(ctx, id, tc.digest); status(err) != tc.want {
			t.Errorf("%s: end: %v, want %d", name, err, tc.want)
		}
	}
	if _, _, err := bad.Create(ctx, idp.idToken(t, "forge", "n2"), "n2", digest); status(err) != http.StatusForbidden {
		t.Errorf("wrong secret: create: %v, want 403", err)
	}
	if _, _, err := good.Create(ctx, idp.idToken(t, "web", "n2"), "n2", digest); status(err) != http.StatusUnauthorized {
		t.Errorf("wrong audience: create: %v, want 401", err)
	}

	cookie := &http.Cookie{Name: forgeSessionCookie, Value: id + "." + forgeSecret(7)}
	if w := browse(t, forgePod(srv, auth, forgeSecret(9)), privatePage, nil, cookie); w.Code != http.StatusServiceUnavailable || w.Header().Get("Set-Cookie") != "" {
		t.Errorf("page with the wrong forge secret: status %d, want 503 and the cookie kept", w.Code)
	}
	if w := browse(t, forgePod(srv, auth, forgeSecret(1)), privatePage, nil, cookie); w.Code != http.StatusOK {
		t.Errorf("page with the right forge secret: status %d, want 200", w.Code)
	}
	// The page can still return 200 by falling back to plain refs.
	api := client.New(srv.URL, func(ctx context.Context) (string, error) {
		return good.Token(ctx, id, digest)
	}, srv.Client())
	if _, err := api.ListBranches(ctx, "acme", "app", client.RefQuery{}); err != nil {
		t.Errorf("list branches: %v", err)
	}
}
