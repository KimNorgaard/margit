//go:build e2e && linux

package main

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// oidcProvider is an IdP on httptest TLS that completes every device flow
// at once with an ID token for alice in the group dev.
func oidcProvider(t *testing.T) *httptest.Server {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithHeader("kid", "k1").WithType("JWT"))
	if err != nil {
		t.Fatal(err)
	}
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body any
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			body = map[string]any{
				"issuer": srv.URL, "authorization_endpoint": srv.URL + "/auth", "token_endpoint": srv.URL + "/token",
				"device_authorization_endpoint": srv.URL + "/device", "jwks_uri": srv.URL + "/keys",
				"id_token_signing_alg_values_supported": []string{"RS256"},
			}
		case "/keys":
			body = jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}}
		case "/device":
			body = map[string]any{"device_code": "dc", "user_code": "ABCD", "verification_uri": srv.URL + "/verify", "expires_in": 600, "interval": 1}
		case "/token":
			now := time.Now()
			idToken, err := jwt.Signed(signer).Claims(jwt.Claims{
				Issuer: srv.URL, Subject: "alice", Audience: jwt.Audience{"cli"},
				IssuedAt: jwt.NewNumericDate(now), Expiry: jwt.NewNumericDate(now.Add(5 * time.Minute)),
			}).Claims(map[string]any{"groups": []string{"dev"}}).Serialize()
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			body = map[string]any{"access_token": "at", "token_type": "Bearer", "id_token": idToken, "refresh_token": "r1", "expires_in": 300}
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestCLIGitCredential logs in with the device flow, sets git up and clones
// and pushes a private repository through margit's credential helper
// (docs/adr/0041-cli-login-and-git-credentials.md). Go reads SSL_CERT_FILE
// only on Linux, and serve and margit need it to trust the IdP.
func TestCLIGitCredential(t *testing.T) {
	idp := oidcProvider(t)
	dir := t.TempDir()
	certFile := filepath.Join(dir, "idp.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: idp.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	secret, scopeMap := filepath.Join(dir, "secret"), filepath.Join(dir, "scope-map.json")
	if err := os.WriteFile(secret, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(scopeMap, []byte(`{"dev": ["acme/*:write"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", certFile)

	bin := buildCLI(t)
	store := filepath.Join(t.TempDir(), "margit-store")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", store, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	isolate(t)
	bucket, _ := newBucket(t)
	addr := freeAddr(t)
	serve := exec.CommandContext(t.Context(), store, "serve", "-admin-listen=127.0.0.1:0", "-listen="+addr, "-store=s3", "-bucket="+bucket,
		"-signing-key-dir="+keyDir, "-token-key-dir="+tokenKeyDir, "-cache-dir="+t.TempDir(),
		"-trusted-key-ids="+strings.Join(trustedIDs(t), ","), "-s3-endpoint="+s3Endpoint(), "-s3-path-style",
		"-public-url=https://git.example.com/", "-oidc-issuer="+idp.URL, "-oidc-client-id=web", "-oidc-client-secret-file="+secret,
		"-oidc-cli-client-id=cli", "-oidc-scopes=openid,offline_access", "-oidc-scope-map="+scopeMap, "-token-issue-key-id="+tokenKeyID(t))
	var serveLog strings.Builder
	serve.Stdout, serve.Stderr = &serveLog, &serveLog
	if err := serve.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = serve.Process.Signal(os.Interrupt)
		_ = serve.Wait()
		if t.Failed() {
			t.Logf("serve:\n%s", serveLog.String())
		}
	})
	host := "http://" + addr
	waitServing(t, host)

	home := t.TempDir()
	environ := []string{
		"HOME=" + home, "XDG_CONFIG_HOME=" + filepath.Join(home, ".config"), "PATH=" + os.Getenv("PATH"), "SSL_CERT_FILE=" + certFile,
		"GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
	}
	runIn := func(dir string, extra []string, name string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), name, args...)
		cmd.Dir, cmd.Env = dir, append(append([]string{}, environ...), extra...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v\n%s", name, args, err, out)
		}
		return string(out)
	}

	admin := []string{"MARGIT_HOST=" + host, "MARGIT_TOKEN=" + storeToken(t, bucket, "admin", "host:admin")}
	runIn(home, admin, bin, "org", "create", "acme")
	admin[1] = "MARGIT_TOKEN=" + storeToken(t, bucket, "acme", "acme/*:admin")
	runIn(home, admin, bin, "repo", "create", "acme/app")

	if out := runIn(home, nil, bin, "auth", "login", "--host", host); !strings.Contains(out, "logged in to "+host+" as oidc-") {
		t.Errorf("login printed %q", out)
	}
	runIn(home, nil, bin, "auth", "setup-git", "--host", host)
	if out := runIn(home, nil, "git", "config", "--global", "--get-all", "credential."+host+".helper"); !strings.Contains(out, bin+"' auth git-credential") {
		t.Errorf("helpers %q", out)
	}
	// A helper git reads after setup-git's entries still gets store.
	stored := filepath.Join(home, "stored")
	other := filepath.Join(home, "other-helper")
	if err := os.WriteFile(other, []byte("#!/bin/sh\n[ \"$1\" = store ] && cat >> '"+stored+"'\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	runIn(home, nil, "git", "config", "--global", "--add", "credential.helper", "!"+other)

	clone := filepath.Join(t.TempDir(), "app")
	runIn(home, nil, "git", "clone", host+"/acme/app.git", clone)
	runIn(clone, nil, "git", "commit", "--allow-empty", "-m", "first")
	runIn(clone, nil, "git", "push", "origin", "HEAD:refs/heads/main")
	if out := runIn(home, nil, "git", "ls-remote", host+"/acme/app.git"); !strings.Contains(out, "refs/heads/main") {
		t.Errorf("ls-remote: %q", out)
	}
	// Without the helper, git has no credentials for the private repository.
	if out, err := git(t, t.TempDir(), "ls-remote", host+"/acme/app.git"); err == nil {
		t.Errorf("anonymous ls-remote of a private repository worked:\n%s", out)
	}

	var major, minor int
	if _, err := fmt.Sscanf(runIn(home, nil, "git", "version"), "git version %d.%d", &major, &minor); err != nil {
		t.Fatal(err)
	}
	if major < 2 || major == 2 && minor < 46 {
		t.Skipf("git %d.%d doesn't offer the authtype capability", major, minor)
	}
	// The other helper gets the token only as an ephemeral credential
	// (docs/adr/0046-ephemeral-git-credential.md).
	got, err := os.ReadFile(stored)
	if err != nil || !strings.Contains(string(got), "ephemeral=1\n") || strings.Contains(string(got), "password=") {
		t.Errorf("the other helper stored %q, %v", got, err)
	}
}

// waitServing waits until serve answers on host.
func waitServing(t *testing.T, host string) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, host+"/-/auth/config", http.NoBody)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("serve isn't answering on %s", host)
		}
	}
}
