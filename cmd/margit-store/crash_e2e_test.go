//go:build e2e

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha512"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/checkpoint"
	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/faultproxy"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/lease"
	"github.com/KimNorgaard/margit/internal/maintenance"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/s3"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/usecases/createorg"
	"github.com/KimNorgaard/margit/internal/usecases/createrepo"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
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
}

func newCrashSeed(t *testing.T) *crashSeed {
	t.Helper()
	bucket, store := newBucket(t)
	signer, err := signing.LoadSigner(keyDir)
	if err != nil {
		t.Fatal(err)
	}
	s := &crashSeed{signer: signer, objects: map[string][]byte{}, work: t.TempDir()}
	holdMaintenance(t, store)
	addr, stop, done := startPod(t, bucket, s3Endpoint(), "-cache-dir="+shortDir(t))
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

	for e, err := range store.List(t.Context(), "", "") {
		if err != nil {
			t.Fatal(err)
		}
		if e.Key == maintenance.LeaseKey {
			continue
		}
		s.objects[e.Key] = getObject(t, store, e.Key)
	}
	return s
}

func (s *crashSeed) url(addr string) string {
	return "http://ci:" + s.token + "@" + addr + "/acme/widgets.git"
}

// mustGit runs git in dir and returns its trimmed output.
func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := git(t, dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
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

// holdMaintenance holds the maintenance lease until the test ends, so no pod
// sweeps, compacts or runs GC.
func holdMaintenance(t *testing.T, store *s3.Store) {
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
	t.Cleanup(func() { cancel(); wg.Wait() })
}

// crashEnv is one crash test's bucket, the child process to kill and a second
// pod that runs throughout.
type crashEnv struct {
	*testing.T
	seed   *crashSeed
	bucket string
	store  *s3.Store

	// second is the address of the second pod.
	second string

	// child runs at addr and reaches the store through proxy.
	child    *exec.Cmd
	addr     string
	proxy    *faultproxy.Proxy
	cacheDir string

	// held receives when the proxy holds the request to kill the child at.
	held chan struct{}

	// point is the failpoint to kill the child at, or empty, and heldFile the
	// file the child creates there.
	point, heldFile string
}

// newCrashEnv copies the seed to a new bucket, starts both pods, and fills
// the child's cache.
func newCrashEnv(t *testing.T, seed *crashSeed, point string) *crashEnv {
	t.Helper()
	e := &crashEnv{T: t, seed: seed, held: make(chan struct{}, 1), point: point, cacheDir: shortDir(t)}
	e.heldFile = filepath.Join(t.TempDir(), "armed", "held")
	e.bucket, e.store = newBucket(t)
	for k, b := range seed.objects {
		if _, err := e.store.Put(t.Context(), k, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
			t.Fatal(err)
		}
	}
	holdMaintenance(t, e.store)
	_, e.second = e.serve("", s3Endpoint(), shortDir(t))
	e.start()
	e.clone(e.addr, seed.base)
	return e
}

// start starts the child, with a fault proxy of its own.
func (e *crashEnv) start() {
	e.Helper()
	proxy := faultproxy.New(e, s3Endpoint(), e.bucket)
	e.proxy = proxy
	e.child, e.addr = e.serve(e.point, proxy.URL(), e.cacheDir)
	pid := e.child.Process.Pid
	e.Cleanup(func() {
		if e.Failed() {
			e.keep(fmt.Sprintf("requests-%d.json", pid), proxy.Log())
		}
	})
}

// serve runs margit-store serve in a process of its own until it listens, and
// returns its address. It stops at the failpoint point, if any.
func (e *crashEnv) serve(point, endpoint, cacheDir string) (*exec.Cmd, string) {
	e.Helper()
	log := filepath.Join(e.TempDir(), "stderr")
	stderr, err := os.Create(log)
	if err != nil {
		e.Fatal(err)
	}
	defer func() { _ = stderr.Close() }()
	cmd := exec.Command(os.Args[0], "serve", "-admin-listen=127.0.0.1:0", "-listen=127.0.0.1:0", "-store=s3", "-bucket="+e.bucket, //nolint:noctx // The test kills it.
		"-signing-key-dir="+keyDir, "-token-key-dir="+tokenKeyDir, "-cache-dir="+cacheDir, "-trusted-key-ids="+strings.Join(trustedIDs(e.T), ","),
		"-s3-endpoint="+endpoint, "-s3-path-style")
	cmd.Env = append(os.Environ(), "MARGIT_FAILPOINT="+point, "MARGIT_FAILPOINT_HELD="+e.heldFile)

	// git processes inherit it, so a pipe would keep Wait from returning.
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		e.Fatal(err)
	}
	e.Cleanup(func() {
		if cmd.ProcessState == nil {
			killTree(e.T, cmd)
		}
		if b, err := os.ReadFile(log); err == nil && e.Failed() {
			e.Logf("stderr of process %d:\n%s", cmd.Process.Pid, b)
		}
	})
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		b, err := os.ReadFile(log)
		if err != nil {
			e.Fatal(err)
		}
		for line := range bytes.Lines(b) {
			var l struct{ Msg, Addr string }
			if json.Unmarshal(line, &l, json.MatchCaseInsensitiveNames(true)) == nil && l.Msg == "serving" {
				return cmd, l.Addr
			}
		}
	}
	e.Fatal("margit-store doesn't serve")
	return nil, ""
}

// keep writes a process's store requests to the test's artifacts, which go
// test -artifacts keeps.
func (e *crashEnv) keep(name string, log []faultproxy.Request) {
	b, err := json.Marshal(log)
	if err == nil {
		err = os.WriteFile(filepath.Join(e.ArtifactDir(), name), b, 0o600)
	}
	if err != nil {
		e.Logf("keep %s: %v", name, err)
	}
}

// killTree kills a process and every descendant, as the exit of a container
// does. git runs in process groups of its own, so it outlives its parent.
func killTree(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	pid := cmd.Process.Pid

	// A stopped process starts no more children while they are listed.
	_ = syscall.Kill(pid, syscall.SIGSTOP)
	out, err := exec.Command("ps", "-axo", "pid=,ppid=").Output() //nolint:noctx // It must run after the test's context ended too.
	if err != nil {
		t.Errorf("ps: %v", err)
	}
	children := map[int][]int{}
	for line := range strings.Lines(string(out)) {
		var p, parent int
		if _, err := fmt.Sscan(line, &p, &parent); err == nil {
			children[parent] = append(children[parent], p)
		}
	}
	tree := []int{pid}
	for i := 0; i < len(tree); i++ {
		tree = append(tree, children[tree[i]]...)
	}
	for _, p := range tree {
		_ = syscall.Kill(p, syscall.SIGKILL)
	}
	_ = cmd.Wait()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if !slices.ContainsFunc(tree[1:], func(p int) bool { return syscall.Kill(p, 0) == nil }) {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("descendants of %d still run", pid)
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

// crashDuring runs op against the child and kills the child once it is held.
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
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(5 * time.Millisecond) {
		held := false
		select {
		case <-e.held:
			held = true
		case <-ended:
			e.Fatal("the operation ended without reaching the crash point")
		default:
			_, err := os.Stat(e.heldFile)
			held = err == nil
		}
		if held {
			break
		}
		if time.Now().After(deadline) {
			e.Fatal("the crash point wasn't reached in a minute")
		}
	}
	killTree(e.T, e.child)
	<-ended
}

// clone clones the repository from addr and checks that main is at want and
// that every object is there.
func (e *crashEnv) clone(addr, want string) {
	e.Helper()
	dir := e.TempDir()
	mustGit(e.T, dir, "clone", "-q", e.seed.url(addr), "clone")
	dir = filepath.Join(dir, "clone")
	mustGit(e.T, dir, "fsck", "--full")
	if got := mustGit(e.T, dir, "rev-parse", "origin/main"); got != want {
		e.Fatalf("%s serves main at %s, want %s", addr, got, want)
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

// verify checks that main is at want, that the log has each seq up to the
// manifest's once, and that everything the manifest and the chain name exists
// and matches its descriptor. Replaced packs may be gone.
func (e *crashEnv) verify(want string) {
	e.Helper()
	m := e.manifest().Manifest
	main := ""
	for _, r := range m.GetRefs() {
		if string(r.GetName()) == "refs/heads/main" {
			main = r.GetOid()
		}
	}
	if main != want {
		e.Fatalf("the manifest has main at %s, want %s", main, want)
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
	for i, ref := range entries {
		_, entry, err := wal.Read(e.Context(), e.store, v, e.seed.repoID, ref)
		if err != nil {
			e.Fatalf("entry: %v", err)
		}
		if entry.GetSeq() != uint64(i)+1 {
			e.Fatalf("entry %d of the log has seq %d", i+1, entry.GetSeq())
		}
	}
	for _, p := range m.GetPacks() {
		for _, ref := range []*margitv1.ObjectRef{p.GetData(), p.GetIndex()} {
			b := getObject(e.T, e.store, ref.GetKey())
			if sum := sha512.Sum384(b); uint64(len(b)) != ref.GetSize() || !bytes.Equal(sum[:], ref.GetSha384()) {
				e.Fatalf("%s doesn't match its descriptor", ref.GetKey())
			}
		}
	}
}

// recover checks every state a crash could have damaged, with main expected at
// want, and restarts the child.
func (e *crashEnv) recover(want string) {
	e.Helper()
	e.verify(want)
	e.clone(e.second, want)

	// serve empties its cache at startup, so only a cache opened without that
	// shows that reconcile trusts no partial file.
	dir := e.TempDir()
	name := e.seed.repoID + ".git"
	if err := os.CopyFS(filepath.Join(dir, name), os.DirFS(filepath.Join(e.cacheDir, name))); err != nil {
		e.Fatal(err)
	}
	c := cache.New(dir, e.store, guardFor(e.store, e.seed.signer), cache.Options{})
	if err := c.Read(e.Context(), e.seed.repoID, e.manifest(), func(gitDir string, _ manifest.Snapshot) error {
		mustGit(e.T, gitDir, "fsck", "--full")
		if got := mustGit(e.T, gitDir, "rev-parse", "refs/heads/main"); got != want {
			return fmt.Errorf("main is at %s, want %s", got, want)
		}
		return nil
	}); err != nil {
		e.Fatalf("reconcile the killed process's cache: %v", err)
	}

	e.point = ""
	e.start()
	e.clone(e.addr, want)
	mustGit(e.T, e.seed.work, "push", "-q", e.seed.url(e.addr), e.seed.last+":refs/heads/main")
	e.verify(e.seed.last)
	e.clone(e.second, e.seed.last)
}

// The store requests of a push.
var (
	packPut     = faultproxy.Rule{Op: faultproxy.OpPut, Key: "repos/*/packs/*.pack"}
	idxPut      = faultproxy.Rule{Op: faultproxy.OpPut, Key: "repos/*/packs/*.idx"}
	entryPut    = faultproxy.Rule{Op: faultproxy.OpPut, Key: "repos/*/wal/*"}
	manifestCAS = faultproxy.Rule{Op: faultproxy.OpPut, Key: "repos/*/manifest", Cond: faultproxy.CondIfMatch}
	manifestGet = faultproxy.Rule{Op: faultproxy.OpGet, Key: "repos/*/manifest"}
)

// skip returns r without its first n matches.
func skip(r faultproxy.Rule, n int) faultproxy.Rule {
	r.Skip = n
	return r
}

// rival pushes another ref through the second pod while the child's first CAS
// waits, so the child loses that CAS.
func (e *crashEnv) rival() faultproxy.Rule {
	r := manifestCAS
	r.Times, r.Fault = 1, faultproxy.Delay(0)
	r.Held = func() {
		if out, err := git(e.T, e.seed.work, "push", "-q", e.seed.url(e.second), e.seed.base+":refs/heads/rival"); err != nil {
			e.Errorf("rival push: %v\n%s", err, out)
		}
	}
	return r
}

// TestCrash kills a process at every point of docs/adr/0059-crash-failpoints.md
// and checks that readers see a whole state and that a restart recovers.
func TestCrash(t *testing.T) {
	isolate(t)
	seed := newCrashSeed(t)
	crashPush(t, seed)
	crashReconcile(t, seed)
}

// crashPush kills a pod around every store request of a push, and at each step
// between the commit and the end of the request.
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
	}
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
		{name: "committed", hit: "push-committed", landed: true},
		{name: "received", hit: "push-received", landed: true},
	}
	for _, applied := range []bool{false, true} {
		when := map[bool]string{false: "before ", true: "after "}[applied]
		for name, r := range map[string]faultproxy.Rule{"pack": packPut, "index": idxPut, "entry": entryPut, "manifest": manifestCAS} {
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
				return []faultproxy.Rule{e.rival(), e.hold(skip(entryPut, 1), applied)}
			}},
			point{name: when + "retried manifest", landed: applied, rival: true, rules: func(e *crashEnv) []faultproxy.Rule {
				return []faultproxy.Rule{e.rival(), e.hold(manifestCAS, applied)}
			}},
		)
	}
	for _, p := range points {
		t.Run("push "+p.name, func(t *testing.T) {
			t.Parallel()
			e := newCrashEnv(t, seed, p.hit)
			before := e.manifest()
			if p.rules != nil {
				for _, r := range p.rules(e) {
					e.proxy.Add(r)
				}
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
			}
			after := e.manifest()
			if got := after.Manifest.GetSeq(); got != seq {
				t.Fatalf("seq is %d after the crash, want %d", got, seq)
			}
			if !p.landed && !p.rival && after.Version != before.Version {
				t.Fatal("the manifest changed without a commit")
			}
			e.recover(want)
		})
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
		_, err := compact.New(e.store, gitexectest.Runner(), t.TempDir(), time.Now).Compact(t.Context(), seed.repoID, e.manifest().Manifest.GetSeq())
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
