//go:build e2e

// Package compat tests that the previous release and the current code work on
// one bucket at the same time. See docs/adr/0003-versioning.md.
package compat

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/eventbridge"
	"github.com/KimNorgaard/margit/internal/maintenance"
	"github.com/KimNorgaard/margit/internal/signing"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// previousRelease is the release that must share a bucket with the current
// code. docs/releasing.md says when to change it. Empty skips the test.
const previousRelease = "v0.1.0-rc.1"

var (
	signingKeyDir = filepath.Join("..", "signing", "testdata", "valid")
	tokenKeyDir   = filepath.Join("..", "..", "cmd", "margit-store", "testdata", "token-keys")
)

// TestAdjacentReleases runs a pod of the previous release and one of the
// current code on one bucket, once with each of them doing the maintenance.
func TestAdjacentReleases(t *testing.T) {
	if previousRelease == "" {
		t.Skip("no previous release to test against")
	}
	bin := t.TempDir()
	previous, current := filepath.Join(bin, "previous", "margit-store"), filepath.Join(bin, "current", "margit-store")

	// The module proxy serves the release's source, and the checksum database
	// verifies it. With -race, both builds share the test's build cache.
	const pkg = "github.com/KimNorgaard/margit/cmd/margit-store"
	build(t, "GOBIN="+filepath.Dir(previous), "install", "-race", pkg+"@"+previousRelease)
	build(t, "", "build", "-race", "-o", current, pkg)
	if out := output(t, previous, "version"); out != "margit-store "+previousRelease {
		t.Fatalf("the previous release reports %q", out)
	}

	missing := filepath.Join(bin, "missing")
	for k, v := range map[string]string{
		"AWS_ACCESS_KEY_ID": "margit", "AWS_SECRET_ACCESS_KEY": "margit-secret", "AWS_SESSION_TOKEN": "", "AWS_PROFILE": "", "AWS_REGION": "us-east-1",
		"AWS_CONFIG_FILE": missing, "AWS_SHARED_CREDENTIALS_FILE": missing, "AWS_EC2_METADATA_DISABLED": "true",
	} {
		t.Setenv(k, v)
	}
	t.Run("previous maintains", func(t *testing.T) {
		t.Parallel()
		share(t, previous, current)
	})
	t.Run("current maintains", func(t *testing.T) {
		t.Parallel()
		share(t, current, previous)
	})
}

// share runs a pod of each binary on a new bucket. The first one holds the
// leases, so it compacts and delivers events, until it stops and the second
// one takes over, as in a rolling upgrade.
func share(t *testing.T, firstBin, secondBin string) {
	t.Helper()
	e := newEnv(t)
	first := e.serve(firstBin)
	e.waitFor("the first pod's leases", 30*time.Second, func() bool { return e.exists("maintenance/lease") && e.exists("events/lease") })
	second := e.serve(secondBin)

	// Each release issues a token, and creates an organization and a
	// repository, that the other one uses.
	e.admin = output(t, firstBin, e.storeArgs("token", "issue", "-token-key-dir="+tokenKeyDir, "-key-id="+tokenKeyID(t), "-name=admin", "-scope=host:admin", "-scope=one/*:admin", "-scope=two/*:admin", "-ttl=1h")...)
	var issued storageapiv1.IssuedToken
	e.call(second, "POST", "/tokens", map[string]any{"name": "ci", "scopes": []string{"one/*:write", "two/*:write"}, "ttl_seconds": 3600}, &issued)
	e.token = issued.Token
	for repo, creator := range map[string]*pod{"one": first, "two": second} {
		e.call(creator, "POST", "/orgs", map[string]any{"name": repo}, nil)
		e.call(creator, "POST", "/orgs/"+repo+"/repos", map[string]any{"name": "app"}, nil)
	}

	// The pushes alternate, so each release rewrites manifests that the other
	// one wrote. They end with enough packs for a compaction.
	for i := range compact.RepackAt {
		writer, reader := first, second
		if i%2 == 1 {
			writer, reader = second, first
		}
		for _, repo := range []string{"one", "two"} {
			e.push(writer, repo)
			e.clone(reader, repo)
		}
	}
	e.waitFor("a compaction of both repositories by the first pod", 2*maintenance.SweepEvery, func() bool {
		return strings.Count(first.stderr(t), `"msg":"compacted"`) >= 2
	})
	for _, repo := range []string{"one", "two"} {
		var u storageapiv1.Usage
		e.call(second, "GET", "/repos/"+repo+"/app/usage", nil, &u)
		if !u.Checkpointed {
			t.Errorf("the second pod sees no checkpoint in %s", repo)
		}
		e.clone(second, repo)
		e.push(second, repo)
		e.clone(first, repo)
		e.push(first, repo)
		e.clone(second, repo)
	}

	// Each release changes a setting that the other one reads.
	mustGit(t, e.work, "push", "-q", e.url(first, "one"), "HEAD:refs/heads/dev")
	e.call(first, "PATCH", "/repos/one/app", map[string]any{"default_branch": "refs/heads/dev"}, nil)
	e.call(second, "PATCH", "/repos/one/app", map[string]any{"visibility": "public"}, nil)
	for _, p := range []*pod{first, second} {
		var r storageapiv1.Repository
		e.call(p, "GET", "/repos/one/app", nil, &r)
		if r.DefaultBranch != "refs/heads/dev" || r.Visibility != "public" {
			t.Errorf("%s has default branch %s and visibility %s", p.bin, r.DefaultBranch, r.Visibility)
		}
	}

	// Verify checks every signature, hash and object that a repository names.
	for _, p := range []*pod{first, second} {
		for _, repo := range []string{"one", "two"} {
			var r storageapiv1.VerifyReport
			e.call(p, "POST", "/repos/"+repo+"/app/verify", nil, &r)
			if len(r.Problems) != 0 {
				t.Errorf("%s finds problems in %s: %+v", p.bin, repo, r.Problems)
			}
		}
	}

	e.waitEvent("two")
	first.stop(t)
	e.push(second, "two")
	e.clone(second, "two")
	e.waitEvent("two")

	// The restarted pod gets the revocation from the other release.
	first = e.serve(firstBin)
	e.clone(first, "two")
	e.call(second, "POST", "/revocations", map[string]any{"token_id": issued.Id}, nil)
	e.waitFor("the first pod to refuse the revoked token", 3*token.MaxStale, func() bool {
		return e.refsStatus(first, e.token) == http.StatusUnauthorized
	})

	// A pod that can't read the revocations refuses every token.
	if got := e.refsStatus(first, e.admin); got != http.StatusOK {
		t.Errorf("%s answers a token that isn't revoked with %d", first.bin, got)
	}
}

// env is one bucket and what the pods on it share.
type env struct {
	*testing.T
	s3       *awss3.Client
	endpoint string
	bucket   string
	webhooks string

	// events receives the ID of the newest commit that the webhook got for
	// each push.
	events chan string

	// admin is a token that may do everything, and token one that may push.
	admin, token string

	// work is the repository that every push comes from.
	work string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{T: t, work: t.TempDir(), events: make(chan string, 1000)}

	// The SDK uses path-style addressing for every IP address, so name the host.
	e.endpoint = strings.Replace(cmp.Or(os.Getenv("MARGIT_TEST_S3_ENDPOINT"), "http://127.0.0.1:7070"), "//127.0.0.1:", "//localhost:", 1)
	cfg, err := awsconfig.LoadDefaultConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	e.s3 = awss3.NewFromConfig(cfg, func(o *awss3.Options) { o.BaseEndpoint, o.UsePathStyle = &e.endpoint, true })
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	e.bucket = "compat-" + hex.EncodeToString(b)
	if _, err := e.s3.CreateBucket(t.Context(), &awss3.CreateBucketInput{Bucket: &e.bucket}); err != nil {
		t.Fatalf("create bucket: %v", err)
	}

	recv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var event struct{ After string }
		if err := json.UnmarshalRead(r.Body, &event, json.MatchCaseInsensitiveNames(true)); err != nil {
			t.Errorf("event: %v", err)
		}
		e.events <- event.After
	}))
	t.Cleanup(recv.Close)
	dir := t.TempDir()
	e.webhooks = filepath.Join(dir, "webhooks.json")
	secret := filepath.Join(dir, "secret")
	config := fmt.Sprintf(`{"webhooks": [{"name": "ci", "url": %q, "repos": ["two/*"], "secret_file": %q}]}`, recv.URL, secret)
	for path, content := range map[string]string{secret: "webhook secret only for testing!\n", e.webhooks: config} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mustGit(t, e.work, "init", "-q")
	return e
}

// storeArgs returns the arguments of a margit-store subcommand on the bucket.
func (e *env) storeArgs(args ...string) []string {
	return append(args, "-store=s3", "-bucket="+e.bucket, "-s3-endpoint="+e.endpoint, "-s3-path-style", "-signing-key-dir="+signingKeyDir)
}

func (e *env) exists(key string) bool {
	_, err := e.s3.HeadObject(e.Context(), &awss3.HeadObjectInput{Bucket: &e.bucket, Key: &key})
	return err == nil
}

func (e *env) waitFor(what string, limit time.Duration, ok func() bool) {
	e.Helper()
	for deadline := time.Now().Add(limit); !ok(); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			e.Fatalf("waited %v for %s", limit, what)
		}
	}
}

// waitEvent waits until the webhook got the event of the last push.
func (e *env) waitEvent(repo string) {
	e.Helper()
	want := mustGit(e.T, e.work, "rev-parse", "HEAD")

	// A new lease holder needs a lease period and a sweep.
	timeout := time.After(time.Minute + eventbridge.SweepEvery)
	for {
		select {
		case got := <-e.events:
			if got == want {
				return
			}
		case <-timeout:
			e.Fatalf("no event for %s in %s", want, repo)
		}
	}
}

func (e *env) url(p *pod, repo string) string {
	return "http://ci:" + e.token + "@" + p.addr + "/" + repo + "/app.git"
}

// push pushes a new commit to main of a repository through p.
func (e *env) push(p *pod, repo string) {
	e.Helper()
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	if err := os.WriteFile(filepath.Join(e.work, "file"), []byte(hex.EncodeToString(b)), 0o600); err != nil {
		e.Fatal(err)
	}
	mustGit(e.T, e.work, "add", "file")
	mustGit(e.T, e.work, "commit", "-q", "-m", "change")
	mustGit(e.T, e.work, "push", "-q", e.url(p, repo), "HEAD:refs/heads/main")
	mustGit(e.T, e.work, "update-ref", "refs/pushed/"+repo, "HEAD")
}

// clone clones a repository through p, and checks that main is at the last
// push and that every object is there.
func (e *env) clone(p *pod, repo string) {
	e.Helper()
	dir := filepath.Join(e.TempDir(), "clone")
	mustGit(e.T, e.work, "clone", "-q", e.url(p, repo), dir)
	mustGit(e.T, dir, "fsck", "--full")
	if got, want := mustGit(e.T, dir, "rev-parse", "origin/main"), mustGit(e.T, e.work, "rev-parse", "refs/pushed/"+repo); got != want {
		e.Fatalf("%s serves main of %s at %s, want %s", p.bin, repo, got, want)
	}
}

// refsStatus returns the status of p's ref advertisement of the private
// repository two/app for a token.
func (e *env) refsStatus(p *pod, tok string) int {
	e.Helper()
	req, err := http.NewRequestWithContext(e.Context(), http.MethodGet, "http://"+p.addr+"/two/app.git/info/refs?service=git-upload-pack", nil)
	if err != nil {
		e.Fatal(err)
	}
	req.SetBasicAuth("ci", tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// call sends a Storage API request to p with the admin token, and decodes the
// answer into into unless it is nil.
func (e *env) call(p *pod, method, path string, body, into any) {
	e.Helper()
	b := []byte{}
	if body != nil {
		var err error
		if b, err = json.Marshal(body); err != nil {
			e.Fatal(err)
		}
	}
	req, err := http.NewRequestWithContext(e.Context(), method, "http://"+p.addr+"/-/api/v1"+path, bytes.NewReader(b))
	if err != nil {
		e.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+e.admin)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err = io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode/100 != 2 {
		e.Fatalf("%s %s on %s = %d, %v: %s", method, path, p.bin, resp.StatusCode, err, b)
	}
	if into != nil {
		if err := json.Unmarshal(b, into); err != nil {
			e.Fatalf("%s %s on %s: %v: %s", method, path, p.bin, err, b)
		}
	}
}

// pod is a running margit-store serve. done is closed once it exited, with err
// set.
type pod struct {
	bin, addr, log string
	cmd            *exec.Cmd
	done           chan struct{}
	err            error
}

// serve runs bin until it listens.
func (e *env) serve(bin string) *pod {
	e.Helper()

	// A path of more than 103 bytes can't be bound as the hook's socket on
	// macOS, and t.TempDir puts the test's name in the path.
	cache, err := os.MkdirTemp("", "c")
	if err != nil {
		e.Fatal(err)
	}
	e.Cleanup(func() { _ = os.RemoveAll(cache) })
	p := &pod{bin: filepath.Base(filepath.Dir(bin)), log: filepath.Join(e.TempDir(), "stderr"), done: make(chan struct{})}
	stderr, err := os.Create(p.log)
	if err != nil {
		e.Fatal(err)
	}
	defer func() { _ = stderr.Close() }()
	p.cmd = exec.Command(bin, e.storeArgs("serve", "-listen=127.0.0.1:0", "-admin-listen=127.0.0.1:0", "-cache-dir="+cache, //nolint:noctx // stop ends it.
		"-token-key-dir="+tokenKeyDir, "-token-issue-key-id="+tokenKeyID(e.T), "-trusted-key-ids="+trustedKeyIDs(e.T),
		"-webhooks="+e.webhooks, "-public-url=https://git.example.com")...)
	p.cmd.Stderr = stderr
	if err := p.cmd.Start(); err != nil {
		e.Fatal(err)
	}
	go func() {
		p.err = p.cmd.Wait()
		close(p.done)
	}()
	e.Cleanup(func() {
		p.stop(e.T)
		if e.Failed() {
			e.Logf("stderr of %s:\n%s", p.bin, p.stderr(e.T))
		}
	})
	e.waitFor(p.bin+" to serve", 30*time.Second, func() bool {
		select {
		case <-p.done:
			e.Fatalf("%s exited: %v", p.bin, p.err)
		default:
		}
		for line := range strings.Lines(p.stderr(e.T)) {
			var l struct{ Msg, Addr string }
			if json.Unmarshal([]byte(line), &l, json.MatchCaseInsensitiveNames(true)) == nil && l.Msg == "serving" {
				p.addr = l.Addr
			}
		}
		return p.addr != ""
	})
	return p
}

// stop ends the pod as Kubernetes does, and kills it if it doesn't exit.
func (p *pod) stop(t *testing.T) {
	t.Helper()
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
		if p.err != nil {
			t.Errorf("%s: %v", p.bin, p.err)
		}
	case <-time.After(time.Minute):
		_ = p.cmd.Process.Kill()
		<-p.done
		t.Errorf("%s didn't stop in a minute", p.bin)
	}
}

func (p *pod) stderr(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(p.log)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// build runs the go command with one extra environment variable, or none.
func build(t *testing.T, env string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "go", args...)
	cmd.Env = append(os.Environ(), env)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go %v: %v\n%s", args, err, out)
	}
}

// output runs bin and returns its trimmed standard output.
func output(t *testing.T, bin string, args ...string) string {
	t.Helper()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(t.Context(), bin, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", bin, args[0], err, &stderr)
	}
	return strings.TrimSpace(string(out))
}

func git(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// mustGit runs git in dir and returns its trimmed output.
func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := git(t, dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return out
}

func trustedKeyIDs(t *testing.T) string {
	t.Helper()
	s, err := signing.LoadSigner(signingKeyDir)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, 2)
	for _, k := range s.PublicKeys() {
		ids = append(ids, signing.KeyID(k))
	}
	return strings.Join(ids, ",")
}

func tokenKeyID(t *testing.T) string {
	t.Helper()
	keys, err := token.LoadKeys(tokenKeyDir)
	if err != nil {
		t.Fatal(err)
	}
	for id := range keys {
		return id
	}
	t.Fatal("no token key")
	return ""
}
