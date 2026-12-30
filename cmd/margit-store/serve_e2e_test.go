//go:build e2e

package main

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/eventbridge"
	"github.com/KimNorgaard/margit/internal/lease"
	"github.com/KimNorgaard/margit/internal/maintenance"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/s3"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/usecases/createorg"
	"github.com/KimNorgaard/margit/internal/usecases/createrepo"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// s3Endpoint names the host, because the AWS SDK always uses path-style
// addressing for an IP address, and -s3-path-style would then change nothing.
// Without path-style, requests go to <bucket>.localhost, which resolves to
// loopback.
func s3Endpoint() string {
	e := os.Getenv("MARGIT_TEST_S3_ENDPOINT")
	if e == "" {
		e = "http://127.0.0.1:7070"
	}
	return strings.Replace(e, "//127.0.0.1:", "//localhost:", 1)
}

// newBucket creates an empty bucket and returns a store for it.
func newBucket(t *testing.T) (string, *s3.Store) {
	t.Helper()
	cfg, err := awsconfig.LoadDefaultConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	endpoint := s3Endpoint()
	opts := func(o *awss3.Options) {
		o.BaseEndpoint = &endpoint
		o.UsePathStyle = true
	}
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	bucket := "serve-" + hex.EncodeToString(b)
	if _, err := awss3.NewFromConfig(cfg, opts).CreateBucket(t.Context(), &awss3.CreateBucketInput{Bucket: &bucket}); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	return bucket, s3.New(cfg, bucket, opts)
}

// startServe runs serve with extra flags on a new bucket until it answers.
// stop ends it, and done then receives what run returned.
func startServe(t *testing.T, extra ...string) (addr, bucket string, store *s3.Store, stop context.CancelFunc, done <-chan error) {
	t.Helper()
	isolate(t)
	bucket, store = newBucket(t)
	addr, stop, done = startPod(t, bucket, s3Endpoint(), extra...)
	return addr, bucket, store, stop, done
}

// startPod runs serve with extra flags on bucket, reached at endpoint, until
// it answers. Several pods can share one bucket.
func startPod(t *testing.T, bucket, endpoint string, extra ...string) (addr string, stop context.CancelFunc, done <-chan error) {
	t.Helper()
	addr = freeAddr(t)
	args := append([]string{
		"serve", "-admin-listen=127.0.0.1:0", "-listen=" + addr, "-store=s3", "-bucket=" + bucket, "-signing-key-dir=" + keyDir, "-token-key-dir=" + tokenKeyDir, "-cache-dir=" + shortDir(t),
		"-trusted-key-ids=" + strings.Join(trustedIDs(t), ","), "-s3-endpoint=" + endpoint, "-s3-path-style",
	}, extra...)

	// The cleanup waits for run to return, so serve is gone before the
	// bucket, the cache directory and the environment are torn down.
	ctx, cancel := context.WithCancel(t.Context())
	errc, exited := make(chan error, 1), make(chan struct{})
	go func() {
		errc <- run(ctx, args, io.Discard, io.Discard)
		close(exited)
	}()
	t.Cleanup(func() {
		cancel()
		<-exited
	})

	var resp *http.Response
	for deadline := time.Now().Add(30 * time.Second); ; {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/", nil)
		var err error
		if resp, err = http.DefaultClient.Do(req); err == nil {
			break
		}
		select {
		case err := <-errc:
			t.Fatalf("run returned %v before serving", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("not serving on %s: %v", addr, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET / = %d, want 404", resp.StatusCode)
	}
	return addr, cancel, errc
}

// adminGet returns the body of path on the admin listener, and fails the test
// unless the answer is a complete 200.
func adminGet(t *testing.T, admin, path string) string {
	t.Helper()
	body, err := fetchAdmin(t.Context(), admin, path)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestServe(t *testing.T) {
	admin := freeAddr(t)
	addr, _, store, cancel, done := startServe(t, "-admin-listen="+admin)
	ids := trustedIDs(t)

	// An anonymous client can't read or write a repository that isn't public.
	url := "http://" + addr + "/acme/widgets.git"
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, url+"/info/refs?service=git-upload-pack", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET info/refs = %d, want 401", resp.StatusCode)
	}
	cmd := exec.CommandContext(t.Context(), "git", "ls-remote", url)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("git ls-remote succeeded: %s", out)
	}
	work := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"commit", "-q", "--allow-empty", "-m", "a"}, {"push", url, "HEAD:refs/heads/main"}} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = work
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		out, err := cmd.CombinedOutput()
		if args[0] == "push" {
			if err == nil {
				t.Fatalf("git push succeeded: %s", out)
			}
		} else if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	// The listener opened, so both public keys are in the bucket's key set.
	signer, err := signing.LoadSigner(keyDir)
	if err != nil {
		t.Fatal(err)
	}
	msg := []byte("published")
	sigs, err := signer.Sign(msg)
	if err != nil {
		t.Fatal(err)
	}
	if err := signing.NewVerifier(store, ids, nil).Verify(t.Context(), "scope", msg, sigs); err != nil {
		t.Fatalf("verify against the published key set: %v", err)
	}

	// The pod is ready, the store requests and the counted results show, and
	// no repository name does.
	adminGet(t, admin, "/readyz")
	out := adminGet(t, admin, "/metrics")

	// The Git listener doesn't serve the admin paths.
	for _, path := range []string{"/livez", "/readyz", "/metrics"} {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s on the Git listener = %d, want 404", path, resp.StatusCode)
		}
	}
	for _, want := range []string{
		`margit_store_request_duration_seconds_count{method="PUT",code="200"} `,
		`margit_store_request_duration_seconds_count{method="PUT",code="412"} `,
		`margit_pushes_total{result="busy"} 0`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics lack %s:\n%s", want, out)
		}
	}
	if strings.Contains(out, "widgets") || strings.Contains(out, "acme") {
		t.Errorf("metrics name a repository:\n%s", out)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run = %v after shutdown", err)
	}
}

// While a Git request drains after shutdown starts, the admin listener still
// answers, and it closes once run returns.
func TestServeAdminOutlivesGit(t *testing.T) {
	admin := freeAddr(t)
	addr, _, store, cancel, done := startServe(t, "-admin-listen="+admin)
	signer, err := signing.LoadSigner(keyDir)
	if err != nil {
		t.Fatal(err)
	}
	w := wal.NewWriter(store, guardFor(store, signer), signer, time.Now)
	if _, err := createorg.Create(t.Context(), store, audit.NewWriter(store, signer, time.Now), wal.Actor{}, "acme"); err != nil {
		t.Fatal(err)
	}
	id, err := createrepo.Create(t.Context(), store, w, wal.Actor{}, "acme", "widgets", nil)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := manifest.Read(t.Context(), store, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.SetVisibility(t.Context(), wal.Actor{}, id, snap, margitv1.Visibility_VISIBILITY_PUBLIC); err != nil {
		t.Fatal(err)
	}

	// net/http answers 100 Continue on the handler's first read of the body,
	// so the fetch is running once it arrives.
	const lsRefs = "0014command=ls-refs\n0000"
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	_, err = fmt.Fprintf(conn, "POST /acme/widgets/git-upload-pack HTTP/1.1\r\nHost: x\r\nGit-Protocol: version=2\r\n"+
		"Content-Type: application/x-git-upload-pack-request\r\nExpect: 100-continue\r\nContent-Length: %d\r\n\r\n", len(lsRefs))
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	if line, err := br.ReadString('\n'); err != nil || !strings.HasPrefix(line, "HTTP/1.1 100 ") {
		t.Fatalf("first answer %q, %v, want 100 Continue", line, err)
	}
	if _, err := br.ReadString('\n'); err != nil {
		t.Fatal(err)
	}

	// The Git listener refuses new connections once its shutdown has begun.
	cancel()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", addr)
		if err != nil {
			break
		}
		_ = c.Close()
		if time.Now().After(deadline) {
			t.Fatal("the Git listener still accepts connections after shutdown began")
		}
	}
	adminGet(t, admin, "/livez")
	select {
	case err := <-done:
		t.Fatalf("run returned %v while a Git request was running", err)
	default:
	}

	if _, err := io.WriteString(conn, lsRefs); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("fetch = %d, want 200", resp.StatusCode)
	}
	if err := <-done; err != nil {
		t.Fatalf("run = %v after shutdown", err)
	}
	if c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", admin); err == nil {
		_ = c.Close()
		t.Fatal("the admin listener accepts connections after run returned")
	}
}

func TestServeWithoutPathStyle(t *testing.T) {
	isolate(t)
	bucket, _ := newBucket(t)
	args := []string{
		"serve", "-admin-listen=127.0.0.1:0", "-listen=" + freeAddr(t), "-store=s3", "-bucket=" + bucket, "-signing-key-dir=" + keyDir, "-token-key-dir=" + tokenKeyDir, "-cache-dir=" + t.TempDir(),
		"-trusted-key-ids=" + strings.Join(trustedIDs(t), ","), "-s3-endpoint=" + s3Endpoint(),
	}

	// If the probe wrongly passes, run serves until the deadline and returns nil.
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	err := run(ctx, args, io.Discard, io.Discard)
	if err == nil || errors.Is(err, errUsage) || !strings.Contains(err.Error(), "probe") {
		t.Fatalf("run = %v, want a probe error", err)
	}
}

// gitCommand returns a git command that runs in dir with none of the inherited
// variables of git. Some of them, such as GIT_DIR, name another repository, which
// dir doesn't override.
func gitCommand(t *testing.T, dir string, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	for _, v := range os.Environ() {
		// Traces print the credentials in a URL. Git traces if GIT_CURL_VERBOSE is
		// set to anything, even 0, so an override can't turn it off.
		if !strings.HasPrefix(v, "GIT_") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	return cmd
}

// git runs git in dir. Its output has no URL credentials, but args can, so a
// failure message names only the command.
func git(t *testing.T, dir string, args ...string) ([]byte, error) {
	t.Helper()
	out, err := gitCommand(t, dir, args...).CombinedOutput()
	return []byte(redact(string(out))), err
}

// TestGitRedacts needs no store. Git repeats an unknown command in its output.
func TestGitRedacts(t *testing.T) {
	out, err := git(t, t.TempDir(), "http://ci:secret@localhost/one/app.git")
	if s := string(out); err == nil || !strings.Contains(s, "http://redacted@localhost/one/app.git") || strings.Contains(s, "secret") {
		t.Errorf("git: %v, want an error and %d bytes of output with a redacted URL", err, len(out))
	}
}

// TestGitDropsTraces needs no store. The server refuses the credentials after git
// sent them. An inherited proxy must not get the request, and git prefers no_proxy
// to NO_PROXY.
func TestGitDropsTraces(t *testing.T) {
	for k, v := range map[string]string{"GIT_TRACE": "1", "GIT_TRACE_CURL": "1", "GIT_CURL_VERBOSE": "1", "GIT_TRACE_REDACT": "0", "no_proxy": "*"} {
		t.Setenv(k, v)
	}
	sent := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, _, ok := r.BasicAuth(); ok {
			sent = true
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	out, err := git(t, t.TempDir(), "ls-remote", strings.Replace(srv.URL, "://", "://ci:secret@", 1)+"/one/app.git")
	srv.Close()
	if err == nil || !sent {
		t.Fatalf("git ls-remote: %v, sent credentials %t, want an error after sending them", err, sent)
	}
	if s := string(out); strings.Contains(s, "secret") || strings.Contains(s, "Authorization:") {
		t.Errorf("git printed the credentials in %d bytes of output", len(out))
	}
}

// A service-account token clones and pushes a private repository, and gets
// 401 once revoked.
func TestServeToken(t *testing.T) {
	// Even a collector refusing every export must leave Git and readiness working.
	traces := make(chan string, 16)
	args := storeTraceArgs(t, func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		select {
		case traces <- string(b):
		default:
			t.Error("unexpected extra export")
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	admin := freeAddr(t)
	addr, bucket, store, _, _ := startServe(t, append(args, "-admin-listen="+admin)...)
	signer, err := signing.LoadSigner(keyDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := createorg.Create(t.Context(), store, audit.NewWriter(store, signer, time.Now), wal.Actor{}, "acme"); err != nil {
		t.Fatal(err)
	}
	repoID, err := createrepo.Create(t.Context(), store, wal.NewWriter(store, guardFor(store, signer), signer, time.Now), wal.Actor{}, "acme", "widgets", nil)
	if err != nil {
		t.Fatal(err)
	}

	var tok, id strings.Builder
	if err := run(t.Context(), tokenArgs(bucket, "issue", "-token-key-dir="+tokenKeyDir, "-key-id="+tokenKeyID(t), "-name=ci", "-scope=acme/*:write", "-ttl=1h"), &tok, &id); err != nil {
		t.Fatal(err)
	}
	url := "http://ci:" + strings.TrimSpace(tok.String()) + "@" + addr + "/acme/widgets.git"

	work := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"commit", "-q", "--allow-empty", "-m", "a"}, {"push", "-q", url, "HEAD:refs/heads/main"}, {"clone", "-q", url, "clone"}} {
		if out, err := git(t, work, args...); err != nil {
			t.Fatalf("git %s: %v\n%s", args[0], err, out)
		}
	}
	checkPusher(t, store, signer, repoID, wal.Actor{Subject: "serviceaccount:ci", TokenID: strings.TrimSpace(id.String())})
	checkGitExports(t, traces)
	adminGet(t, admin, "/readyz")

	revoke := tokenArgs(bucket, "revoke", "-id="+strings.TrimSpace(id.String()))
	if err := run(t.Context(), revoke, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	checkAudit(t, store, signer, strings.TrimSpace(id.String()))

	// The pod's copy of the revocations is up to MaxStale old.
	time.Sleep(token.MaxStale)
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, url+"/info/refs?service=git-upload-pack", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET info/refs with a revoked token = %d, want 401", resp.StatusCode)
	}
	if rid := resp.Header.Get(requestid.Header); !ulid.Valid(rid) {
		t.Errorf("%s = %q, want a ULID", requestid.Header, rid)
	}
}

func checkGitExports(t *testing.T, traces <-chan string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for _, root := range []string{"push", "fetch"} {
		for {
			select {
			case b := <-traces:
				if !strings.Contains(b, "margit.result") || !strings.Contains(b, root) {
					continue // advertisement or ls_refs
				}
				if !strings.Contains(b, "margit-store") || !strings.Contains(b, "store.request") {
					t.Errorf("%s trace missing service or store requests", root)
				}
			case <-deadline:
				t.Fatalf("no %s trace", root)
			}
			break
		}
	}
}

// checkPusher checks that the newest WAL entry of repoID is a push by want's
// subject and token, with a request ID.
func checkPusher(t *testing.T, store *s3.Store, signer *signing.Signer, repoID string, want wal.Actor) {
	t.Helper()
	snap, err := manifest.Read(t.Context(), store, repoID)
	if err != nil {
		t.Fatal(err)
	}
	trusted := make([]string, 0, 2)
	for _, k := range signer.PublicKeys() {
		trusted = append(trusted, signing.KeyID(k))
	}
	es := snap.Manifest.GetEntries()
	_, e, err := wal.Read(t.Context(), store, signing.NewVerifier(store, trusted, nil), repoID, es[len(es)-1])
	if err != nil {
		t.Fatal(err)
	}
	if e.GetPush() == nil || e.GetActor() != want.Subject || e.GetActorTokenId() != want.TokenID || !ulid.Valid(e.GetRequestId()) {
		t.Errorf("entry = %v, want a push by %+v with a request ID", e, want)
	}
}

// A push reaches a webhook as a signed GitHub push event, and shutdown frees
// the event lease.
func TestServeWebhooks(t *testing.T) {
	got := make(chan *http.Request, 10)
	bodies := make(chan []byte, 10)
	recv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- r
		bodies <- b
	}))
	t.Cleanup(recv.Close)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "secret"), []byte("webhook secret only for testing!\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	config := `{"webhooks": [{"name": "tekton", "url": "` + recv.URL + `", "repos": ["acme/*"], "secret_file": "` + filepath.Join(dir, "secret") + `"}]}`
	if err := os.WriteFile(filepath.Join(dir, "webhooks.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}

	admin := freeAddr(t)
	addr, bucket, store, cancel, done := startServe(t, "-admin-listen="+admin, "-public-url=https://git.example.com", "-webhooks="+filepath.Join(dir, "webhooks.json"))
	signer, err := signing.LoadSigner(keyDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := createorg.Create(t.Context(), store, audit.NewWriter(store, signer, time.Now), wal.Actor{}, "acme"); err != nil {
		t.Fatal(err)
	}
	if _, err := createrepo.Create(t.Context(), store, wal.NewWriter(store, guardFor(store, signer), signer, time.Now), wal.Actor{}, "acme", "widgets", nil); err != nil {
		t.Fatal(err)
	}
	var tok strings.Builder
	if err := run(t.Context(), tokenArgs(bucket, "issue", "-token-key-dir="+tokenKeyDir, "-key-id="+tokenKeyID(t), "-name=ci", "-scope=acme/*:write", "-ttl=1h"), &tok, io.Discard); err != nil {
		t.Fatal(err)
	}
	url := "http://ci:" + strings.TrimSpace(tok.String()) + "@" + addr + "/acme/widgets.git"
	work := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"commit", "-q", "--allow-empty", "-m", "a"}, {"push", "-q", url, "HEAD:refs/heads/main"}} {
		if out, err := git(t, work, args...); err != nil {
			t.Fatalf("git %s: %v\n%s", args[0], err, out)
		}
	}

	select {
	case r := <-got:
		b := <-bodies
		mac := hmac.New(sha256.New, []byte("webhook secret only for testing!"))
		mac.Write(b)
		if want := "sha256=" + hex.EncodeToString(mac.Sum(nil)); r.Header.Get("X-Hub-Signature-256") != want {
			t.Errorf("X-Hub-Signature-256 = %q, want %q", r.Header.Get("X-Hub-Signature-256"), want)
		}
		if r.Header.Get("X-GitHub-Event") != "push" || !strings.Contains(string(b), `"ref":"refs/heads/main"`) ||
			!strings.Contains(string(b), `"clone_url":"https://git.example.com/acme/widgets.git"`) {
			t.Errorf("event %v %s", r.Header, b)
		}
	case <-time.After(2 * eventbridge.SweepEvery):
		t.Fatal("no event within two sweeps")
	}

	// The sweep just delivered, so the nudge delivers the next push before
	// the next sweep. The pause lets the cursor write land first.
	time.Sleep(time.Second)
	for _, args := range [][]string{{"commit", "-q", "--allow-empty", "-m", "b"}, {"push", "-q", url, "HEAD:refs/heads/main"}} {
		if out, err := git(t, work, args...); err != nil {
			t.Fatalf("git %s: %v\n%s", args[0], err, out)
		}
	}
	select {
	case <-got:
		<-bodies
	case <-time.After(eventbridge.SweepEvery / 2):
		t.Fatal("no event within half a sweep of the push")
	}

	// A sweep after the deliveries reports an empty backlog. The metrics
	// name the webhook and nothing that identifies the repository, the
	// receiver, the secret or the token.
	var out string
	for deadline := time.Now().Add(3 * eventbridge.SweepEvery); ; {
		out = adminGet(t, admin, "/metrics")
		if strings.Contains(out, `margit_webhook_backlog_entries{webhook="tekton"} 0`+"\n") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no empty backlog within three sweeps:\n%s", out)
		}
		time.Sleep(500 * time.Millisecond)
	}
	if !strings.Contains(out, "margit_eventbridge_sweep_duration_seconds_count ") ||
		strings.Contains(out, "margit_cache_size_bytes 0\n") || !strings.Contains(out, "margit_cache_size_bytes ") {
		t.Errorf("metrics lack a sweep or a cache size:\n%s", out)
	}
	for _, secret := range []string{"acme", "widgets", strings.TrimPrefix(recv.URL, "http://"), "webhook secret only for testing!", strings.TrimSpace(tok.String())} {
		if strings.Contains(out, secret) {
			t.Errorf("metrics contain %q:\n%s", secret, out)
		}
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run = %v after shutdown", err)
	}
	o, err := store.Get(t.Context(), eventbridge.LeaseKey, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = o.Body.Close() }()
	b, _ := io.ReadAll(o.Body)
	if l, err := lease.Decode(b); err != nil || len(l.GetHolder()) != 0 {
		t.Fatalf("event lease after shutdown = %v, %v, want free", l, err)
	}
}

// tokenArgs returns the arguments of margit-store token sub with the store
// flags for bucket, the signing keys and extra.
func tokenArgs(bucket, sub string, extra ...string) []string {
	return append([]string{
		"token", sub, "-store=s3", "-bucket=" + bucket, "-s3-endpoint=" + s3Endpoint(), "-s3-path-style", "-signing-key-dir=" + keyDir,
	}, extra...)
}

// checkAudit checks that the bucket's audit log holds the serving pod's two
// signing keys, the organization, and the issue and revocation of tokenID.
func checkAudit(t *testing.T, store *s3.Store, signer *signing.Signer, tokenID string) {
	t.Helper()
	trusted := make([]string, 0, 2)
	for _, k := range signer.PublicKeys() {
		trusted = append(trusted, signing.KeyID(k))
	}
	v := signing.NewVerifier(store, trusted, nil)
	counts := map[string]int{}
	for o, err := range store.List(t.Context(), audit.Prefix, "") {
		if err != nil {
			t.Fatal(err)
		}
		_, e, err := audit.Read(t.Context(), store, v, o.Key)
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case e.GetSigningKeyAdded() != nil && strings.HasPrefix(e.GetActor(), "pod:"):
			counts["key"]++
		case e.GetOrganizationCreated().GetName() == "acme":
			counts["org"]++
		case e.GetTokenIssued().GetTokenId() == tokenID && e.GetActor() == operator:
			counts["issued"]++
		case e.GetTokenRevoked().GetTokenId() == tokenID && e.GetActor() == operator:
			counts["revoked"]++
		default:
			t.Errorf("unexpected event %v", e)
		}
	}
	if want := map[string]int{"key": 2, "org": 1, "issued": 1, "revoked": 1}; !maps.Equal(counts, want) {
		t.Errorf("events %v, want %v", counts, want)
	}
}

// TestServeCompacts pushes until a repository lists compact.RepackAt packs,
// waits for the maintenance sweep to repack them, and checks that a clone
// matches what was pushed.
func TestServeCompacts(t *testing.T) {
	admin := freeAddr(t)
	addr, bucket, store, _, _ := startServe(t, "-admin-listen="+admin)
	signer, err := signing.LoadSigner(keyDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := createorg.Create(t.Context(), store, audit.NewWriter(store, signer, time.Now), wal.Actor{}, "acme"); err != nil {
		t.Fatal(err)
	}
	repoID, err := createrepo.Create(t.Context(), store, wal.NewWriter(store, guardFor(store, signer), signer, time.Now), wal.Actor{}, "acme", "widgets", nil)
	if err != nil {
		t.Fatal(err)
	}
	var tok strings.Builder
	if err := run(t.Context(), tokenArgs(bucket, "issue", "-token-key-dir="+tokenKeyDir, "-key-id="+tokenKeyID(t), "-name=ci", "-scope=acme/*:write", "-ttl=1h"), &tok, io.Discard); err != nil {
		t.Fatal(err)
	}
	url := "http://ci:" + strings.TrimSpace(tok.String()) + "@" + addr + "/acme/widgets.git"

	work := t.TempDir()
	if out, err := git(t, work, "init", "-q"); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	for i := range compact.RepackAt {
		for _, args := range [][]string{{"commit", "-q", "--allow-empty", "-m", fmt.Sprint(i)}, {"push", "-q", url, "HEAD:refs/heads/main"}} {
			if out, err := git(t, work, args...); err != nil {
				t.Fatalf("git %s: %v\n%s", args[0], err, out)
			}
		}
	}

	// The first sweep ran before the pushes, so the next comes SweepEvery
	// after the start.
	for deadline := time.Now().Add(maintenance.SweepEvery + 30*time.Second); ; time.Sleep(time.Second) {
		snap, err := manifest.Read(t.Context(), store, repoID)
		if err != nil {
			t.Fatal(err)
		}
		compacted := len(snap.Manifest.GetPacks()) == 1 && snap.Manifest.GetCheckpoint() != nil
		recorded := strings.Contains(adminGet(t, admin, "/metrics"), "margit_compaction_duration_seconds_count 1\n")
		if compacted && recorded {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("not compacted (%d packs) or not recorded (%v)", len(snap.Manifest.GetPacks()), recorded)
		}
	}

	if out, err := git(t, work, "clone", "-q", url, "clone"); err != nil {
		t.Fatalf("git clone: %v\n%s", err, out)
	}
	want, _ := git(t, work, "rev-parse", "HEAD")
	got, err := git(t, filepath.Join(work, "clone"), "rev-parse", "HEAD")
	if err != nil || string(got) != string(want) {
		t.Fatalf("clone at %s (%v), want %s", got, err, want)
	}
	if out, err := git(t, filepath.Join(work, "clone"), "fsck", "--full"); err != nil {
		t.Fatalf("git fsck: %v\n%s", err, out)
	}
	code, out, errs := runCLI(t, buildCLI(t), "http://"+addr, storeToken(t, bucket, "admin", "host:admin"), "admin", "verify", "--git", "acme/widgets")
	if code != 0 || !strings.Contains(out, "git checked:  true") {
		t.Errorf("verify --git of the compacted repository: exit %d\n%s%s", code, out, errs)
	}
}

// A host admin creates an organization over the Storage API, an organization
// admin creates a repository and makes it public, and an anonymous client
// clones it.
func TestServeAPI(t *testing.T) {
	// A budget of one byte evicts each repository once its request ends.
	adminAddr := freeAddr(t)
	addr, bucket, _, _, _ := startServe(t, "-admin-listen="+adminAddr, "-cache-max-bytes=1", "-token-issue-key-id="+tokenKeyID(t))
	issue := func(name, scope string) string {
		var tok strings.Builder
		if err := run(t.Context(), tokenArgs(bucket, "issue", "-token-key-dir="+tokenKeyDir, "-key-id="+tokenKeyID(t), "-name="+name, "-scope="+scope, "-ttl=1h"), &tok, io.Discard); err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(tok.String())
	}
	call := func(method, path, tok, body string, want int) []byte {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, "http://"+addr+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			// A response from the token endpoint can hold a token.
			if path == "/-/api/v1/tokens" {
				t.Fatalf("%s %s = %d, want %d, with a body of %d bytes", method, path, resp.StatusCode, want, len(b))
			}
			t.Fatalf("%s %s = %d, want %d: %s", method, path, resp.StatusCode, want, b)
		}
		return b
	}
	admin := issue("admin", "host:admin")
	// The admin issues the organization's token through the API.
	var issued storageapiv1.IssuedToken
	if err := json.Unmarshal(call("POST", "/-/api/v1/tokens", admin, `{"name": "acme", "scopes": ["acme/*:admin"], "ttl_seconds": 3600}`, http.StatusCreated), &issued); err != nil {
		t.Fatal(err)
	}
	acme := issued.Token
	call("POST", "/-/api/v1/orgs", admin, `{"name": "acme"}`, http.StatusCreated)
	call("POST", "/-/api/v1/orgs/acme/repos", acme, `{"name": "widgets"}`, http.StatusCreated)
	url := "http://" + addr + "/acme/widgets.git"
	if out, err := git(t, t.TempDir(), "ls-remote", url); err == nil {
		t.Fatalf("anonymous ls-remote of a private repository succeeded:\n%s", out)
	}
	call("PATCH", "/-/api/v1/repos/acme/widgets", acme, `{"visibility": "public"}`, http.StatusOK)
	// The default branch is unborn, and the answer comes after the cache read.
	call("GET", "/-/api/v1/repos/acme/widgets/tree", acme, "", http.StatusNotFound)
	if out, err := git(t, t.TempDir(), "clone", "-q", url, "clone"); err != nil {
		t.Fatalf("anonymous clone: %v\n%s", err, out)
	}
	checkSetPolicy(t, call, "http://x:"+acme+"@"+addr+"/acme/widgets.git", acme, admin)
	out := adminGet(t, adminAddr, "/metrics")
	if strings.Contains(out, "margit_cache_evictions_total 0\n") || !strings.Contains(out, "margit_cache_evictions_total ") ||
		strings.Contains(out, "margit_cache_evicted_bytes_total 0\n") || !strings.Contains(out, "margit_cache_evicted_bytes_total ") {
		t.Errorf("metrics lack an eviction:\n%s", out)
	}
}

// checkSetPolicy protects main of acme/widgets through the API and expects git pushes
// to follow the rule until an admin lifts it. url has the credentials of acme.
func checkSetPolicy(t *testing.T, call func(method, path, tok, body string, want int) []byte, url, acme, admin string) {
	t.Helper()
	const path = "/-/api/v1/repos/acme/widgets/ref-policy"
	dir := t.TempDir()
	push := func(want bool, refspec string) {
		t.Helper()
		if out, err := git(t, dir, "push", "-q", url, refspec); (err == nil) != want || !want && !strings.Contains(string(out), "the ref policy refuses the push") {
			t.Fatalf("push of %s: %v, want success %t\n%s", refspec, err, want, out)
		}
	}
	commit := func() {
		t.Helper()
		if out, err := git(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "c"); err != nil {
			t.Fatalf("commit: %v\n%s", err, out)
		}
	}
	set := func(revision string, approvals int) string {
		t.Helper()
		var p storageapiv1.RefPolicy
		body := fmt.Sprintf(`{"revision": %q, "rules": [{"ref_raw": "cmVmcy9oZWFkcy9tYWlu", "required_approvals": %d}]}`, revision, approvals)
		if err := json.Unmarshal(call("PUT", path, acme, body, http.StatusOK), &p); err != nil || p.Revision == nil {
			t.Fatalf("policy %v, %v", p, err)
		}
		return *p.Revision
	}
	if out, err := git(t, dir, "init", "-q", "-b", "main"); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	commit()
	push(true, "main")

	revision := set("", 1)
	commit()
	push(false, "main")
	push(true, "main:dev")
	set(revision, 0)
	push(true, "main")
	push(false, "+main~1:main")

	var rep storageapiv1.VerifyReport
	if err := json.Unmarshal(call("POST", "/-/api/v1/repos/acme/widgets/verify", admin, "", http.StatusOK), &rep); err != nil || len(rep.Problems) != 0 {
		t.Errorf("verify: %v, %v", rep.Problems, err)
	}
}

// guardFor returns a WAL guard that reads through st and trusts s's keys.
func guardFor(st objectstore.Getter, s *signing.Signer) *wal.Guard {
	ids := make([]string, 0, 2)
	for _, k := range s.PublicKeys() {
		ids = append(ids, signing.KeyID(k))
	}
	return wal.NewGuard(st, signing.NewVerifier(st, ids, nil))
}
