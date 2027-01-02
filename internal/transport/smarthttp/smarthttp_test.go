package smarthttp_test

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/gitexec"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/tracing"
	"github.com/KimNorgaard/margit/internal/tracingtest"
	"github.com/KimNorgaard/margit/internal/transport/gitssh"
	"github.com/KimNorgaard/margit/internal/transport/hook"
	"github.com/KimNorgaard/margit/internal/transport/smarthttp"
	"github.com/KimNorgaard/margit/internal/usecases/createorg"
	"github.com/KimNorgaard/margit/internal/usecases/createrepo"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/writedeadline"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	requestType = "application/x-git-upload-pack-request"
	lsRefs      = "0014command=ls-refs\n0000"
)

// git runs git in dir with the host's configuration switched off.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitErr(t, dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return out
}

func gitErr(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// env is the repository acme/widgets in a fake store, served by the handler,
// and a working repository that produces its commits.
// TestMain makes the test binary the pre-receive hook command and the
// git-sandbox subcommand.
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == "hook" && os.Args[2] == "pre-receive" {
		os.Exit(hook.Run(context.Background(), os.Stdin, os.Stderr, os.Getenv)) //nolint:forbidigo // the test binary is the hook process here
	}
	gitexectest.Main(m)
}

type env struct {
	t    *testing.T
	s    *fake.Store
	w    *wal.Writer
	id   string
	snap manifest.Snapshot
	src  string
	url  string
	head string
	n    int

	// run is the spool directory of the server at url, and lastRun that of
	// the server serve started last.
	run, lastRun string
	ssh          func(context.Context, gitssh.Command) error // on the most recent pod
}

// access is what the handler authenticates, authorizes and admits with.
type access struct {
	authn     authn.Authenticator
	authz     authz.Authorizer
	admit     admission.Admitter
	committed func(repoID, org, repo string)
	maxPushes int
	pushes    *metrics.Counter
	retries   *metrics.Counter
	recorded  recorded
	tracing   *tracing.Recorder

	certificates func(*smarthttp.Config)

	// store, if set, is the handler's Store in place of the env's.
	store objectstore.Getter

	// cacheMax is the cache's budget.
	cacheMax int64

	// log, if set, is the handler's logger in place of a discarding one.
	log *slog.Logger

	// git, if set, runs git in place of the sandbox.
	git *gitexec.Runner
	// wrap, if set, wraps the handler, as serve wraps it in main.
	wrap func(http.Handler) http.Handler

	// reads, if set, is the handler's read slots in place of 16 new ones.
	reads chan struct{}
}

var allowAll = authz.Func(func(context.Context, authn.Principal, string, authz.Action, authz.Resource) (bool, error) {
	return true, nil
})

// allow lets anonymous clients do anything.
var allow = access{authn: authn.Anonymous, authz: allowAll, admit: policy.New(allowAll)}

type authnFunc func(*http.Request) (authn.Principal, error)

func (f authnFunc) Authenticate(r *http.Request) (authn.Principal, string, error) {
	p, err := f(r)
	return p, "", err
}

type admitFunc func(context.Context, *margitv1.AdmissionRequest) error

func (f admitFunc) Admit(ctx context.Context, req *margitv1.AdmissionRequest, _, _ string) error {
	return f(ctx, req)
}

func newEnv(t *testing.T, a access) *env {
	t.Helper()
	ctx := t.Context()
	s := fake.New(nil)
	w := wal.NewWriter(s, wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now))), signingtest.Signer(), time.Now)
	if _, err := createorg.Create(ctx, s, audit.NewWriter(s, signingtest.Signer(), time.Now), wal.Actor{}, "acme"); err != nil {
		t.Fatal(err)
	}
	id, err := createrepo.Create(ctx, s, w, wal.Actor{}, "acme", "widgets", nil)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := manifest.Read(ctx, s, id)
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	git(t, src, "init", "-q", "-b", "main")
	e := &env{t: t, s: s, w: w, id: id, snap: snap, src: src}
	e.url = e.serve(a)
	e.run = e.lastRun
	return e
}

// serve starts a handler with its own cache over the env's store, as another
// pod, and returns its URL.
func (e *env) serve(a access) string {
	e.t.Helper()
	exe, err := os.Executable()
	if err != nil {
		e.t.Fatal(err)
	}

	// t.TempDir holds the test's name, which can push the socket path past
	// 104 bytes on macOS.
	run, err := os.MkdirTemp("", "margit-run-")
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = os.RemoveAll(run) })
	run, err = filepath.EvalSymlinks(run)
	if err != nil {
		e.t.Fatal(err)
	}
	e.lastRun = run
	log := slog.New(slog.DiscardHandler)
	if a.log != nil {
		log = a.log
	}
	hooks, err := hook.Listen(e.t.Context(), run, exe, log)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = hooks.Close() })
	git := gitexectest.Runner()
	if a.git != nil {
		git = a.git
	}
	git.Hooks = hooks.HooksDir()
	dir, err := filepath.EvalSymlinks(e.t.TempDir())
	if err != nil {
		e.t.Fatal(err)
	}
	var store objectstore.Getter = e.s
	if a.store != nil {
		store = a.store
	}
	cfg := smarthttp.Config{
		Guard: wal.NewGuard(store, signingtest.Verifier(e.t, fake.New(time.Now))), Names: names.NewCache(store), Cache: cache.New(dir, e.s, wal.NewGuard(e.s, signingtest.Verifier(e.t, fake.New(time.Now))), cache.Options{MaxBytes: a.cacheMax}), WAL: e.w, Hooks: hooks, Git: git,
		SpoolDir: run, Authn: a.authn, Authz: a.authz, Admit: a.admit, Refs: policy.RefChecker{}, Log: log,
		Committed: a.committed, MaxPushes: max(a.maxPushes, 1), Pushes: a.pushes, Retries: a.retries,
		ReadSlots:   cmp.Or(a.reads, make(chan struct{}, 16)),
		PushSeconds: a.recorded.push, FetchSeconds: a.recorded.fetch, Tracing: a.tracing,
		PushTurns: a.recorded.turns, PushSlots: a.recorded.slots, ReadQueue: a.recorded.reads,
	}
	if a.certificates != nil {
		a.certificates(&cfg)
	}
	h, ssh := smarthttp.NewWithSSH(cfg, store)
	e.ssh = ssh
	if a.wrap != nil {
		h = a.wrap(h)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.Config.ConnContext = writedeadline.ConnContext
	srv.Start()
	e.t.Cleanup(srv.Close)
	return srv.URL
}

// commit adds a commit to main and pushes it through the WAL.
func (e *env) commit() string {
	e.t.Helper()
	e.n++
	name := fmt.Sprintf("f%d", e.n)
	if err := os.WriteFile(filepath.Join(e.src, name), []byte(name), 0o600); err != nil {
		e.t.Fatal(err)
	}
	git(e.t, e.src, "add", name)
	git(e.t, e.src, "commit", "-q", "-m", name)
	next := git(e.t, e.src, "rev-parse", "HEAD")

	revs := next + "\n"
	if e.head != "" {
		revs += "^" + e.head + "\n"
	}
	base := filepath.Join(e.t.TempDir(), "p")
	cmd := exec.CommandContext(e.t.Context(), "git", "pack-objects", "-q", "--revs", base)
	cmd.Dir, cmd.Stdin = e.src, strings.NewReader(revs)
	if out, err := cmd.CombinedOutput(); err != nil {
		e.t.Fatalf("pack-objects: %v\n%s", err, out)
	}
	packs, _ := filepath.Glob(base + "-*.pack")
	data, err := os.ReadFile(packs[0])
	if err != nil {
		e.t.Fatal(err)
	}
	index, err := os.ReadFile(strings.TrimSuffix(packs[0], ".pack") + ".idx")
	if err != nil {
		e.t.Fatal(err)
	}
	e.snap, err = e.w.Push(e.t.Context(), wal.Actor{}, e.id, e.snap,
		[]*margitv1.RefUpdate{{Ref: []byte("refs/heads/main"), OldOid: e.head, NewOid: next}},
		&wal.Pack{Data: bytes.NewReader(data), Index: bytes.NewReader(index)}, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	e.head = next
	return next
}

// response is the part of an *http.Response the tests check, after the body
// is read and closed.
type response struct {
	StatusCode int
	Header     http.Header
}

func (e *env) do(method, path string, header http.Header, body io.Reader) (response, []byte) {
	e.t.Helper()
	req, err := http.NewRequestWithContext(e.t.Context(), method, e.url+path, body)
	if err != nil {
		e.t.Fatal(err)
	}
	maps(req.Header, header)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	return response{resp.StatusCode, resp.Header}, b
}

func maps(dst, src http.Header) {
	for k, v := range src {
		dst[k] = v
	}
}

func post() http.Header {
	return http.Header{"Content-Type": {requestType}, "Git-Protocol": {"version=2"}}
}

func TestCloneAndFetch(t *testing.T) {
	for _, proto := range []string{"0", "2"} {
		for _, path := range []string{"/acme/widgets", "/acme/widgets.git"} {
			t.Run("v"+proto+path, func(t *testing.T) {
				e := newEnv(t, allow)
				e.commit()
				dst := filepath.Join(t.TempDir(), "clone")
				git(t, "", "-c", "protocol.version="+proto, "clone", "-q", e.url+path, dst)
				if got := git(t, dst, "rev-parse", "HEAD"); got != e.head {
					t.Fatalf("clone HEAD = %s, want %s", got, e.head)
				}

				next := e.commit()
				git(t, dst, "-c", "protocol.version="+proto, "fetch", "-q")
				if got := git(t, dst, "rev-parse", "origin/main"); got != next {
					t.Fatalf("fetched origin/main = %s, want %s", got, next)
				}
				git(t, dst, "fsck", "--full", "--strict")
			})
		}
	}
}

func TestShallowClone(t *testing.T) {
	e := newEnv(t, allow)
	e.commit()
	e.commit()
	dst := filepath.Join(t.TempDir(), "clone")
	git(t, "", "clone", "-q", "--depth=1", e.url+"/acme/widgets", dst)
	if got := git(t, dst, "rev-list", "--count", "HEAD"); got != "1" {
		t.Fatalf("shallow clone has %s commits, want 1", got)
	}
}

func TestCloneEmpty(t *testing.T) {
	for _, proto := range []string{"0", "2"} {
		e := newEnv(t, allow)
		dst := filepath.Join(t.TempDir(), "clone")
		git(t, "", "-c", "protocol.version="+proto, "clone", "-q", e.url+"/acme/widgets", dst)
		if out, err := gitErr(t, dst, "rev-parse", "--verify", "-q", "HEAD"); err == nil {
			t.Fatalf("v%s: empty clone has HEAD %s", proto, out)
		}
	}
}

func TestNotFound(t *testing.T) {
	e := newEnv(t, allow)
	e.commit()
	before := e.keys()
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/acme/nothing/info/refs?service=git-upload-pack"},
		{http.MethodGet, "/acme/nothing/info/refs?service=git-receive-pack"},
		{http.MethodPost, "/acme/nothing/git-receive-pack"},
		{http.MethodGet, "/nobody/widgets/info/refs?service=git-upload-pack"},
		{http.MethodPost, "/nobody/widgets/git-receive-pack"},
		{http.MethodGet, "/Acme/widgets/info/refs?service=git-upload-pack"},
		{http.MethodGet, "/acme/widgets.git.git/info/refs?service=git-upload-pack"},
		{http.MethodGet, "/acme/widgets/info/refs"},
		{http.MethodGet, "/acme/widgets/info/refs?service=git-annex"},
		{http.MethodPost, "/acme/widgets/receive-pack"},
		{http.MethodGet, "/acme/widgets/info/refs?service=receive-pack"},
		{http.MethodPost, "/acme/widgets/info/refs?service=git-upload-pack"},
		{http.MethodGet, "/acme/widgets/git-upload-pack"},
		{http.MethodGet, "/acme/widgets/HEAD"},
		{http.MethodGet, "/acme/widgets/objects/info/packs"},
		{http.MethodGet, "/x/acme/widgets/info/refs?service=git-upload-pack"},
	} {
		header, body := post(), lsRefs
		if strings.HasSuffix(tc.path, "/git-receive-pack") {
			header, body = http.Header{"Content-Type": {pushType}}, "0000"
		}
		resp, _ := e.do(tc.method, tc.path, header, strings.NewReader(body))
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s %s: status %d, want 404", tc.method, tc.path, resp.StatusCode)
		}
	}
	if after := e.keys(); !slices.Equal(after, before) {
		t.Errorf("the refused requests changed the bucket: %q, want %q", after, before)
	}
}

// keys lists every object in the env's store.
func (e *env) keys() []string {
	e.t.Helper()
	var keys []string
	for o, err := range e.s.List(e.t.Context(), "", "") {
		if err != nil {
			e.t.Fatal(err)
		}
		keys = append(keys, o.Key)
	}
	return keys
}

func TestAuthorize(t *testing.T) {
	alice := authnFunc(func(*http.Request) (authn.Principal, error) {
		return authn.Principal{Subject: "alice"}, nil
	})
	expired := authnFunc(func(*http.Request) (authn.Principal, error) {
		return authn.Principal{}, fmt.Errorf("token expired: %w", authn.ErrUnauthenticated)
	})
	broken := authnFunc(func(*http.Request) (authn.Principal, error) {
		return authn.Principal{}, errors.New("revocations unreadable")
	})
	fails := authz.Func(func(context.Context, authn.Principal, string, authz.Action, authz.Resource) (bool, error) {
		return true, errors.New("openfga unreachable")
	})
	big := strings.Repeat("x", 11<<20)
	for _, tc := range []struct {
		name   string
		authn  authn.Authenticator
		authz  authz.Authorizer
		status int
	}{
		{"anonymous denied", authn.Anonymous, authz.DenyAll, http.StatusUnauthorized},
		{"credentials refused", expired, allowAll, http.StatusUnauthorized},
		{"authentication fails", broken, allowAll, http.StatusInternalServerError},
		{"check fails", alice, fails, http.StatusInternalServerError},
		{"denied", alice, authz.DenyAll, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, access{authn: tc.authn, authz: tc.authz, admit: policy.New(tc.authz)})
			e.commit()
			for _, r := range []struct {
				method, path string
				header       http.Header
				body         string
			}{
				{http.MethodGet, "/acme/widgets/info/refs?service=git-upload-pack", nil, ""},
				{http.MethodGet, "/acme/nothing/info/refs?service=git-upload-pack", nil, ""},
				{http.MethodPost, "/acme/widgets/git-upload-pack", post(), lsRefs},
				{http.MethodPost, "/acme/widgets/git-upload-pack", post(), big},
				{http.MethodPost, "/acme/widgets/git-upload-pack", http.Header{"Content-Type": {requestType}, "Content-Encoding": {"gzip"}}, "junk"},
				{http.MethodPost, "/acme/widgets/git-upload-pack", http.Header{"Content-Type": {"text/plain"}}, ""},
				{http.MethodGet, "/acme/widgets/info/refs?service=git-receive-pack", nil, ""},
				{http.MethodPost, "/acme/widgets/git-receive-pack", http.Header{"Content-Type": {"application/x-git-receive-pack-request"}}, "0000"},
			} {
				resp, body := e.do(r.method, r.path, r.header, strings.NewReader(r.body))
				if resp.StatusCode != tc.status {
					t.Errorf("%s %s: status %d, want %d", r.method, r.path, resp.StatusCode, tc.status)
				}
				if got := resp.Header.Get("WWW-Authenticate"); (got != "") != (tc.status == http.StatusUnauthorized) {
					t.Errorf("%s %s: WWW-Authenticate %q", r.method, r.path, got)
				}
				if bytes.Contains(body, []byte("refs/heads/main")) {
					t.Errorf("%s %s: refused response holds refs", r.method, r.path)
				}
			}
		})
	}
}

// Credentials stay out of the log, whether the request is refused or fails.
func TestCredentialsNotLogged(t *testing.T) {
	const bearer, password, cookie = "bearer-secret-7f3a", "basic-secret-91c2", "cookie-secret-4e8d"
	alice := authnFunc(func(*http.Request) (authn.Principal, error) {
		return authn.Principal{Subject: "alice"}, nil
	})
	expired := authnFunc(func(*http.Request) (authn.Principal, error) {
		return authn.Principal{}, fmt.Errorf("token expired: %w", authn.ErrUnauthenticated)
	})
	broken := authnFunc(func(*http.Request) (authn.Principal, error) {
		return authn.Principal{}, errors.New("revocations unreadable")
	})
	fails := authz.Func(func(context.Context, authn.Principal, string, authz.Action, authz.Resource) (bool, error) {
		return true, errors.New("openfga unreachable")
	})
	for _, tc := range []struct {
		name  string
		authn authn.Authenticator
		authz authz.Authorizer
	}{
		{"credentials refused", expired, allowAll},
		{"authentication fails", broken, allowAll},
		{"check fails", alice, fails},
		{"denied", alice, authz.DenyAll},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log lockedBuffer
			logger := slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))
			e := newEnv(t, access{authn: tc.authn, authz: tc.authz, admit: policy.New(tc.authz), log: logger})
			basic := base64.StdEncoding.EncodeToString([]byte("alice:" + password))
			for _, auth := range []string{"Bearer " + bearer, "Basic " + basic} {
				h := http.Header{"Authorization": {auth}, "Cookie": {"margit_login=" + cookie}}
				e.do(http.MethodGet, "/acme/widgets/info/refs?service=git-upload-pack", h, nil)
				h.Set("Content-Type", "application/x-git-receive-pack-request")
				e.do(http.MethodPost, "/acme/widgets/git-receive-pack", h, strings.NewReader("0000"))
			}
			got := log.String()
			for _, secret := range []string{bearer, password, basic, cookie} {
				if strings.Contains(got, secret) {
					t.Errorf("log holds %q:\n%s", secret, got)
				}
			}
		})
	}
}

// The log names the route a request matched and never the path the client sent.
// The wrapped writer has no read deadline, so closeUnread logs its failure too.
func TestPathsNotLogged(t *testing.T) {
	const marker = "private-7f3a"
	alice := authnFunc(func(*http.Request) (authn.Principal, error) {
		return authn.Principal{Subject: "alice", TokenID: "T1"}, nil
	})
	revoked := authnFunc(func(*http.Request) (authn.Principal, error) {
		return authn.Principal{}, fmt.Errorf("%w: %w", authn.ErrUnauthenticated, &authn.RefusedError{Subject: "alice", TokenID: "T1", Reason: "is revoked"})
	})
	broken := authnFunc(func(*http.Request) (authn.Principal, error) {
		return authn.Principal{}, errors.New("revocations unreadable")
	})
	for _, tc := range []struct {
		name  string
		authn authn.Authenticator
		msg   string
	}{
		{"denied", alice, "request denied"},
		{"revoked token", revoked, "credentials refused"},
		{"authentication fails", broken, "smart http request failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log lockedBuffer
			e := newEnv(t, access{
				authn: tc.authn, authz: authz.DenyAll, admit: policy.New(authz.DenyAll), log: slog.New(slog.NewTextHandler(&log, nil)),
				wrap: func(h http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						h.ServeHTTP(struct{ http.ResponseWriter }{w}, r)
					})
				},
			})
			e.do(http.MethodGet, "/acme/"+marker+"/info/refs?service=git-upload-pack", nil, nil)
			e.do(http.MethodPost, "/acme/"+marker+"/git-upload-pack", post(), strings.NewReader(lsRefs))
			e.do(http.MethodPost, "/acme/"+marker+"/git-receive-pack", nil, strings.NewReader("0000"))
			e.do(http.MethodPost, "/acme/"+marker+"%0Aforged", nil, strings.NewReader("0000"))
			got := log.String()
			for _, want := range []string{
				`msg="` + tc.msg + `" route="GET /{org}/{repo}/info/refs"`,
				`msg="` + tc.msg + `" route="POST /{org}/{repo}/git-upload-pack"`,
				`msg="` + tc.msg + `" route="POST /{org}/{repo}/git-receive-pack"`,
				`msg="set read deadline" route="POST /{org}/{repo}/git-receive-pack"`,
				`msg="set read deadline" route=unmatched`,
			} {
				if !strings.Contains(got, want) {
					t.Errorf("no %q in the log:\n%s", want, got)
				}
			}
			if strings.Contains(got, marker) || strings.Contains(got, "forged") {
				t.Errorf("the log holds the path:\n%s", got)
			}
		})
	}
}

// The test decodes the JSON record, so it sees the value before the log
// handler's own escaping.
func TestErrorLineBreaksEscaped(t *testing.T) {
	var log bytes.Buffer
	h := smarthttp.New(smarthttp.Config{
		Authn: authnFunc(func(*http.Request) (authn.Principal, error) {
			return authn.Principal{}, errors.New("read a\r\nb\nc\rd: store down")
		}),
		Log: slog.New(slog.NewJSONHandler(&log, nil)), MaxPushes: 1, ReadSlots: make(chan struct{}, 1),
	})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/acme/widgets/info/refs?service=git-upload-pack", nil))
	if w.Code != http.StatusInternalServerError {
		t.Errorf("status %d, want 500", w.Code)
	}
	var rec struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(log.Bytes(), &rec); err != nil {
		t.Fatalf("log %q: %v", log.String(), err)
	}
	if want := `read a\r\nb\nc\rd: store down`; rec.Error != want {
		t.Errorf("error %q, want %q", rec.Error, want)
	}
}

// Refused tokens and denied requests are logged with the token's subject and ID
// and the route. A denied request also has the repository's ID if the name
// resolved, even if the manifest can't be read. Anonymous requests aren't
// logged.
func TestRefusalsLogged(t *testing.T) {
	alice := authnFunc(func(*http.Request) (authn.Principal, error) {
		return authn.Principal{Subject: "alice", TokenID: "T1"}, nil
	})
	revoked := authnFunc(func(*http.Request) (authn.Principal, error) {
		return authn.Principal{}, fmt.Errorf("%w: %w", authn.ErrUnauthenticated, &authn.RefusedError{Subject: "alice", TokenID: "T1", Reason: "is revoked"})
	})
	for _, tc := range []struct {
		name       string
		authn      authn.Authenticator
		repo       string
		unreadable bool
		want       string
	}{
		{"anonymous", authn.Anonymous, "widgets", false, ""},
		{"revoked token", revoked, "widgets", false, `level=WARN msg="credentials refused" route="GET /{org}/{repo}/info/refs" reason="is revoked" subject=alice token_id=T1`},
		{"denied", alice, "widgets", false, `level=WARN msg="request denied" route="GET /{org}/{repo}/info/refs" repo=REPO_ID subject=alice token_id=T1`},
		{"denied, manifest unreadable", alice, "widgets", true, `level=WARN msg="request denied" route="GET /{org}/{repo}/info/refs" repo=REPO_ID subject=alice token_id=T1`},
		{"denied, unknown name", alice, "ghost", false, `level=WARN msg="request denied" route="GET /{org}/{repo}/info/refs" subject=alice token_id=T1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log lockedBuffer
			logger := slog.New(slog.NewTextHandler(&log, nil))
			e := newEnv(t, access{authn: tc.authn, authz: authz.DenyAll, admit: policy.New(authz.DenyAll), log: logger})
			if tc.unreadable {
				e.s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/manifest", Fault: fake.Fail(errors.New("store down"))})
			}
			e.do(http.MethodGet, "/acme/"+tc.repo+"/info/refs?service=git-upload-pack", nil, nil)
			got := log.String()
			want := strings.ReplaceAll(tc.want, "REPO_ID", e.id)
			if want == "" && got != "" || !strings.Contains(got, want) || strings.Count(got, "\n") != min(len(want), 1) {
				t.Errorf("log %q, want %q", got, want)
			}
		})
	}
}

// lockedBuffer is a log destination that the test reads while the handler
// writes.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func gzipped(t *testing.T, b []byte) string {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func TestRequestBody(t *testing.T) {
	a := allow
	a.recorded = newRecorded()
	e := newEnv(t, a)
	e.commit()
	withEnc := func(enc string) http.Header {
		h := post()
		h.Set("Content-Encoding", enc)
		return h
	}
	tenMiB := 10 << 20
	for _, tc := range []struct {
		name   string
		header http.Header
		body   string
		status int
	}{
		{"plain", post(), lsRefs, http.StatusOK},
		{"gzip", withEnc("gzip"), gzipped(t, []byte(lsRefs)), http.StatusOK},
		{"limit", post(), lsRefs + strings.Repeat("0000", (tenMiB-len(lsRefs))/4), http.StatusOK},
		{"content type", http.Header{"Content-Type": {"application/octet-stream"}}, lsRefs, http.StatusUnsupportedMediaType},
		{"encoding", withEnc("br"), lsRefs, http.StatusUnsupportedMediaType},
		{"invalid gzip", withEnc("gzip"), "not gzip at all", http.StatusBadRequest},
		{"truncated gzip", withEnc("gzip"), gzipped(t, []byte(lsRefs))[:20], http.StatusBadRequest},
		{"raw over limit", post(), strings.Repeat("0", tenMiB+1), http.StatusRequestEntityTooLarge},
		{"gzip raw over limit", withEnc("gzip"), gzipped(t, []byte(lsRefs)) + strings.Repeat(gzipped(t, nil), tenMiB/20+1), http.StatusRequestEntityTooLarge},
		{"gzip bomb", withEnc("gzip"), gzipped(t, make([]byte, tenMiB+1)), http.StatusRequestEntityTooLarge},
	} {
		resp, body := e.do(http.MethodPost, "/acme/widgets/git-upload-pack", tc.header, strings.NewReader(tc.body))
		if resp.StatusCode != tc.status {
			t.Errorf("%s: status %d, want %d: %s", tc.name, resp.StatusCode, tc.status, body)
			continue
		}
		if tc.status != http.StatusOK {
			continue
		}
		if !bytes.Contains(body, []byte(e.head+" refs/heads/main")) {
			t.Errorf("%s: response %q doesn't list main", tc.name, body)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "application/x-git-upload-pack-result" {
			t.Errorf("%s: Content-Type %q", tc.name, ct)
		}
	}

	// Every refused body arrived whole, so none counts as canceled.
	a.recorded.fetched(t, "fetch", "rejected", 7)
	a.recorded.fetched(t, "fetch", "canceled", 0)
}

// dial opens a raw connection to the env's server that fails reads and writes
// after two seconds.
func (e *env) dial() net.Conn {
	e.t.Helper()
	var d net.Dialer
	c, err := d.DialContext(e.t.Context(), "tcp", strings.TrimPrefix(e.url, "http://"))
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = c.Close() })
	if err := c.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		e.t.Fatal(err)
	}
	return c
}

// TestUnreadBody checks that a POST answered before its body arrives is
// answered at once and its connection closed, though the client never sends
// the rest of the body.
func TestUnreadBody(t *testing.T) {
	deny := access{authn: authn.Anonymous, authz: authz.DenyAll, admit: policy.New(authz.DenyAll)}
	alice := authnFunc(func(*http.Request) (authn.Principal, error) {
		return authn.Principal{Subject: "alice"}, nil
	})
	denyAlice := access{authn: alice, authz: authz.DenyAll, admit: policy.New(authz.DenyAll)}

	// A gzip header followed by a deflate block of the reserved type 3.
	badGzip := gzipped(t, nil)[:10] + "\xff"
	for _, tc := range []struct {
		name   string
		access access
		path   string
		header string
		body   string
		status int
	}{
		{"no route", allow, "/acme/widgets/info/refs", "Content-Type: " + requestType, "", http.StatusNotFound},
		{"unauthenticated", deny, "/acme/widgets/git-upload-pack", "Content-Type: " + requestType, "", http.StatusUnauthorized},
		{"denied", denyAlice, "/acme/widgets/git-upload-pack", "Content-Type: " + requestType, "", http.StatusForbidden},
		{"upload-pack content type", allow, "/acme/widgets/git-upload-pack", "Content-Type: text/plain", "", http.StatusUnsupportedMediaType},
		{"receive-pack content type", allow, "/acme/widgets/git-receive-pack", "Content-Type: text/plain", "", http.StatusUnsupportedMediaType},
		{"invalid gzip", allow, "/acme/widgets/git-upload-pack", "Content-Type: " + requestType + "\r\nContent-Encoding: gzip", badGzip, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, tc.access)
			c := e.dial()
			_, err := fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: x\r\n%s\r\nContent-Length: 100000\r\n\r\n%s", tc.path, tc.header, tc.body)
			if err != nil {
				t.Fatal(err)
			}
			br := bufio.NewReader(c)
			line, err := br.ReadString('\n')
			if err != nil {
				t.Fatalf("status line: %v", err)
			}
			if want := fmt.Sprintf("HTTP/1.1 %d ", tc.status); !strings.HasPrefix(line, want) {
				t.Fatalf("status line %q, want %q", line, want)
			}
			if _, err := io.Copy(io.Discard, br); err != nil {
				t.Fatalf("connection not closed: %v", err)
			}
		})
	}
}

// TestFetchBodyIdle checks that a fetch body that stalls gets 408 and a closed
// connection. The gzip case stalls before the gzip header, so the deadline
// must apply below the decompressor.
func TestFetchBodyIdle(t *testing.T) {
	defer smarthttp.SetReadIdle(200 * time.Millisecond)()
	for _, tc := range []struct{ name, header string }{
		{"plain", ""},
		{"gzip", "Content-Encoding: gzip\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, allow)
			c := e.dial()
			_, err := fmt.Fprintf(c, "POST /acme/widgets/git-upload-pack HTTP/1.1\r\nHost: x\r\nContent-Type: %s\r\n%sContent-Length: 100\r\n\r\n", requestType, tc.header)
			if err != nil {
				t.Fatal(err)
			}
			br := bufio.NewReader(c)
			resp, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatalf("response: %v", err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusRequestTimeout {
				t.Fatalf("answer %d, want 408", resp.StatusCode)
			}
			if _, err := io.Copy(io.Discard, br); err != nil {
				t.Fatalf("connection not closed: %v", err)
			}
		})
	}
}

// TestFetchBodyBeforeLock checks that a fetch whose body stalls holds no lock,
// so a push to the repository still commits. The gzip case stalls inside the
// gzip header.
func TestFetchBodyBeforeLock(t *testing.T) {
	for _, tc := range []struct{ name, header, body string }{
		{"plain", "", lsRefs},
		{"gzip", "Content-Encoding: gzip\r\n", gzipped(t, []byte(lsRefs))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The check of the fetch is the handler's last step before it
			// reads the body. The principal tells the fetch from the clone.
			who := authnFunc(func(r *http.Request) (authn.Principal, error) {
				return authn.Principal{Subject: r.Header.Get("X-Test-User")}, nil
			})
			reading := make(chan struct{})
			signal := authz.Func(func(_ context.Context, p authn.Principal, _ string, _ authz.Action, _ authz.Resource) (bool, error) {
				if p.Subject == "staller" {
					close(reading)
				}
				return true, nil
			})
			e := newEnv(t, access{authn: who, authz: signal, admit: policy.New(allowAll)})
			e.commit()
			w := work(t, e.url+"/acme/widgets")
			git(t, w, "checkout", "-q", "main")

			c := e.dial()
			_, err := fmt.Fprintf(c, "POST /acme/widgets/git-upload-pack HTTP/1.1\r\nHost: x\r\nX-Test-User: staller\r\nContent-Type: %s\r\n%sContent-Length: %d\r\n\r\n%s",
				requestType, tc.header, len(tc.body), tc.body[:4])
			if err != nil {
				t.Fatal(err)
			}
			<-reading

			// Closing the connection ends the fetch, so a push stuck behind
			// it finishes before the test's directories are removed.
			res := pushAsync(t, w)
			select {
			case err := <-res:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				_ = c.Close()
				if err := <-res; err != nil {
					t.Logf("push: %v", err)
				}
				t.Fatal("the push waited for the stalled fetch")
			}
		})
	}
}

// TestKeepAlive checks that a fetch whose body was read keeps its connection.
func TestKeepAlive(t *testing.T) {
	e := newEnv(t, allow)
	c := e.dial()
	br := bufio.NewReader(c)
	for i := range 2 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, e.url+"/acme/widgets/git-upload-pack", strings.NewReader(lsRefs))
		if err != nil {
			t.Fatal(err)
		}
		maps(req.Header, post())
		if err := req.Write(c); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		resp, err := http.ReadResponse(br, req)
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		_, err = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		if resp.StatusCode != http.StatusOK || resp.Close {
			t.Fatalf("request %d: status %d, close %t", i, resp.StatusCode, resp.Close)
		}
	}
}

func TestAdvertisement(t *testing.T) {
	e := newEnv(t, allow)
	e.commit()
	const service = "001e# service=git-upload-pack\n0000"
	for _, tc := range []struct {
		protocol string
		v2       bool
	}{
		{"", false},
		{"version=1", false},
		{"version=2", true},
		{"version=2:agent=x", true},
		{"version=2;evil", false},
		{"version=2:" + strings.Repeat("x", 300), false},
	} {
		resp, body := e.do(http.MethodGet, "/acme/widgets/info/refs?service=git-upload-pack", http.Header{"Git-Protocol": {tc.protocol}}, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%q: status %d", tc.protocol, resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "application/x-git-upload-pack-advertisement" {
			t.Errorf("%q: Content-Type %q", tc.protocol, ct)
		}
		if cc := resp.Header.Get("Cache-Control"); cc != "no-cache" {
			t.Errorf("%q: Cache-Control %q", tc.protocol, cc)
		}
		want := service
		if tc.v2 {
			want = "000eversion 2\n"
		}
		if !bytes.HasPrefix(body, []byte(want)) {
			t.Errorf("%q: advertisement starts %q, want %q", tc.protocol, body[:min(len(body), 40)], want)
		}
		if !tc.v2 && !bytes.Contains(body, []byte(e.head+" HEAD\x00")) {
			t.Errorf("%q: v0 advertisement %q doesn't list HEAD", tc.protocol, body)
		}
	}
}

// fakeGit puts a git script first on PATH.
func fakeGit(t *testing.T, script string) {
	t.Helper()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	script = strings.ReplaceAll(script, "$REALGIT", gitPath)
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// fakeGitAccess is allow with git run outside the sandbox, so a fake git
// from fakeGit can run.
func fakeGitAccess(t *testing.T) access {
	t.Helper()
	a := allow
	a.git = gitexectest.PassThrough(t)
	return a
}

func TestGitFails(t *testing.T) {
	e := newEnv(t, fakeGitAccess(t))
	e.commit()
	fakeGit(t, "echo boom >&2\nexit 1\n")
	resp, body := e.do(http.MethodGet, "/acme/widgets/info/refs?service=git-upload-pack", nil, nil)
	if resp.StatusCode != http.StatusInternalServerError || bytes.Contains(body, []byte("# service")) {
		t.Errorf("advertise: status %d, body %q", resp.StatusCode, body)
	}
	resp, body = e.do(http.MethodPost, "/acme/widgets/git-upload-pack", post(), strings.NewReader(lsRefs))
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("upload-pack: status %d, body %q", resp.StatusCode, body)
	}
}

// A repository whose manifest has a newer schema version isn't served, even
// from a warm cache (Spec 4 section 2.1).
func TestNewerManifestRefused(t *testing.T) {
	e := newEnv(t, allow)
	e.commit()
	if resp, body := e.do(http.MethodPost, "/acme/widgets/git-upload-pack", post(), strings.NewReader(lsRefs)); !bytes.Contains(body, []byte(e.head)) {
		t.Fatalf("ls-refs before: status %d, body %q", resp.StatusCode, body)
	}
	snap, err := manifest.Read(t.Context(), e.s, e.id)
	if err != nil {
		t.Fatal(err)
	}
	newer := proto.CloneOf(snap.Manifest)
	newer.SchemaVersion = manifest.AutomaticSchemaVersion + 1
	b, err := proto.Marshal(newer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Put(t.Context(), manifest.Key(e.id), bytes.NewReader(b), int64(len(b)), objectstore.IfMatch(snap.Version)); err != nil {
		t.Fatal(err)
	}

	for _, r := range []struct {
		method, path string
		header       http.Header
		body         string
	}{
		{http.MethodGet, "/acme/widgets/info/refs?service=git-upload-pack", nil, ""},
		{http.MethodGet, "/acme/widgets/info/refs?service=git-receive-pack", nil, ""},
		{http.MethodPost, "/acme/widgets/git-upload-pack", post(), lsRefs},
	} {
		resp, body := e.do(r.method, r.path, r.header, strings.NewReader(r.body))
		if resp.StatusCode != http.StatusInternalServerError || bytes.Contains(body, []byte(e.head)) {
			t.Errorf("%s %s: status %d, body %q", r.method, r.path, resp.StatusCode, body)
		}
	}
}

func TestGitFailsMidResponse(t *testing.T) {
	for _, tc := range []struct{ service, contentType, body, root string }{
		{"git-upload-pack", requestType, lsRefs, "ls_refs"},
		{"git-receive-pack", pushType, "0000", "push"},
	} {
		t.Run(tc.service, func(t *testing.T) {
			a := fakeGitAccess(t)
			rec, next := tracingtest.Collector(t)
			a.tracing = rec
			e := newEnv(t, a)
			e.commit()
			fakeGit(t, "printf 0008NAK\\n\nexit 1\n")
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, e.url+"/acme/widgets/"+tc.service, strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", tc.contentType)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			if b, err := io.ReadAll(resp.Body); err == nil || resp.StatusCode != http.StatusOK {
				t.Fatalf("response %d %q: %v, want a broken stream after HTTP 200", resp.StatusCode, b, err)
			}
			// A failed push probe is a request even though a successful one is not.
			e.checkTrace(next(), tc.root, "error", true, nil)
		})
	}
}

func TestCancelKillsGit(t *testing.T) {
	e := newEnv(t, fakeGitAccess(t))
	e.commit()
	pidFile := filepath.Join(t.TempDir(), "pid")

	// The background sleep stands in for pack-objects, a child of upload-pack.
	fakeGit(t, fmt.Sprintf("sleep 300 >/dev/null 2>&1 &\necho $! > %s\nwait\n", pidFile))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.url+"/acme/widgets/git-upload-pack", strings.NewReader(lsRefs))
	if err != nil {
		t.Fatal(err)
	}
	maps(req.Header, post())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()

	var pid int
	waitFor(t, func() bool {
		b, err := os.ReadFile(pidFile)
		pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil && pid > 0
	})
	cancel()
	<-done
	waitFor(t, func() bool { return syscall.Kill(pid, 0) != nil })
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
	}
}

func TestVisibility(t *testing.T) {
	b := builtin.New()
	as := func(scopes ...string) access {
		alice := authnFunc(func(*http.Request) (authn.Principal, error) {
			return authn.Principal{Subject: "alice", Scopes: scopes}, nil
		})
		return access{authn: alice, authz: b, admit: policy.New(b)}
	}
	anonymous := access{authn: authn.Anonymous, authz: b, admit: policy.New(b)}
	e := newEnv(t, anonymous)
	e.commit()
	status := func(a access, path string) int {
		t.Helper()
		e.url = e.serve(a)
		resp, _ := e.do(http.MethodGet, path, nil, nil)
		return resp.StatusCode
	}
	const (
		widgets = "/acme/widgets/info/refs?service=git-upload-pack"
		push    = "/acme/widgets/info/refs?service=git-receive-pack"
		nothing = "/acme/nothing/info/refs?service=git-upload-pack"
	)
	if got := status(anonymous, widgets); got != http.StatusUnauthorized {
		t.Errorf("anonymous read of a private repository: %d, want 401", got)
	}

	snap, err := manifest.Read(t.Context(), e.s, e.id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.w.SetVisibility(t.Context(), wal.Actor{}, e.id, snap, margitv1.Visibility_VISIBILITY_PUBLIC); err != nil {
		t.Fatal(err)
	}
	e.url = e.serve(anonymous)
	if got := git(t, work(t, e.url+"/acme/widgets"), "rev-parse", "origin/main"); got != e.head {
		t.Errorf("anonymous clone of a public repository has main at %s, want %s", got, e.head)
	}

	for _, tc := range []struct {
		name string
		a    access
		path string
		want int
	}{
		{"anonymous push to a public repository", anonymous, push, http.StatusUnauthorized},
		{"anonymous, unknown name", anonymous, nothing, http.StatusUnauthorized},
		{"no scope, unknown name", as(), nothing, http.StatusForbidden},
		{"scope, unknown name", as("acme/*:read"), nothing, http.StatusNotFound},
		{"other scope, unknown name", as("acme/widgets:read"), nothing, http.StatusForbidden},
	} {
		if got := status(tc.a, tc.path); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}

	// An unreadable manifest hides that the repository is public. A missing
	// one behind a claim is a broken repository, not an unknown name.
	for name, fault := range map[string]fake.Fault{
		"unreadable": fake.Fail(errors.New("unreadable")),
		"missing":    fake.Fail(objectstore.ErrNotFound),
	} {
		e.s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/manifest", Times: 2, Fault: fault})
		if got := status(anonymous, widgets); got != http.StatusUnauthorized {
			t.Errorf("anonymous, %s manifest: %d, want 401", name, got)
		}
		if got := status(as("acme/*:read"), widgets); got != http.StatusInternalServerError {
			t.Errorf("scope, %s manifest: %d, want 500", name, got)
		}
	}
}

// afterRead runs fn once, right after the first manifest read past the
// first skip returns, and hands back the bytes read before fn ran.
type afterRead struct {
	objectstore.Getter
	once sync.Once
	fn   func()
	skip atomic.Int32
}

func (a *afterRead) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	o, err := a.Getter.Get(ctx, key, v)
	if err != nil || !strings.HasSuffix(key, "/manifest") {
		return o, err
	}
	b, err := io.ReadAll(o.Body)
	_ = o.Body.Close()
	if err != nil {
		return nil, err
	}
	if a.skip.Add(-1) < 0 {
		a.once.Do(a.fn)
	}
	return &objectstore.Object{Body: io.NopCloser(bytes.NewReader(b)), Size: o.Size, Version: o.Version}, nil
}

// accountAuthn authenticates everyone as alice with this account ID.
type accountAuthn string

func (a accountAuthn) Authenticate(*http.Request) (authn.Principal, string, error) {
	return authn.Principal{Subject: "alice"}, string(a), nil
}

// The first check and the recheck of the served snapshot both get the account ID
// from authentication, even if it is empty.
func TestCheckedAccount(t *testing.T) {
	for _, want := range []string{"", "01JF000000000000000000000B"} {
		var mu sync.Mutex
		var checked []authz.Resource
		a := access{authn: accountAuthn(want), admit: policy.New(allowAll)}
		a.authz = authz.Func(func(_ context.Context, _ authn.Principal, accountID string, _ authz.Action, res authz.Resource) (bool, error) {
			mu.Lock()
			defer mu.Unlock()
			if accountID != want {
				t.Errorf("checked account %q, want %q", accountID, want)
			}
			checked = append(checked, res)
			return res.Public, nil
		})
		e := newEnv(t, a)
		public, err := e.w.SetVisibility(t.Context(), wal.Actor{}, e.id, e.snap, margitv1.Visibility_VISIBILITY_PUBLIC)
		if err != nil {
			t.Fatal(err)
		}
		a.store = &afterRead{Getter: e.s, fn: func() {
			if _, err := e.w.SetVisibility(t.Context(), wal.Actor{}, e.id, public, margitv1.Visibility_VISIBILITY_PRIVATE); err != nil {
				t.Error(err)
			}
		}}
		e.url = e.serve(a)
		if resp, _ := e.do(http.MethodGet, "/acme/widgets/info/refs?service=git-upload-pack", nil, nil); resp.StatusCode != http.StatusForbidden {
			t.Errorf("status %d, want 403", resp.StatusCode)
		}
		mu.Lock()
		if res := (authz.Resource{Org: "acme", Repo: "widgets", RepoID: e.id}); len(checked) != 2 || !checked[0].Public || checked[1] != res {
			t.Errorf("checked %+v, want the public repository and then %+v", checked, res)
		}
		mu.Unlock()
	}
}

// TestTurnedPrivate checks that a fetch authorized while the repository was
// public isn't served what was pushed after it turned private.
func TestTurnedPrivate(t *testing.T) {
	b := builtin.New()
	anonymous := access{authn: authn.Anonymous, authz: b, admit: policy.New(b)}
	as := func(scopes ...string) access {
		return access{authn: authnFunc(func(*http.Request) (authn.Principal, error) {
			return authn.Principal{Subject: "alice", Scopes: scopes}, nil
		}), authz: b, admit: policy.New(b)}
	}

	// failing allows a public repository and fails for a private one.
	failing := authz.Func(func(_ context.Context, _ authn.Principal, _ string, _ authz.Action, res authz.Resource) (bool, error) {
		if res.Public {
			return true, nil
		}
		return false, errors.New("authorizer down")
	})
	broken := access{authn: authn.Anonymous, authz: failing, admit: policy.New(failing)}

	// publicOnly lets anyone write to a public repository, so the
	// receive-pack advertisement passes the first check.
	publicOnly := authz.Func(func(_ context.Context, _ authn.Principal, _ string, _ authz.Action, res authz.Resource) (bool, error) {
		return res.Public, nil
	})
	const (
		advertisement = "/acme/widgets/info/refs?service=git-upload-pack"
		fetch         = "/acme/widgets/git-upload-pack"
		pushRefs      = "/acme/widgets/info/refs?service=git-receive-pack"
	)
	for _, tc := range []struct {
		name   string
		a      access
		method string
		path   string
		want   int

		// quiet pushes nothing after the change, on a cache warmed at the
		// public state, so only the visibility tells the snapshots apart.
		quiet bool
	}{
		{"advertisement", anonymous, http.MethodGet, advertisement, http.StatusUnauthorized, false},
		{"body sent after the change", anonymous, http.MethodPost, fetch, http.StatusUnauthorized, false},
		{"body sent after the change, no push", anonymous, http.MethodPost, fetch, http.StatusUnauthorized, true},
		{"no scope", as(), http.MethodGet, advertisement, http.StatusForbidden, false},
		{"reader", as("acme/widgets:read"), http.MethodPost, fetch, http.StatusOK, false},
		{"authorizer error", broken, http.MethodGet, advertisement, http.StatusInternalServerError, false},
		{"receive-pack advertisement", access{authn: authn.Anonymous, authz: publicOnly, admit: policy.New(publicOnly)}, http.MethodGet, pushRefs, http.StatusUnauthorized, false},
		{"receive-pack advertisement, authorizer error", broken, http.MethodGet, pushRefs, http.StatusInternalServerError, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log lockedBuffer
			tc.a.log = slog.New(slog.NewTextHandler(&log, nil))
			e := newEnv(t, tc.a)
			e.commit()
			if _, err := e.w.SetVisibility(t.Context(), wal.Actor{}, e.id, e.snap, margitv1.Visibility_VISIBILITY_PUBLIC); err != nil {
				t.Fatal(err)
			}
			var secret string
			changed := make(chan struct{})
			a := tc.a
			store := &afterRead{Getter: e.s, fn: func() {
				defer close(changed)
				snap, err := manifest.Read(t.Context(), e.s, e.id)
				if err != nil {
					t.Error(err)
					return
				}
				e.snap, err = e.w.SetVisibility(t.Context(), wal.Actor{}, e.id, snap, margitv1.Visibility_VISIBILITY_PRIVATE)
				if err != nil {
					t.Error(err)
					return
				}
				if !tc.quiet {
					secret = e.commit()
				}
			}}
			a.store = store
			e.url = e.serve(a)
			if tc.quiet {
				store.skip.Store(1)
				if resp, _ := e.do(http.MethodGet, advertisement, nil, nil); resp.StatusCode != http.StatusOK {
					t.Fatalf("warming the cache: status %d", resp.StatusCode)
				}
			}

			var header http.Header
			var body io.Reader
			if tc.method == http.MethodPost {
				pr, pw := io.Pipe()
				header, body = post(), pr
				go func() {
					<-changed
					_, _ = io.WriteString(pw, lsRefs)
					_ = pw.Close()
				}()
			}
			resp, got := e.do(tc.method, tc.path, header, body)
			<-changed
			if resp.StatusCode != tc.want {
				t.Errorf("status %d, want %d", resp.StatusCode, tc.want)
			}
			if got := strings.Contains(log.String(), "request denied"); got != (tc.want == http.StatusForbidden) {
				t.Errorf("denial logged: %v", got)
			}
			if tc.want == http.StatusForbidden && !strings.Contains(log.String(), " repo="+e.id+" subject=alice") {
				t.Errorf("the denial doesn't name repository %s:\n%s", e.id, log.String())
			}
			if tc.want == http.StatusOK {
				if !strings.Contains(string(got), secret) {
					t.Errorf("reader not served %s:\n%s", secret, got)
				}
				return
			}
			if resp.Header.Get("Cache-Control") != "" {
				t.Errorf("Cache-Control %q on a refusal", resp.Header.Get("Cache-Control"))
			}
			if !tc.quiet && (secret == "" || strings.Contains(string(got), secret)) {
				t.Errorf("served %s, pushed after the repository turned private:\n%s", secret, got)
			}
		})
	}
}

// TestForgedManifest checks that a forged manifest isn't served, and that the
// lookup doesn't authorize on its state: an anonymous fetch of a private
// repository forged public is asked to authenticate.
func TestForgedManifest(t *testing.T) {
	b := builtin.New()
	e := newEnv(t, access{authn: authn.Anonymous, authz: b, admit: policy.New(b)})
	e.commit()
	m := proto.CloneOf(e.snap.Manifest)
	m.WriterToken = []byte("forged")
	m.Visibility = margitv1.Visibility_VISIBILITY_PUBLIC
	enc, err := manifest.Encode(e.id, m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Put(t.Context(), manifest.Key(e.id), bytes.NewReader(enc), int64(len(enc)), objectstore.IfMatch(e.snap.Version)); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/acme/widgets/info/refs?service=git-upload-pack", "/acme/widgets/info/refs?service=git-receive-pack"} {
		if resp, _ := e.do(http.MethodGet, path, nil, nil); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", path, resp.StatusCode)
		}
	}
}
