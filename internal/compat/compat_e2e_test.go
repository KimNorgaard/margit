//go:build e2e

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
	"regexp"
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
	"github.com/KimNorgaard/margit/internal/objectstore/s3"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const storePkg = "github.com/KimNorgaard/margit/cmd/margit-store"

// publicURL is the -public-url of every pod.
const publicURL = "https://git.example.com"

// TestAdjacentReleases runs a pod of the previous release and one of the
// current code on one bucket, once with each of them doing the maintenance.
func TestAdjacentReleases(t *testing.T) {
	if previousRelease == "" {
		t.Skip("no previous release to test against")
	}
	previous := install(t, previousRelease)
	current := buildCurrent(t)
	setStoreEnv(t)
	t.Run("previous maintains", func(t *testing.T) {
		t.Parallel()
		share(t, previous, current)
	})
	t.Run("current maintains", func(t *testing.T) {
		t.Parallel()
		share(t, current, previous)
	})
}

// install builds a release and returns its margit-store.
func install(t *testing.T, release string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "previous", "margit-store")

	// The module proxy serves the release's source, and the checksum database
	// verifies it. With -race, the build shares the test's build cache.
	build(t, "GOBIN="+filepath.Dir(bin), "install", "-race", storePkg+"@"+release)
	if out := output(t, bin, "version"); out != "margit-store "+release {
		t.Fatalf("release %s reports %q", release, out)
	}
	return bin
}

// buildCurrent builds the current code and returns its margit-store.
func buildCurrent(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "current", "margit-store")
	build(t, "", "build", "-race", "-o", bin, storePkg)
	return bin
}

// setStoreEnv gives the test and the pods the test store's credentials, and
// keeps the AWS SDK away from the machine's own.
func setStoreEnv(t *testing.T) {
	t.Helper()
	missing := filepath.Join(t.TempDir(), "missing")
	for k, v := range map[string]string{
		"AWS_ACCESS_KEY_ID": "margit", "AWS_SECRET_ACCESS_KEY": "margit-secret", "AWS_SESSION_TOKEN": "", "AWS_PROFILE": "", "AWS_REGION": "us-east-1",
		"AWS_CONFIG_FILE": missing, "AWS_SHARED_CREDENTIALS_FILE": missing, "AWS_EC2_METADATA_DISABLED": "true",
	} {
		t.Setenv(k, v)
	}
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
	e.issueAdmin(firstBin)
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
	store    *s3.Store
	endpoint string
	bucket   string
	webhooks string

	// signingKeys is the directory of the signing keys, and trusted the IDs of
	// the keys that the pods trust.
	signingKeys, trusted string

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
	e := &env{T: t, work: t.TempDir(), events: make(chan string, 1000), signingKeys: signingKeyDir, trusted: keyIDs(t, signingKeyDir)}

	// The SDK uses path-style addressing for every IP address, so name the host.
	e.endpoint = strings.Replace(cmp.Or(os.Getenv("MARGIT_TEST_S3_ENDPOINT"), "http://127.0.0.1:7070"), "//127.0.0.1:", "//localhost:", 1)
	cfg, err := awsconfig.LoadDefaultConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	opts := func(o *awss3.Options) { o.BaseEndpoint, o.UsePathStyle = &e.endpoint, true }
	e.s3 = awss3.NewFromConfig(cfg, opts)
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	e.bucket = "compat-" + hex.EncodeToString(b)
	e.store = s3.New(cfg, e.bucket, opts)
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
	return append(args, "-store=s3", "-bucket="+e.bucket, "-s3-endpoint="+e.endpoint, "-s3-path-style", "-signing-key-dir="+e.signingKeys)
}

// issueAdmin sets the admin token to one that bin issues.
func (e *env) issueAdmin(bin string) {
	e.Helper()
	e.admin = output(e.T, bin, e.storeArgs("token", "issue", "-token-key-dir="+tokenKeyDir, "-key-id="+tokenKeyID(e.T), "-name=admin",
		"-scope=host:admin", "-scope=one/*:admin", "-scope=two/*:admin", "-ttl=1h")...)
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
	e.send(p, method+" /-/api/v1"+path, e.admin, body, into)
}

// send is call for any route, such as "POST /-/sessions", and bearer credential.
func (e *env) send(p *pod, route, credential string, body, into any) {
	e.Helper()
	method, path, _ := strings.Cut(route, " ")
	b := []byte{}
	if body != nil {
		var err error
		if b, err = json.Marshal(body); err != nil {
			e.Fatal(err)
		}
	}
	req, err := http.NewRequestWithContext(e.Context(), method, "http://"+p.addr+path, bytes.NewReader(b))
	if err != nil {
		e.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+credential)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err = io.ReadAll(resp.Body)

	// Bodies can hold a token, so failures report only their size.
	if err != nil || resp.StatusCode/100 != 2 {
		e.Fatalf("%s %s on %s = %d, %v (%d byte body omitted)", method, path, p.bin, resp.StatusCode, err, len(b))
	}
	if into != nil {
		if err := json.Unmarshal(b, into); err != nil {
			// The text of a json error can quote a value from the body.
			e.Fatalf("%s %s on %s = %d, decode into %T: %T (%d byte body omitted)", method, path, p.bin, resp.StatusCode, into, err, len(b))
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

// podArgs returns the arguments of a pod with its cache in the directory cache and the
// extra flags in args.
func (e *env) podArgs(cache string, args ...string) []string {
	e.Helper()
	return e.storeArgs(append([]string{
		"serve", "-listen=127.0.0.1:0", "-admin-listen=127.0.0.1:0", "-cache-dir=" + cache,
		"-token-key-dir=" + tokenKeyDir, "-token-issue-key-id=" + tokenKeyID(e.T), "-trusted-key-ids=" + e.trusted,
		"-webhooks=" + e.webhooks, "-public-url=" + publicURL,
	}, args...)...)
}

// serve runs bin with the extra flags in args until it listens.
func (e *env) serve(bin string, args ...string) *pod {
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
	p.cmd = exec.Command(bin, e.podArgs(cache, args...)...) //nolint:noctx // stop ends it.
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

// urlUser matches the user information of a URL, which holds a token.
var urlUser = regexp.MustCompile(`://[^\s@]+@`)

func redact(s string) string { return urlUser.ReplaceAllString(s, "://redacted@") }

// git runs git in dir and returns its trimmed output. Neither that nor the
// error has the credentials of a URL, so both can be logged.
func git(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	for _, v := range os.Environ() {
		// Traces print the credentials in a URL. Git traces if GIT_CURL_VERBOSE is
		// set to anything, even 0, so an override can't turn it off.
		if !strings.HasPrefix(v, "GIT_TRACE") && !strings.HasPrefix(v, "GIT_CURL_VERBOSE=") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		err = fmt.Errorf("git %s: %w", redact(strings.Join(args, " ")), err)
	}
	return redact(strings.TrimSpace(string(out))), err
}

// TestGitRedacts needs no store. Git repeats an unknown command in its output.
func TestGitRedacts(t *testing.T) {
	out, err := git(t, t.TempDir(), "http://ci:secret@localhost/one/app.git")
	const want = "http://redacted@localhost/one/app.git"
	if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(out, want) {
		t.Errorf("git = %q, %v, want both to have %s", out, err, want)
	}
	if strings.Contains(fmt.Sprint(out, err), "secret") {
		t.Error("the output or the error has the password")
	}
}

// mustGit runs git in dir and returns its trimmed output.
func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := git(t, dir, args...)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return out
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
	if s := out; strings.Contains(s, "secret") || strings.Contains(s, "Authorization:") {
		t.Errorf("git printed the credentials in %d bytes of output", len(out))
	}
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
