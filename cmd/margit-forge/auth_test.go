package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/transport/webui"
)

const module = "github.com/KimNorgaard/margit/"

var b64 = base64.RawURLEncoding

// keyText returns the content of a key file whose 32 bytes are all n.
func keyText(n byte) string { return b64.EncodeToString(bytes.Repeat([]byte{n}, 32)) }

// authArgs returns valid sign-in flags by name, with their files.
func authArgs(t *testing.T, issuer string) map[string]string {
	t.Helper()
	args := map[string]string{
		"public-url":     "https://forge.example.com/",
		"oidc-issuer":    issuer,
		"oidc-client-id": "forge",
	}
	for name, content := range map[string]string{
		"oidc-client-secret-file": "idp-client-secret\n",
		"session-secret-file":     keyText(1) + "\n",
		"login-key-file":          keyText(2),
		"csrf-key-file":           keyText(3) + "\n",
	} {
		args[name] = writeFile(t, content)
	}
	return args
}

func writeFile(t *testing.T, content string) string {
	t.Helper()
	name := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return name
}

func flags(args map[string]string) []string {
	list := make([]string, 0, len(args))
	for name, v := range args {
		list = append(list, "-"+name+"="+v)
	}
	return list
}

func config(args map[string]string) authConfig {
	return authConfig{
		publicURL:         args["public-url"],
		issuer:            args["oidc-issuer"],
		clientID:          args["oidc-client-id"],
		clientSecretFile:  args["oidc-client-secret-file"],
		sessionSecretFile: args["session-secret-file"],
		loginKeyFile:      args["login-key-file"],
		csrfKeyFile:       args["csrf-key-file"],
	}
}

// readAuth reads the secret files of c and returns its sign-in, as serve does.
func readAuth(t *testing.T, c authConfig) (*webui.Auth, error) {
	t.Helper()
	secrets, err := c.readSecrets()
	if err != nil {
		return nil, err
	}
	return newAuth(t.Context(), c, secrets, "https://git.example.com", nil)
}

// TestAuthFlags checks that sign-in never starts with a part of its flags.
func TestAuthFlags(t *testing.T) {
	valid := authArgs(t, "https://127.0.0.1:1")
	usage := func(args map[string]string, want string) {
		t.Helper()
		var out strings.Builder
		err := run(t.Context(), append([]string{"serve", "-storage-url=https://git.example.com"}, flags(args)...), io.Discard, &out)
		if !errors.Is(err, errUsage) || !strings.Contains(out.String(), want) {
			t.Errorf("err %v, want errUsage and %q in %q", err, want, out.String())
		}
	}
	for name := range valid {
		args := maps.Clone(valid)
		delete(args, name)
		usage(args, "sign-in needs -"+name+"\n")
	}
	for _, v := range []string{"http://forge.example.com", "https://forge.example.com/ui", "https://forge.example.com?x", "forge.example.com"} {
		args := maps.Clone(valid)
		args["public-url"] = v
		usage(args, "-public-url must")
	}
	if enabled, msg := (&authConfig{}).check(); enabled || msg != "" {
		t.Errorf("no flags: enabled %v, %q", enabled, msg)
	}
}

func TestSSHLoginStorageURL(t *testing.T) {
	const forge = "https://forge.example.com"
	for _, tc := range []struct {
		self, store string
		want        string // Empty for a usage error.
	}{
		{forge, "https://GIT.example.com:443/", "https://git.example.com/-/ssh/login"},
		{forge, "", ""},
		{"", "https://git.example.com", ""},
		{forge, "http://git.example.com", ""},
		{forge, "https://user@git.example.com", ""},
		{forge, "https://git.example.com/path", ""},
		{forge, "https://git.example.com?", ""},
		{forge, "https://git.example.com#", ""},
		{forge, "https://FORGE.example.com.:8443", ""},
		{"https://[::1]:8443", "https://[0:0:0:0:0:0:0:1]", ""},
		{"https://3221225985", "https://git.example.com", ""},
	} {
		fs := flag.NewFlagSet("", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		urls := addStorageFlags(fs)
		ac := config(authArgs(t, "https://idp.example.com"))
		ac.publicURL = tc.self
		if tc.self == "" {
			ac = authConfig{}
		}
		if err := fs.Parse([]string{"-storage-url=https://internal", "-ssh-login-storage-url=" + tc.store}); err != nil {
			t.Fatal(err)
		}
		_, clone, err := checkFlags(fs, &ac, profileConfig{}, &pullConfig{}, urls)
		if errors.Is(err, errUsage) != (tc.want == "") || err == nil && (urls.sshLogin != tc.want || clone != "") {
			t.Errorf("%s and %s: link %q, clone %q, error %v", tc.self, tc.store, urls.sshLogin, clone, err)
		}
	}
}

func TestServeSSHLoginLink(t *testing.T) {
	p := newIdP(t)
	store := pullStorage(t, p)
	public := httptest.NewUnstartedServer(http.NotFoundHandler())
	public.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			t.Error("forge connected to the SSH login link target")
		}
	}
	public.StartTLS()
	defer public.Close()

	args := authArgs(t, p.URL)
	args["storage-url"] = store.URL
	for _, enabled := range []bool{false, true} {
		if enabled {
			args["ssh-login-storage-url"] = public.URL + "/"
		}
		base, stop := startForge(t, flags(args))
		visitor := &http.Cookie{Name: "other", Value: "test"}
		session := wantSignIn(t, p, base, "login-1", "alice@example.com")
		for _, cookie := range []*http.Cookie{visitor, session} {
			status, body := getPage(t, base, "/?q=private", cookie)
			settings := `href="/-/ssh-keys">Account settings</a>`
			if status != http.StatusOK || strings.Contains(body, settings) != enabled || strings.Contains(body, "/-/ssh/login") {
				t.Errorf("enabled=%t, signed in=%t: status %d, wrong account settings link", enabled, cookie == session, status)
			}

			want := http.StatusNotFound
			if enabled {
				want = http.StatusOK
			}
			status, body = getPage(t, base, "/-/ssh-keys", cookie)
			link := `<a href="` + public.URL + `/-/ssh/login" target="_blank" rel="noopener noreferrer">`
			if status != want || strings.Contains(body, link) != enabled || strings.Contains(body, "/-/ssh/login") != enabled {
				t.Errorf("enabled=%t, signed in=%t: SSH keys page has status %d, want %d, or a wrong storage link", enabled, cookie == session, status, want)
			}
		}
		stop()
	}
}

func TestOrigin(t *testing.T) {
	for in, want := range map[string]string{
		"https://Forge.Example.com/":     "https://forge.example.com",
		"https://forge.example.com:443":  "https://forge.example.com",
		"https://forge.example.com:8443": "https://forge.example.com:8443",
		"https://[::1]:443":              "https://[::1]",
	} {
		if got, err := origin(in); err != nil || got != want {
			t.Errorf("%s: %q, %v, want %q", in, got, err, want)
		}
	}
}

// The identity provider compares the redirect URL as text, so a registered one must
// not change its spelling.
func TestRedirectURLSpelling(t *testing.T) {
	p := newIdP(t)
	for in, want := range map[string]string{
		"https://Forge.Example.com:443/": "https://forge.example.com",
		"https://[0:0:0:0:0:0:0:1]:8443": "https://[0:0:0:0:0:0:0:1]:8443",
		"https://bücher.example":         "https://bücher.example",
	} {
		args := authArgs(t, p.URL)
		args["public-url"] = in
		auth, err := readAuth(t, config(args))
		if err != nil {
			t.Fatal(err)
		}
		if auth.Origin != want {
			t.Errorf("%s: origin %q, want %q", in, auth.Origin, want)
		}
		u, err := url.Parse(auth.AuthCodeURL("state", "nonce", "verifier"))
		if err != nil {
			t.Fatal(err)
		}
		if got := u.Query().Get("redirect_uri"); got != want+"/-/callback" {
			t.Errorf("%s: redirect URL %q", in, got)
		}
	}
}

func TestReadKey(t *testing.T) {
	good := keyText(7)
	for _, content := range []string{good, good + "\n", good + "\r\n"} {
		if key, err := readKey("login-key-file", writeFile(t, content)); err != nil || !bytes.Equal(key[:], bytes.Repeat([]byte{7}, 32)) {
			t.Errorf("%q: %v, %v", content, key, err)
		}
	}
	for _, content := range []string{
		"", "\n", good + "\n\n", " " + good, good + "=", good[:42], good[:20] + "\n" + good[20:], good[:42] + "d",
		b64.EncodeToString(make([]byte, 31)), b64.EncodeToString(make([]byte, 33)), strings.Repeat("+", 43),
	} {
		_, err := readKey("login-key-file", writeFile(t, content))
		if err == nil {
			t.Errorf("%q is accepted", content)
		} else if len(content) > 40 && strings.Contains(err.Error(), content[:20]) {
			t.Errorf("the error shows the key: %v", err)
		}
	}
	if _, err := readKey("login-key-file", filepath.Join(t.TempDir(), "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing file: %v", err)
	}
}

func TestNewAuthRefused(t *testing.T) {
	for name, tt := range map[string]struct {
		flag, content, want string
	}{
		"blank client secret": {"oidc-client-secret-file", " \n", "is empty"},
		"bad session secret":  {"session-secret-file", "x", "-session-secret-file: "},
		"bad login key":       {"login-key-file", "x", "-login-key-file: "},
		"bad CSRF key":        {"csrf-key-file", "x", "-csrf-key-file: "},
		"shared key":          {"csrf-key-file", keyText(2), "must differ"},
		"shared secret":       {"login-key-file", keyText(1), "must differ"},
	} {
		args := authArgs(t, "https://127.0.0.1:1")
		args[tt.flag] = writeFile(t, tt.content)
		if _, err := readAuth(t, config(args)); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v, want %q", name, err, tt.want)
		}
	}
	for _, flag := range []string{"oidc-client-secret-file", "session-secret-file", "login-key-file", "csrf-key-file"} {
		args := authArgs(t, "https://127.0.0.1:1")
		args[flag] = filepath.Join(t.TempDir(), "missing")
		if _, err := readAuth(t, config(args)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("missing %s: %v", flag, err)
		}
	}
	for _, issuer := range []string{"https://127.0.0.1:1", "http://127.0.0.1:1"} {
		if _, err := readAuth(t, config(authArgs(t, issuer))); err == nil {
			t.Errorf("issuer %s is accepted", issuer)
		}
	}
}

// fakeIdP is an OIDC issuer on TLS with one confidential client, forge.
type fakeIdP struct {
	exchanges atomic.Int32
	*httptest.Server
	key *rsa.PrivateKey

	mu sync.Mutex
	// codes has the authorization request of each unused code.
	codes map[string]url.Values
	// claims replace those of the next ID tokens.
	claims map[string]any
	// response, when set, is the token endpoint's whole answer.
	response func(w http.ResponseWriter)
	// doc replaces members of the discovery document.
	doc map[string]any
	// jwks, when set, is the JWKS endpoint's whole answer.
	jwks       func(w http.ResponseWriter)
	keyFetches int
	keysDown   bool
	issued     []string
}

func newIdP(t *testing.T) *fakeIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &fakeIdP{key: key, codes: map[string]url.Values{}}
	p.Server = httptest.NewTLSServer(p)
	t.Cleanup(p.Close)

	// The forge uses the default transport, which has to trust the test
	// servers. They all have the same certificate.
	old := http.DefaultTransport
	http.DefaultTransport = p.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = old })
	return p
}

func (p *fakeIdP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		doc := map[string]any{
			"issuer": p.URL, "authorization_endpoint": p.URL + "/auth", "token_endpoint": p.URL + "/token", "jwks_uri": p.URL + "/keys",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		}
		maps.Copy(doc, p.doc)
		writeJSON(w, doc)
	case "/keys":
		p.keyFetches++
		switch {
		case p.keysDown:
			w.WriteHeader(http.StatusServiceUnavailable)
		case p.jwks != nil:
			p.jwks(w)
		default:
			writeJSON(w, map[string]any{"keys": []any{p.jwk()}})
		}
	case "/token":
		p.exchanges.Add(1)
		p.token(w, r)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (p *fakeIdP) token(w http.ResponseWriter, r *http.Request) {
	if p.response != nil {
		p.response(w)
		return
	}
	id, secret, ok := r.BasicAuth()
	if !ok {
		id, secret = r.PostFormValue("client_id"), r.PostFormValue("client_secret")
	}
	code := r.PostFormValue("code")
	req, known := p.codes[code]
	challenge := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
	if !known || id != "forge" || secret != "idp-client-secret" || r.PostFormValue("redirect_uri") != req.Get("redirect_uri") ||
		b64.EncodeToString(challenge[:]) != req.Get("code_challenge") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `{"error":"invalid_grant","error_description":"%s"}`, code)
		return
	}
	delete(p.codes, code)
	now := time.Now().Unix()
	claims := map[string]any{"iss": p.URL, "sub": "alice", "aud": "forge", "iat": now, "exp": now + 300, "nonce": req.Get("nonce")}
	maps.Copy(claims, p.claims)
	tok, err := p.sign(`{"alg":"RS256","kid":"k1"}`, claims)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	p.issued = append(p.issued, tok)
	writeJSON(w, map[string]any{"access_token": "idp-access-token", "token_type": "Bearer", "id_token": tok})
}

// jwk returns the public key as the JWKS endpoint serves it.
func (p *fakeIdP) jwk() map[string]any {
	return map[string]any{
		"kty": "RSA", "kid": "k1", "alg": "RS256", "use": "sig", "n": b64.EncodeToString(p.key.N.Bytes()), "e": "AQAB",
	}
}

// sign returns a token with an RS256 signature, whatever header says.
func (p *fakeIdP) sign(header string, claims any) (string, error) {
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	input := b64.EncodeToString([]byte(header)) + "." + b64.EncodeToString(payload)
	sum := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, p.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return input + "." + b64.EncodeToString(sig), nil
}

// approve returns the code for an authorization request.
func (p *fakeIdP) approve(t *testing.T, authURL string) (code string, q url.Values) {
	t.Helper()
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	q = u.Query()
	code = fmt.Sprintf("secret-code-%d", len(p.issued))
	p.codes[code] = q
	return code, q
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, v)
}

func TestRedeem(t *testing.T) {
	answer := func(status int, contentType, body string) func(*fakeIdP) {
		return func(p *fakeIdP) {
			p.response = func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", contentType)
				w.WriteHeader(status)
				_, _ = io.WriteString(w, body)
			}
		}
	}
	claim := func(name string, v any) func(*fakeIdP) {
		return func(p *fakeIdP) { p.claims = map[string]any{name: v} }
	}
	for name, tt := range map[string]struct {
		change        func(*fakeIdP)
		code          string // Empty means the right one.
		nonce         string // Empty means the right one.
		ok, isRefusal bool
	}{
		"valid":             {ok: true},
		"other nonce":       {nonce: "other", isRefusal: true},
		"token's nonce":     {change: claim("nonce", "other"), isRefusal: true},
		"CLI audience":      {change: claim("aud", "cli"), isRefusal: true},
		"store audience":    {change: claim("aud", "web"), isRefusal: true},
		"other issuer":      {change: claim("iss", "https://evil.example/secret-code-a"), isRefusal: true},
		"foreign azp":       {change: claim("azp", "secret-code-a"), isRefusal: true},
		"malformed claim":   {change: claim("exp", "secret-code-a"), isRefusal: true},
		"expired":           {change: claim("exp", 1), isRefusal: true},
		"unknown code":      {code: "secret-code-x", isRefusal: true},
		"groups of any use": {change: claim("groups", "not an array"), ok: true},
		"no ID token":       {change: answer(200, "application/json", `{"access_token":"secret-code-a","token_type":"Bearer"}`), isRefusal: true},
		"error with text":   {change: answer(400, "text/html", "secret-code-a"), isRefusal: true},
		"IdP down":          {change: answer(503, "text/plain", "secret-code-a")},
		"redirect": {change: func(p *fakeIdP) {
			p.response = func(w http.ResponseWriter) {
				w.Header().Set("Location", "https://evil.example/secret-code-a")
				w.WriteHeader(http.StatusTemporaryRedirect)
			}
		}},
		"bad form":  {change: answer(200, "text/plain", "%secret-code-a")},
		"keys down": {change: func(p *fakeIdP) { p.keysDown = true }},
	} {
		t.Run(name, func(t *testing.T) {
			p := newIdP(t)
			auth, err := readAuth(t, config(authArgs(t, p.URL)))
			if err != nil {
				t.Fatal(err)
			}
			code, q := p.approve(t, auth.AuthCodeURL("the-state", "the-nonce", "the-verifier"))
			for k, want := range map[string]string{
				"client_id": "forge", "redirect_uri": "https://forge.example.com/-/callback", "response_type": "code",
				"scope": "openid", "state": "the-state", "nonce": "the-nonce", "code_challenge_method": "S256",
			} {
				if q.Get(k) != want {
					t.Errorf("%s is %q, want %q", k, q.Get(k), want)
				}
			}
			if strings.Contains(q.Encode(), "the-verifier") {
				t.Error("the verifier is in the authorization URL")
			}
			if tt.change != nil {
				tt.change(p)
			}
			if tt.code != "" {
				code = tt.code
			}
			nonce := "the-nonce"
			if tt.nonce != "" {
				nonce = tt.nonce
			}
			raw, id, err := auth.Redeem(t.Context(), code, nonce, "the-verifier")
			if n := p.exchanges.Load(); n != 1 {
				t.Fatalf("sent authorization code %d times", n)
			}
			if (err == nil) != tt.ok || (raw != "") != tt.ok || errors.Is(err, webui.ErrSignInRefused) != tt.isRefusal {
				t.Fatalf("token %v, err %v, want ok %v, refusal %v", raw != "", err, tt.ok, tt.isRefusal)
			}
			want := webui.Identity{}
			if tt.ok {
				want.Subject = "alice"
			}
			if !reflect.DeepEqual(id, want) {
				t.Errorf("identity %#v, want %#v", id, want)
			}
			if err != nil {
				for _, s := range append([]string{"secret-code", "the-verifier", "idp-client-secret", "idp-access-token"}, p.issued...) {
					if strings.Contains(err.Error(), s) {
						t.Errorf("%q in the error %v", s, err)
					}
				}
				return
			}
			if _, _, err := auth.Redeem(t.Context(), code, nonce, "the-verifier"); !errors.Is(err, webui.ErrSignInRefused) {
				t.Errorf("replayed code: %v", err)
			}
		})
	}
}

// TestRedeemIdentity checks that the identity comes from the returned ID token
// and that a refusal shows none of it.
func TestRedeemIdentity(t *testing.T) {
	p := newIdP(t)
	c := config(authArgs(t, p.URL))
	c.handleClaim = "email"
	auth, err := readAuth(t, c)
	if err != nil {
		t.Fatal(err)
	}
	p.claims = map[string]any{"sub": "subject-1", "email": "person@example.com", "email_verified": true, "name": "Some Person"}

	code, _ := p.approve(t, auth.AuthCodeURL("s", "n", "v"))
	raw, id, err := auth.Redeem(t.Context(), code, "n", "v")
	want := webui.Identity{Subject: "subject-1", Claims: map[string]any{"email": "person@example.com", "email_verified": true}}
	if err != nil || !reflect.DeepEqual(id, want) {
		t.Fatalf("identity %#v, %v, want %#v", id, err, want)
	}
	if len(p.issued) != 1 || raw != p.issued[0] {
		t.Error("the returned token isn't the one the identity provider issued")
	}

	code, _ = p.approve(t, auth.AuthCodeURL("s", "n", "v"))
	raw, id, err = auth.Redeem(t.Context(), code, "other", "v")
	if !errors.Is(err, webui.ErrSignInRefused) || raw != "" || !reflect.DeepEqual(id, webui.Identity{}) {
		t.Fatalf("other nonce: token %v, identity %#v, %v", raw != "", id, err)
	}
	for _, s := range []string{"subject-1", "person@example.com", "Some Person"} {
		if strings.Contains(err.Error(), s) {
			t.Errorf("%q in the error %v", s, err)
		}
	}
}

// startForge runs serve until the test ends or stop is called, which returns
// the log.
func startForge(t *testing.T, args []string) (base string, stop func() string) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	logs, stderr := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := run(ctx, append([]string{"serve", "-listen=127.0.0.1:0"}, args...), io.Discard, stderr)
		_ = stderr.Close()
		done <- err
	}()
	br := bufio.NewReader(logs)
	first, err := br.ReadString('\n')
	if err != nil {
		cancel()
		t.Fatalf("no log line: %v, serve: %v", err, <-done)
	}
	var line struct {
		Addr string `json:"addr"`
	}
	if err := json.Unmarshal([]byte(first), &line); err != nil {
		cancel()
		t.Fatal(err)
	}
	var rest strings.Builder
	copied := make(chan struct{})
	go func() {
		_, _ = io.Copy(&rest, br)
		close(copied)
	}()
	stop = sync.OnceValue(func() string {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("serve: %v", err)
		}
		<-copied
		return first + rest.String()
	})
	t.Cleanup(func() { stop() })
	return "http://" + line.Addr, stop
}

// TestServeSignIn signs in and out through serve, with a real authorization
// code flow against a test issuer.
func TestServeSignIn(t *testing.T) {
	p := newIdP(t)
	p.claims = map[string]any{"sub": "subject-1", "email": "person@example.com", "email_verified": true}
	const id = "01J00000000000000000000000"
	storage := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		switch {
		case r.URL.Path == "/-/api/v1/orgs/acme/repos" && auth == "Bearer mgt_session":
			writeJSON(w, map[string]any{"repositories": []any{map[string]string{
				"id": "01J", "org": "acme", "name": "hidden", "visibility": "private", "default_branch": "refs/heads/main",
			}}})
		case r.URL.Path == "/-/api/v1/orgs/acme/repos" && auth == "":
			writeJSON(w, map[string]any{"repositories": []any{}})
		case auth != "Bearer "+keyText(1):
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/-/sessions":
			writeJSON(w, map[string]any{"id": id, "expires_at": time.Now().Add(8 * time.Hour)})
		case r.URL.Path == "/-/sessions/token":
			writeJSON(w, map[string]string{"token": "mgt_session"})
		case r.URL.Path == "/-/sessions/end":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer storage.Close()

	base, stop := startForge(t, append(flags(authArgs(t, p.URL)), "-storage-url="+storage.URL))
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	// A cookie jar would hold back Secure cookies from the plain listener.
	cookies := map[string]string{}
	send := func(method, target, form string) (status int, location, page string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, base+target, strings.NewReader(form))
		if err != nil {
			t.Fatal(err)
		}
		for name, v := range cookies {
			req.AddCookie(&http.Cookie{Name: name, Value: v})
		}
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Origin", "https://forge.example.com")
		}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range resp.Cookies() {
			if c.MaxAge < 0 {
				delete(cookies, c.Name)
			} else {
				cookies[c.Name] = c.Value
			}
		}
		return resp.StatusCode, resp.Header.Get("Location"), string(body)
	}

	if _, _, body := send(http.MethodGet, "/acme", ""); strings.Contains(body, "/acme/hidden") {
		t.Errorf("an anonymous visitor sees the private repository:\n%s", body)
	}
	_, authURL, _ := send(http.MethodGet, "/-/login", "")
	code, q := p.approve(t, authURL)
	status, _, body := send(http.MethodGet, "/-/callback?"+url.Values{"code": {code}, "state": {q.Get("state")}}.Encode(), "")
	if status != http.StatusSeeOther || len(cookies) != 1 {
		t.Fatalf("callback: status %d, cookies %v\n%s", status, cookies, body)
	}
	sessionValue := ""
	for _, v := range cookies {
		sessionValue = v
	}
	_, _, body = send(http.MethodGet, "/acme", "")
	m := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindStringSubmatch(body)
	if m == nil || !strings.Contains(body, `href="/acme/hidden"`) {
		t.Fatalf("signed-in page:\n%s", body)
	}
	status, _, body = send(http.MethodPost, "/-/logout", url.Values{"csrf": {m[1]}}.Encode())
	if status != http.StatusSeeOther || len(cookies) != 0 {
		t.Errorf("logout: status %d, cookies %v\n%s", status, cookies, body)
	}

	// A refused callback is logged without its query.
	send(http.MethodGet, "/-/callback?code="+code+"&state="+q.Get("state"), "")
	log := stop()
	if !strings.Contains(log, `"route":"GET /-/callback"`) {
		t.Errorf("the refused callback isn't in the log:\n%s", log)
	}
	_, secret, _ := strings.Cut(sessionValue, ".")
	for _, s := range append([]string{code, q.Get("state"), q.Get("nonce"), secret, keyText(1), keyText(2), keyText(3), "idp-client-secret", "mgt_", "subject-1", "person@example.com"}, p.issued...) {
		if strings.Contains(log, s) {
			t.Errorf("%q in the log:\n%s", s, log)
		}
	}
}

// TestDependencies checks that the forge, with its tests, links no store
// package (docs/adr/0001-project-layout.md) except internal/metrics (ADR 0129),
// internal/serverconfig (ADR 0142) and internal/tracing (ADR 0130).
func TestDependencies(t *testing.T) {
	out, err := exec.CommandContext(t.Context(), "go", "list", "-deps", "-test", "-f", "{{if not .ForTest}}{{.ImportPath}}{{end}}", ".").Output()
	if err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{
		"cmd/margit-forge": true, "cmd/margit-forge.test": true, "internal/transport/webui": true,
		"internal/forge/collabdb": true, "internal/forge/profiles": true, "internal/forge/projector": true,
		"internal/forge/pulls": true, "internal/forge/reviewers": true,
		"internal/markup": true, "internal/metrics": true, "internal/serverconfig": true, "internal/tracing": true,
		"pkg/api/margit/v1": true, "pkg/api/reviewdigest": true, "pkg/api/storageapi/v1": true, "pkg/client": true,
	}
	linked := map[string]bool{}
	for pkg := range strings.FieldsSeq(string(out)) {
		name, ok := strings.CutPrefix(pkg, module)
		if !ok {
			continue
		}
		linked[name] = true
		if !allowed[name] {
			t.Errorf("the forge links %s", pkg)
		}
	}
	if !linked["pkg/client"] {
		t.Error("go list doesn't show pkg/client, so this test checks nothing")
	}
}

func TestForgeOIDCOptions(t *testing.T) {
	p := newIdP(t)
	c := config(authArgs(t, p.URL))
	c.scopes = "openid,groups"
	c.algorithms = "RS256"
	if _, msg := c.check(); msg != "" {
		t.Fatal(msg)
	}
	auth, err := readAuth(t, c)
	if err != nil {
		t.Fatal(err)
	}
	code, q := p.approve(t, auth.AuthCodeURL("s", "n", "v"))
	if q.Get("scope") != "openid groups" {
		t.Fatal("missing groups scope")
	}
	if _, _, err := auth.Redeem(t.Context(), code, "n", "v"); err != nil {
		t.Fatal(err)
	}
	c.algorithms = "none"
	if _, msg := c.check(); msg == "" {
		t.Error("accepted unsigned tokens")
	}
	c.algorithms = "RS256"
	for _, scopes := range []string{"groups", "openid,", "openid,openid"} {
		c.scopes = scopes
		if _, msg := c.check(); msg == "" {
			t.Error("accepted invalid scopes")
		}
	}
}
