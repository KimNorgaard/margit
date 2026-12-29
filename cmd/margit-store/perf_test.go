//go:build e2e && perf

package main

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore/s3"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/usecases/createorg"
	"github.com/KimNorgaard/margit/internal/usecases/createrepo"
	"github.com/KimNorgaard/margit/internal/wal"
)

// perfDuration is how long each measured run lasts, from MARGIT_PERF_DURATION.
func perfDuration(t *testing.T) time.Duration {
	t.Helper()
	return envDuration(t, "MARGIT_PERF_DURATION", time.Minute)
}

// storeDelay is the latency added to every store request, from
// MARGIT_PERF_STORE_DELAY. It stands in for the first-byte latency of S3.
func storeDelay(t *testing.T) time.Duration {
	t.Helper()
	return envDuration(t, "MARGIT_PERF_STORE_DELAY", 20*time.Millisecond)
}

func envDuration(t *testing.T, name string, def time.Duration) time.Duration {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return d
}

// latencyProxy delays each store request and counts requests by method. It
// streams bodies, unlike faultproxy, so large packs don't sit in memory.
type latencyProxy struct {
	mu        sync.Mutex
	n         map[string]int64
	keepTimes bool        // set before any request, by tests that read manifests
	manifests []time.Time // when each manifest GET arrived

	// modify, if set, changes the store's replies as ReverseProxy.ModifyResponse does.
	// Set it before any request.
	modify func(*http.Response) error
}

func startLatencyProxy(t *testing.T, backend string, delay time.Duration) (*latencyProxy, string) {
	t.Helper()
	u, err := url.Parse(backend)
	if err != nil {
		t.Fatal(err)
	}
	// NewSingleHostReverseProxy keeps the client's Host header, which SigV4
	// signs.
	rp := httputil.NewSingleHostReverseProxy(u)
	p := &latencyProxy{n: map[string]int64{}}
	rp.ModifyResponse = func(resp *http.Response) error {
		if p.modify == nil {
			return nil
		}
		return p.modify(resp)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		k := r.Method
		if r.Header.Get("If-Match") != "" || r.Header.Get("If-None-Match") != "" {
			k += "-cond"
		}
		p.mu.Lock()
		p.n[k]++
		if p.keepTimes && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/manifest") {
			p.manifests = append(p.manifests, time.Now())
		}
		p.mu.Unlock()
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return p, srv.URL
}

func (p *latencyProxy) counts() map[string]int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	c := make(map[string]int64, len(p.n))
	for k, v := range p.n {
		c[k] = v
	}
	return c
}

// total returns how many requests the pods have sent.
func (p *latencyProxy) total() int64 {
	var n int64
	for _, v := range p.counts() {
		n += v
	}
	return n
}

// firstBurst returns how long the manifest GETs after since kept arriving
// without a pause of gap. A sweep reads every manifest in one such burst.
func (p *latencyProxy) firstBurst(since time.Time, gap time.Duration) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	var start, last time.Time
	for _, at := range p.manifests {
		if at.Before(since) {
			continue
		}
		if start.IsZero() {
			start = at
		} else if at.Sub(last) > gap {
			break
		}
		last = at
	}
	return last.Sub(start)
}

// perfPod is a pod in a process of its own, with the memory and cache limits
// of the scale targets in docs/performance.md.
type perfPod struct {
	addr, admin, stats string
	proc               *os.Process
	done               chan error
}

// stop ends the pod and waits for it to exit.
func (p *perfPod) stop() error {
	if err := p.proc.Signal(syscall.SIGTERM); err != nil {
		return err
	}
	return <-p.done
}

// ready waits until the pod is ready.
func (p *perfPod) ready(ctx context.Context) error {
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(10 * time.Millisecond) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+p.admin+"/readyz", nil)
		if err != nil {
			return err
		}
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			err = fmt.Errorf("/readyz = %d", resp.StatusCode)
		}
		select {
		case err := <-p.done:
			return fmt.Errorf("the pod exited: %w", err)
		default:
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			return fmt.Errorf("not ready: %w", err)
		}
	}
}

// perfEnv is a bucket behind a latency proxy, served by several pods, with an
// organization and a write token.
type perfEnv struct {
	t      *testing.T
	bucket string
	store  *s3.Store
	proxy  *latencyProxy
	purl   string
	pods   []*perfPod
	token  string

	// env is the extra environment of every pod.
	env []string
}

func newPerfEnv(t *testing.T, pods int, extra ...string) *perfEnv {
	t.Helper()
	isolate(t)
	e := &perfEnv{t: t}
	e.bucket, e.store = newBucket(t)
	e.proxy, e.purl = startLatencyProxy(t, s3Endpoint(), storeDelay(t))
	signer, err := signing.LoadSigner(keyDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := createorg.Create(t.Context(), e.store, audit.NewWriter(e.store, signer, time.Now), wal.Actor{}, "acme"); err != nil {
		t.Fatal(err)
	}
	for range pods {
		e.startPod(extra...)
	}
	var tok strings.Builder
	if err := run(t.Context(), tokenArgs(e.bucket, "issue", "-token-key-dir="+tokenKeyDir, "-key-id="+tokenKeyID(t), "-name=ci", "-scope=acme/*:write", "-ttl=48h"), &tok, io.Discard); err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(tok.String())
	return e
}

// startPod starts a pod, waits until it is ready and returns its index.
func (e *perfEnv) startPod(extra ...string) int {
	e.t.Helper()
	i := e.spawnPod(extra...)
	if err := e.pods[i].ready(e.t.Context()); err != nil {
		e.t.Fatal(err)
	}
	return i
}

// spawnPod starts a pod without waiting for it.
func (e *perfEnv) spawnPod(extra ...string) int {
	e.t.Helper()
	dir := e.t.TempDir()
	p := &perfPod{addr: freeAddr(e.t), admin: freeAddr(e.t), stats: filepath.Join(dir, "stats"), done: make(chan error, 1)}
	log, err := os.Create(filepath.Join(dir, "stderr"))
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	cmd := exec.Command(os.Args[0], append([]string{ //nolint:noctx // stop and the cleanup end it.
		"serve", "-admin-listen=" + p.admin, "-listen=" + p.addr, "-store=s3", "-bucket=" + e.bucket, "-signing-key-dir=" + keyDir, "-token-key-dir=" + tokenKeyDir,
		"-cache-dir=" + shortDir(e.t), "-cache-max-bytes=" + strconv.Itoa(20<<30), "-trusted-key-ids=" + strings.Join(trustedIDs(e.t), ","), "-s3-endpoint=" + e.purl, "-s3-path-style",
	}, extra...)...)
	cmd.Env = append(slices.Concat(os.Environ(), e.env), "GOMEMLIMIT=2GiB", statsEnv+"="+p.stats,
		profilesEnv+"="+filepath.Join(e.t.ArtifactDir(), fmt.Sprintf("pod-%d", podSeq.Add(1)-1)))
	cmd.Stderr = log
	if err := cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	p.proc = cmd.Process
	exited := make(chan struct{})
	go func() {
		p.done <- cmd.Wait()
		close(exited)
	}()
	e.t.Cleanup(func() {
		_ = p.proc.Signal(syscall.SIGTERM)
		<-exited
		if b, err := os.ReadFile(log.Name()); err == nil && e.t.Failed() {
			e.t.Logf("stderr of pod %s, last 4 KiB:\n%s", p.addr, b[max(0, len(b)-4096):])
		}
	})
	e.pods = append(e.pods, p)
	return len(e.pods) - 1
}

// createRepo creates acme/name and returns its ID.
func (e *perfEnv) createRepo(name string) string {
	e.t.Helper()
	signer, err := signing.LoadSigner(keyDir)
	if err != nil {
		e.t.Fatal(err)
	}
	id, err := createrepo.Create(e.t.Context(), e.store, wal.NewWriter(e.store, guardFor(e.store, signer), signer, time.Now), wal.Actor{}, "acme", name, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *perfEnv) url(pod int, repo string) string {
	return "http://ci:" + e.token + "@" + e.pods[pod].addr + "/acme/" + repo + ".git"
}

// metric sums the samples of name whose labels contain match, over every pod. A pod
// without such a sample adds 0.
func (e *perfEnv) metric(name, match string) float64 {
	e.t.Helper()
	var total float64
	for _, p := range e.pods {
		sum, _, err := sumSamples(adminGet(e.t, p.admin, "/metrics"), func(series string) bool {
			return (series == name || strings.HasPrefix(series, name+"{")) && strings.Contains(series, match)
		})
		if err != nil {
			e.t.Fatal(err)
		}
		total += sum
	}
	return total
}

func until(deadline time.Time) func() bool {
	return func() bool { return time.Now().After(deadline) }
}

// pct returns the p-th percentile of sorted durations.
func pct(d []time.Duration, p float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	return d[min(len(d)-1, int(p*float64(len(d))))]
}

func ms(d time.Duration) string { return strconv.FormatInt(d.Milliseconds(), 10) }

// span is when something ran.
type span struct{ start, end time.Time }

// The stages of a bot's attempts, as indexes of stageNames and botResult.stages.
const (
	stageFetch = iota
	stagePrepare
	stagePushAccepted
	stagePushFailed
	stageBackoff
)

var stageNames = [...]string{"git fetch", "local preparation", "git push, accepted", "git push, failed", "backoff"}

// botResult is what one bot measured.
type botResult struct {
	// ran lasts from the start of the first bot until the last one ended. Only burst sets it.
	ran span

	stages   [len(stageNames)][]time.Duration
	pushes   []span          // each git push, also a rejected one
	latency  []time.Duration // first attempt to accepted push, per update
	attempts int
	busy     int // 429 from a full pod
	gaveUp   int
}

// A bot retries a rejected update up to maxAttempts times, with exponential
// backoff and full jitter from backoffBase up to backoffCap, as a pipeline
// step with a retry loop would. Without the jitter, bots that lose together
// retry together, and one of them can lose every attempt.
const (
	maxAttempts = 10
	backoffBase = 250 * time.Millisecond
	backoffCap  = 8 * time.Second
)

// noDetach, set to false, makes git finish the maintenance of a clone before
// the command that started it returns. In the background, the maintenance of a
// fetch and of the commit after it can overlap, and git 2.54 then deletes
// objects that the clone needs.
const noDetach = "maintenance.autoDetach"

// runBot updates its own file on branch until stop reports true, as a GitOps
// bot does. Each attempt fetches the branch, commits on top of it and pushes.
// each, if not nil, gets every update's latency, or false when it gave up. It
// runs in its own goroutine, so it reports failures with t.Error.
//
//nolint:revive // a test helper, and each argument differs per caller
func runBot(t *testing.T, url, branch, file string, stop func() bool, each func(time.Duration, bool)) botResult {
	t.Helper()
	dir := t.TempDir()

	// A bot that starts again must not write what it already pushed, because
	// git refuses an empty commit.
	run := time.Now().UnixNano()
	var r botResult
	mark := func(stage int, start time.Time) time.Time {
		end := time.Now()
		r.stages[stage] = append(r.stages[stage], end.Sub(start))
		return end
	}
	step := func(args ...string) bool {
		out, err := git(t, dir, args...)
		if err != nil {
			t.Errorf("git %s: %v\n%s", args[0], err, out)
		}
		return err == nil
	}
	if !step("init", "-q") || !step("config", noDetach, "false") || !step("remote", "add", "origin", url) {
		return r
	}
	for n := 0; !stop(); n++ {
		start := time.Now()
		for a := 1; ; a++ {
			r.attempts++
			fetchStart := time.Now()
			if !step("fetch", "-q", "origin", branch) {
				return r
			}
			prepareStart := mark(stageFetch, fetchStart)
			if !step("reset", "-q", "--hard", "FETCH_HEAD") {
				return r
			}
			if err := os.WriteFile(filepath.Join(dir, file), []byte(fmt.Sprintf("tag: %d-%d-%d\n", run, n, a)), 0o600); err != nil {
				t.Error(err)
				return r
			}
			if !step("add", file) || !step("commit", "-q", "-m", file) {
				keepClone(t, dir)
				return r
			}
			mark(stagePrepare, prepareStart)

			// Not the end that mark returns, because the span must not begin before the push.
			pushStart := time.Now()
			out, err := git(t, dir, "push", "-q", "origin", "HEAD:refs/heads/"+branch)
			pushed := stagePushAccepted
			if err != nil {
				pushed = stagePushFailed
			}
			r.pushes = append(r.pushes, span{pushStart, mark(pushed, pushStart)})
			if err == nil {
				r.latency = append(r.latency, time.Since(start))
				if each != nil {
					each(time.Since(start), true)
				}
				break
			}
			if strings.Contains(string(out), "429") {
				r.busy++
			}
			if a == maxAttempts {
				r.gaveUp++
				if each != nil {
					each(time.Since(start), false)
				}
				break
			}
			backoffStart := time.Now()
			time.Sleep(rand.N(min(backoffCap, backoffBase<<(a-1))))
			mark(stageBackoff, backoffStart)
		}
	}
	return r
}

// keptClone is set once keepClone has kept a clone, so a soak that fails over
// and over doesn't fill the disk.
var keptClone atomic.Bool

// keepClone logs what git finds wrong in a bot's clone, and copies the first
// such clone to the test's artifacts, which go test -artifacts keeps. It removes
// the bot's token from the clone first, so the bot can't use the clone again.
func keepClone(t *testing.T, dir string) {
	t.Helper()
	out, err := git(t, dir, "fsck", "--full", "--no-dangling")
	t.Logf("%s: fsck: %v\n%s", time.Now().Format(time.TimeOnly), err, out)
	if keptClone.Swap(true) {
		return
	}
	config := filepath.Join(dir, ".git", "config")
	b, err := os.ReadFile(config)
	if err == nil {
		err = os.WriteFile(config, []byte(redact(string(b))), 0o600)
	}
	if err != nil {
		t.Logf("remove the token from the clone: %v", err)
		return
	}
	if err := os.CopyFS(filepath.Join(t.ArtifactDir(), "clone"), os.DirFS(dir)); err != nil {
		t.Logf("keep the clone: %v", err)
	}
}

// A bot fetches before the step that fails, so the clone also has what git
// writes about a fetch.
func TestKeepCloneRemovesToken(t *testing.T) {
	const token = "secret-token"
	backend, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	mustGit(t, root, "init", "-q", "-b", "main", "repo")
	mustGit(t, filepath.Join(root, "repo"), "commit", "-q", "--allow-empty", "-m", "seed")
	srv := httptest.NewServer(&cgi.Handler{Path: backend, Args: []string{"http-backend"}, Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"}})
	defer srv.Close()

	dir := t.TempDir()
	mustGit(t, dir, "init", "-q")
	mustGit(t, dir, "remote", "add", "origin", strings.Replace(srv.URL, "://", "://ci:"+token+"@", 1)+"/repo/.git")
	mustGit(t, dir, "fetch", "-q", "origin", "main")
	mustGit(t, dir, "reset", "-q", "--hard", "FETCH_HEAD")

	defer keptClone.Store(keptClone.Swap(false))
	keepClone(t, dir)

	kept := filepath.Join(t.ArtifactDir(), "clone")
	if b, err := os.ReadFile(filepath.Join(kept, ".git", "config")); err != nil || !strings.Contains(string(b), "://redacted@") {
		t.Errorf("config of the kept clone: %v\n%s", err, b)
	}
	if err := filepath.WalkDir(kept, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if strings.Contains(string(b), token) {
			t.Errorf("%s has the token", path)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// Many bots push to one repository at once, on one or several pods, to the
// same branch or each to its own. Each row starts on a fresh repository.
func TestPerfPush(t *testing.T) {
	dur := perfDuration(t)
	scenarios := []struct {
		name    string
		pods    int
		ownRefs bool
	}{
		{"1 pod, one branch", 1, false},
		{"3 pods, one branch", 3, false},
		{"3 pods, own branch", 3, true},
	}
	writers := []int{1, 2, 5, 10, 20}

	// The stages go in a table of their own after the last burst. The defer logs the
	// finished rows also when a later one stops the test.
	stages := make([]string, 0, len(scenarios)*len(writers)*len(stageNames))
	defer func() {
		// Markdown needs a blank line between two tables.
		t.Log("")
		t.Logf("| Scenario | Bots | Stage | Count | Total ms | p50 ms | p95 ms | max ms |")
		t.Logf("|---|---|---|---|---|---|---|---|")
		for _, row := range stages {
			t.Log(row)
		}
	}()
	t.Logf("store delay %s, %s per row", storeDelay(t), dur)
	logBurstHeader(t)
	for _, sc := range scenarios {
		for _, w := range writers {
			// A fresh bucket per row, so maintenance of earlier rows'
			// repositories doesn't count here.
			e := newPerfEnv(t, sc.pods)
			repo := fmt.Sprintf("r%d-%d", sc.pods, w)
			if sc.ownRefs {
				repo += "-own"
			}
			e.createRepo(repo)
			seed := t.TempDir()
			mustGit(t, seed, "init", "-q", "-b", "main")
			mustGit(t, seed, "commit", "-q", "--allow-empty", "-m", "seed")
			refs := []string{"HEAD:refs/heads/main"}
			for i := range w {
				refs = append(refs, fmt.Sprintf("HEAD:refs/heads/bot-%d", i))
			}
			mustGit(t, seed, append([]string{"push", "-q", e.url(0, repo)}, refs...)...)

			sum := e.burst(sc.name, repo, w, sc.ownRefs, dur)
			stages = append(stages, stageRows(sc.name, w, sum)...)
			e.stopPods()
		}
	}
}

// logBurstHeader logs the header of the rows that burst logs.
func logBurstHeader(t *testing.T) {
	t.Helper()
	t.Logf("| Scenario | Bots | Updates/s | Attempts per update | p50 ms | p95 ms | max ms | Gave up | 429 | CAS conflicts | Store requests per update |")
	t.Logf("|---|---|---|---|---|---|---|---|---|---|---|")
}

// burst runs w bots on repo for dur, spread over the pods, and logs one row. They
// push to main, or each to its own branch bot-<i>. The branches must exist. It
// returns what all bots measured.
func (e *perfEnv) burst(scenario, repo string, w int, ownRefs bool, dur time.Duration) botResult {
	e.t.Helper()
	conflicts0 := e.metric("margit_pushes_total", `result="conflict"`)
	req0 := e.proxy.total()
	ran := span{start: time.Now()}
	deadline := ran.start.Add(dur)
	results := make([]botResult, w)

	// Updates/s counts only updates done by the deadline, because the
	// last bots can retry alone for up to a minute after it.
	var inTime atomic.Int64
	each := func(_ time.Duration, ok bool) {
		if ok && !time.Now().After(deadline) {
			inTime.Add(1)
		}
	}
	var wg sync.WaitGroup
	for i := range w {
		branch := "main"
		if ownRefs {
			branch = fmt.Sprintf("bot-%d", i)
		}
		wg.Go(func() {
			results[i] = runBot(e.t, e.url(i%len(e.pods), repo), branch, fmt.Sprintf("bot-%d.yaml", i), until(deadline), each)
		})
	}
	wg.Wait()
	ran.end = time.Now()

	sum, err := sumBots(results)
	sum.ran = ran
	if err != nil {
		e.t.Errorf("%s, %d bots: %v", scenario, w, err)
		return sum
	}
	reqs := e.proxy.total() - req0
	updates := float64(len(sum.latency))
	e.t.Logf("| %s | %d | %.2f | %.2f | %s | %s | %s | %d | %d | %.0f | %.1f |",
		scenario, w, float64(inTime.Load())/dur.Seconds(), float64(sum.attempts)/updates,
		ms(pct(sum.latency, 0.5)), ms(pct(sum.latency, 0.95)), ms(pct(sum.latency, 1)), sum.gaveUp, sum.busy,
		e.metric("margit_pushes_total", `result="conflict"`)-conflicts0, float64(reqs)/updates)
	return sum
}

// stageRows returns a table row for each stage of sum, which sumBots returned.
func stageRows(scenario string, w int, sum botResult) []string {
	rows := make([]string, 0, len(stageNames))
	for i, d := range sum.stages {
		var total time.Duration
		for _, v := range d {
			total += v
		}
		rows = append(rows, fmt.Sprintf("| %s | %d | %s | %d | %s | %s | %s | %s |",
			scenario, w, stageNames[i], len(d), ms(total), ms(pct(d, 0.5)), ms(pct(d, 0.95)), ms(pct(d, 1))))
	}
	return rows
}

// sumBots adds up results and sorts the stages and the latencies. It returns an
// error if no update succeeded, because the latency percentiles would then be 0.
func sumBots(results []botResult) (botResult, error) {
	var sum botResult
	for _, r := range results {
		sum.pushes = append(sum.pushes, r.pushes...)
		sum.latency = append(sum.latency, r.latency...)
		sum.attempts += r.attempts
		sum.busy += r.busy
		sum.gaveUp += r.gaveUp
		for i, d := range r.stages {
			sum.stages[i] = append(sum.stages[i], d...)
		}
	}
	for _, d := range sum.stages {
		slices.Sort(d)
	}
	if len(sum.latency) == 0 {
		return sum, fmt.Errorf("no update succeeded in %d attempts, %d gave up, %d got a 429", sum.attempts, sum.gaveUp, sum.busy)
	}
	slices.Sort(sum.latency)
	return sum, nil
}

func TestSumBots(t *testing.T) {
	if _, err := sumBots([]botResult{{attempts: 10, gaveUp: 1}, {}}); err == nil {
		t.Error("no error without a successful update")
	}
	sum, err := sumBots([]botResult{{latency: []time.Duration{3, 1}, attempts: 4, busy: 1}, {latency: []time.Duration{2}, attempts: 11, gaveUp: 1}})
	if err != nil || !slices.Equal(sum.latency, []time.Duration{1, 2, 3}) || sum.attempts != 15 || sum.busy != 1 || sum.gaveUp != 1 {
		t.Errorf("sumBots = %+v, %v", sum, err)
	}
}

func TestStageRows(t *testing.T) {
	var a, b botResult
	a.stages[stageFetch] = []time.Duration{30 * time.Millisecond, 10 * time.Millisecond}
	b.stages[stageFetch] = []time.Duration{20 * time.Millisecond}
	b.stages[stagePushFailed] = []time.Duration{40 * time.Millisecond}

	// Without a successful update, the stages still count.
	sum, err := sumBots([]botResult{a, b})
	if err == nil {
		t.Error("no error without a successful update")
	}
	want := []string{
		"| s | 2 | git fetch | 3 | 60 | 20 | 30 | 30 |",
		"| s | 2 | local preparation | 0 | 0 | 0 | 0 | 0 |",
		"| s | 2 | git push, accepted | 0 | 0 | 0 | 0 | 0 |",
		"| s | 2 | git push, failed | 1 | 40 | 40 | 40 | 40 |",
		"| s | 2 | backoff | 0 | 0 | 0 | 0 | 0 |",
	}
	if got := stageRows("s", 2, sum); !slices.Equal(got, want) {
		t.Errorf("stageRows = %q, want %q", got, want)
	}
}

// TestRunBotStages needs no store. The bot pushes to a local repository that
// refuses the first push.
func TestRunBotStages(t *testing.T) {
	remote := t.TempDir()
	mustGit(t, remote, "init", "-q", "-b", "main")
	mustGit(t, remote, "commit", "-q", "--allow-empty", "-m", "seed")
	mustGit(t, remote, "branch", "bot")
	hook := filepath.Join(remote, ".git", "hooks", "pre-receive")
	if err := os.MkdirAll(filepath.Dir(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook, []byte("#!/bin/sh\n[ -e refused ] || { touch refused; exit 1; }\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	done := false
	r := runBot(t, remote, "bot", "bot.yaml", func() bool { return done }, func(time.Duration, bool) { done = true })

	var counts [len(stageNames)]int
	var stages, pushes, spans time.Duration
	for i, d := range r.stages {
		counts[i] = len(d)
		for _, v := range d {
			stages += v
			if i == stagePushAccepted || i == stagePushFailed {
				pushes += v
			}
		}
	}
	for _, p := range r.pushes {
		spans += p.end.Sub(p.start)
	}
	want := [len(stageNames)]int{stageFetch: 2, stagePrepare: 2, stagePushAccepted: 1, stagePushFailed: 1, stageBackoff: 1}
	if counts != want || r.attempts != 2 || len(r.latency) != 1 {
		t.Fatalf("stage counts %v, %d attempts, %d updates, want %v, 2, 1", counts, r.attempts, len(r.latency), want)
	}
	if pushes != spans {
		t.Errorf("the push stages took %s, the pushes %s", pushes, spans)
	}

	// The stages of an update don't overlap, so they fit in its latency.
	if stages > r.latency[0] {
		t.Errorf("the stages took %s, the update %s", stages, r.latency[0])
	}
}

// fillRepo commits mib files of 1 MiB of random bytes in dir, which git can't
// compress or delta, so the pack is about mib MiB.
func fillRepo(t *testing.T, dir string, mib int) {
	t.Helper()
	mustGit(t, dir, "init", "-q", "-b", "main")
	r := rand.NewChaCha8([32]byte{})
	buf := make([]byte, 1<<20)
	for i := range mib {
		_, _ = r.Read(buf)
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("blob-%04d", i)), buf, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mustGit(t, dir, "add", ".")
	mustGit(t, dir, "commit", "-q", "-m", "fill")
}

// timeGit runs git and fails the test if it fails. It reports the duration
// and the peak resident memory of the git upload-pack and pack-objects
// processes the machine ran meanwhile, summed and sampled every 100 ms with
// ps. pack-objects does the work for upload-pack.
func timeGit(t *testing.T, dir string, args ...string) (time.Duration, int64) {
	t.Helper()
	stop, peak := make(chan struct{}), make(chan int64)
	go func() {
		var peakRSS int64
		for {
			out, _ := exec.CommandContext(t.Context(), "ps", "-axo", "rss=,command=").Output()
			var sum int64
			for _, line := range strings.Split(string(out), "\n") {
				f := strings.Fields(line)
				if len(f) > 1 && (strings.Contains(line, "upload-pack") || strings.Contains(line, "pack-objects")) {
					kb, _ := strconv.ParseInt(f[0], 10, 64)
					sum += kb << 10
				}
			}
			peakRSS = max(peakRSS, sum)
			select {
			case <-stop:
				peak <- peakRSS
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}()
	start := time.Now()
	out, err := git(t, dir, args...)
	d := time.Since(start)
	close(stop)
	rss := <-peak
	if err != nil {
		t.Fatalf("git %s: %v\n%s", args[0], err, out)
	}
	return d, rss
}

func mib(b int64) string { return strconv.FormatInt(b>>20, 10) }

// A pod with an empty cache serves its first clone of a large repository, and
// many pods that restart at once serve a clone each.
func TestPerfCold(t *testing.T) {
	e := newPerfEnv(t, 1)
	t.Logf("store delay %s", storeDelay(t))
	t.Logf("| Size MiB | Push s | Cold clone s | Warm clone s | Server git peak RSS MiB | Store GETs, cold |")
	t.Logf("|---|---|---|---|---|---|")
	sizes := []int{50, 200, 1024}
	for _, size := range sizes {
		repo := fmt.Sprintf("cold-%d", size)
		e.createRepo(repo)
		src := t.TempDir()
		fillRepo(t, src, size)
		push, _ := timeGit(t, src, "push", "-q", e.url(0, repo), "HEAD:refs/heads/main")

		pod := e.startPod()
		gets0 := e.proxy.counts()["GET"]
		cold, rss := timeGit(t, t.TempDir(), "clone", "-q", "--bare", e.url(pod, repo), "c")
		gets := e.proxy.counts()["GET"] - gets0
		warm, _ := timeGit(t, t.TempDir(), "clone", "-q", "--bare", e.url(pod, repo), "c")
		t.Logf("| %d | %.1f | %.1f | %.1f | %s | %d |", size, push.Seconds(), cold.Seconds(), warm.Seconds(), mib(rss), gets)
		if err := e.pods[pod].stop(); err != nil {
			t.Error(err)
		}
	}

	t.Logf("| Size MiB | Pods | Ready s, max | Clone s, p50 | Clone s, max | All served s |")
	t.Logf("|---|---|---|---|---|---|")
	for _, size := range sizes {
		repo := fmt.Sprintf("cold-%d", size)
		const n = 10
		ids := make([]int, n)
		readies, clones := make([]time.Duration, n), make([]time.Duration, n)
		start := time.Now()
		for i := range n {
			ids[i] = e.spawnPod()
		}
		var wg sync.WaitGroup
		for i := range n {
			wg.Go(func() {
				if err := e.pods[ids[i]].ready(t.Context()); err != nil {
					t.Error(err)
					return
				}
				readies[i] = time.Since(start)
				s := time.Now()
				if out, err := git(t, t.TempDir(), "clone", "-q", "--bare", e.url(ids[i], repo), "c"); err != nil {
					t.Errorf("clone: %v\n%s", err, out)
				}
				clones[i] = time.Since(s)
			})
		}
		wg.Wait()
		all := time.Since(start)
		slices.Sort(readies)
		slices.Sort(clones)
		t.Logf("| %d | %d | %.1f | %.1f | %.1f | %.1f |", size, n, pct(readies, 1).Seconds(), pct(clones, 0.5).Seconds(), pct(clones, 1).Seconds(), all.Seconds())
		for _, id := range ids {
			if err := e.pods[id].stop(); err != nil {
				t.Error(err)
			}
		}
	}
}

// Many clients clone one repository at once from a warm pod, and many pollers
// fetch it in a loop as Flux does, with and without a bot pushing to it.
// MARGIT_PERF_FETCH_MIB sets the repository's size, 50 by default, and
// MARGIT_PERF_MAX_READS the pods' -max-reads. Pollers run only at the default
// size, because each keeps a clone.
func TestPerfFetch(t *testing.T) {
	dur := perfDuration(t)
	mib := 50
	if v := os.Getenv("MARGIT_PERF_FETCH_MIB"); v != "" {
		var err error
		if mib, err = strconv.Atoi(v); err != nil {
			t.Fatalf("MARGIT_PERF_FETCH_MIB: %v", err)
		}
	}
	var extra []string
	if v := os.Getenv("MARGIT_PERF_MAX_READS"); v != "" {
		extra = append(extra, "-max-reads="+v)
	}
	e := newPerfEnv(t, 3, extra...)
	repo := "fetch"
	e.createRepo(repo)
	src := t.TempDir()
	fillRepo(t, src, mib)
	mustGit(t, src, "push", "-q", e.url(0, repo), "HEAD:refs/heads/main")
	for i := range e.pods {
		mustGit(t, t.TempDir(), "clone", "-q", "--bare", e.url(i, repo), "c")
	}

	t.Logf("store delay %s, %d MiB repository, %v", storeDelay(t), mib, extra)
	t.Logf("| Clients | Clone s, p50 | Clone s, p95 | All served s |")
	t.Logf("|---|---|---|---|")
	for _, n := range []int{10, 50} {
		clones := make([]time.Duration, n)
		start := time.Now()
		var wg sync.WaitGroup
		for i := range n {
			wg.Go(func() {
				s := time.Now()
				if out, err := git(t, t.TempDir(), "clone", "-q", "--bare", e.url(0, repo), "c"); err != nil {
					t.Errorf("clone: %v\n%s", err, out)
				}
				clones[i] = time.Since(s)
			})
		}
		wg.Wait()
		all := time.Since(start)
		slices.Sort(clones)
		t.Logf("| %d on 1 pod | %.1f | %.1f | %.1f |", n, pct(clones, 0.5).Seconds(), pct(clones, 0.95).Seconds(), all.Seconds())
	}
	if mib != 50 {
		return
	}

	t.Logf("| Pollers on 3 pods | Bot | Fetches/s | p50 ms | p95 ms | max ms | Store requests per fetch |")
	t.Logf("|---|---|---|---|---|---|---|")
	for _, sc := range []struct {
		pollers int
		bot     bool
	}{{10, false}, {50, false}, {50, true}} {
		dirs := make([]string, sc.pollers)
		for i := range dirs {
			dirs[i] = t.TempDir()
			mustGit(t, dirs[i], "clone", "-q", "--bare", e.url(i%3, repo), "c")
		}
		deadline := time.Now().Add(dur)
		lat := make([][]time.Duration, sc.pollers)
		req0 := e.proxy.counts()
		var wg sync.WaitGroup
		for i, dir := range dirs {
			wg.Go(func() {
				for time.Now().Before(deadline) {
					s := time.Now()
					if out, err := git(t, filepath.Join(dir, "c"), "fetch", "-q", "origin", "+refs/heads/*:refs/heads/*"); err != nil {
						t.Errorf("fetch: %v\n%s", err, out)
						return
					}
					lat[i] = append(lat[i], time.Since(s))
				}
			})
		}
		var bot botResult
		if sc.bot {
			// One bot alone updates about once a second, the push target for
			// one repository.
			wg.Go(func() { bot = runBot(t, e.url(0, repo), "main", "bot.yaml", until(deadline), nil) })
		}
		wg.Wait()
		var all []time.Duration
		for _, l := range lat {
			all = append(all, l...)
		}
		slices.Sort(all)
		var reqs int64
		byMethod := map[string]int64{}
		for k, v := range e.proxy.counts() {
			reqs += v - req0[k]
			byMethod[k] = v - req0[k]
		}
		t.Logf("store requests by method: %v", byMethod)
		botCol := "none"
		if sc.bot {
			botCol = fmt.Sprintf("%d updates", len(bot.latency))
		}
		t.Logf("| %d | %s | %.1f | %s | %s | %s | %.2f |", sc.pollers, botCol, float64(len(all))/dur.Seconds(),
			ms(pct(all, 0.5)), ms(pct(all, 0.95)), ms(pct(all, 1)), float64(reqs)/float64(max(len(all), 1)))
	}
}

// A repository with many refs: the manifest holds every ref, so each push
// reads, writes and reads back all of them.
func TestPerfRefs(t *testing.T) {
	e := newPerfEnv(t, 1)
	t.Logf("store delay %s", storeDelay(t))
	t.Logf("| Refs | Manifest KiB | Push of one ref ms, p50 | ls-remote ms, p50 |")
	t.Logf("|---|---|---|---|")
	for _, n := range []int{100, 1000, 10000} {
		repo := fmt.Sprintf("refs-%d", n)
		id := e.createRepo(repo)
		dir := t.TempDir()
		mustGit(t, dir, "init", "-q", "-b", "main")
		mustGit(t, dir, "commit", "-q", "--allow-empty", "-m", "seed")
		var stdin strings.Builder
		for i := range n {
			fmt.Fprintf(&stdin, "create refs/tags/v%05d HEAD\n", i)
		}
		cmd := exec.CommandContext(t.Context(), "git", "update-ref", "--stdin")
		cmd.Dir, cmd.Stdin = dir, strings.NewReader(stdin.String())
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("update-ref: %v\n%s", err, out)
		}
		mustGit(t, dir, "push", "-q", e.url(0, repo), "HEAD:refs/heads/main", "refs/tags/*:refs/tags/*")

		push, ls := make([]time.Duration, 0, 10), make([]time.Duration, 0, 10)
		for i := range 10 {
			mustGit(t, dir, "commit", "-q", "--allow-empty", "-m", strconv.Itoa(i))
			d, _ := timeGit(t, dir, "push", "-q", e.url(0, repo), "HEAD:refs/heads/main")
			push = append(push, d)
			d, _ = timeGit(t, dir, "ls-remote", "-q", e.url(0, repo))
			ls = append(ls, d)
		}
		slices.Sort(push)
		slices.Sort(ls)
		o, err := e.store.Get(t.Context(), manifest.Key(id), "")
		if err != nil {
			t.Fatal(err)
		}
		_ = o.Body.Close()
		t.Logf("| %d | %d | %s | %s |", n, o.Size>>10, ms(pct(push, 0.5)), ms(pct(ls, 0.5)))
	}
}

// writeWebhooks writes a webhook config that sends every acme repository's
// events to a receiver that accepts them, and returns its path.
func writeWebhooks(t *testing.T) string {
	t.Helper()
	recv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(recv.Close)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "secret"), []byte("webhook secret only for testing!\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	config := `{"webhooks": [{"name": "tekton", "url": "` + recv.URL + `", "repos": ["acme/*"], "secret_file": "` + filepath.Join(dir, "secret") + `"}]}`
	if err := os.WriteFile(filepath.Join(dir, "webhooks.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "webhooks.json")
}

// Idle repositories cost store requests: maintenance reads every manifest each
// sweep, and so does the event bridge. Both read -sweep-workers manifests at
// once.
func TestPerfRepos(t *testing.T) {
	e := newPerfEnv(t, 0)
	e.proxy.keepTimes = true
	signer, err := signing.LoadSigner(keyDir)
	if err != nil {
		t.Fatal(err)
	}
	hooks := writeWebhooks(t)
	t.Logf("store delay %s", storeDelay(t))
	t.Logf("| Repositories | Maintenance sweep s | Event bridge sweep s | Manifest GETs per minute, both |")
	t.Logf("|---|---|---|---|")
	created := 0
	var failed atomic.Int64
	for _, n := range []int{1000, 10000} {
		// Created directly in the bucket, without the delay, 8 at a time. Even
		// so, macOS can run out of ephemeral ports near 10,000, so a failed
		// creation is logged and the row counts the repositories that exist.
		next := make(chan int)
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				w := wal.NewWriter(e.store, guardFor(e.store, signer), signer, time.Now)
				for i := range next {
					if _, err := createrepo.Create(t.Context(), e.store, w, wal.Actor{}, "acme", fmt.Sprintf("idle-%05d", i), nil); err != nil {
						t.Log(err)
						failed.Add(1)
					}
				}
			})
		}
		for i := created; i < n; i++ {
			next <- i
		}
		close(next)
		wg.Wait()
		created = n

		// The pod takes the free maintenance lease and sweeps at once.
		since := time.Now()
		e.startPod()
		for e.proxy.firstBurst(since, 5*time.Second) == 0 || time.Since(e.lastManifest()) < 10*time.Second {
			time.Sleep(time.Second)
		}
		maint := e.proxy.firstBurst(since, 5*time.Second)
		e.stopPods()

		e.startPod("-webhooks="+hooks, "-public-url=https://git.example.com")
		gets0 := len(e.proxy.manifestTimes())
		start := time.Now()
		for e.metric("margit_eventbridge_sweep_duration_seconds_count", "") < 3 {
			time.Sleep(time.Second)
		}
		bridge := e.metric("margit_eventbridge_sweep_duration_seconds_sum", "") / e.metric("margit_eventbridge_sweep_duration_seconds_count", "")
		perMin := float64(len(e.proxy.manifestTimes())-gets0) / time.Since(start).Minutes()
		e.stopPods()
		t.Logf("| %d | %.1f | %.1f | %.0f |", int64(n)-failed.Load(), maint.Seconds(), bridge, perMin)
	}
}

// stopPods stops every pod and waits for it to exit.
func (e *perfEnv) stopPods() {
	for _, p := range e.pods {
		if err := p.stop(); err != nil {
			e.t.Error(err)
		}
	}
	e.pods = e.pods[:0]
}

func (e *perfEnv) lastManifest() time.Time {
	m := e.proxy.manifestTimes()
	if len(m) == 0 {
		return time.Time{}
	}
	return m[len(m)-1]
}

func (p *latencyProxy) manifestTimes() []time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.manifests)
}

// addBlobs commits n files of 1 MiB of random bytes in dir, named from seed.
func addBlobs(t *testing.T, dir string, seed, n int) {
	t.Helper()
	r := rand.NewChaCha8([32]byte{byte(seed), byte(seed >> 8)})
	buf := make([]byte, 1<<20)
	for i := range n {
		_, _ = r.Read(buf)
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("blob-%d-%04d", seed, i)), buf, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mustGit(t, dir, "add", ".")
	mustGit(t, dir, "commit", "-q", "-m", strconv.Itoa(seed))
}

// A large repository sits in one pack, and a bot pushes to it about once a
// second for compactFor. Maintenance merges the bot's packs geometrically and
// leaves the large pack alone.
func TestPerfCompact(t *testing.T) {
	const compactFor = 5 * time.Minute
	t.Logf("store delay %s", storeDelay(t))
	t.Logf("| Size MiB | Compactions | Compaction mean s | Bot updates | Push p50 ms | Push p95 ms | Push max ms | CAS conflicts | Gave up | Live packs after |")
	t.Logf("|---|---|---|---|---|---|---|---|---|---|")
	for _, size := range []int{200, 1024} {
		// A fresh bucket per size, so the sweep compacts only this repository.
		e := newPerfEnv(t, 1)
		repo := fmt.Sprintf("compact-%d", size)
		id := e.createRepo(repo)
		src := t.TempDir()
		mustGit(t, src, "init", "-q", "-b", "main")
		addBlobs(t, src, 0, size)
		mustGit(t, src, "push", "-q", e.url(0, repo), "HEAD:refs/heads/main")

		count0 := e.metric("margit_compaction_duration_seconds_count", "")
		sum0 := e.metric("margit_compaction_duration_seconds_sum", "")
		conflicts0 := e.metric("margit_pushes_total", `result="conflict"`)
		bot := runBot(t, e.url(0, repo), "main", "bot.yaml", until(time.Now().Add(compactFor)), nil)

		n := e.metric("margit_compaction_duration_seconds_count", "") - count0
		mean := 0.0
		if n > 0 {
			mean = (e.metric("margit_compaction_duration_seconds_sum", "") - sum0) / n
		}
		snap, err := manifest.Read(t.Context(), e.store, id)
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(bot.latency)
		t.Logf("| %d | %.0f | %.1f | %d | %s | %s | %s | %.0f | %d | %d |", size,
			n, mean, len(bot.latency),
			ms(pct(bot.latency, 0.5)), ms(pct(bot.latency, 0.95)), ms(pct(bot.latency, 1)),
			e.metric("margit_pushes_total", `result="conflict"`)-conflicts0, bot.gaveUp, len(snap.Manifest.GetPacks()))
		e.stopPods()
	}
}

// podSeq numbers the pods a test binary starts, so pods started after others
// stopped don't overwrite their profiles.
var podSeq atomic.Int64

// statsEnv names the file a pod writes its podStats to, and profilesEnv the
// directory it writes a heap profile to every hour.
const (
	statsEnv    = "MARGIT_PERF_STATS"
	profilesEnv = "MARGIT_PERF_PROFILES"
)

// podStats is what a pod's process knows about itself.
type podStats struct {
	// Taken is right before the pod read Memory.
	Taken time.Time

	Goroutines, Files int
	Heap              uint64

	// CPU is the processor time of the pod and of the git processes it has
	// waited for, in nanoseconds.
	CPU int64

	// Memory holds the runtime/metrics memory classes in bytes, which tell
	// resident memory the heap doesn't account for apart.
	Memory map[string]uint64
}

func init() {
	name := os.Getenv(statsEnv)
	if name == "" || len(os.Args) < 2 || os.Args[1] != "serve" {
		return
	}
	go func() {
		dir := os.Getenv(profilesEnv)
		for n := 0; ; n++ {
			if err := writeStats(name); err != nil {
				panic(err)
			}
			if dir != "" && n%3600 == 0 {
				// A profile is diagnostic, so failing to write one doesn't
				// stop the pod under measurement.
				if err := writeHeap(dir, n/3600); err != nil {
					fmt.Fprintln(os.Stderr, "heap profile:", err)
				}
			}
			time.Sleep(time.Second)
		}
	}()
}

// writeHeap writes the heap profile of hour h, which go tool pprof reads.
func writeHeap(dir string, h int) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.Create(filepath.Join(dir, fmt.Sprintf("heap-%02d.pb.gz", h)))
	if err != nil {
		return err
	}
	if err := pprof.Lookup("heap").WriteTo(f, 0); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// memoryClasses reads every /memory/classes/ metric of the runtime.
func memoryClasses() map[string]uint64 {
	var samples []metrics.Sample
	for _, d := range metrics.All() {
		if strings.HasPrefix(d.Name, "/memory/classes/") {
			samples = append(samples, metrics.Sample{Name: d.Name})
		}
	}
	metrics.Read(samples)
	m := make(map[string]uint64, len(samples))
	for _, s := range samples {
		m[strings.TrimSuffix(strings.TrimPrefix(s.Name, "/memory/classes/"), ":bytes")] = s.Value.Uint64()
	}
	return m
}

func writeStats(name string) error {
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	fds, err := os.ReadDir("/dev/fd")
	if err != nil {
		return err
	}
	st := podStats{Taken: time.Now(), Goroutines: runtime.NumGoroutine(), Files: len(fds), Heap: mem.HeapInuse, Memory: memoryClasses()}
	for _, who := range []int{syscall.RUSAGE_SELF, syscall.RUSAGE_CHILDREN} {
		var u syscall.Rusage
		if err := syscall.Getrusage(who, &u); err != nil {
			return err
		}
		st.CPU += u.Utime.Nano() + u.Stime.Nano()
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if err := os.WriteFile(name+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(name+".tmp", name)
}

func (p *perfPod) loadStats() (podStats, error) {
	var st podStats
	b, err := os.ReadFile(p.stats)
	if err != nil {
		return st, err
	}
	err = json.Unmarshal(b, &st)
	return st, err
}

func (p *perfPod) readStats(t *testing.T) podStats {
	t.Helper()
	st, err := p.loadStats()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// memory returns the resident memory of the largest pod, without and with its
// git processes. Memory that git processes share counts once for each.
func (e *perfEnv) memory() (pod, tree int64) {
	e.t.Helper()
	out, err := exec.CommandContext(e.t.Context(), "ps", "-axo", "pid=,ppid=,rss=").Output()
	if err != nil {
		e.t.Logf("ps: %v", err)
		return 0, 0
	}
	rss, children := map[int]int64{}, map[int][]int{}
	for line := range strings.Lines(string(out)) {
		var pid, parent int
		var kb int64
		if _, err := fmt.Sscan(line, &pid, &parent, &kb); err == nil {
			rss[pid] = kb << 10
			children[parent] = append(children[parent], pid)
		}
	}
	for _, p := range e.pods {
		var sum int64
		pids := []int{p.proc.Pid}
		for i := 0; i < len(pids); i++ {
			sum += rss[pids[i]]
			pids = append(pids, children[pids[i]]...)
		}
		pod, tree = max(pod, rss[p.proc.Pid]), max(tree, sum)
	}
	return pod, tree
}

// machine returns the machine's 1-minute load average and the share of its
// memory that macOS counts as available, in percent.
func machine(ctx context.Context) (load float64, free int, err error) {
	out, err := exec.CommandContext(ctx, "sysctl", "-n", "vm.loadavg", "kern.memorystatus_level").Output()
	if err != nil {
		return 0, 0, fmt.Errorf("sysctl: %w", err)
	}

	// vm.loadavg prints "{ 1m 5m 15m }".
	f := strings.Fields(string(out))
	if len(f) != 6 {
		return 0, 0, fmt.Errorf("sysctl: %q", out)
	}
	if load, err = strconv.ParseFloat(f[1], 64); err != nil {
		return 0, 0, fmt.Errorf("load %q: %w", f[1], err)
	}
	if free, err = strconv.Atoi(f[5]); err != nil {
		return 0, 0, fmt.Errorf("free memory %q: %w", f[5], err)
	}
	return load, free, nil
}

// Three pods serve one busy repository and 100 idle ones for
// MARGIT_PERF_SOAK, with webhooks on: three bots push to one branch, ten
// pollers fetch once a second each. Every five minutes it reports latency,
// the live pack count, the resources of the pod that uses the most of each,
// the machine's highest load and its lowest free memory. Every hour it logs
// each pod's runtime memory classes, and each pod writes a heap profile to the
// test's artifacts.
// CPU is in cores, averaged over the row. The memory of the process is the
// peak of one sample a second, and the heap is that at the end of the row. The
// cache is the sum over the pods. A failed fetch or bot step fails the test, but the load goes on.
func TestPerfSoak(t *testing.T) {
	soak := envDuration(t, "MARGIT_PERF_SOAK", time.Hour)
	hooks := writeWebhooks(t)
	e := newPerfEnv(t, 3, "-webhooks="+hooks, "-public-url=https://git.example.com")
	for i := range 100 {
		e.createRepo(fmt.Sprintf("idle-%03d", i))
	}
	repo := "soak"
	id := e.createRepo(repo)
	src := t.TempDir()
	fillRepo(t, src, 50)
	mustGit(t, src, "push", "-q", e.url(0, repo), "HEAD:refs/heads/main")

	var mu sync.Mutex
	var pushes, fetches []time.Duration
	var gaveUp, maxPacks int
	deadline := time.Now().Add(soak)
	var wg sync.WaitGroup
	for i := range 3 {
		wg.Go(func() {
			// runBot returns early when a step fails, and each start needs
			// disk for a new clone.
			for ; !until(deadline)(); time.Sleep(time.Minute) {
				runBot(t, e.url(i, repo), "main", fmt.Sprintf("bot-%d.yaml", i), until(deadline), func(d time.Duration, ok bool) {
					mu.Lock()
					defer mu.Unlock()
					if ok {
						pushes = append(pushes, d)
					} else {
						gaveUp++
					}
				})
			}
		})
	}
	for i := range 10 {
		dir := t.TempDir()
		mustGit(t, dir, "clone", "-q", "--bare", "-c", noDetach+"=false", e.url(i%3, repo), "c")
		wg.Go(func() {
			for !until(deadline)() {
				s := time.Now()
				if out, err := git(t, filepath.Join(dir, "c"), "fetch", "-q", "origin", "+refs/heads/*:refs/heads/*"); err != nil {
					t.Errorf("fetch: %v\n%s", err, out)
					time.Sleep(time.Second)
					continue
				}
				d := time.Since(s)
				mu.Lock()
				fetches = append(fetches, d)
				mu.Unlock()
				time.Sleep(time.Second - d)
			}
		})
	}

	t.Logf("store delay %s, soak %s", storeDelay(t), soak)
	t.Logf("| Minute | Updates | Push p95 ms | Fetch p95 ms | Max live packs | Gave up | Goroutines | Open files | Heap MiB | Pod MiB | With git MiB | CPU cores | Cache MiB | Load | Free %% |")
	t.Logf("|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|")
	start, last := time.Now(), time.Now()
	loggedMachine := false
	cpu := make([]int64, len(e.pods))
	for i, p := range e.pods {
		cpu[i] = p.readStats(t).CPU
	}
	for w := 5 * time.Minute; w < soak+5*time.Minute; w += 5 * time.Minute {
		next := start.Add(min(w, soak))
		var podMem, treeMem int64
		// A row without a machine sample shows a load of -1.
		load, free := -1.0, 100
		for time.Now().Before(next) {
			if l, f, err := machine(t.Context()); err == nil {
				load, free = max(load, l), min(free, f)
			} else if !loggedMachine {
				t.Log(err)
				loggedMachine = true
			}
			if snap, err := manifest.Read(t.Context(), e.store, id); err == nil {
				maxPacks = max(maxPacks, len(snap.Manifest.GetPacks()))
			}
			pod, tree := e.memory()
			podMem, treeMem = max(podMem, pod), max(treeMem, tree)
			time.Sleep(time.Second)
		}
		var top podStats
		hourly := w%time.Hour == 0 || w >= soak
		for i, p := range e.pods {
			st := p.readStats(t)
			if hourly {
				t.Logf("pod %d memory classes MiB: %s", i, classesMiB(st.Memory))
			}
			top.Goroutines, top.Files, top.Heap = max(top.Goroutines, st.Goroutines), max(top.Files, st.Files), max(top.Heap, st.Heap)
			top.CPU = max(top.CPU, st.CPU-cpu[i])
			cpu[i] = st.CPU
		}
		cores := float64(top.CPU) / float64(time.Since(last))
		last = time.Now()
		cache := e.metric("margit_cache_size_bytes", "")
		mu.Lock()
		p, f := slices.Sorted(slices.Values(pushes)), slices.Sorted(slices.Values(fetches))
		row := fmt.Sprintf("| %.0f | %d | %d | %d | %d | %d | %d | %d | %d | %s | %s | %.2f | %.0f | %.1f | %d |", time.Since(start).Minutes(), len(p),
			pct(p, 0.95).Milliseconds(), pct(f, 0.95).Milliseconds(), maxPacks, gaveUp,
			top.Goroutines, top.Files, top.Heap>>20, mib(podMem), mib(treeMem), cores, cache/(1<<20), load, free)
		pushes, fetches, maxPacks, gaveUp = nil, nil, 0, 0
		mu.Unlock()
		t.Log(row)
	}
	wg.Wait()
}

// classesMiB formats memory classes in MiB, sorted by name.
func classesMiB(m map[string]uint64) string {
	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(m)) {
		fmt.Fprintf(&b, "%s=%.1f ", k, float64(m[k])/(1<<20))
	}
	return strings.TrimSpace(b.String())
}
