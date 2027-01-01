package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn/oidc"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// oidcArgs returns serve's arguments with every OIDC flag set and valid,
// with store requests going to endpoint.
func oidcArgs(t *testing.T, endpoint string) []string {
	t.Helper()
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret")
	scopeMap := filepath.Join(dir, "scope-map.json")
	if err := os.WriteFile(secret, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(scopeMap, []byte(`{"dev": ["acme/*:read"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	keys, err := token.LoadKeys(tokenKeyDir)
	if err != nil {
		t.Fatal(err)
	}
	var keyID string
	for id := range keys {
		keyID = id
	}
	return []string{
		"-store=s3", "-bucket=b", "-signing-key-dir=" + keyDir, "-token-key-dir=" + tokenKeyDir, "-cache-dir=" + t.TempDir(),
		"-trusted-key-ids=" + strings.Join(trustedIDs(t), ","), "-s3-endpoint=" + endpoint, "-s3-path-style",
		"-public-url=https://git.example.com/", "-oidc-issuer=https://127.0.0.1:1", "-oidc-client-id=web",
		"-oidc-client-secret-file=" + secret, "-oidc-cli-client-id=cli", "-oidc-scope-map=" + scopeMap,
		"-token-issue-key-id=" + keyID,
	}
}

// set returns args with flag name set to v, or removed when v is "".
func set(args []string, name, v string) []string {
	out := make([]string, 0, len(args)+1)
	for _, a := range args {
		if !strings.HasPrefix(a, "-"+name+"=") && a != "-"+name {
			out = append(out, a)
		}
	}
	if v != "" {
		out = append(out, "-"+name+"="+v)
	}
	return out
}

// only returns args without the OIDC flags except keep.
func only(args []string, keep string) []string {
	for _, name := range []string{"public-url", "oidc-client-id", "oidc-client-secret-file", "oidc-cli-client-id", "oidc-scope-map", "token-issue-key-id"} {
		if name != keep {
			args = set(args, name, "")
		}
	}
	return args
}

func TestOIDCUsage(t *testing.T) {
	isolate(t)
	base := oidcArgs(t, "http://127.0.0.1:1")
	noOIDC := set(base, "oidc-issuer", "")
	if err := run(t.Context(), append([]string{"serve", "-admin-listen=127.0.0.1:0"}, only(noOIDC, "")...), io.Discard, io.Discard); errors.Is(err, errUsage) {
		t.Fatalf("no OIDC flags: %v", err)
	}
	// The issue key also signs tokens issued through the Storage API.
	if err := run(t.Context(), append([]string{"serve", "-admin-listen=127.0.0.1:0"}, only(noOIDC, "token-issue-key-id")...), io.Discard, io.Discard); errors.Is(err, errUsage) {
		t.Fatalf("issue key without issuer: %v", err)
	}
	var msg strings.Builder
	_ = run(t.Context(), append([]string{"serve", "-admin-listen=127.0.0.1:0", "-oidc-issuer="}, only(noOIDC, "oidc-client-id")...), io.Discard, &msg)
	if !strings.Contains(msg.String(), "-oidc-client-id needs -oidc-issuer") {
		t.Errorf("empty issuer: %q", msg.String())
	}
	cases := map[string][]string{
		"public URL without issuer": only(noOIDC, "public-url"),
		"scopes without issuer":     append(only(noOIDC, ""), "-oidc-scopes=openid"),
		"empty issuer":              append(only(noOIDC, "public-url"), "-oidc-issuer="),
		"no public URL":             set(base, "public-url", ""),
		"no client ID":              set(base, "oidc-client-id", ""),
		"no secret file":            set(base, "oidc-client-secret-file", ""),
		"no CLI client ID":          set(base, "oidc-cli-client-id", ""),
		"no scope map":              set(base, "oidc-scope-map", ""),
		"no issue key ID":           set(base, "token-issue-key-id", ""),
		"http issuer":               set(base, "oidc-issuer", "http://idp.example.com"),
		"http public URL":           set(base, "public-url", "http://git.example.com"),
		"public URL without host":   set(base, "public-url", "https://"),
		"public URL with user":      set(base, "public-url", "https://u@git.example.com"),
		"public URL with path":      set(base, "public-url", "https://git.example.com/git"),
		"public URL with two /":     set(base, "public-url", "https://git.example.com//"),
		"public URL with query":     set(base, "public-url", "https://git.example.com?x=1"),
		"public URL with empty ?":   set(base, "public-url", "https://git.example.com?"),
		"public URL with fragment":  set(base, "public-url", "https://git.example.com#x"),
		"public URL with empty #":   set(base, "public-url", "https://git.example.com/#"),
		"public URL with only port": set(base, "public-url", "https://:443"),
		"same client IDs":           set(base, "oidc-cli-client-id", "web"),
		"scopes without openid":     set(base, "oidc-scopes", "groups"),
		"empty scope":               set(base, "oidc-scopes", "openid,"),
		"repeated scope":            set(base, "oidc-scopes", "openid,groups,openid"),
		"empty groups claim":        append(set(base, "oidc-groups-claim", ""), "-oidc-groups-claim="),
		"HS256":                     set(base, "oidc-algorithms", "RS256,HS256"),
		"empty algorithms":          append(set(base, "oidc-algorithms", ""), "-oidc-algorithms="),
	}

	// Spec 9, section 7.1.
	for _, c := range []string{"iss", "sub", "aud", "exp", "nbf", "iat", "jti", "auth_time", "nonce", "acr", "amr", "azp"} {
		cases["groups claim "+c] = set(base, "oidc-groups-claim", c)
	}
	for name, args := range cases {
		err := run(t.Context(), append([]string{"serve", "-admin-listen=127.0.0.1:0"}, args...), io.Discard, io.Discard)
		if !errors.Is(err, errUsage) {
			t.Errorf("%s: %v, want errUsage", name, err)
		}
	}
}

// The OIDC files fail before the store or the IdP sees a request.
func TestOIDCFiles(t *testing.T) {
	isolate(t)
	srv, n := countingServer(t, http.StatusOK)
	base := oidcArgs(t, srv.URL)
	dir := t.TempDir()
	write := func(name, s string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"unknown issue key":                {set(base, "token-issue-key-id", strings.Repeat("a", 96)), "isn't in -token-key-dir"},
		"unknown issue key without issuer": {only(set(set(base, "oidc-issuer", ""), "token-issue-key-id", strings.Repeat("a", 96)), "token-issue-key-id"), "isn't in -token-key-dir"},
		"missing secret":                   {set(base, "oidc-client-secret-file", filepath.Join(dir, "missing")), "secret"},
		"blank secret":                     {set(base, "oidc-client-secret-file", write("blank", " \n\t\n")), "empty"},
		"missing scope map":                {set(base, "oidc-scope-map", filepath.Join(dir, "missing")), "scope map"},
		"duplicate group":                  {set(base, "oidc-scope-map", write("dup.json", `{"a": [], "a": []}`)), "scope map"},
		"bad scope":                        {set(base, "oidc-scope-map", write("bad.json", `{"a": ["acme:admin"]}`)), "scope map"},
		"check scope for a group":          {set(base, "oidc-scope-map", write("check.json", `{"a": ["acme/app:read", "acme/app:check"]}`)), "a group can't grant check"},
		"status scope for a group":         {set(base, "oidc-scope-map", write("status.json", `{"a": ["acme/app:read", "acme/app:status"]}`)), "a group can't grant status"},
		"scope map not JSON":               {set(base, "oidc-scope-map", write("x.json", `x`)), "scope map"},
		"scope map with null":              {set(base, "oidc-scope-map", write("null.json", `{"a": null}`)), "scope map"},
	} {
		err := run(t.Context(), append([]string{"serve", "-admin-listen=127.0.0.1:0"}, tc.args...), io.Discard, io.Discard)
		if err == nil || errors.Is(err, errUsage) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want an error with %q", name, err, tc.want)
		}
	}
	if n.Load() != 0 {
		t.Errorf("%d store requests", n.Load())
	}
}

// Discovery runs before the store sees a request, and its failure stops
// serve.
func TestOIDCDiscoveryFails(t *testing.T) {
	isolate(t)
	srv, n := countingServer(t, http.StatusOK)
	err := run(t.Context(), append([]string{"serve", "-admin-listen=127.0.0.1:0"}, oidcArgs(t, srv.URL)...), io.Discard, io.Discard)
	if err == nil || errors.Is(err, errUsage) || !strings.Contains(err.Error(), "discovery") {
		t.Fatalf("run = %v, want a discovery error", err)
	}
	if n.Load() != 0 {
		t.Errorf("%d store requests", n.Load())
	}
}

// A discovered issuer serves /-/auth/ and leaves every other path to git.
func TestAuthHandler(t *testing.T) {
	var idp *httptest.Server
	idp = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/openid-configuration" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": idp.URL, "authorization_endpoint": idp.URL + "/auth", "token_endpoint": idp.URL + "/token",
			"jwks_uri": idp.URL + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"},
		})
	}))
	t.Cleanup(idp.Close)

	args := set(set(oidcArgs(t, "http://127.0.0.1:1"), "oidc-issuer", idp.URL), "oidc-scopes", "openid,groups")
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
	if f.secret != "s3cret" {
		t.Errorf("secret %q", f.secret)
	}
	revs := token.NewRevocationCache(fake.New(nil), nil)
	p, err := f.provider(t.Context(), revs, idp.Client())
	if err != nil {
		t.Fatal(err)
	}
	auth := f.authHandler(p, audit.NewWriter(fake.New(nil), signingtest.Signer(), time.Now), revs, slog.New(slog.DiscardHandler))
	git := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	h := withAuth(git, auth)

	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/-/auth/config", nil))
	var got struct {
		Issuer   string   `json:"issuer"`
		ClientID string   `json:"client_id"`
		Scopes   []string `json:"scopes"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Issuer != idp.URL || got.ClientID != "cli" || strings.Join(got.Scopes, ",") != "openid,groups" {
		t.Errorf("config %+v", got)
	}

	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/-/auth/login", nil))
	if loc := w.Header().Get("Location"); !strings.HasPrefix(loc, idp.URL+"/auth?") ||
		!strings.Contains(loc, "redirect_uri=https%3A%2F%2Fgit.example.com%2F-%2Fauth%2Fcallback") || !strings.Contains(loc, "client_id=web") {
		t.Errorf("login redirect %q", loc)
	}

	for _, path := range []string{"/acme/app.git/info/refs", "/-/authz", "//-/auth/config"} {
		w = httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://x"+path, nil))
		if w.Code != http.StatusTeapot {
			t.Errorf("%s: %d, want git", path, w.Code)
		}
	}
	w = httptest.NewRecorder()
	withAuth(git, nil).ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/-/auth/config", nil))
	if w.Code != http.StatusTeapot {
		t.Errorf("without OIDC, /-/auth/config: %d, want git", w.Code)
	}
}

func TestIssueAudited(t *testing.T) {
	keys, err := token.LoadKeys(tokenKeyDir)
	if err != nil {
		t.Fatal(err)
	}
	k := keys[tokenKeyID(t)]
	now := time.Now()
	cl := oidc.Claims{Subject: "oidc-0123456789abcdef0123456789abcdef:alice", Scopes: []string{"acme/*:write"}}
	st := fake.New(nil)
	var ctx context.Context
	requestid.Middleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		ctx = r.Context()
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))

	tok, id, err := issueAudited(ctx, k, audit.NewWriter(st, signingtest.Signer(), time.Now), cl, now)
	if err != nil {
		t.Fatal(err)
	}
	at, err := token.Verify(keys, tok, now)
	if err != nil || at.GetId() != id {
		t.Fatalf("token %v, %v, want ID %s", at, err, id)
	}
	es := auditEvents(t, st)
	if len(es) != 1 {
		t.Fatalf("%d events, want 1", len(es))
	}
	e, ti := es[0], es[0].GetTokenIssued()
	if e.GetActor() != cl.Subject || e.GetRequestId() != requestid.FromContext(ctx) || ti.GetTokenId() != id ||
		ti.GetSubject() != cl.Subject || !slices.Equal(ti.GetScopes(), cl.Scopes) || !ti.GetExpires().AsTime().Equal(at.GetExpiresAt().AsTime()) {
		t.Errorf("event %v, want token %s of %s expiring %v", e, id, cl.Subject, at.GetExpiresAt().AsTime())
	}

	// No token leaves without its event.
	boom := errors.New("boom")
	failing := fake.New(nil)
	failing.Add(fake.Rule{Op: fake.OpPut, Fault: fake.Fail(boom)})
	if tok, _, err := issueAudited(ctx, k, audit.NewWriter(failing, signingtest.Signer(), time.Now), cl, now); !errors.Is(err, boom) || tok != "" {
		t.Errorf("failing audit: %q, %v, want no token and %v", tok, err, boom)
	}
	// A token that can't be issued is the client's fault.
	if _, _, err := issueAudited(ctx, k, audit.NewWriter(st, signingtest.Signer(), time.Now), oidc.Claims{}, now); !errors.Is(err, oidc.ErrInvalid) {
		t.Errorf("no subject: %v, want oidc.ErrInvalid", err)
	}
}

// auditEvents returns the verified audit events in st.
func auditEvents(t *testing.T, st *fake.Store) []*margitv1.AuditEvent {
	t.Helper()
	v := signingtest.Verifier(t, fake.New(nil))
	var out []*margitv1.AuditEvent
	for o, err := range st.List(t.Context(), audit.Prefix, "") {
		if err != nil {
			t.Fatal(err)
		}
		_, e, err := audit.Read(t.Context(), st, v, o.Key)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}
