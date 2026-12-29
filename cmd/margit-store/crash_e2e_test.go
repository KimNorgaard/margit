//go:build e2e

package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha512"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/checkpoint"
	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/faultproxy"
	"github.com/KimNorgaard/margit/internal/gc"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/lease"
	"github.com/KimNorgaard/margit/internal/maintenance"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/objectstore/s3"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/usecases/createorg"
	"github.com/KimNorgaard/margit/internal/usecases/createrepo"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"google.golang.org/protobuf/proto"
)

// crashSeed is a bucket with one repository of compact.RepackAt pushes, which
// every crash test starts from.
type crashSeed struct {
	signer  *signing.Signer
	objects map[string][]byte
	repoID  string
	token   string

	// work is a repository with the commits base, which main is at, next on
	// top of it and last on top of next.
	work             string
	base, next, last string

	// markers is the review marker file of every pod, and replaced the review
	// nodes that the manifest doesn't name. Both are empty without review state,
	// except that the seed of crashEnable has markers.
	markers  string
	replaced []string

	// policy is the ref policy of the repository, or nil. Only a seed with markers
	// has one.
	policy *margitv1.RefPolicy

	// pullRequest is the ID of the pull request that a test registers, or empty for
	// crashPullRequest. source and target are its branches, or empty for dev and main.
	pullRequest, source, target string

	// flags are extra flags of every pod, and env the extra environment of every
	// child process.
	flags, env []string
}

// reviewed reports whether the manifest has review state, or gets it before a test
// calls verify.
func (s *crashSeed) reviewed() bool { return s.markers != "" }

// name returns the name of a test that runs on more than one seed.
func (s *crashSeed) name(test string) string {
	if s.policy != nil {
		return "policy " + test
	}
	if s.reviewed() {
		return "review " + test
	}
	return test
}

func newCrashSeed(t *testing.T) *crashSeed {
	t.Helper()
	bucket, store := newBucket(t)
	signer, err := signing.LoadSigner(keyDir)
	if err != nil {
		t.Fatal(err)
	}
	s := &crashSeed{signer: signer, work: t.TempDir()}
	holdMaintenance(t, store)
	addr, stop, done := startPod(t, bucket, s3Endpoint())
	if _, err := createorg.Create(t.Context(), store, audit.NewWriter(store, signer, time.Now), wal.Actor{}, "acme"); err != nil {
		t.Fatal(err)
	}
	if s.repoID, err = createrepo.Create(t.Context(), store, wal.NewWriter(store, guardFor(store, signer), signer, time.Now), wal.Actor{}, "acme", "widgets", nil); err != nil {
		t.Fatal(err)
	}
	var tok strings.Builder
	if err := run(t.Context(), tokenArgs(bucket, "issue", "-token-key-dir="+tokenKeyDir, "-key-id="+tokenKeyID(t), "-name=ci", "-scope=acme/*:write", "-ttl=1h"), &tok, io.Discard); err != nil {
		t.Fatal(err)
	}
	s.token = strings.TrimSpace(tok.String())

	commit := func(content string) string {
		if err := os.WriteFile(filepath.Join(s.work, "file"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		mustGit(t, s.work, "add", "file")
		mustGit(t, s.work, "commit", "-q", "-m", content)
		return mustGit(t, s.work, "rev-parse", "HEAD")
	}
	mustGit(t, s.work, "init", "-q")
	for i := range compact.RepackAt {
		s.base = commit(strconv.Itoa(i))
		mustGit(t, s.work, "push", "-q", s.url(addr), "HEAD:refs/heads/main")
	}
	s.next, s.last = commit("next"), commit("last")
	stop()
	if err := <-done; err != nil {
		t.Fatalf("serve: %v", err)
	}

	s.load(t, store)
	return s
}

// load makes the objects in store those of the seed.
func (s *crashSeed) load(t *testing.T, store *s3.Store) {
	t.Helper()
	s.objects = map[string][]byte{}
	for e, err := range store.List(t.Context(), "", "") {
		if err != nil {
			t.Fatal(err)
		}
		if e.Key != maintenance.LeaseKey {
			s.objects[e.Key] = getObject(t, store, e.Key)
		}
	}
}

// store copies the seed to a new bucket.
func (s *crashSeed) store(t *testing.T) (string, *s3.Store) {
	t.Helper()
	bucket, store := newBucket(t)
	for k, b := range s.objects {
		if _, err := store.Put(t.Context(), k, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
			t.Fatal(err)
		}
	}
	return bucket, store
}

// review returns the seed with review enabled in its repository and two pushes
// on top through a pod. The first creates enough refs for an index of several
// leaves, and the second replaces one leaf. Neither adds a commit or a pack.
func (s *crashSeed) review(t *testing.T) *crashSeed {
	t.Helper()
	r := *s
	bucket, store := s.store(t)
	holdMaintenance(t, store)
	r.markers = filepath.Join(t.TempDir(), "markers.json")
	if err := os.WriteFile(r.markers, []byte(`{"`+s.repoID+`": "`+crashMarker+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	waltest.EnableReview(t, store, s.signer, s.repoID, crashMarker)

	addr, stop, done := startPod(t, bucket, s3Endpoint(), "-review-markers-file="+r.markers)
	s.pushRefs(t, addr)
	mustGit(t, s.work, "push", "-q", s.url(addr), s.base+":refs/heads/topic")
	stop()
	if err := <-done; err != nil {
		t.Fatalf("serve: %v", err)
	}
	r.load(t, store)

	snap, err := guardFor(store, s.signer).Read(t.Context(), s.repoID)
	if err != nil {
		t.Fatal(err)
	}
	live := map[string]bool{}
	state := reviewindex.Tree{RepoID: s.repoID, ManifestVersion: snap.Manifest.GetSchemaVersion(), Review: snap.Manifest.GetReview()}
	if err := reviewindex.Walk(t.Context(), store, state, func(key string) error {
		live[key] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// The root and two leaves.
	if len(live) < 3 {
		t.Fatalf("the index has %d nodes, want several leaves", len(live))
	}
	for k := range r.objects {
		if strings.HasPrefix(k, "repos/"+s.repoID+"/review/") && !live[k] {
			r.replaced = append(r.replaced, k)
		}
	}
	slices.Sort(r.replaced)
	return &r
}

// withPolicy returns the seed, which has markers, with a ref policy on top.
// The policy allows the fast-forwards of main that the tests push, and refuses
// every push to release. A merge into topic needs one approval.
func (s *crashSeed) withPolicy(t *testing.T) *crashSeed {
	t.Helper()
	p := *s
	p.policy = &margitv1.RefPolicy{Revision: "01JF000000000000000000000P", Rules: []*margitv1.RefPolicyRule{
		{Ref: []byte("refs/heads/main")},
		{
			Ref: []byte("refs/heads/release"), RequiredApprovals: 1,
			RequiredChecks: []*margitv1.RequiredCheck{{Context: "ci/build", Reporter: "serviceaccount:ci"}},
		},
		{Ref: []byte("refs/heads/topic"), RequiredApprovals: 1},
	}}
	_, store := s.store(t)
	waltest.SetRefPolicy(t, store, s.signer, s.repoID, p.policy)
	p.load(t, store)
	return &p
}

// pushRefs creates enough refs at base for a review index of several leaves, with one
// push to the pod at addr.
func (s *crashSeed) pushRefs(t *testing.T, addr string) {
	t.Helper()
	const refs = 1000
	push := append(make([]string, 0, refs+3), "push", "-q", s.url(addr))
	for n := range refs {
		push = append(push, fmt.Sprintf("%s:refs/heads/%04d", s.base, n))
	}
	mustGit(t, s.work, push...)
}

func (s *crashSeed) url(addr string) string {
	return "http://ci:" + s.token + "@" + addr + "/acme/widgets.git"
}

// urlCredentials matches the credentials in a URL.
var urlCredentials = regexp.MustCompile(`://[^@\s]+@`)

// redact returns s without the credentials of the URLs in it.
func redact(s string) string { return urlCredentials.ReplaceAllString(s, "://redacted@") }

func TestRedact(t *testing.T) {
	seed := &crashSeed{token: "a.b/c-d_e"}
	got := redact(fmt.Sprintf("git %v: failed\nfatal: %s", []string{"push", seed.url("127.0.0.1:1"), "x:refs/heads/main"}, seed.url("[::1]:1")))
	want := "git [push http://redacted@127.0.0.1:1/acme/widgets.git x:refs/heads/main]: failed\nfatal: http://redacted@[::1]:1/acme/widgets.git"
	if got != want {
		t.Fatalf("redact = %q, want %q", got, want)
	}
}

// mustGit runs git in dir and returns its trimmed output. A failure doesn't
// print the credentials in a URL.
func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := git(t, dir, args...)
	if err != nil {
		t.Fatal(redact(fmt.Sprintf("git %v: %v\n%s", args, err, out)))
	}
	return strings.TrimSpace(string(out))
}

// shortDir returns a temporary directory whose name leaves room for the hook's
// socket, because a path of more than 103 bytes can't be bound on macOS.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "c") //nolint:usetesting // t.TempDir puts the test's name in the path.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func getObject(t *testing.T, g objectstore.Getter, key string) []byte {
	t.Helper()
	o, err := g.Get(t.Context(), key, "")
	if err != nil {
		t.Fatalf("get %s: %v", key, err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(o.Body)
	if err != nil {
		t.Fatalf("get %s: %v", key, err)
	}
	return b
}

// holdMaintenance holds the maintenance lease until the test ends or calls
// release, so no pod sweeps, compacts or runs GC. After release, a pod can take
// the lease at once.
func holdMaintenance(t *testing.T, store waltest.Store) (release func()) {
	t.Helper()
	holder := make([]byte, 16)
	_, _ = rand.Read(holder)
	l := lease.New(store, maintenance.LeaseKey, holder, time.Now)
	if ok, err := l.TryAcquire(t.Context()); !ok || err != nil {
		t.Fatalf("take the maintenance lease: %v, %v", ok, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(lease.RenewEvery / 2):
			}
			if err := l.Renew(ctx); err != nil && ctx.Err() == nil {
				t.Errorf("renew the maintenance lease: %v", err)
			}
		}
	})
	stop := func() { cancel(); wg.Wait() }
	t.Cleanup(stop)
	return func() {
		t.Helper()
		stop()
		if err := l.Release(t.Context()); err != nil {
			t.Fatalf("release the maintenance lease: %v", err)
		}
	}
}

func TestHoldMaintenance(t *testing.T) {
	s := fake.New(nil)
	release := holdMaintenance(t, s)
	pod := lease.New(s, maintenance.LeaseKey, bytes.Repeat([]byte{1}, 16), time.Now)
	if ok, err := pod.TryAcquire(t.Context()); ok || err != nil {
		t.Fatalf("a pod took the held lease: %v, %v", ok, err)
	}
	release()
	if ok, err := pod.TryAcquire(t.Context()); !ok || err != nil {
		t.Fatalf("a pod didn't get the released lease: %v, %v", ok, err)
	}
}

// crashEnv is one crash test's bucket, the child process to kill and a second
// pod that runs throughout.
type crashEnv struct {
	*testing.T
	seed   *crashSeed
	bucket string
	store  *s3.Store

	// second is the address of the second pod, and secondPod its process.
	second    string
	secondPod *process

	// child is the process to kill. It reaches the store through proxy, and
	// serves at addr when it is a pod.
	child    *process
	addr     string
	proxy    *faultproxy.Proxy
	cacheDir string

	// flags are extra flags of the child when it is a pod.
	flags []string

	// proxies has every process's proxy, by the name of the process. proxiesMu
	// guards it, because tests start processes concurrently.
	proxiesMu sync.Mutex
	proxies   map[string]*faultproxy.Proxy

	// held receives when the proxy holds the request to kill the child at.
	held chan struct{}

	// settled, if set, reports whether the child can be killed once a request
	// is held.
	settled func() bool

	// point is the failpoint to kill the child at, or empty, and heldFile the
	// file the child creates there.
	point, heldFile string
}

// newCrashEnv copies the seed to a new bucket and starts the second pod.
func newCrashEnv(t *testing.T, seed *crashSeed, point string) *crashEnv {
	t.Helper()
	e := &crashEnv{T: t, seed: seed, held: make(chan struct{}, 1), point: point, cacheDir: shortDir(t), proxies: map[string]*faultproxy.Proxy{}}
	t.Cleanup(e.keepLog)
	e.heldFile = filepath.Join(t.TempDir(), "armed", "held")
	e.bucket, e.store = seed.store(t)
	holdMaintenance(t, e.store)
	e.startSecond()
	return e
}

func (e *crashEnv) startSecond() {
	e.Helper()
	e.secondPod, e.second = e.serve("", e.newProxy("second pod").URL(), shortDir(e.T))
}

// start starts a pod as the child.
func (e *crashEnv) start() {
	e.Helper()
	e.proxy = e.newProxy("child")
	e.child, e.addr = e.serve(e.point, e.proxy.URL(), e.cacheDir, e.flags...)
}

// startFilled starts a pod as the child and fills its cache.
func (e *crashEnv) startFilled() {
	e.Helper()
	e.start()
	e.clone(e.addr, e.seed.base)
}

// newProxy returns a fault proxy for one process.
func (e *crashEnv) newProxy(process string) *faultproxy.Proxy {
	e.Helper()
	p := faultproxy.New(e, s3Endpoint(), e.bucket)
	e.proxiesMu.Lock()
	defer e.proxiesMu.Unlock()
	e.proxies[fmt.Sprintf("%d %s", len(e.proxies)+1, process)] = p
	return p
}

// process is a process of the test binary. done is closed once it exited, with
// err set.
type process struct {
	pid  int
	log  string
	done chan struct{}
	err  error
}

// spawn starts the test binary with args. It stops at the failpoint point, if
// any.
func (e *crashEnv) spawn(point string, args ...string) *process {
	e.Helper()
	p := &process{log: filepath.Join(e.TempDir(), "stderr"), done: make(chan struct{})}
	stderr, err := os.Create(p.log)
	if err != nil {
		e.Fatal(err)
	}
	defer func() { _ = stderr.Close() }()
	cmd := exec.Command(os.Args[0], args...) //nolint:noctx // The test kills it.
	cmd.Env = slices.Concat(os.Environ(), e.seed.env, []string{"MARGIT_FAILPOINT=" + point, "MARGIT_FAILPOINT_HELD=" + e.heldFile})

	// git processes inherit it, so a pipe would keep Wait from returning.
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		e.Fatal(err)
	}
	p.pid = cmd.Process.Pid
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	e.Cleanup(func() {
		p.kill(e.T)
		if b, err := os.ReadFile(p.log); err == nil && e.Failed() {
			e.Logf("stderr of margit-store %s, process %d:\n%s", args[0], p.pid, b)
		}
	})
	return p
}

// serve runs margit-store serve until it listens, and returns its address.
func (e *crashEnv) serve(point, endpoint, cacheDir string, flags ...string) (*process, string) {
	e.Helper()
	args := append([]string{
		"serve", "-admin-listen=127.0.0.1:0", "-listen=127.0.0.1:0", "-store=s3", "-bucket=" + e.bucket,
		"-signing-key-dir=" + keyDir, "-token-key-dir=" + tokenKeyDir, "-cache-dir=" + cacheDir, "-trusted-key-ids=" + strings.Join(trustedIDs(e.T), ","),
		"-s3-endpoint=" + endpoint, "-s3-path-style",
	}, slices.Concat(e.seed.flags, flags)...)
	if e.seed.reviewed() {
		args = append(args, "-review-markers-file="+e.seed.markers)
	}
	p := e.spawn(point, args...)
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		b, err := os.ReadFile(p.log)
		if err != nil {
			e.Fatal(err)
		}
		for line := range bytes.Lines(b) {
			var l struct{ Msg, Addr string }
			if json.Unmarshal(line, &l, json.MatchCaseInsensitiveNames(true)) == nil && l.Msg == "serving" {
				return p, l.Addr
			}
		}
	}
	e.Fatal("margit-store doesn't serve")
	return nil, ""
}

// keepLog writes the store requests of every process, ordered by their start,
// to a failed test's artifacts, which go test -artifacts keeps.
func (e *crashEnv) keepLog() {
	if !e.Failed() {
		return
	}
	type request struct {
		Process string
		faultproxy.Request
	}
	var log []request
	e.proxiesMu.Lock()
	defer e.proxiesMu.Unlock()
	for name, p := range e.proxies {
		for _, r := range p.Log() {
			log = append(log, request{name, r})
		}
	}
	slices.SortFunc(log, func(a, b request) int { return a.Start.Compare(b.Start) })
	b, err := json.Marshal(log)
	if err == nil {
		err = os.WriteFile(filepath.Join(e.ArtifactDir(), "requests.json"), b, 0o600)
	}
	if err != nil {
		e.Logf("keep the requests: %v", err)
	}
}

// kill kills the process and every descendant, as the exit of a container
// does. git runs in process groups of its own, so it outlives its parent.
func (p *process) kill(t *testing.T) {
	t.Helper()
	select {
	case <-p.done:
		return
	default:
	}

	// A stopped process starts no more children while they are listed.
	_ = syscall.Kill(p.pid, syscall.SIGSTOP)
	out, err := exec.Command("ps", "-axo", "pid=,ppid=").Output() //nolint:noctx // It must run after the test's context ended too.
	if err != nil {
		t.Errorf("ps: %v", err)
	}
	children := map[int][]int{}
	for line := range strings.Lines(string(out)) {
		var pid, parent int
		if _, err := fmt.Sscan(line, &pid, &parent); err == nil {
			children[parent] = append(children[parent], pid)
		}
	}
	tree := []int{p.pid}
	for i := 0; i < len(tree); i++ {
		tree = append(tree, children[tree[i]]...)
	}
	for _, pid := range tree {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	<-p.done
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if !slices.ContainsFunc(tree[1:], func(pid int) bool { return syscall.Kill(pid, 0) == nil }) {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("descendants of %d still run", p.pid)
			return
		}
	}
}

// hold returns r with a fault that holds the request, and tells the test. With
// applied set, the store applies it first.
func (e *crashEnv) hold(r faultproxy.Rule, applied bool) faultproxy.Rule {
	r.Times = 1
	r.Fault = faultproxy.Delay(time.Hour)
	if applied {
		r.Fault = faultproxy.DelayReply(time.Hour)
	}
	r.Held = func() { e.held <- struct{}{} }
	return r
}

// crashDuring runs op against the child and kills the child once it is held and
// settled.
func (e *crashEnv) crashDuring(op func()) {
	e.Helper()
	if e.point != "" {
		if err := os.Mkdir(filepath.Dir(e.heldFile), 0o700); err != nil {
			e.Fatal(err)
		}
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		op()
	}()
	held := false
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(5 * time.Millisecond) {
		select {
		case <-e.held:
			held = true
		case <-ended:
			e.Fatal("the operation ended without reaching the crash point")
		default:
			if _, err := os.Stat(e.heldFile); err == nil {
				held = true
			}
		}
		if held && (e.settled == nil || e.settled()) {
			break
		}
		if time.Now().After(deadline) {
			e.Fatal("the crash point wasn't reached in a minute")
		}
	}
	e.child.kill(e.T)
	<-ended
}

// clone mirrors the repository from addr and checks it with checkRepo.
func (e *crashEnv) clone(addr, want string) {
	e.Helper()
	dir := e.TempDir()
	mustGit(e.T, dir, "clone", "-q", "--mirror", e.seed.url(addr), "clone")
	e.checkRepo(addr, filepath.Join(dir, "clone"), want)
}

// checkRepo checks that the repository in gitDir, which came from from, has
// every object, main at want, and exactly the refs and the default branch of the
// manifest.
func (e *crashEnv) checkRepo(from, gitDir, want string) {
	e.Helper()
	mustGit(e.T, gitDir, "fsck", "--full")
	if got := mustGit(e.T, gitDir, "rev-parse", "refs/heads/main"); got != want {
		e.Fatalf("%s has main at %s, want %s", from, got, want)
	}
	got, refs := map[string]string{}, map[string]string{}
	for line := range strings.Lines(mustGit(e.T, gitDir, "for-each-ref", "--format=%(refname) %(objectname)")) {
		name, oid, _ := strings.Cut(strings.TrimSpace(line), " ")
		got[name] = oid
	}
	m := e.manifest().Manifest
	if head := mustGit(e.T, gitDir, "symbolic-ref", "HEAD"); head != string(m.GetDefaultBranch()) {
		e.Fatalf("%s has HEAD at %s, want %s", from, head, m.GetDefaultBranch())
	}
	for _, r := range m.GetRefs() {
		refs[string(r.GetName())] = r.GetOid()
	}
	if !maps.Equal(got, refs) {
		e.Fatalf("%s has %d refs that differ from the %d in the manifest, with rival at %q, want %q", from, len(got), len(refs), got["refs/heads/rival"], refs["refs/heads/rival"])
	}
}

func (e *crashEnv) manifest() manifest.Snapshot {
	e.Helper()
	snap, err := manifest.Read(e.Context(), e.store, e.seed.repoID)
	if err != nil {
		e.Fatal(err)
	}
	return snap
}

// ref returns the object a branch is at in the manifest, or nothing.
func (e *crashEnv) ref(branch string) string {
	e.Helper()
	for _, r := range e.manifest().Manifest.GetRefs() {
		if string(r.GetName()) == "refs/heads/"+branch {
			return r.GetOid()
		}
	}
	return ""
}

// checkRival checks that the rival push of oid is in the manifest. A clone and
// its fsck show that its objects are there.
func (e *crashEnv) checkRival(oid string) {
	e.Helper()
	if got := e.ref("rival"); got != oid {
		e.Fatalf("the manifest has rival at %q, want %s", got, oid)
	}
}

// verify checks that main is at want, that the log has each seq up to the
// manifest's once, and that everything the manifest and the chain name exists
// and matches its descriptor. Replaced packs may be gone. The manifest must be
// one that a pod accepts, and a review index must match the log.
func (e *crashEnv) verify(want string) {
	e.Helper()
	snap, err := guardFor(e.store, e.seed.signer).Read(e.Context(), e.seed.repoID)
	if err != nil {
		e.Fatal(err)
	}
	m := snap.Manifest
	if main := e.ref("main"); main != want {
		e.Fatalf("the manifest has main at %q, want %s", main, want)
	}
	entries := m.GetEntries()
	for ref := m.GetCheckpoint(); ref != nil; {
		c, err := checkpoint.Read(e.Context(), e.store, e.seed.repoID, ref)
		if err != nil {
			e.Fatalf("checkpoint: %v", err)
		}
		entries = append(slices.Clone(c.GetEntries()), entries...)
		ref = c.GetPrevious()
	}
	if uint64(len(entries)) != m.GetSeq() {
		e.Fatalf("the log has %d entries at seq %d", len(entries), m.GetSeq())
	}
	v := signing.NewVerifier(e.store, trustedIDs(e.T), nil)
	log := make([]*margitv1.Entry, len(entries))
	for i, ref := range entries {
		_, entry, err := wal.Read(e.Context(), e.store, v, e.seed.repoID, ref)
		if err != nil {
			e.Fatalf("entry: %v", err)
		}
		if entry.GetSeq() != uint64(i)+1 {
			e.Fatalf("entry %d of the log has seq %d", i+1, entry.GetSeq())
		}
		log[i] = entry
	}
	e.checkPolicy(m, log)
	e.checkIndex(m, entries, log)
	for _, p := range m.GetPacks() {
		for _, ref := range []*margitv1.ObjectRef{p.GetData(), p.GetIndex()} {
			b := getObject(e.T, e.store, ref.GetKey())
			if sum := sha512.Sum384(b); uint64(len(b)) != ref.GetSize() || !bytes.Equal(sum[:], ref.GetSha384()) {
				e.Fatalf("%s doesn't match its descriptor", ref.GetKey())
			}
		}
	}
}

// checkPolicy checks that m has the ref policy of the seed with its revision, and that
// the log ends with it. Each change must replace the policy before it, and its entry and
// every later one up to the next change must sign its hash. Without a policy in the
// seed, m must have none and no entry may sign one.
func (e *crashEnv) checkPolicy(m *margitv1.Manifest, log []*margitv1.Entry) {
	e.Helper()
	if !proto.Equal(m.GetRefPolicy(), e.seed.policy) {
		e.Fatalf("the manifest has ref policy %v, want %v", m.GetRefPolicy(), e.seed.policy)
	}
	var last *margitv1.RefPolicy
	var want []byte
	for _, entry := range log {
		if set := entry.GetSetRefPolicy(); set != nil {
			if !proto.Equal(set.GetOld(), last) {
				e.Fatalf("entry %d replaces ref policy %v, want %v", entry.GetSeq(), set.GetOld(), last)
			}
			last = set.GetNew()
			var err error
			if want, err = wal.RefPolicyHash(last); err != nil {
				e.Fatal(err)
			}
		}
		if got := entry.GetRefPolicySha384(); !bytes.Equal(got, want) {
			e.Fatalf("entry %d signs ref policy hash %x, want %x", entry.GetSeq(), got, want)
		}
	}
	if !proto.Equal(last, e.seed.policy) {
		e.Fatalf("the log ends with ref policy %v, want %v", last, e.seed.policy)
	}
}

// checkIndex checks that m has version 3, or 4 with a ref policy, and a review
// index that is complete and holds the records that the entries of the log imply,
// and no others. refs names the entries. Without review state in the seed, m must have
// version 2 and none.
func (e *crashEnv) checkIndex(m *margitv1.Manifest, refs []*margitv1.ObjectRef, log []*margitv1.Entry) {
	e.Helper()
	r := m.GetReview()
	if !e.seed.reviewed() {
		if m.GetSchemaVersion() != manifest.SchemaVersion || r != nil {
			e.Fatalf("the manifest has version %d and review state %v, want version %d and none", m.GetSchemaVersion(), r, manifest.SchemaVersion)
		}
		return
	}
	version := uint32(manifest.ReviewSchemaVersion)
	if e.seed.policy != nil {
		version = manifest.RefPolicySchemaVersion
	}
	if m.GetSchemaVersion() != version || r.GetMarker() != crashMarker || r.GetThroughSeq() != m.GetSeq() {
		e.Fatalf("the manifest has version %d and review state %v at seq %d, want version %d and a complete index", m.GetSchemaVersion(), r, m.GetSeq(), version)
	}
	key := func(k []byte, err error) string {
		e.Helper()
		if err != nil {
			e.Fatal(err)
		}
		return string(k)
	}

	// No push deletes a ref, so only the first one that reaches a commit
	// introduces it.
	reaches := map[string][]string{e.seed.next: {e.seed.next}, e.seed.last: {e.seed.next, e.seed.last}}
	want, moved, introduced, enabled := map[string]uint64{}, map[string]bool{}, map[string]bool{}, false
	values := map[string]proto.Message{}
	register := func(k string, seq uint64, value proto.Message) {
		e.Helper()
		if _, ok := want[k]; ok {
			e.Fatalf("the log records %q twice", k)
		}
		want[k], values[k] = seq, value
	}
	for i, entry := range log {
		account := entry.GetActorAccountId()

		// A later approval or withdrawal replaces the record of an earlier one, but
		// every operation has a receipt of its own.
		if a := entry.GetApprove(); a != nil {
			k := key(reviewindex.ApprovalKey(a.GetPullRequestId(), a.GetVersionId(), account))
			want[k], values[k] = entry.GetSeq(), a.GetApproval()
			register(key(reviewindex.AccountOperationKey(account, a.GetOperationId())), entry.GetSeq(), &margitv1.ReviewOperation{
				Outcome: margitv1.ReviewOutcome_REVIEW_OUTCOME_COMMITTED, EntryKey: refs[i].GetKey(),
				Approve: &margitv1.ApproveOperation{
					RequestDigest: a.GetRequestDigest(), PullRequestId: a.GetPullRequestId(), VersionId: a.GetVersionId(), Approval: a.GetApproval(),
				},
			})
		}
		if w := entry.GetWithdraw(); w != nil {
			k := key(reviewindex.WithdrawalKey(w.GetPullRequestId(), w.GetVersionId(), w.GetReviewerAccountId()))
			want[k], values[k] = entry.GetSeq(), w.GetWithdrawal()
			register(key(reviewindex.AccountOperationKey(account, w.GetOperationId())), entry.GetSeq(), &margitv1.ReviewOperation{
				Outcome: margitv1.ReviewOutcome_REVIEW_OUTCOME_COMMITTED, EntryKey: refs[i].GetKey(),
				Withdraw: &margitv1.WithdrawOperation{
					RequestDigest: w.GetRequestDigest(), PullRequestId: w.GetPullRequestId(), VersionId: w.GetVersionId(),
					ReviewerAccountId: w.GetReviewerAccountId(), Withdrawal: w.GetWithdrawal(),
				},
			})
		}

		// A later report replaces the result of an earlier one. Reports have no receipt.
		if c := entry.GetReportCheck(); c != nil {
			k := key(reviewindex.CheckResultKey(c.GetCommit(), c.GetResult().GetContext(), c.GetResult().GetReporterSubject()))
			want[k], values[k] = entry.GetSeq(), c.GetResult()
		}

		// A merge and its cancellation have the same key. The updates below give the
		// ref record of a merge.
		binding, outcome := entry.GetPush().GetMerge(), margitv1.ReviewOutcome_REVIEW_OUTCOME_COMMITTED
		if c := entry.GetCancelMerge(); c != nil {
			binding, outcome = c.GetMerge(), margitv1.ReviewOutcome_REVIEW_OUTCOME_CANCELLED //nolint:misspell // the spelling of ADR 0087
		}
		if binding != nil {
			register(key(reviewindex.ForgeOperationKey(binding.GetForgeClientId(), binding.GetOperationId())), entry.GetSeq(), &margitv1.ReviewOperation{
				Outcome: outcome, EntryKey: refs[i].GetKey(), Merge: binding,
			})
		}

		// The record of a pull request has no seq.
		if r := entry.GetRegisterPullRequest(); r != nil {
			register(key(reviewindex.PullRequestKey(r.GetPullRequestId())), 0, r.GetPullRequest())
			register(key(reviewindex.VersionKey(r.GetPullRequestId(), r.GetPullRequest().GetFirstVersionId())), entry.GetSeq(), r.GetFirstVersion())
		}
		if r := entry.GetRegisterVersion(); r != nil {
			register(key(reviewindex.VersionKey(r.GetPullRequestId(), r.GetVersionId())), entry.GetSeq(), r.GetVersion())
		}
		for _, u := range entry.GetPush().GetUpdates() {
			ref := key(reviewindex.RefKey(u.GetRef()))
			moved[ref] = true
			if !enabled {
				continue
			}
			want[ref] = entry.GetSeq()
			for _, c := range reaches[u.GetNewOid()] {
				if !introduced[c] {
					introduced[c] = true
					want[key(reviewindex.IntroducerKey(c, cmp.Or(account, reviewindex.Unattributed)))] = entry.GetSeq()
				}
			}
		}
		if entry.GetEnableReview() != nil {
			enabled = true
			for ref := range moved {
				want[ref] = entry.GetSeq()
			}
		}
	}

	// Walk checks every node against its reference, which the decoders don't.
	if err := reviewindex.Walk(e.Context(), e.store, reviewindex.Tree{RepoID: e.seed.repoID, ManifestVersion: m.GetSchemaVersion(), Review: r}, func(string) error { return nil }); err != nil {
		e.Fatalf("review index: %v", err)
	}
	got, records := map[string]uint64{}, map[string]reviewindex.Record{}
	var collect func(n *reviewindex.Node, err error)
	collect = func(n *reviewindex.Node, err error) {
		if err != nil {
			e.Fatalf("review index: %v", err)
		}
		for _, rec := range n.Records {
			got[string(rec.Key)], records[string(rec.Key)] = rec.Seq, rec
		}
		for i, c := range n.Children {
			collect(n.DecodeChild(i, getObject(e.T, e.store, c.GetNode().GetKey())))
		}
	}
	collect(reviewindex.DecodeRoot(getObject(e.T, e.store, r.GetRoot().GetKey()), e.seed.repoID))
	if !maps.Equal(got, want) {
		e.Fatalf("the review index has %d records that differ from the %d that the log implies", len(got), len(want))
	}
	for k, value := range values {
		var rec proto.Message
		var err error
		switch value.(type) {
		case *margitv1.ReviewPullRequest:
			rec, err = reviewindex.DecodePullRequest(records[k])
		case *margitv1.ReviewVersion:
			rec, err = reviewindex.DecodeVersion(records[k])
		case *margitv1.ReviewApproval:
			rec, err = reviewindex.DecodeApproval(records[k])
		case *margitv1.ReviewWithdrawal:
			rec, err = reviewindex.DecodeWithdrawal(records[k])
		case *margitv1.ReviewCheckResult:
			rec, err = reviewindex.DecodeCheckResult(records[k])
		default:
			rec, err = reviewindex.DecodeOperation(e.seed.repoID, records[k])
		}
		if err != nil || !proto.Equal(rec, value) {
			e.Fatalf("the review index has %v for %q, %v, and the signed entry has %v", rec, k, err, value)
		}
	}
}

// checkCache reconciles a copy of the killed pod's cache and checks it with
// checkRepo. serve empties its cache at startup, so only a cache opened
// without that shows that reconcile trusts no partial file.
func (e *crashEnv) checkCache(want string) {
	e.Helper()
	dir := e.TempDir()
	name := e.seed.repoID + ".git"
	if err := os.CopyFS(filepath.Join(dir, name), os.DirFS(filepath.Join(e.cacheDir, name))); err != nil {
		e.Fatal(err)
	}
	c := cache.New(dir, e.store, guardFor(e.store, e.seed.signer), cache.Options{})
	if err := c.Read(e.Context(), e.seed.repoID, e.manifest(), func(_ context.Context, gitDir string, _ manifest.Snapshot) error {
		e.checkRepo("the killed process's cache", gitDir, want)
		return nil
	}); err != nil {
		e.Fatalf("reconcile the killed process's cache: %v", err)
	}
}

// recover checks the bucket and the second pod with main expected at want. It
// then starts a pod on the killed process's cache directory and pushes to it.
func (e *crashEnv) recover(want string) {
	e.Helper()
	e.verify(want)
	e.clone(e.second, want)
	e.point = ""
	e.start()
	e.resume(want)
}

// resume checks that the restarted pod serves main at want and enforces the ref
// policy, if any, and pushes to it.
func (e *crashEnv) resume(want string) {
	e.Helper()
	e.clone(e.addr, want)
	if e.seed.policy != nil {
		before := e.manifest().Version
		out, err := git(e.T, e.seed.work, "push", e.seed.url(e.addr), e.seed.base+":refs/heads/release")
		if err == nil || !strings.Contains(string(out), "moves only through a merge") {
			e.Fatalf("push to a branch that needs a merge: %v, want a refusal by the ref policy\n%s", err, redact(string(out)))
		}
		if e.manifest().Version != before {
			e.Fatal("the push that the ref policy refused changed the manifest")
		}
	}
	mustGit(e.T, e.seed.work, "push", "-q", e.seed.url(e.addr), e.seed.last+":refs/heads/main")
	e.verify(e.seed.last)
	e.clone(e.second, e.seed.last)
}

// checkAnonymous checks that the pod at addr serves the repository without
// credentials if it is public, and answers 401 if it isn't.
func (e *crashEnv) checkAnonymous(addr string, public bool) {
	e.Helper()
	url, want := "http://"+addr+"/acme/widgets.git", http.StatusUnauthorized
	if public {
		want = http.StatusOK
	}
	req, err := http.NewRequestWithContext(e.Context(), http.MethodGet, url+"/info/refs?service=git-upload-pack", nil)
	if err != nil {
		e.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != want {
		e.Fatalf("anonymous read from %s = %d, want %d", addr, resp.StatusCode, want)
	}
	if public {
		mustGit(e.T, e.seed.work, "ls-remote", url)
	}
}

// nodeLevel returns the level of an encoded review node, 0 for a leaf.
func nodeLevel(b []byte) (uint64, error) {
	var n margitv1.ReviewNode
	err := proto.Unmarshal(b, &n)
	return n.GetLevel(), err
}

// newNodes returns the sorted levels of the review nodes that aren't in the seed.
func (e *crashEnv) newNodes() []uint64 {
	e.Helper()
	var levels []uint64
	for k := range e.keys() {
		if e.seed.objects[k] != nil || !strings.HasPrefix(k, "repos/"+e.seed.repoID+"/review/") {
			continue
		}
		level, err := nodeLevel(getObject(e.T, e.store, k))
		if err != nil {
			e.Fatalf("%s: %v", k, err)
		}
		levels = append(levels, level)
	}
	slices.Sort(levels)
	return levels
}

// The store requests of a push.
var (
	packPut     = faultproxy.Rule{Op: faultproxy.OpPut, Key: "repos/*/packs/*.pack"}
	idxPut      = faultproxy.Rule{Op: faultproxy.OpPut, Key: "repos/*/packs/*.idx"}
	nodePut     = faultproxy.Rule{Op: faultproxy.OpPut, Key: "repos/*/review/*"}
	entryPut    = faultproxy.Rule{Op: faultproxy.OpPut, Key: "repos/*/wal/*"}
	manifestCAS = faultproxy.Rule{Op: faultproxy.OpPut, Key: "repos/*/manifest", Cond: faultproxy.CondIfMatch}
	manifestGet = faultproxy.Rule{Op: faultproxy.OpGet, Key: "repos/*/manifest"}
)

// checkpointPut is the store request of a compaction that no push sends.
var checkpointPut = faultproxy.Rule{Op: faultproxy.OpPut, Key: "repos/*/checkpoints/*"}

// nodePutAt returns nodePut for the nodes at level only, 0 for a leaf.
func nodePutAt(level uint64) faultproxy.Rule {
	r := nodePut
	r.Body = func(b []byte) bool {
		got, err := nodeLevel(b)
		return err == nil && got == level
	}
	return r
}

// skip returns r without its first n matches.
func skip(r faultproxy.Rule, n int) faultproxy.Rule {
	r.Skip = n
	return r
}

// rival pushes another ref at oid through the second pod while the child's first
// CAS waits, so the child loses that CAS. The child's cache lacks the pack of that
// push.
func (e *crashEnv) rival(oid string) faultproxy.Rule {
	r := manifestCAS
	r.Times, r.Fault = 1, faultproxy.Delay(0)
	r.Held = func() {
		if out, err := git(e.T, e.seed.work, "push", "-q", e.seed.url(e.second), oid+":refs/heads/rival"); err != nil {
			e.Errorf("rival push: %v\n%s", err, out)
		}
	}
	return r
}

// TestCrash kills a process at every point of docs/adr/0059-crash-failpoints.md,
// and around the writes of a settings change, a registration, an approval, a
// withdrawal, a merge and its cancellation, a policy change, and of review enable, and
// checks that readers see a whole state and that a restart recovers.
// It also restores manifests with review state, which ends review, and lets a merge
// that was sent before a restore of only the forge database land after it.
// Last, it lets a policy change race a merge.
func TestCrash(t *testing.T) {
	isolate(t)
	seed := newCrashSeed(t)
	crashPush(t, seed)
	crashReconcile(t, seed)
	crashCompact(t, seed)
	crashGC(t, seed)
	crashAbandoned(t, seed)
	crashEnable(t, seed)

	reviewed := seed.review(t)
	protected := reviewed.withPolicy(t)
	for _, s := range []*crashSeed{reviewed, protected} {
		crashPush(t, s)
		crashLostReply(t, s)
		crashSettings(t, s)
		crashCompact(t, s)
		crashCompactLostReply(t, s)
		crashObserve(t, s)
		crashReviewNodes(t, s)
		crashRetire(t, s)
		crashReviewRestore(t, s)
		crashRegister(t, s)
	}

	// A decision doesn't read the ref policy, so one seed keeps the suite short.
	crashDecide(t, protected)
	restoreDecide(t, protected)

	// A merge does, and the rule of its target makes it count approvals.
	crashMerge(t, protected)
	restoreMerge(t, protected)
	racePolicy(t, protected)
	crashPolicy(t, protected)
}

// crashPush kills a pod around every store request of a push, and at each step
// between the commit and the end of the request. With review state, it leaves
// out the steps after the commit.
func crashPush(t *testing.T, seed *crashSeed) {
	t.Helper()
	type point struct {
		name string

		// rules are added before the push, and hit is a failpoint to use instead.
		rules func(e *crashEnv) []faultproxy.Rule
		hit   string

		// landed says that the push is in the manifest, and rival that another
		// push is.
		landed, rival bool

		// nodes has the levels of the review nodes that the store has got since
		// the seed when the child stops at one, and orphans how many entries the
		// child uploaded before that.
		nodes   []uint64
		orphans int
	}

	writes := map[string]faultproxy.Rule{"pack": packPut, "index": idxPut, "entry": entryPut, "manifest": manifestCAS}
	points := []point{
		{name: "read-back", landed: true, rules: func(e *crashEnv) []faultproxy.Rule {
			lost := manifestCAS
			lost.Times, lost.Fault = 1, faultproxy.DropResponse()

			// The first manifest read after the entry upload is the read-back.
			after := entryPut
			after.Times, after.Fault = 1, faultproxy.DelayReply(0)
			after.Held = func() { e.proxy.Add(e.hold(manifestGet, true)) }
			return []faultproxy.Rule{lost, after}
		}},
	}
	if !seed.reviewed() {
		points = append(points,
			point{name: "committed", hit: "push-committed", landed: true},
			point{name: "received", hit: "push-received", landed: true},
		)
	}
	for _, applied := range []bool{false, true} {
		when := map[bool]string{false: "before ", true: "after "}[applied]
		for name, r := range writes {
			points = append(points, point{name: when + name, landed: applied && name == "manifest", rules: func(e *crashEnv) []faultproxy.Rule {
				return []faultproxy.Rule{e.hold(r, applied)}
			}})
		}
		points = append(points,
			point{name: when + "resent manifest", landed: applied, rules: func(e *crashEnv) []faultproxy.Rule {
				throttled := manifestCAS
				throttled.Times, throttled.Fault = 1, faultproxy.Fail(http.StatusServiceUnavailable, "SlowDown")
				return []faultproxy.Rule{throttled, e.hold(manifestCAS, applied)}
			}},
			point{name: when + "retried entry", rival: true, rules: func(e *crashEnv) []faultproxy.Rule {
				return []faultproxy.Rule{e.rival(seed.last), e.hold(skip(entryPut, 1), applied)}
			}},
			point{name: when + "retried manifest", landed: applied, rival: true, rules: func(e *crashEnv) []faultproxy.Rule {
				return []faultproxy.Rule{e.rival(seed.last), e.hold(manifestCAS, applied)}
			}},
		)
		if seed.reviewed() {
			// An attempt uploads a leaf and the root concurrently. The other one
			// must land before the kill, so the store always has the same nodes.
			for level, node := range []string{"leaf", "root"} {
				nodes := []uint64{0, 1}
				if !applied {
					nodes = []uint64{1 - uint64(level)}
				}
				hold := func(e *crashEnv) faultproxy.Rule { return e.hold(nodePutAt(uint64(level)), applied) }

				// The first attempt and the rival each stored a leaf and a root.
				retried := slices.Sorted(slices.Values(append([]uint64{0, 0, 1, 1}, nodes...)))
				points = append(points,
					point{name: when + node, nodes: nodes, rules: func(e *crashEnv) []faultproxy.Rule {
						return []faultproxy.Rule{hold(e)}
					}},

					// The hold starts once the rival has won, so it skips the nodes of
					// the first attempt.
					point{name: when + "retried " + node, nodes: retried, orphans: 1, rival: true, rules: func(e *crashEnv) []faultproxy.Rule {
						r := e.rival(seed.last)
						push := r.Held
						r.Held = func() { push(); e.proxy.Add(hold(e)) }
						return []faultproxy.Rule{r}
					}},
				)
			}
		}
	}
	for _, p := range points {
		t.Run(seed.name("push "+p.name), func(t *testing.T) {
			t.Parallel()
			e := newCrashEnv(t, seed, p.hit)
			e.startFilled()
			before := e.manifest()
			if p.rules != nil {
				for _, r := range p.rules(e) {
					e.proxy.Add(r)
				}
			}
			if p.nodes != nil {
				e.settled = func() bool { return len(e.newNodes()) >= len(p.nodes) }
			}
			e.crashDuring(func() {
				_, _ = git(t, seed.work, "push", "-q", seed.url(e.addr), seed.next+":refs/heads/main")
			})

			want, seq := seed.base, before.Manifest.GetSeq()
			if p.landed {
				want = seed.next
				seq++
			}
			if p.rival {
				seq++
				e.checkRival(seed.last)
			}
			after := e.manifest()
			if got := after.Manifest.GetSeq(); got != seq {
				t.Fatalf("seq is %d after the crash, want %d", got, seq)
			}
			if p.nodes != nil {
				if got := e.newNodes(); !slices.Equal(got, p.nodes) {
					t.Fatalf("the store has new nodes at levels %v, want %v", got, p.nodes)
				}
				stored := 0
				for k := range e.keys() {
					if strings.HasPrefix(k, "repos/"+seed.repoID+"/wal/") {
						stored++
					}
				}
				if got := stored - len(after.Manifest.GetEntries()); got != p.orphans {
					t.Fatalf("%d entries are stored that the manifest doesn't name, want %d before every node is stored", got, p.orphans)
				}
			}
			if !p.landed && !p.rival && after.Version != before.Version {
				t.Fatal("the manifest changed without a commit")
			}
			e.checkCache(want)
			e.recover(want)
			if p.rival {
				e.checkRival(seed.last)
			}
		})
	}
}

// lostReply returns the child's request whose reply the proxy lost, and the
// requests after it. The child must not have sent any object twice, because a
// resend can get a 412 from the write that landed, and must not have deleted any.
func (e *crashEnv) lostReply() (faultproxy.Request, []faultproxy.Request) {
	e.Helper()
	log := e.proxy.Log()
	lost := slices.IndexFunc(log, func(r faultproxy.Request) bool { return r.StoreStatus/100 == 2 && r.ClientStatus == 0 })
	if lost < 0 {
		e.Fatal("no reply was lost")
	}
	sent := map[string]bool{}
	for _, r := range log {
		if !strings.HasPrefix(r.Key, "repos/") {
			continue
		}
		if r.Op == faultproxy.OpDelete {
			e.Fatalf("the child deleted %s", r.Key)
		}
		if r.Op != faultproxy.OpPut {
			continue
		}
		if sent[r.Key] {
			e.Fatalf("the child sent %s twice", r.Key)
		}
		sent[r.Key] = true
	}
	return log[lost], log[lost+1:]
}

// checkLostReply checks what the pod did after a commit lost a reply. If the
// commit landed, the pod read the manifest back. If not, it sent no later step.
func (e *crashEnv) checkLostReply(landed bool) {
	e.Helper()
	lost, rest := e.lostReply()
	if landed {
		if !slices.ContainsFunc(rest, func(r faultproxy.Request) bool {
			return r.Op == faultproxy.OpGet && r.Key == manifest.Key(e.seed.repoID)
		}) {
			e.Fatal("the pod didn't read the manifest back")
		}
		return
	}
	nodes := "repos/" + e.seed.repoID + "/review/"
	for _, r := range rest {
		// The nodes of an attempt are uploaded concurrently, so others can follow
		// a lost one.
		if strings.HasPrefix(lost.Key, nodes) && strings.HasPrefix(r.Key, nodes) {
			continue
		}
		if r.Op == faultproxy.OpPut && strings.HasPrefix(r.Key, "repos/") {
			e.Fatalf("the pod sent %s after the lost reply", r.Key)
		}
	}
}

// crashLostReply loses the reply to each upload or to the manifest CAS of a
// push. Only the CAS is resolved by reading the manifest back. Any other lost
// reply refuses the push. The same pod then takes the push again, before the test
// kills it.
func crashLostReply(t *testing.T, seed *crashSeed) {
	t.Helper()
	for name, r := range map[string]faultproxy.Rule{
		"pack": packPut, "index": idxPut, "leaf": nodePutAt(0), "root": nodePutAt(1), "entry": entryPut, "manifest": manifestCAS,
	} {
		t.Run(seed.name("push lost "+name+" reply"), func(t *testing.T) {
			t.Parallel()
			e := newCrashEnv(t, seed, "")
			e.startFilled()
			before := e.manifest()
			r.Times, r.Fault = 1, faultproxy.DropResponse()
			e.proxy.Add(r)
			out, err := git(t, seed.work, "push", "-q", seed.url(e.addr), seed.next+":refs/heads/main")

			want, landed := seed.base, name == "manifest"
			if landed {
				want = seed.next
			}
			e.checkLostReply(landed)
			if (err == nil) != landed {
				t.Fatalf("push: %v, want success %t\n%s", err, landed, out)
			}
			if !landed && e.manifest().Version != before.Version {
				t.Fatal("the refused push changed the manifest")
			}
			e.verify(want)
			e.clone(e.addr, want)

			// It changes nothing if the first push landed.
			mustGit(t, seed.work, "push", "-q", seed.url(e.addr), seed.next+":refs/heads/main")
			if got, want := e.manifest().Manifest.GetSeq(), before.Manifest.GetSeq()+1; got != want {
				t.Fatalf("seq is %d after the second push, want %d", got, want)
			}
			e.child.kill(t)
			e.checkCache(seed.next)
			e.recover(seed.next)
		})
	}
}

// crashSettings kills a pod before and after the store applied the entry and the
// manifest CAS of a settings change, or loses the reply to one of them and lets the
// pod take the change again. The change uploads no review node and keeps the root
// of the index.
func crashSettings(t *testing.T, seed *crashSeed) {
	t.Helper()
	settings := map[string]struct {
		body  string
		apply func(m *margitv1.Manifest)

		// entry has the body that the WAL entry must have.
		entry *margitv1.Entry
	}{
		"default branch": {
			body:  `{"default_branch": "refs/heads/topic"}`,
			apply: func(m *margitv1.Manifest) { m.DefaultBranch = []byte("refs/heads/topic") },
			entry: &margitv1.Entry{Body: &margitv1.Entry_SetDefaultBranch{SetDefaultBranch: &margitv1.SetDefaultBranch{
				Old: []byte("refs/heads/main"), New: []byte("refs/heads/topic"),
			}}},
		},

		// The seed never set a visibility, which an entry records as private.
		"visibility": {
			body:  `{"visibility": "public"}`,
			apply: func(m *margitv1.Manifest) { m.Visibility = margitv1.Visibility_VISIBILITY_PUBLIC },
			entry: &margitv1.Entry{Body: &margitv1.Entry_SetVisibility{SetVisibility: &margitv1.SetVisibility{
				Old: margitv1.Visibility_VISIBILITY_PRIVATE, New: margitv1.Visibility_VISIBILITY_PUBLIC,
			}}},
		},
	}
	points := map[string]struct {
		rule    faultproxy.Rule
		applied bool

		// lost loses the reply instead of killing the pod at the request.
		lost bool

		// uploaded is how many entries the first change leaves, and landed says
		// that the manifest names the last one.
		uploaded int
		landed   bool
	}{
		"before entry":    {rule: entryPut},
		"after entry":     {rule: entryPut, applied: true, uploaded: 1},
		"before manifest": {rule: manifestCAS, uploaded: 1},
		"after manifest":  {rule: manifestCAS, applied: true, uploaded: 1, landed: true},

		"lost entry reply":    {rule: entryPut, lost: true, uploaded: 1},
		"lost manifest reply": {rule: manifestCAS, lost: true, uploaded: 1, landed: true},
	}
	for setting, change := range settings {
		for name, p := range points {
			t.Run(seed.name("settings "+setting+" "+name), func(t *testing.T) {
				t.Parallel()
				e := newCrashEnv(t, seed, "")
				e.startFilled()
				tok := storeToken(t, e.bucket, "admin", "acme/*:admin")
				patch := func() (int, error) {
					req, err := http.NewRequestWithContext(t.Context(), http.MethodPatch, "http://"+e.addr+"/-/api/v1/repos/acme/widgets", strings.NewReader(change.body))
					if err != nil {
						return 0, err
					}
					req.Header.Set("Authorization", "Bearer "+tok)
					req.Header.Set("Content-Type", "application/json")
					resp, err := http.DefaultClient.Do(req)
					if err != nil {
						return 0, err
					}
					return resp.StatusCode, resp.Body.Close()
				}
				before, keys := e.manifest(), e.keys()

				if p.lost {
					r := p.rule
					r.Times, r.Fault = 1, faultproxy.DropResponse()
					e.proxy.Add(r)
					status, err := patch()

					// A 500 says that nothing changed, and a 503 that the outcome is
					// unknown.
					want := http.StatusInternalServerError
					if p.landed {
						want = http.StatusOK
					}
					if err != nil || status != want {
						t.Fatalf("the change after a lost reply: %d, %v, want %d", status, err, want)
					}
					e.checkLostReply(p.landed)
				} else {
					e.proxy.Add(e.hold(p.rule, p.applied))
					e.crashDuring(func() {
						// The pod answers only if it never reached the crash point.
						if status, err := patch(); err == nil {
							t.Errorf("the pod answered %d", status)
						}
					})
				}

				after := e.manifest()
				got, want := after.Manifest, proto.CloneOf(before.Manifest)
				if !p.landed && after.Version != before.Version {
					t.Fatal("the manifest changed without a commit")
				}
				uploaded := slices.DeleteFunc(slices.Sorted(maps.Keys(e.keys())), func(k string) bool { return keys[k] })
				if len(uploaded) != p.uploaded || p.uploaded == 1 && !strings.HasPrefix(uploaded[0], "repos/"+seed.repoID+"/wal/") {
					t.Fatalf("the pod uploaded %q, want %d entries and nothing else", uploaded, p.uploaded)
				}
				var ref *margitv1.ObjectRef
				if p.uploaded == 1 {
					b := getObject(t, e.store, uploaded[0])
					sum := sha512.Sum384(b)
					ref = &margitv1.ObjectRef{Key: uploaded[0], Size: uint64(len(b)), Sha384: sum[:]}
					_, entry, err := wal.Read(t.Context(), e.store, signing.NewVerifier(e.store, trustedIDs(t), nil), seed.repoID, ref)
					if err != nil {
						t.Fatalf("entry: %v", err)
					}
					if body := (&margitv1.Entry{Body: entry.GetBody()}); !proto.Equal(body, change.entry) {
						t.Fatalf("the entry has body %v, want %v", body, change.entry)
					}
				}
				if p.landed {
					change.apply(want)
					want.Seq++
					want.Review.ThroughSeq = want.GetSeq()
					want.Entries = append(want.Entries, ref)

					// Every write has its own token and checksum.
					want.WriterToken, want.Sha384 = got.GetWriterToken(), got.GetSha384()
				}
				if !proto.Equal(got, want) {
					// Without the refs, which are too many to print.
					sameRefs := slices.EqualFunc(got.GetRefs(), want.GetRefs(), func(a, b *margitv1.Ref) bool { return proto.Equal(a, b) })
					got.Refs, want.Refs = nil, nil
					t.Fatalf("the manifest after the fault is %v with the same refs %t, want %v", got, sameRefs, want)
				}
				if p.lost {
					e.checkAnonymous(e.addr, manifest.Public(want.GetVisibility()))

					// It changes nothing if the first change landed.
					if status, err := patch(); err != nil || status != http.StatusOK {
						t.Fatalf("the second change: %d, %v", status, err)
					}
					change.apply(want)
					if got, want := e.manifest().Manifest.GetSeq(), before.Manifest.GetSeq()+1; got != want {
						t.Fatalf("seq is %d after the second change, want %d", got, want)
					}
					e.child.kill(t)
				}
				e.checkCache(seed.base)
				e.verify(seed.base)

				// Each pod gets the anonymous read first, so no clone or push has
				// refreshed its state.
				public := manifest.Public(want.GetVisibility())
				e.checkAnonymous(e.second, public)
				e.clone(e.second, seed.base)
				e.start()
				e.checkAnonymous(e.addr, public)
				e.resume(seed.base)

				// The push to the restarted pod keeps the settings.
				got = e.manifest().Manifest
				if !bytes.Equal(got.GetDefaultBranch(), want.GetDefaultBranch()) || got.GetVisibility() != want.GetVisibility() {
					t.Fatalf("the manifest has default branch %s and visibility %v after a push, want %s and %v", got.GetDefaultBranch(), got.GetVisibility(), want.GetDefaultBranch(), want.GetVisibility())
				}
				for _, addr := range []string{e.second, e.addr} {
					e.checkAnonymous(addr, public)
				}
			})
		}
	}
}

// crashReconcile kills a pod around every store request and at every disk step
// of a reconcile that replaces all packs of a filled cache.
func crashReconcile(t *testing.T, seed *crashSeed) {
	t.Helper()
	reads := map[string]faultproxy.Rule{
		"lookup manifest": manifestGet,
		"entry":           {Op: faultproxy.OpGet, Key: "repos/*/wal/*"},

		// The repository lookup reads the manifest first.
		"manifest": skip(manifestGet, 1),
		"pack":     {Op: faultproxy.OpGet, Key: "repos/*/packs/*.pack"},
		"index":    {Op: faultproxy.OpGet, Key: "repos/*/packs/*.idx"},
	}
	crash := func(t *testing.T, hit string, rule *faultproxy.Rule) {
		t.Helper()
		t.Parallel()
		e := newCrashEnv(t, seed, hit)
		e.startFilled()
		_, err := compact.New(e.store, gitexectest.Runner(), t.TempDir(), time.Now).Compact(t.Context(), seed.repoID, e.manifest().Manifest.GetSeq(), true)
		if err != nil {
			t.Fatal(err)
		}
		mustGit(t, seed.work, "push", "-q", seed.url(e.second), seed.next+":refs/heads/main")
		if n := len(e.manifest().Manifest.GetPacks()); n != 2 {
			t.Fatalf("the manifest has %d packs, want the compacted one and the push's", n)
		}
		if rule != nil {
			e.proxy.Add(e.hold(*rule, true))
		}
		dir := t.TempDir()
		e.crashDuring(func() { _, _ = git(t, dir, "clone", "-q", seed.url(e.addr), "clone") })
		e.checkCache(seed.next)
		e.recover(seed.next)
	}
	for name, r := range reads {
		t.Run("reconcile "+name, func(t *testing.T) { crash(t, "", &r) })
	}
	for _, hit := range []string{
		"cache-pruned", "cache-rename-pack", "cache-rename-idx", "cache-rename-config",
		"cache-rename-packed-refs", "cache-rename-HEAD", "cache-written",
	} {
		t.Run("reconcile "+hit, func(t *testing.T) { crash(t, hit, nil) })
	}
}

func init() {
	crashCommands["crash-compact"] = crashCompactCmd
	crashCommands["crash-gc"] = crashGCCmd
	crashCommands["crash-observe"] = crashObserveCmd
}

// crashStore opens the store that args, an endpoint and a bucket, name.
func crashStore(args []string) (store, error) {
	return newStore(context.Background(), storeConfig{store: storeS3, s3Endpoint: args[0], bucket: args[1], s3PathStyle: true}, metrics.NewRegistry().Histogram("h", "h", metrics.DefBuckets, "method", "code"))
}

// crashCompactCmd compacts a repository once. serve would fold no entry in its
// first two minutes.
func crashCompactCmd(args []string) error {
	st, err := crashStore(args)
	if err != nil {
		return err
	}
	_, err = compact.New(st, gitexectest.Runner(), args[2], time.Now).Compact(context.Background(), args[3], math.MaxUint64, true)
	return err
}

// crashGCCmd runs GC once with a clock past the retention window.
func crashGCCmd(args []string) error {
	st, err := crashStore(args)
	if err != nil {
		return err
	}
	now := func() time.Time { return time.Now().Add(gc.Retention + 24*time.Hour) }
	return gc.New(st, now, slog.New(slog.NewJSONHandler(os.Stderr, nil))).Run(context.Background())
}

const crashMarker = "initial-01JF000000000000000000000M"

// crashObserveCmd runs GC once with crashMarker for a repository and a clock that
// is ahead by a duration. It reads manifests and wires observations as serve
// does.
func crashObserveCmd(args []string) error {
	st, err := crashStore(args)
	if err != nil {
		return err
	}
	signer, err := signing.LoadSigner(keyDir)
	if err != nil {
		return err
	}
	keys, err := token.LoadKeys(tokenKeyDir)
	if err != nil {
		return err
	}
	ahead, err := time.ParseDuration(args[3])
	if err != nil {
		return err
	}
	c := config{reviewMarkers: map[string]string{args[2]: crashMarker}}
	c.oidc.issueKeyID = slices.Min(slices.Collect(maps.Keys(keys)))
	now := func() time.Time { return time.Now().Add(ahead) }
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	return gc.New(st, now, log).WithObservations(reviewObservations(c, guardFor(st, signer), keys)).Run(context.Background())
}

// crashCommand kills the crash command name with args at the rules' hold.
func (e *crashEnv) crashCommand(rules []faultproxy.Rule, name string, args ...string) {
	e.Helper()
	e.proxy = e.newProxy(name)
	for _, r := range rules {
		e.proxy.Add(r)
	}
	e.child = e.spawn("", append([]string{name, e.proxy.URL(), e.bucket}, args...)...)
	e.crashDuring(func() { <-e.child.done })
}

// command runs the crash command name with args to its end.
func (e *crashEnv) command(name string, args ...string) {
	e.Helper()
	p := e.spawn("", append([]string{name, e.newProxy(name).URL(), e.bucket}, args...)...)
	<-p.done
	if p.err != nil {
		e.Fatalf("%s: %v", name, p.err)
	}
}

// crashCompact kills a compaction around every store request. It merges every
// pack and folds every entry. With review state, it leaves out the reads, which
// don't depend on it.
func crashCompact(t *testing.T, seed *crashSeed) {
	t.Helper()
	type point struct {
		name          string
		rules         func(e *crashEnv) []faultproxy.Rule
		landed, rival bool
	}
	points := []point{{name: "read-back", landed: true, rules: func(e *crashEnv) []faultproxy.Rule {
		lost := manifestCAS
		lost.Times, lost.Fault = 1, faultproxy.DropResponse()

		// The compaction reads the manifest once before its CAS.
		return []faultproxy.Rule{lost, e.hold(skip(manifestGet, 1), true)}
	}}}
	reads := map[string]faultproxy.Rule{
		"first manifest": manifestGet,
		"pack download":  {Op: faultproxy.OpGet, Key: "repos/*/packs/*.pack"},
		"index download": {Op: faultproxy.OpGet, Key: "repos/*/packs/*.idx"},
	}
	writes := map[string]faultproxy.Rule{"pack": packPut, "index": idxPut, "checkpoint": checkpointPut, "manifest": manifestCAS}
	if seed.reviewed() {
		reads = nil
	}
	for name, r := range reads {
		points = append(points, point{name: name, rules: func(e *crashEnv) []faultproxy.Rule { return []faultproxy.Rule{e.hold(r, true)} }})
	}
	for _, applied := range []bool{false, true} {
		when := map[bool]string{false: "before ", true: "after "}[applied]
		for name, r := range writes {
			points = append(points, point{name: when + name, landed: applied && name == "manifest", rules: func(e *crashEnv) []faultproxy.Rule {
				return []faultproxy.Rule{e.hold(r, applied)}
			}})
		}
		points = append(points,
			point{name: when + "resent manifest", landed: applied, rules: func(e *crashEnv) []faultproxy.Rule {
				throttled := manifestCAS
				throttled.Times, throttled.Fault = 1, faultproxy.Fail(http.StatusServiceUnavailable, "SlowDown")
				return []faultproxy.Rule{throttled, e.hold(manifestCAS, applied)}
			}},
			point{name: when + "merged manifest", landed: applied, rival: true, rules: func(e *crashEnv) []faultproxy.Rule {
				return []faultproxy.Rule{e.rival(seed.last), e.hold(manifestCAS, applied)}
			}},
		)
	}
	for _, p := range points {
		t.Run(seed.name("compact "+p.name), func(t *testing.T) {
			t.Parallel()
			e := newCrashEnv(t, seed, "")
			e.clone(e.second, seed.base)
			before := e.manifest()
			run := filepath.Join(e.cacheDir, runDir)
			if err := os.Mkdir(run, 0o700); err != nil {
				t.Fatal(err)
			}
			e.crashCommand(p.rules(e), "crash-compact", run, seed.repoID)

			after := e.manifest()
			seq := before.Manifest.GetSeq()
			if p.rival {
				seq++
				e.checkRival(seed.last)
			}
			if got := after.Manifest.GetSeq(); got != seq {
				t.Fatalf("seq is %d after the crash, want %d", got, seq)
			}
			if !p.landed && !p.rival && after.Version != before.Version {
				t.Fatal("the manifest changed without a commit")
			}
			packs := len(before.Manifest.GetPacks())
			if p.landed {
				packs = 1
			}

			// The rival's pack is newer than what the compaction merges.
			if p.rival {
				packs++
			}
			if got := after.Manifest; len(got.GetPacks()) != packs || (got.GetCheckpoint() != nil) != p.landed {
				t.Fatalf("the manifest has %d packs and checkpoint %v, want %d packs and a checkpoint %v", len(got.GetPacks()), got.GetCheckpoint(), packs, p.landed)
			}
			e.verify(seed.base)
			e.clone(e.second, seed.base)

			e.command("crash-compact", run, seed.repoID)
			if got := e.manifest().Manifest; compact.Rollup(got.GetPacks()) != nil || got.GetCheckpoint() == nil {
				t.Fatalf("the next compaction left %d packs and checkpoint %v", len(got.GetPacks()), got.GetCheckpoint())
			}
			e.recover(seed.base)
			if p.rival {
				e.checkRival(seed.last)
			}
			if left, err := filepath.Glob(filepath.Join(run, "compact-*")); err != nil || len(left) > 0 {
				t.Fatalf("the pod left %v, %v", left, err)
			}
		})
	}
}

// crashCompactLostReply loses the reply to each upload of a compaction, which
// then fails. A lost pack or index leaves the packs unmerged but still folds the
// entries, and a lost checkpoint changes nothing. The next compaction finishes.
func crashCompactLostReply(t *testing.T, seed *crashSeed) {
	t.Helper()
	for name, p := range map[string]struct {
		rule   faultproxy.Rule
		folded bool
	}{
		"pack":       {packPut, true},
		"index":      {idxPut, true},
		"checkpoint": {checkpointPut, false},
	} {
		t.Run(seed.name("compact lost "+name+" reply"), func(t *testing.T) {
			t.Parallel()
			e := newCrashEnv(t, seed, "")
			before, run := e.manifest(), t.TempDir()
			p.rule.Times, p.rule.Fault = 1, faultproxy.DropResponse()
			e.proxy = e.newProxy("crash-compact")
			e.proxy.Add(p.rule)
			e.child = e.spawn("", "crash-compact", e.proxy.URL(), e.bucket, run, seed.repoID)
			<-e.child.done
			lost, _ := e.lostReply()

			// TestMain exits with 1 when the command returns an error, and a panic
			// exits with 2.
			stderr, err := os.ReadFile(e.child.log)
			if err != nil {
				t.Fatal(err)
			}
			var exit *exec.ExitError
			if !errors.As(e.child.err, &exit) || exit.ExitCode() != 1 {
				t.Fatalf("the compaction ended with %v, want exit status 1", e.child.err)
			}
			if want := "upload " + lost.Key + ": " + objectstore.ErrUnknownOutcome.Error(); !strings.Contains(string(stderr), want) {
				t.Fatalf("the compaction didn't report %q", want)
			}
			if got := strings.Contains(string(stderr), compact.ErrRepack.Error()); got != p.folded {
				t.Fatalf("the compaction reported a failed repack %t, want %t", got, p.folded)
			}

			after := e.manifest()
			if !p.folded && after.Version != before.Version {
				t.Fatal("the failed compaction changed the manifest")
			}
			if got := after.Manifest; p.folded && (got.GetCheckpoint() == nil || len(got.GetEntries()) != 0 || len(got.GetPacks()) != len(before.Manifest.GetPacks())) {
				t.Fatalf("the manifest has checkpoint %v, %d entries and %d packs, want a fold that kept the packs", got.GetCheckpoint(), len(got.GetEntries()), len(got.GetPacks()))
			}
			if p.folded {
				c, err := checkpoint.Read(t.Context(), e.store, seed.repoID, after.Manifest.GetCheckpoint())
				if err != nil {
					t.Fatal(err)
				}
				if n := len(c.GetReplaced()); n != 0 {
					t.Fatalf("the checkpoint lists %d replaced packs after a failed repack, want none", n)
				}
			}
			e.verify(seed.base)
			e.clone(e.second, seed.base)

			e.command("crash-compact", run, seed.repoID)
			if got := e.manifest().Manifest; compact.Rollup(got.GetPacks()) != nil || got.GetCheckpoint() == nil {
				t.Fatalf("the next compaction left %d packs and checkpoint %v", len(got.GetPacks()), got.GetCheckpoint())
			}
			e.recover(seed.base)
		})
	}
}

// keys returns every key in the bucket but the maintenance lease and the
// probes, which the pods write.
func (e *crashEnv) keys() map[string]bool {
	e.Helper()
	keys := map[string]bool{}
	for o, err := range e.store.List(e.Context(), "", "") {
		if err != nil {
			e.Fatal(err)
		}
		if o.Key != maintenance.LeaseKey && !strings.HasPrefix(o.Key, "probe/") {
			keys[o.Key] = true
		}
	}
	return keys
}

// crashGC kills a GC run around its reads and deletes. The bucket holds
// replaced packs, an orphaned pack and a repository that no name claims.
func crashGC(t *testing.T, seed *crashSeed) {
	t.Helper()
	const (
		// Each of the seed's packs was replaced, and one more is orphaned.
		namedDeletes = 2 * (compact.RepackAt + 1)

		// A manifest and a pack.
		unnamedDeletes = 3
	)

	// Sorts after the seed's repository, so GC reaches it last.
	unnamed := ulid.New(time.Now().Add(time.Minute))
	type point struct {
		rule    faultproxy.Rule
		applied bool
		deleted int
	}
	points := map[string]point{}
	for name, r := range map[string]faultproxy.Rule{
		"list names":              {Op: faultproxy.OpList, Key: "names/"},
		"list repositories":       {Op: faultproxy.OpList, Key: "repos/"},
		"list named repository":   {Op: faultproxy.OpList, Key: "repos/" + seed.repoID + "/"},
		"list unnamed repository": {Op: faultproxy.OpList, Key: "repos/" + unnamed + "/"},
		"list probes":             {Op: faultproxy.OpList, Key: "probe/"},
		"claim":                   {Op: faultproxy.OpGet, Key: "names/*/*"},
		"manifest":                manifestGet,
		"checkpoint":              {Op: faultproxy.OpGet, Key: "repos/*/checkpoints/*"},
	} {
		p := point{rule: r, applied: true}
		switch name {
		case "list unnamed repository":
			p.deleted = namedDeletes
		case "list probes":
			p.deleted = namedDeletes + unnamedDeletes
		}
		points[name] = p
	}
	for name, n := range map[string]int{
		"first named": 0, "middle named": namedDeletes / 2, "last named": namedDeletes - 1,
		"first unnamed": namedDeletes, "middle unnamed": namedDeletes + 1, "last unnamed": namedDeletes + 2,
	} {
		del := faultproxy.Rule{Op: faultproxy.OpDelete, Skip: n}
		points["before "+name+" delete"] = point{rule: del, deleted: n}
		points["after "+name+" delete"] = point{rule: del, applied: true, deleted: n + 1}
	}
	for name, p := range points {
		t.Run("gc "+name, func(t *testing.T) {
			t.Parallel()
			e := newCrashEnv(t, seed, "")
			garbage := map[string]bool{}
			for _, p := range e.manifest().Manifest.GetPacks() {
				garbage[p.GetData().GetKey()], garbage[p.GetIndex().GetKey()] = true, true
			}
			e.command("crash-compact", t.TempDir(), seed.repoID)
			orphan := "repos/" + seed.repoID + "/packs/" + ulid.New(time.Now())
			for _, k := range []string{orphan + ".pack", orphan + ".idx", manifest.Key(unnamed), "repos/" + unnamed + "/packs/" + unnamed + ".pack", "repos/" + unnamed + "/packs/" + unnamed + ".idx"} {
				if _, err := e.store.Put(t.Context(), k, strings.NewReader("x"), 1, objectstore.CreateOnly()); err != nil {
					t.Fatal(err)
				}
				garbage[k] = true
			}
			before, live := e.keys(), map[string]bool{}
			for k := range before {
				if !garbage[k] {
					live[k] = true
				}
			}

			e.crashCommand([]faultproxy.Rule{e.hold(p.rule, p.applied)}, "crash-gc")
			after := e.keys()
			if got := len(before) - len(after); got != p.deleted {
				t.Fatalf("the killed run deleted %d objects, want %d", got, p.deleted)
			}
			for k := range live {
				if !after[k] {
					t.Fatalf("the killed run deleted %s", k)
				}
			}
			e.verify(seed.base)
			e.clone(e.second, seed.base)

			e.command("crash-gc")
			if got := e.keys(); !maps.Equal(got, live) {
				t.Fatalf("the next run left %q, want %q", slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(live)))
			}
			e.recover(seed.base)
		})
	}
}

// observations returns the number of observations, which must all be valid and
// record the manifest's review state.
func (e *crashEnv) observations() int {
	e.Helper()
	keys, err := token.LoadKeys(tokenKeyDir)
	if err != nil {
		e.Fatal(err)
	}
	n := 0
	for k := range e.keys() {
		id, ok := strings.CutPrefix(k, "repos/"+e.seed.repoID+"/review-observations/")
		if !ok {
			continue
		}
		r, err := token.OpenObservation(keys, e.seed.repoID, id, crashMarker, getObject(e.T, e.store, k))
		if err != nil {
			e.Fatalf("%s: %v", k, err)
		}
		if want := e.manifest().Manifest.GetReview(); !proto.Equal(r, want) {
			e.Fatalf("%s records %v, want %v", k, r, want)
		}
		n++
	}
	return n
}

// reviewAhead makes GC judge the review nodes of the seed by the observation of the
// same run.
const reviewAhead = gc.Retention + 24*time.Hour

// crashReviewNodes kills a GC run at the requests with which it judges review
// nodes, and before and after the store applied the first, a middle and the last
// delete. The next run deletes the rest of the replaced nodes and no other.
func crashReviewNodes(t *testing.T, seed *crashSeed) {
	t.Helper()

	// The empty root that enabling review started from, its first root, and the
	// root and the leaf that the last push replaced.
	const deletes = 4
	if len(seed.replaced) != deletes {
		t.Fatalf("the commits replaced %q, want %d nodes", seed.replaced, deletes)
	}
	type point struct {
		rule    faultproxy.Rule
		applied bool
		deleted int
	}
	list := faultproxy.Rule{Op: faultproxy.OpList, Key: "repos/" + seed.repoID + "/review/"}
	node := faultproxy.Rule{Op: faultproxy.OpGet, Key: "repos/*/review/*"}
	points := map[string]point{}
	for name, r := range map[string]faultproxy.Rule{
		"observation read": {Op: faultproxy.OpGet, Key: "repos/*/review-observations/*"},
		"range listing":    list,
		"batch listing":    skip(list, 1),
		"root read":        node,
		"leaf read":        skip(node, 2),
		"second listing":   skip(list, 2),
	} {
		points[name] = point{rule: r, applied: true}
	}
	for name, n := range map[string]int{"first": 0, "middle": deletes / 2, "last": deletes - 1} {
		del := faultproxy.Rule{Op: faultproxy.OpDelete, Key: "repos/*/review/*", Skip: n}
		points["before "+name+" delete"] = point{rule: del, deleted: n}
		points["after "+name+" delete"] = point{rule: del, applied: true, deleted: n + 1}
	}
	for name, p := range points {
		t.Run(seed.name("gc review "+name), func(t *testing.T) {
			t.Parallel()
			e := newCrashEnv(t, seed, "")
			before := e.keys()
			gone := func() []string {
				after := e.keys()
				return slices.DeleteFunc(slices.Sorted(maps.Keys(before)), func(k string) bool { return after[k] })
			}
			e.crashCommand([]faultproxy.Rule{e.hold(p.rule, p.applied)}, "crash-observe", seed.repoID, reviewAhead.String())

			got := gone()
			if len(got) != p.deleted {
				t.Fatalf("the killed run deleted %q, want %d nodes", got, p.deleted)
			}
			for _, k := range got {
				if !slices.Contains(seed.replaced, k) {
					t.Fatalf("the killed run deleted %s, want only nodes in %q", k, seed.replaced)
				}
			}

			e.command("crash-observe", seed.repoID, reviewAhead.String())
			if got := gone(); !slices.Equal(got, seed.replaced) {
				t.Fatalf("after the next run %q are gone, want %q", got, seed.replaced)
			}
			if n := e.observations(); n != 0 {
				t.Fatalf("the next run left %d observations, want none", n)
			}
			e.recover(seed.base)
		})
	}
}

// crashRetire kills a GC run that has deleted the replaced review nodes, at the
// listing of the observations it can delete, and before and after the store
// applied the delete of the older one and of the one it judged by. The next run
// deletes the rest.
func crashRetire(t *testing.T, seed *crashSeed) {
	t.Helper()
	type point struct {
		rule    faultproxy.Rule
		applied bool
		left    int
	}
	list := faultproxy.Rule{Op: faultproxy.OpList, Key: "repos/" + seed.repoID + "/review-observations/"}
	del := faultproxy.Rule{Op: faultproxy.OpDelete, Key: "repos/*/review-observations/*"}
	for name, p := range map[string]point{
		// The run lists them twice before, to write one and to find the newest.
		"listing":             {skip(list, 2), true, 2},
		"before older delete": {del, false, 2},
		"after older delete":  {del, true, 1},
		"before last delete":  {skip(del, 1), false, 1},
		"after last delete":   {skip(del, 1), true, 0},
	} {
		t.Run(seed.name("gc retire "+name), func(t *testing.T) {
			t.Parallel()
			e := newCrashEnv(t, seed, "")
			e.command("crash-observe", seed.repoID, "0s")
			prefix := "repos/" + seed.repoID + "/review-observations/"
			before := e.keys()
			nodesGone := func() {
				t.Helper()
				after := e.keys()
				for k := range before {
					if want := !slices.Contains(seed.replaced, k); !strings.HasPrefix(k, prefix) && after[k] != want {
						t.Fatalf("%s exists: %t, want %t", k, after[k], want)
					}
				}
			}

			e.crashCommand([]faultproxy.Rule{e.hold(p.rule, p.applied)}, "crash-observe", seed.repoID, reviewAhead.String())
			nodesGone()
			if n := e.observations(); n != p.left {
				t.Fatalf("the killed run left %d observations, want %d", n, p.left)
			}
			if p.left == 1 {
				for k := range e.keys() {
					if before[k] && strings.HasPrefix(k, prefix) {
						t.Fatalf("the killed run left %s, want the newer observation that it judged by", k)
					}
				}
			}

			e.command("crash-observe", seed.repoID, reviewAhead.String())
			nodesGone()
			if n := e.observations(); n != 0 {
				t.Fatalf("the next run left %d observations, want none", n)
			}
			e.recover(seed.base)
		})
	}
}

// crashAbandoned kills a GC run in a repository without review state at each
// listing of the nodes that an abandoned enable left, and before and after the
// store applied each delete. The next run deletes the rest and nothing else.
func crashAbandoned(t *testing.T, seed *crashSeed) {
	t.Helper()
	const nodes = 3
	type point struct {
		rule    faultproxy.Rule
		applied bool
		deleted int
	}
	list := faultproxy.Rule{Op: faultproxy.OpList, Key: "repos/" + seed.repoID + "/review/"}
	points := map[string]point{
		"range listing":  {rule: list, applied: true},
		"batch listing":  {rule: skip(list, 1), applied: true},
		"second listing": {rule: skip(list, 2), applied: true},
	}
	for n := range nodes {
		del := faultproxy.Rule{Op: faultproxy.OpDelete, Key: "repos/*/review/*", Skip: n}
		points[fmt.Sprintf("before delete %d", n+1)] = point{rule: del, deleted: n}
		points[fmt.Sprintf("after delete %d", n+1)] = point{rule: del, applied: true, deleted: n + 1}
	}
	for name, p := range points {
		t.Run("gc abandoned "+name, func(t *testing.T) {
			t.Parallel()
			e := newCrashEnv(t, seed, "")
			before := e.keys()
			for range nodes {
				key := "repos/" + seed.repoID + "/review/" + ulid.New(time.Now())
				if _, err := e.store.Put(t.Context(), key, strings.NewReader("x"), 1, objectstore.CreateOnly()); err != nil {
					t.Fatal(err)
				}
			}
			e.crashCommand([]faultproxy.Rule{e.hold(p.rule, p.applied)}, "crash-observe", seed.repoID, reviewAhead.String())
			after := e.keys()
			if got, want := len(after)-len(before), nodes-p.deleted; got != want {
				t.Fatalf("the killed run left %d nodes, want %d", got, want)
			}
			for k := range before {
				if !after[k] {
					t.Fatalf("the killed run deleted %s", k)
				}
			}

			e.command("crash-observe", seed.repoID, reviewAhead.String())
			if got := e.keys(); !maps.Equal(got, before) {
				t.Fatalf("the next run left %q, want %q", slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(before)))
			}
			e.recover(seed.base)
		})
	}
}

// crashReviewRestore restores a node while the proxy holds a DELETE of it. The
// node stays only if the pod is stopped and the request can't land any more, as
// docs/adr/0094-review-node-retention.md requires before a restore.
func crashReviewRestore(t *testing.T, seed *crashSeed) {
	t.Helper()
	for name, drained := range map[string]bool{"drained": true, "undrained": false} {
		t.Run(seed.name("gc review restore "+name), func(t *testing.T) {
			t.Parallel()
			e := newCrashEnv(t, seed, "")
			key := seed.replaced[0]
			restore := func() {
				t.Helper()
				b := getObject(t, e.store, key)
				if err := e.store.Delete(t.Context(), key); err != nil {
					t.Fatal(err)
				}
				if _, err := e.store.Put(t.Context(), key, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
					t.Fatal(err)
				}
			}
			del := faultproxy.Rule{Op: faultproxy.OpDelete, Key: key}

			if drained {
				// The proxy drops the held request once its client is gone.
				e.crashCommand([]faultproxy.Rule{e.hold(del, false)}, "crash-observe", seed.repoID, reviewAhead.String())
				e.secondPod.kill(t)
				restore()

				// With the real time, no node is old enough to delete.
				e.command("crash-observe", seed.repoID, "0s")
				e.startSecond()
				e.recover(seed.base)
				if !e.keys()[key] {
					t.Fatalf("%s is gone after a restore with every pod stopped", key)
				}
				return
			}

			release := make(chan struct{})
			free := sync.OnceFunc(func() { close(release) })
			del.Times, del.Fault = 1, faultproxy.Delay(0)
			del.Held = func() { e.held <- struct{}{}; <-release }
			e.proxy = e.newProxy("crash-observe")

			// The proxy can't close while it holds the request.
			t.Cleanup(free)
			e.proxy.Add(del)
			e.child = e.spawn("", "crash-observe", e.proxy.URL(), e.bucket, seed.repoID, reviewAhead.String())
			select {
			case <-e.held:
			case <-e.child.done:
				t.Fatalf("the run ended without a delete of %s: %v", key, e.child.err)
			case <-time.After(time.Minute):
				t.Fatal("the delete wasn't sent in a minute")
			}
			restore()
			free()
			<-e.child.done
			if e.child.err != nil {
				t.Fatalf("crash-observe: %v", e.child.err)
			}
			if e.keys()[key] {
				t.Fatalf("%s survived the delayed delete, want it lost", key)
			}
		})
	}
}

// crashObserve kills a GC run before and after the store applied an
// observation. The next run writes the lost one or finds the stored one.
func crashObserve(t *testing.T, seed *crashSeed) {
	t.Helper()
	for name, applied := range map[string]bool{"before": false, "after": true} {
		t.Run(seed.name("gc "+name+" observation"), func(t *testing.T) {
			t.Parallel()
			e := newCrashEnv(t, seed, "")
			before := e.manifest()
			put := faultproxy.Rule{Op: faultproxy.OpPut, Key: "repos/*/review-observations/*", Cond: faultproxy.CondCreateOnly}
			e.crashCommand([]faultproxy.Rule{e.hold(put, applied)}, "crash-observe", seed.repoID, "0s")

			want := 0
			if applied {
				want = 1
			}
			if got := e.observations(); got != want {
				t.Fatalf("the killed run left %d observations, want %d", got, want)
			}
			if e.manifest().Version != before.Version {
				t.Fatal("the killed run changed the manifest")
			}
			e.command("crash-observe", seed.repoID, "0s")
			if got := e.observations(); got != 1 {
				t.Fatalf("the next run left %d observations, want 1", got)
			}
			e.recover(seed.base)
		})
	}
}

// TestFailpointsCompileOut checks that only a build with the e2e tag can stop
// at a failpoint.
func TestFailpointsCompileOut(t *testing.T) {
	for _, tags := range []string{"", "e2e"} {
		bin := filepath.Join(t.TempDir(), "margit-store")
		if out, err := exec.CommandContext(t.Context(), "go", "build", "-tags="+tags, "-o", bin, ".").CombinedOutput(); err != nil {
			t.Fatalf("go build: %v\n%s", err, out)
		}
		b, err := os.ReadFile(bin)
		if err != nil {
			t.Fatal(err)
		}

		// Only a call to Hit names push-committed.
		for _, s := range []string{"MARGIT_FAILPOINT", "push-committed"} {
			if got, want := bytes.Contains(b, []byte(s)), tags != ""; got != want {
				t.Errorf("a build with tags %q contains %s: %v, want %v", tags, s, got, want)
			}
		}
	}
}
