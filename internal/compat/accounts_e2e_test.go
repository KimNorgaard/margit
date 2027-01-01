//go:build e2e

package compat

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/token"
)

// TestGoldenAccounts lets the current code write what the previous release
// can't write yet, and reads the bucket as TestGolden does. It keeps
// `just golden` working for the next previousRelease.
func TestGoldenAccounts(t *testing.T) {
	bin := buildCurrent(t)
	setStoreEnv(t)
	e := newEnv(t)
	pod := e.serve(bin)
	e.issueAdmin(bin)
	e.call(pod, "POST", "/orgs", map[string]any{"name": "two"}, nil)
	pod.stop(t)
	e.finishGolden(bin, newExternal(t), filepath.Join(t.TempDir(), "golden.zip"), true, (*golden).checkAccounts)
}

// external is an HTTPS server that is both the identity provider and the
// recovery bucket of the account directory. The golden files leave that bucket
// out.
type external struct {
	*httptest.Server
	signer jose.Signer

	// Files with the credentials that serve and account init read.
	forgeSecret, clientSecret, scopeMap, archiveKeys string

	// secrets must not get into the golden files.
	secrets []string

	// redeemed counts the codes that browser logins exchanged.
	redeemed atomic.Int64
}

// newExternal also makes every process that the test starts later trust the
// server. Go reads SSL_CERT_FILE on macOS too since 1.27.
func newExternal(t *testing.T) *external {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	x := &external{}
	if x.signer, err = jose.NewSigner(jose.SigningKey{Algorithm: jose.ES384, Key: key}, (&jose.SignerOptions{}).WithHeader("kid", "k1")); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	reply := func(path string, body func() any) {
		mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.MarshalWrite(w, body())
		})
	}
	reply("/.well-known/openid-configuration", func() any {
		return map[string]string{"issuer": x.URL, "authorization_endpoint": x.URL + "/auth", "token_endpoint": x.URL + "/token", "jwks_uri": x.URL + "/keys"}
	})
	reply("/keys", func() any {
		return jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "ES384", Use: "sig"}}}
	})
	mux.HandleFunc("/auth", x.authorize)
	mux.HandleFunc("/token", x.redeem)
	archive := archiveBucket()
	mux.HandleFunc("/backup", archive)
	mux.HandleFunc("/backup/", archive)
	x.Server = httptest.NewTLSServer(mux)
	t.Cleanup(x.Close)

	dir := t.TempDir()
	file := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	t.Setenv("SSL_CERT_FILE", file("ca.pem", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: x.Certificate().Raw}))))
	forge, client, archiveSecret := random32(), random32(), random32()
	x.secrets = []string{forge, client, archiveSecret}
	x.forgeSecret, x.clientSecret = file("forge", forge), file("client", client)
	x.scopeMap = file("scope-map.json", `{"dev": ["two/*:write"]}`)

	// The archive's access key must differ from that of the live bucket.
	x.archiveKeys = file("archive", "[default]\naws_access_key_id = ARCHIVE\naws_secret_access_key = "+archiveSecret+"\n")
	return x
}

// authorize signs alice in at once and sends the browser back to the callback. The code
// is the nonce of the login, so the provider keeps no state.
func (x *external) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("client_id") != "web" || q.Get("redirect_uri") != publicURL+callbackPath {
		http.Error(w, "another client", http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, publicURL+callbackPath+"?"+url.Values{"state": {q.Get("state")}, "code": {q.Get("nonce")}}.Encode(), http.StatusFound)
}

// redeem answers the token request of a browser login.
func (x *external) redeem(w http.ResponseWriter, r *http.Request) {
	x.redeemed.Add(1)
	idToken, err := x.idToken("web", r.PostFormValue("code"))
	if err != nil {
		http.Error(w, "no ID token", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, map[string]string{"access_token": "x", "token_type": "Bearer", "id_token": idToken})
}

// idToken returns an ID token of alice, who is in the group dev.
func (x *external) idToken(audience, nonce string) (string, error) {
	now := time.Now()
	claims := map[string]any{"groups": []string{"dev"}, "nonce": nonce}
	if audience == "web" {
		claims["auth_time"] = now.Unix()
	}
	return jwt.Signed(x.signer).Claims(jwt.Claims{
		Issuer: x.URL, Subject: "alice", Audience: jwt.Audience{audience},
		IssuedAt: jwt.NewNumericDate(now), Expiry: jwt.NewNumericDate(now.Add(5 * time.Minute)),
	}).Claims(claims).Serialize()
}

// archiveBucket serves a bucket with a default Object Lock retention. It checks
// no signatures.
func archiveBucket() http.HandlerFunc {
	var mu sync.Mutex
	objects := map[string][]byte{}
	return func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		b, exists := objects[r.URL.Path]

		// Objects are written once, so all of them can have the same ETag.
		w.Header().Set("ETag", `"v1"`)
		switch {
		case r.URL.Query().Has("object-lock"):
			_, _ = io.WriteString(w, "<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled><Rule><DefaultRetention>"+
				"<Mode>COMPLIANCE</Mode><Days>1</Days></DefaultRetention></Rule></ObjectLockConfiguration>")
		case r.Method == http.MethodPut:
			body, err := io.ReadAll(r.Body)
			switch {
			case err != nil:
				w.WriteHeader(http.StatusInternalServerError)
			case exists:
				w.WriteHeader(http.StatusPreconditionFailed)
			default:
				objects[r.URL.Path] = body
			}
		case !exists:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, "<Error><Code>NoSuchKey</Code></Error>")
		default:
			w.Header().Set("Content-Length", strconv.Itoa(len(b)))
			w.Header().Set("X-Amz-Object-Lock-Mode", "COMPLIANCE")
			w.Header().Set("X-Amz-Object-Lock-Retain-Until-Date", time.Now().Add(24*time.Hour).UTC().Format(time.RFC3339))
			_, _ = w.Write(b)
		}
	}
}

// oidcArgs returns the flags that serve and account init share.
func (x *external) oidcArgs() []string {
	return []string{"-oidc-issuer=" + x.URL, "-oidc-client-id=web", "-oidc-cli-client-id=cli", "-oidc-forge-client-id=forge"}
}

// serveArgs returns the flags that turn on browser sessions.
func (x *external) serveArgs() []string {
	return append(x.oidcArgs(), "-oidc-client-secret-file="+x.clientSecret, "-oidc-scope-map="+x.scopeMap, "-session-secret-file="+x.forgeSecret)
}

// archiveArgs returns the flags of the recovery bucket.
func (x *external) archiveArgs() []string {
	return []string{"-archive-bucket=backup", "-archive-region=us-east-1", "-archive-endpoint=" + x.URL, "-archive-credentials-file=" + x.archiveKeys}
}

// account runs an account subcommand of bin with the extra flags in args and
// returns its output.
func (e *env) account(bin string, x *external, command string, args ...string) string {
	e.Helper()
	all := append([]string{"account", command, "-trusted-key-ids=" + e.trusted}, x.oidcArgs()...)
	all = append(append(all, x.archiveArgs()...), args...)
	return output(e.T, bin, e.storeArgs(all...)...)
}

// writeAccounts signs a person in to p and out again as the forge does, and
// creates the account directory with bin. It returns a file with the directory's
// pin, and the pin as the comment of the golden files.
func (e *env) writeAccounts(bin string, p *pod, x *external) (pinFile, comment string) {
	e.Helper()
	nonce := random32()
	idToken, err := x.idToken("forge", nonce)
	if err != nil {
		e.Fatal(err)
	}
	secret := random32()
	x.secrets = append(x.secrets, idToken, secret)

	// The digest covers the 32 bytes and not their base64 form.
	raw, err := base64.RawURLEncoding.DecodeString(secret)
	if err != nil {
		e.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	digest := base64.RawURLEncoding.EncodeToString(sum[:])
	forge := x.secrets[0]

	var session struct {
		ID string `json:"id"`
	}
	e.send(p, "POST /-/sessions", forge, map[string]any{"id_token": idToken, "nonce": nonce, "digest": digest, "write": true}, &session)
	e.send(p, "POST /-/sessions/end", forge, map[string]any{"id": session.ID, "digest": digest}, nil)

	out := e.account(bin, x, "init", "-confirm-fresh-install", "-confirm-common-namespace", "-confirm-complete-client-set")

	// Only the IDs come from the release. The rest is what oidcArgs asked for,
	// so a directory with the clients in the wrong roles doesn't match the pin.
	pin := accounts.Config{StartGeneration: 1, Issuer: x.URL, BrowserClientID: "web", CLIClientID: "cli", ForgeClientID: "forge"}
	_, err = fmt.Sscanf(out, "directory_id=%s\nepoch=%s\n", &pin.DirectoryID, &pin.Epoch)
	want := fmt.Sprintf("directory_id=%s\nepoch=%s\nstart_generation=1\nissuer=%q\nbrowser_client_id=\"web\"\ncli_client_id=\"cli\"\nforge_client_id=\"forge\"",
		pin.DirectoryID, pin.Epoch, x.URL)
	if err != nil || out != want {
		e.Fatalf("account init printed the pin\n%s\nwant\n%s\n(%v)", out, want, err)
	}
	b, err := json.Marshal(pin)
	if err != nil {
		e.Fatal(err)
	}
	return e.tempFile("pin", out+"\n"), string(b)
}

// addPerson binds the person name to a new account in the directory that pinFile pins.
// It returns the account's ID and a token of theirs that may write to two/app.
func (e *env) addPerson(bin string, x *external, pinFile, name string) (accountID, tok string) {
	e.Helper()
	out := e.account(bin, x, "add", "-pin-file="+pinFile, "-subject-file="+e.tempFile("subject", strconv.Quote(name)),
		"-account-provisioning=restricted", "-confirm-common-namespace", "-confirm-verified-subject")
	if _, err := fmt.Sscanf(out, "account_id=%s\n", &accountID); err != nil {
		e.Fatalf("account add printed no account ID: %v\n%s", err, out)
	}
	keys, err := token.LoadKeys(tokenKeyDir)
	if err != nil {
		e.Fatal(err)
	}
	claims := token.Claims{Subject: authn.HumanSubject(x.URL, name), Scopes: []string{"two/app:write"}}
	if tok, _, err = token.Issue(keys[tokenKeyID(e.T)], claims, time.Now(), time.Hour); err != nil {
		e.Fatal(err)
	}
	return accountID, tok
}

// tempFile writes content to a new file and returns its path.
func (e *env) tempFile(name, content string) string {
	e.Helper()
	path := filepath.Join(e.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		e.Fatal(err)
	}
	return path
}

// random32 returns 32 random bytes in unpadded URL-safe base64.
func random32() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
