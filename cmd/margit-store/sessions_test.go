package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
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

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn/oidc"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/pkg/client"
)

// forgeSecret returns a session secret of 32 bytes of c.
func forgeSecret(c byte) string {
	return base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{c}, 32))
}

func writeFile(t *testing.T, name, s string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSessionFlags(t *testing.T) {
	base := append(oidcArgs(t, "http://127.0.0.1:1"), "-oidc-forge-client-id=forge", "-session-secret-file=current", "-previous-session-secret-file=previous")
	noOIDC := only(set(base, "oidc-issuer", ""), "")
	noForge := set(noOIDC, "oidc-forge-client-id", "")
	for name, args := range map[string][]string{
		"all":                  base,
		"no previous secret":   set(base, "previous-session-secret-file", ""),
		"off":                  oidcArgs(t, "http://127.0.0.1:1"),
		"different client IDs": set(base, "oidc-forge-client-id", "ui"),
	} {
		if _, err := parseFlags(args, io.Discard); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"forge client without issuer":    {set(set(noOIDC, "session-secret-file", ""), "previous-session-secret-file", ""), "-oidc-forge-client-id needs -oidc-issuer"},
		"secret without issuer":          {set(noForge, "previous-session-secret-file", ""), "-session-secret-file needs -oidc-issuer"},
		"previous secret without issuer": {set(noForge, "session-secret-file", ""), "-previous-session-secret-file needs -oidc-issuer"},
		"secret without forge client":    {set(base, "oidc-forge-client-id", ""), "-session-secret-file needs -oidc-forge-client-id"},
		"forge client without secret":    {set(base, "session-secret-file", ""), "-oidc-forge-client-id needs -session-secret-file"},
		"previous secret alone":          {set(set(base, "session-secret-file", ""), "oidc-forge-client-id", ""), "-previous-session-secret-file needs -session-secret-file"},
		"browser client's ID":            {set(base, "oidc-forge-client-id", "web"), "-oidc-forge-client-id must differ"},
		"CLI client's ID":                {set(base, "oidc-forge-client-id", "cli"), "-oidc-forge-client-id must differ"},
	} {
		var stderr strings.Builder
		if _, err := parseFlags(tc.args, &stderr); !errors.Is(err, errUsage) || !strings.HasPrefix(stderr.String(), tc.want) {
			first, _, _ := strings.Cut(stderr.String(), "\n")
			t.Errorf("%s: %v, %q, want errUsage and %q", name, err, first, tc.want)
		}
	}
}

func TestSessionSecretFiles(t *testing.T) {
	keys, err := token.LoadKeys(tokenKeyDir)
	if err != nil {
		t.Fatal(err)
	}
	read := func(current, previous string) (authSetup, error) {
		args := append(oidcArgs(t, "http://127.0.0.1:1"), "-oidc-forge-client-id=forge", "-session-secret-file="+current)
		if previous != "" {
			args = append(args, "-previous-session-secret-file="+previous)
		}
		c, err := parseFlags(args, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		return readOIDCFiles(c.oidc, keys)
	}
	good := writeFile(t, "good", forgeSecret(1)+"\n")
	old := writeFile(t, "old", forgeSecret(2))

	f, err := read(good, "")
	if err != nil || len(f.sessionSecrets) != 1 || !bytes.Equal(f.sessionSecrets[0], bytes.Repeat([]byte{1}, 32)) {
		t.Errorf("one secret: %d secrets, %v", len(f.sessionSecrets), err)
	}
	f, err = read(good, old)
	if err != nil || len(f.sessionSecrets) != 2 || !bytes.Equal(f.sessionSecrets[1], bytes.Repeat([]byte{2}, 32)) {
		t.Errorf("two secrets: %d secrets, %v", len(f.sessionSecrets), err)
	}

	missing := filepath.Join(t.TempDir(), "missing")
	weak := "hunter2-hunter2"
	for name, tc := range map[string][2]string{
		"missing":          {missing, ""},
		"missing previous": {good, missing},
		"empty":            {writeFile(t, "empty", "\n"), ""},
		"weak":             {writeFile(t, "weak", weak), ""},
		"weak previous":    {good, writeFile(t, "weak", weak)},
	} {
		if _, err := read(tc[0], tc[1]); err == nil || !strings.Contains(err.Error(), "session secret") || strings.Contains(err.Error(), weak) {
			t.Errorf("%s: %v, want a session secret error without the secret", name, err)
		}
	}
}

func TestWithSessions(t *testing.T) {
	answer := func(status int) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
	}
	get := func(h http.Handler, path string) int {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://x"+path, nil))
		return w.Code
	}
	h := withSessions(answer(http.StatusTeapot), answer(http.StatusAccepted))
	for path, want := range map[string]int{
		"/-/sessions": http.StatusAccepted, "/-/sessions/token": http.StatusAccepted, "/-/sessions/end": http.StatusAccepted, "/-/sessions/x": http.StatusAccepted,
		"/-/sessionsx": http.StatusTeapot, "//-/sessions": http.StatusTeapot, "/-/auth/token": http.StatusTeapot, "/acme/app.git/info/refs": http.StatusTeapot,
	} {
		if got := get(h, path); got != want {
			t.Errorf("%s: %d, want %d", path, got, want)
		}
	}
	if got := get(withSessions(answer(http.StatusTeapot), nil), "/-/sessions"); got != http.StatusTeapot {
		t.Errorf("sessions off: %d, want git", got)
	}
}

// forgeIdP is an IdP that signs ID tokens for alice in the group dev.
type forgeIdP struct {
	*httptest.Server
	signer jose.Signer

	// subject, if set, returns the sub of alice for an audience.
	subject func(audience string) string
	// claims are added to every ID token.
	claims map[string]any
}

func newForgeIdP(t *testing.T) *forgeIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	idp := &forgeIdP{}
	if idp.signer, err = jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithHeader("kid", "k1")); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer": idp.URL, "authorization_endpoint": idp.URL + "/auth", "token_endpoint": idp.URL + "/token", "jwks_uri": idp.URL + "/keys",
		})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	// The code is the nonce of the login, so the IdP keeps no state.
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		raw, _, err := idp.sign("web", r.PostFormValue("code"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "x", "token_type": "Bearer", "id_token": raw})
	})
	idp.Server = httptest.NewTLSServer(mux)
	t.Cleanup(idp.Close)
	return idp
}

func (idp *forgeIdP) idToken(t *testing.T, audience, nonce string) string {
	t.Helper()
	raw, _, err := idp.sign(audience, nonce)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// sign is idToken for a goroutine that can't end the test.
func (idp *forgeIdP) sign(audience, nonce string) (raw, subject string, err error) {
	now, subject := time.Now(), "alice"
	if idp.subject != nil {
		subject = idp.subject(audience)
	}
	raw, err = jwt.Signed(idp.signer).Claims(jwt.Claims{
		Issuer: idp.URL, Subject: subject, Audience: jwt.Audience{audience},
		IssuedAt: jwt.NewNumericDate(now), Expiry: jwt.NewNumericDate(now.Add(5 * time.Minute)),
	}).Claims(map[string]any{"groups": []string{"dev"}, "nonce": nonce}).Claims(idp.claims).Serialize()
	return raw, subject, err
}

// sessionPod serves the session routes over st, as one storage pod does, and
// returns a client for it with the forge's secret.
func sessionPod(t *testing.T, idp *forgeIdP, st *fake.Store) (*client.Sessions, token.Keys) {
	t.Helper()
	args := set(oidcArgs(t, "http://127.0.0.1:1"), "oidc-issuer", idp.URL)
	args = set(args, "oidc-scope-map", writeFile(t, "scope-map.json", `{"dev": ["acme/*:admin", "acme/app:write", "host:admin"]}`))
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
	revs := token.NewRevocationCache(st, time.Now)
	p, err := f.provider(t.Context(), revs, idp.Client())
	if err != nil {
		t.Fatal(err)
	}
	sessions := f.sessionsHandler(p, st, revs, audit.NewWriter(st, signingtest.Signer(), time.Now), slog.New(slog.DiscardHandler))
	srv := httptest.NewTLSServer(withSessions(http.NotFoundHandler(), sessions))
	t.Cleanup(srv.Close)
	return client.NewSessions(srv.URL, forgeSecret(1), srv.Client()), keys
}

// status returns the HTTP status of a client error, or 0.
func status(err error) int {
	if e, ok := errors.AsType[*client.Error](err); ok {
		return e.StatusCode
	}
	return 0
}

func digestOf(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func newSessionStore(t *testing.T) *fake.Store {
	t.Helper()
	st := fake.New(nil)
	if err := token.EnsureRevocations(t.Context(), st, time.Now()); err != nil {
		t.Fatal(err)
	}
	return st
}

// A session created on one pod works and ends on another.
func TestSessionsAcrossPods(t *testing.T) {
	idp, st := newForgeIdP(t), newSessionStore(t)
	a, keys := sessionPod(t, idp, st)
	b, _ := sessionPod(t, idp, st)
	ctx, digest := t.Context(), digestOf("browser secret")

	for _, aud := range []string{"web", "cli"} {
		if _, _, err := a.Create(ctx, idp.idToken(t, aud, "n1"), "n1", digest); status(err) != http.StatusUnauthorized {
			t.Errorf("audience %s: %v, want 401", aud, err)
		}
	}
	if _, _, err := a.Create(ctx, idp.idToken(t, "forge", "n1"), "n2", digest); status(err) != http.StatusUnauthorized {
		t.Errorf("other nonce: %v, want 401", err)
	}
	id, expires, err := a.Create(ctx, idp.idToken(t, "forge", "n1"), "n1", digest)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Until(expires); d > 8*time.Hour || d < 8*time.Hour-time.Minute {
		t.Errorf("session expires in %v, want 8 hours", d)
	}

	tok, err := b.Token(ctx, id, digest)
	if err != nil {
		t.Fatal(err)
	}
	at, err := token.Verify(keys, tok, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if at.GetId() != id || !strings.HasSuffix(at.GetSubject(), ":alice") || !slices.Equal(at.GetScopes(), []string{"acme/*:read", "acme/app:read"}) || len(at.GetGroups()) != 0 {
		t.Errorf("token %v, want session %s of alice with read scopes and no groups", at, id)
	}
	if d := time.Until(at.GetExpiresAt().AsTime()); d > 5*time.Minute {
		t.Errorf("token expires in %v, want at most 5 minutes", d)
	}
	if _, err := b.Token(ctx, id, digestOf("other")); status(err) != http.StatusUnauthorized {
		t.Errorf("other digest: %v, want 401", err)
	}
	if err := b.End(ctx, id, digestOf("other")); status(err) != http.StatusUnauthorized {
		t.Errorf("end with another digest: %v, want 401", err)
	}

	// Without the logout marker's answer, a pod can't tell if the session lives.
	st.Add(fake.Rule{Op: fake.OpGet, Key: "sessions/*/ended", Times: 1, Fault: fake.Fail(errors.New("boom"))})
	if _, err := a.Token(ctx, id, digest); status(err) != http.StatusServiceUnavailable {
		t.Errorf("marker unreadable: %v, want 503", err)
	}

	if err := b.End(ctx, id, digest); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Token(ctx, id, digest); status(err) != http.StatusUnauthorized {
		t.Errorf("after logout on the other pod: %v, want 401", err)
	}
	if err := a.End(ctx, id, digest); err != nil {
		t.Errorf("second logout: %v", err)
	}

	var grants, ends, tokens int
	for _, e := range auditEvents(t, st) {
		switch {
		case e.GetSessionGrant() != nil:
			grants++
		case e.GetSessionEndRequested() != nil:
			ends++
		case e.GetTokenIssued() != nil:
			tokens++
		}
	}
	if grants != 1 || ends < 1 || tokens != 0 {
		t.Errorf("%d grants, %d ends, %d tokens issued, want 1, at least 1 and 0", grants, ends, tokens)
	}
}

// A login whose audit event can't be written creates no session.
func TestSessionAuditFails(t *testing.T) {
	idp, st := newForgeIdP(t), newSessionStore(t)
	pod, _ := sessionPod(t, idp, st)
	st.Add(fake.Rule{Op: fake.OpPut, Times: 1, Fault: fake.Fail(errors.New("boom"))})
	if _, _, err := pod.Create(t.Context(), idp.idToken(t, "forge", "n3"), "n3", digestOf("x")); status(err) != http.StatusServiceUnavailable {
		t.Errorf("create: %v, want 503", err)
	}
	for o, err := range st.List(t.Context(), "sessions/", "") {
		t.Errorf("%s, %v, want no session", o.Key, err)
	}
}

func TestSessionError(t *testing.T) {
	refused := fmt.Errorf("%w: digest", token.ErrInvalid)
	if got := sessionError(refused); !errors.Is(got, oidc.ErrInvalid) || !errors.Is(got, refused) {
		t.Errorf("refusal: %v, want oidc.ErrInvalid around it", got)
	}
	if got := sessionError(errors.New("boom")); got == nil || errors.Is(got, oidc.ErrInvalid) {
		t.Errorf("store error: %v, want it without oidc.ErrInvalid", got)
	}
	if got := sessionError(nil); got != nil {
		t.Errorf("no error: %v", got)
	}
}
