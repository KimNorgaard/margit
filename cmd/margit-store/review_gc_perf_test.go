//go:build e2e && perf

package main

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	// The workload that docs/adr/0094-review-node-retention.md requires.
	reviewGCLive  = 1_100_000
	reviewGCDead  = 432_000
	reviewGCDelay = 20 * time.Millisecond

	// The first pass has read both trees for its batch by then, and leaves nearly all
	// deletes to the pass after the restart.
	reviewGCRestartAt = 1000

	// How long the full run waits for GC after the setup, and the time that go test must
	// leave for the whole test.
	reviewGCLimit   = 10 * time.Hour
	reviewGCTimeout = reviewGCLimit + time.Hour

	// Below this many accepted updates per second, the pods didn't have the load of 1
	// push per second that the ADR requires.
	reviewGCMinRate = 0.95

	// reviewGCEnv turns on the full run if it is "full".
	reviewGCEnv = "MARGIT_PERF_REVIEW_GC"
)

// reviewGCPass is one pass of GC over the review nodes, as the proxies see it.
type reviewGCPass struct {
	pod int

	// start is when GC read the seeded observation, right before its first listing of
	// the nodes. end is when it had deleted that observation, which it does only after
	// a pass without an error. It is zero for a pass that didn't finish.
	start, end time.Time

	// deleted counts the seeded unreachable nodes that the store said it deleted.
	deleted int
}

// reviewGCWatch finds the passes in the replies of the store to all pods.
type reviewGCWatch struct {
	ages   seedAges
	bucket string

	mu     sync.Mutex
	owner  int // the last pod that listed the observations, which only GC does, or -1
	passes []reviewGCPass
}

// record takes a reply to the pod with this number.
func (w *reviewGCWatch) record(pod int, resp *http.Response) {
	if resp.StatusCode/100 != 2 {
		return
	}
	r := resp.Request
	key := strings.TrimPrefix(r.URL.Path, "/"+w.bucket+"/")
	node, isNode := strings.CutPrefix(key, w.ages.seed.prefix())
	w.mu.Lock()
	defer w.mu.Unlock()
	last := len(w.passes) - 1
	switch {
	case r.Method == http.MethodGet && r.URL.Query().Get("prefix") == w.ages.seed.observations():
		w.owner = pod
	case r.Method == http.MethodGet && key == w.ages.observation:
		w.passes = append(w.passes, reviewGCPass{pod: pod, start: time.Now()})
	case r.Method != http.MethodDelete || last < 0 || w.passes[last].pod != pod:
	case key == w.ages.observation:
		w.passes[last].end = time.Now()
	case isNode && ulid.Valid(node) && node[10:18] == seedDeadTag:
		w.passes[last].deleted++
	}
}

// seen returns the pod that runs GC, or -1, and the passes so far.
func (w *reviewGCWatch) seen() (owner int, passes []reviewGCPass) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.owner, slices.Clone(w.passes)
}

// restartDue reports whether the first pass has deleted at least n seeded nodes. It
// returns an error if owner, the pod that runs GC now, isn't pod, or if that pass isn't a
// running one of pod or isn't the only one, because a restart of pod then doesn't
// interrupt GC.
func restartDue(pod, owner int, passes []reviewGCPass, n int) (bool, error) {
	// A new owner lists the observations before its pass shows up in passes.
	if owner != pod {
		return false, fmt.Errorf("GC moved from pod %d to pod %d, with passes %+v", pod, owner, passes)
	}
	if len(passes) == 0 {
		return false, nil
	}
	if p := passes[0]; len(passes) > 1 || p.pod != pod || !p.end.IsZero() {
		return false, fmt.Errorf("want one running pass of pod %d, got %+v", pod, passes)
	}
	return passes[0].deleted >= n, nil
}

// reviewGCRun is what one run measured.
type reviewGCRun struct {
	live, dead int

	passes []reviewGCPass

	// stopping is right before the pod of the first pass got the signal to stop, and
	// stopped is when it had exited. The pod gives up its lease in between, so the
	// second pass can start before stopped.
	stopping, stopped time.Time

	load pacedResult

	// stored counts all review nodes that are left, and garbage the seeded unreachable
	// ones among them. observed and current count the nodes of the two trees.
	stored, garbage, observed, current int
}

// problems returns why r isn't a valid run. Only a full one has to keep up the push load.
func (r reviewGCRun) problems(full bool) []string {
	var p []string
	add := func(bad bool, format string, args ...any) {
		if bad {
			p = append(p, fmt.Sprintf(format, args...))
		}
	}
	if len(r.passes) == 2 {
		first, second := r.passes[0], r.passes[1]
		add(!first.end.IsZero() || first.deleted < 1 || first.deleted >= r.dead, "the restart didn't come during the deletes of the first pass: %d of %d deleted, finished %t", first.deleted, r.dead, !first.end.IsZero())
		add(!second.start.After(r.stopping), "the second pass started before the restart")
		add(second.end.IsZero(), "the second pass didn't finish")
		add(second.deleted < 1, "the second pass deleted nothing")
	} else {
		add(true, "%d passes, want the interrupted one and its replacement", len(r.passes))
	}
	add(r.garbage != 0, "%d seeded unreachable nodes left", r.garbage)
	add(r.observed != r.live, "the observed index has %d nodes, want %d", r.observed, r.live)
	add(r.current < r.live, "the current index has %d nodes, want at least %d", r.current, r.live)
	add(r.stored < r.current, "%d nodes stored, fewer than the %d of the current index", r.stored, r.current)
	add(r.load.inTime == 0, "no push was accepted during GC")
	if full {
		_, ok := r.load.p95()
		add(!ok, "more than 5%% of the %d due updates weren't accepted, so there is no p95", r.load.due)
		add(r.load.rate() < reviewGCMinRate, "%.3f updates per second, want at least %.2f", r.load.rate(), reviewGCMinRate)
		add(len(r.passes) > 0 && !r.load.bots.ran.start.Before(r.passes[0].start), "the pushes started after the first pass")
	}
	return p
}

// log prints the passes and the push load.
func (r reviewGCRun) log(t *testing.T) {
	t.Helper()
	t.Logf("| Pass | Pod | Seconds | Seeded nodes deleted | Finished |")
	t.Logf("|---|---|---|---|---|")
	for i, p := range r.passes {
		end := p.end
		if end.IsZero() {
			end = r.stopped
		}
		t.Logf("| %d | %d | %.1f | %d | %t |", i+1, p.pod, end.Sub(p.start).Seconds(), p.deleted, !p.end.IsZero())
	}
	if n := len(r.passes); n > 1 {
		t.Logf("%.1f s from the start of the first pass to the end of the last. After the signal, the pod took %.1f s to exit and the last pass started after %.1f s",
			r.passes[n-1].end.Sub(r.passes[0].start).Seconds(), r.stopped.Sub(r.stopping).Seconds(), r.passes[n-1].start.Sub(r.stopping).Seconds())
	}

	l := r.load
	p95 := "none"
	if d, ok := l.p95(); ok {
		p95 = ms(d)
	}
	t.Logf("| Updates due | Accepted in time | Updates/s | Not started | Retries | Gave up | 429 | Due to accepted p95 ms | Lag p50 ms | Lag p95 ms | Lag max ms |")
	t.Logf("|---|---|---|---|---|---|---|---|---|---|---|")
	t.Logf("| %d | %d | %.3f | %d | %d | %d | %d | %s | %s | %s | %s |", l.due, l.inTime, l.rate(), l.missed(), l.retries(), l.bots.gaveUp, l.bots.busy,
		p95, ms(pct(l.lag, 0.5)), ms(pct(l.lag, 0.95)), ms(pct(l.lag, 1)))
	t.Logf("| Scenario | Bots | Stage | Count | Total ms | p50 ms | p95 ms | max ms |")
	t.Logf("|---|---|---|---|---|---|---|---|")
	for _, row := range stageRows("review GC", pacedBots, l.bots) {
		t.Log(row)
	}
	t.Logf("%d nodes left that the current index doesn't name, %d of them seeded as unreachable, %d nodes in the observed index and %d in the current one",
		r.stored-r.current, r.garbage, r.observed, r.current)
}

// reviewGCPod is a pod with a proxy of its own, so its requests can be told apart.
type reviewGCPod struct {
	*perfPod
	url string

	// heap waits for a sample from after end and returns the heap use from when the pod
	// was ready until end.
	heap func(end time.Time) (heapUse, error)
}

// watchPodHeap starts to collect the heap samples of p.
func watchPodHeap(p *perfPod, start time.Time) func(end time.Time) (heapUse, error) {
	type result struct {
		samples []heapSample
		err     error
	}

	// With the buffers, a test that stops early leaves no collector blocked.
	ended, results := make(chan time.Time, 1), make(chan result, 1)
	go func() {
		samples, err := collectHeap(p.loadStats, ended)
		results <- result{samples, err}
	}()
	return func(end time.Time) (heapUse, error) {
		ended <- end
		r := <-results
		if r.err != nil {
			return heapUse{}, r.err
		}
		return heapPeak(r.samples, span{start, end})
	}
}

// runReviewGC seeds a repository, lets three pods maintain it while four bots push
// through the two that don't run GC, and restarts the pod that does once it has deleted
// restartAt nodes. It returns after the next pass that finishes, and checks both
// trees without pods. It fails the test if it still waits for GC when limit has passed
// since the setup. The limit doesn't cover the work after that pass.
func runReviewGC(t *testing.T, live, dead, restartAt int, limit time.Duration) reviewGCRun {
	t.Helper()

	// The proxies send up to 32 requests at a time for each pod. With the 2 idle
	// connections of the default transport, most of them would open a new one, and
	// macOS runs out of ports.
	old, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		t.Fatalf("the default transport is a %T", http.DefaultTransport)
	}
	transport := old.Clone()
	transport.MaxIdleConns, transport.MaxIdleConnsPerHost = 256, 256
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = old })

	r := newReviewPerf(t, 1, 0)

	// The bots start from a commit without history, as in TestPerfReview.
	release := holdMaintenance(t, r.store)
	r.startPod(r.podFlags...)
	r.pushBranches(mustGit(t, r.seed.work, "commit-tree", "-m", "bots", r.seed.base+"^{tree}"), "refs/heads/bot-%d", pacedBots)
	r.stopPods()
	release()

	g := gcSeed{
		repoID: r.seed.repoID, marker: crashMarker, account: r.alice.accountID, signer: r.seed.signer,
		live: live, dead: dead, now: time.Now(),
	}
	observed := g.store(t, r.store).Manifest.GetReview()
	var observations []string
	for e, err := range r.store.List(t.Context(), g.observations(), "") {
		if err != nil {
			t.Fatal(err)
		}
		observations = append(observations, e.Key)
	}
	if len(observations) != 1 {
		t.Fatalf("observations %q, want the seeded one", observations)
	}
	t.Logf("seeded %d live and %d unreachable nodes in %s, store delay %s", live, dead, time.Since(g.now).Round(time.Second), reviewGCDelay)

	w := &reviewGCWatch{ages: seedAges{g, observations[0]}, bucket: r.bucket, owner: -1}
	var pods []reviewGCPod
	start := func() {
		n := len(pods)
		proxy, addr := startLatencyProxy(t, s3Endpoint(), reviewGCDelay)
		proxy.modify = func(resp *http.Response) error {
			w.record(n, resp)
			return w.ages.modify(resp, w.bucket, func(err error) { t.Errorf("date a listing: %v", err) })
		}
		r.purl = addr
		i := r.startPod(r.podFlags...)
		pods = append(pods, reviewGCPod{r.pods[i], r.url(i, "widgets"), watchPodHeap(r.pods[i], time.Now())})
	}
	logHeap := func(n int) {
		u, err := pods[n].heap(time.Now())
		if err != nil {
			t.Errorf("pod %d: %v", n, err)
			return
		}
		t.Logf("pod %d: sampled peak of %.1f MiB of Go heap objects in %d samples, longest gap %.1f s", n, float64(u.peak)/(1<<20), u.samples, u.gap.Seconds())
	}

	// GC starts only once every pod has the packs.
	release = holdMaintenance(t, r.store)
	for range 3 {
		start()
	}
	r.warm()
	release()

	deadline := time.Now().Add(limit)
	var podMem, treeMem int64
	wait := func(what string, done func(owner int, passes []reviewGCPass) bool) {
		t.Helper()
		for n := 0; ; n++ {
			owner, passes := w.seen()
			if done(owner, passes) {
				return
			}
			if t.Failed() || time.Now().After(deadline) {
				t.Fatalf("gave up waiting for %s, with passes %+v", what, passes)
			}
			if n%10 == 0 {
				pod, tree := r.memory()
				podMem, treeMem = max(podMem, pod), max(treeMem, tree)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	wait("GC to start", func(owner int, _ []reviewGCPass) bool { return owner >= 0 })
	owner, _ := w.seen()
	var urls []string
	for i, p := range pods {
		if i != owner {
			urls = append(urls, p.url)
		}
	}

	run := reviewGCRun{live: live, dead: dead}
	s := newPacedStop()
	var bots sync.WaitGroup
	bots.Go(func() { run.load = runPacedBots(t, s, urls) })
	endLoad := func() { s.stop(); bots.Wait() }
	t.Cleanup(endLoad)

	due := func(now int, passes []reviewGCPass) bool {
		t.Helper()
		ok, err := restartDue(owner, now, passes, restartAt)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	wait("the first deletes", due)

	// The collector needs one more sample, so the pod deletes for another second or two,
	// and could lose its lease meanwhile.
	logHeap(owner)
	due(w.seen())
	run.stopping = time.Now()
	if err := pods[owner].stop(); err != nil {
		t.Errorf("stop the pod that runs GC: %v", err)
	}
	run.stopped = time.Now()
	r.pods = slices.DeleteFunc(r.pods, func(p *perfPod) bool { return p == pods[owner].perfPod })

	// Any of the three pods can take the lease now, also one that serves bots.
	start()
	wait("the replacement pass", func(_ int, passes []reviewGCPass) bool { return !passes[len(passes)-1].end.IsZero() })
	endLoad()
	for n := range pods {
		if n != owner {
			logHeap(n)
		}
	}
	t.Logf("largest pod: %s MiB resident, %s MiB with its git processes", mib(podMem), mib(treeMem))
	r.stopPods()
	_, run.passes = w.seen()

	// The logs tell which batches a pass finished, and why one failed.
	for n, p := range pods {
		b, err := os.ReadFile(filepath.Join(filepath.Dir(p.stats), "stderr"))
		if err == nil {
			err = os.WriteFile(filepath.Join(t.ArtifactDir(), fmt.Sprintf("stderr-%d", n)), b, 0o600)
		}
		if err != nil {
			t.Errorf("keep the log of pod %d: %v", n, err)
		}
		t.Logf("pod %d finished %d batches of review nodes", n, strings.Count(string(b), "gc: finished batch of review nodes"))
	}

	var err error
	if run.stored, run.garbage, err = storedNodes(t.Context(), r.store, g.repoID); err != nil {
		t.Fatal(err)
	}

	// Read checks the signed root, and the walks every node below it.
	snap, err := guardFor(r.store, r.seed.signer).Read(t.Context(), g.repoID)
	if err != nil {
		t.Fatal(err)
	}
	if m := snap.Manifest; m.GetReview().GetThroughSeq() != m.GetSeq() {
		t.Errorf("the current index is complete through seq %d of %d", m.GetReview().GetThroughSeq(), m.GetSeq())
	}
	count := func(name string, review *margitv1.ReviewState) (n int) {
		t.Helper()
		tree := reviewindex.Tree{RepoID: g.repoID, ManifestVersion: snap.Manifest.GetSchemaVersion(), Review: review}
		if err := reviewindex.WalkParallel(t.Context(), r.store, tree, func(string) error { n++; return nil }); err != nil {
			t.Errorf("walk the %s index: %v", name, err)
		}
		return n
	}
	run.observed, run.current = count("observed", observed), count("current", snap.Manifest.GetReview())
	return run
}

// checkReviewGC logs run and fails the test if it isn't valid.
func checkReviewGC(t *testing.T, run reviewGCRun, full bool) {
	t.Helper()
	run.log(t)
	for _, p := range run.problems(full) {
		t.Error(p)
	}
}

// The GC run of ADR 0094 with a restart, at full size. It takes hours and tens of
// gigabytes, so it needs MARGIT_PERF_REVIEW_GC=full, a store of its own on this machine
// in MARGIT_TEST_S3_ENDPOINT, and a -timeout of 12h.
func TestPerfReviewGC(t *testing.T) {
	switch v := os.Getenv(reviewGCEnv); v {
	case "":
		t.Skipf("set %s=full to run it", reviewGCEnv)
	case "full":
	default:
		t.Fatalf("%s=%q, want full", reviewGCEnv, v)
	}
	if d, ok := t.Deadline(); ok && time.Until(d) < reviewGCTimeout {
		t.Fatalf("go test ends in %s, want a -timeout of 12h", time.Until(d).Round(time.Minute))
	}
	isolate(t)
	if err := checkLoopback(os.Getenv("MARGIT_TEST_S3_ENDPOINT")); err != nil {
		t.Fatalf("MARGIT_TEST_S3_ENDPOINT: %v", err)
	}
	checkNoBuckets(t)
	checkReviewGC(t, runReviewGC(t, reviewGCLive, reviewGCDead, reviewGCRestartAt, reviewGCLimit), true)
}

// The same run on a small index. It checks the test itself, and its times say nothing
// about the workload of the ADR.
func TestReviewGCRestart(t *testing.T) {
	checkReviewGC(t, runReviewGC(t, 500, 1000, 20, 5*time.Minute), false)
}

// checkLoopback returns an error unless endpoint is the root URL of a server on this
// machine. The proxies expect a bucket right below the root. endpoint can hold
// credentials, so no error quotes it. An error of url.Parse would.
func checkLoopback(endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil {
		return errors.New("not a valid URL")
	}
	if host := u.Hostname(); host != "localhost" && !net.ParseIP(host).IsLoopback() {
		return errors.New("not a URL with a loopback address")
	}
	if u.User != nil || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("the URL has more than a scheme, a host and a port")
	}
	return nil
}

// checkNoBuckets fails the test if the store has a bucket, because someone else then uses
// it.
func checkNoBuckets(t *testing.T) {
	t.Helper()
	cfg, err := awsconfig.LoadDefaultConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	endpoint := s3Endpoint()
	out, err := awss3.NewFromConfig(cfg, func(o *awss3.Options) {
		o.BaseEndpoint = &endpoint
		o.UsePathStyle = true
	}).ListBuckets(t.Context(), &awss3.ListBucketsInput{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Buckets) > 0 {
		t.Fatalf("the store has %d buckets, want a new one", len(out.Buckets))
	}
}

func TestCheckLoopback(t *testing.T) {
	for endpoint, ok := range map[string]bool{
		"http://127.0.0.1:7171": true, "http://localhost:7171": true, "http://[::1]:7171": true, "http://localhost:7171/": true,
		"": false, "127.0.0.1": false, "https://s3.amazonaws.com": false, "http://10.0.0.1:7070": false, "http://localhost.example.com": false,
		"http://key:hunter2@localhost:7171": false, "http://hunter2@localhost:7171": false, "http://key:hunter2@10.0.0.1": false, "http://key:hunter2@localhost:x": false,
		"http://localhost:7171/hunter2": false, "http://localhost:7171/?key=hunter2": false, "http://localhost:7171/#hunter2": false,
	} {
		err := checkLoopback(endpoint)
		if (err == nil) != ok {
			t.Errorf("%q: %v, want ok %t", endpoint, err, ok)
		}
		if err != nil && strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%q: the error %q quotes it", endpoint, err)
		}
	}
}

func TestReviewGCWatch(t *testing.T) {
	l := newAgedListing()
	w := &reviewGCWatch{ages: l.seedAges, bucket: "b", owner: -1}
	reply := func(pod int, method, path string, status int) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, "http://localhost/b"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		w.record(pod, &http.Response{StatusCode: status, Request: req})
	}
	var live, dead string
	for n := range l.seed.live + l.seed.dead {
		if key := "/" + l.node(n); strings.Contains(key, seedDeadTag) {
			dead = key
		} else {
			live = key
		}
	}
	observation := "/" + l.observation

	reply(2, http.MethodGet, "?list-type=2&prefix=names/", http.StatusOK)
	if owner, passes := w.seen(); owner != -1 || len(passes) != 0 {
		t.Fatalf("pod %d runs GC with passes %+v before any listed the observations", owner, passes)
	}
	reply(1, http.MethodGet, "?list-type=2&prefix="+l.seed.observations(), http.StatusOK)
	reply(1, http.MethodGet, observation, http.StatusServiceUnavailable)
	reply(1, http.MethodGet, observation, http.StatusOK)
	reply(1, http.MethodDelete, dead, http.StatusNoContent)
	reply(1, http.MethodDelete, dead, http.StatusServiceUnavailable)
	reply(1, http.MethodDelete, live, http.StatusNoContent)
	reply(0, http.MethodDelete, dead, http.StatusNoContent)
	reply(1, http.MethodGet, dead, http.StatusOK)
	reply(3, http.MethodGet, "?list-type=2&prefix="+l.seed.observations(), http.StatusOK)
	reply(3, http.MethodGet, observation, http.StatusOK)
	reply(3, http.MethodDelete, dead, http.StatusNoContent)
	reply(3, http.MethodDelete, dead, http.StatusNoContent)
	reply(3, http.MethodDelete, observation, http.StatusInternalServerError)
	_, passes := w.seen()
	if len(passes) != 2 || !passes[1].end.IsZero() {
		t.Fatalf("passes %+v, want two that haven't finished", passes)
	}
	reply(3, http.MethodDelete, observation, http.StatusNoContent)

	owner, passes := w.seen()
	if owner != 3 || passes[0].pod != 1 || passes[0].deleted != 1 || !passes[0].end.IsZero() ||
		passes[1].pod != 3 || passes[1].deleted != 2 || passes[1].end.Before(passes[1].start) {
		t.Errorf("pod %d runs GC with passes %+v, want pod 3 after 1 delete by pod 1 and 2 by pod 3", owner, passes)
	}
}

func TestRestartDue(t *testing.T) {
	now := time.Now()
	for name, tc := range map[string]struct {
		owner   int
		passes  []reviewGCPass
		due, ok bool
	}{
		"no pass yet":                      {1, nil, false, true},
		"too few deletes":                  {1, []reviewGCPass{{pod: 1, start: now, deleted: 19}}, false, true},
		"enough deletes":                   {1, []reviewGCPass{{pod: 1, start: now, deleted: 20}}, true, true},
		"another pod":                      {1, []reviewGCPass{{pod: 2, start: now}}, false, false},
		"finished":                         {1, []reviewGCPass{{pod: 1, start: now, end: now, deleted: 20}}, false, false},
		"second pass":                      {1, []reviewGCPass{{pod: 1, start: now}, {pod: 1, start: now, deleted: 20}}, false, false},
		"pod lost its pass":                {2, []reviewGCPass{{pod: 1, start: now, deleted: 20}, {pod: 2, start: now}}, false, false},
		"pod lost its lease before a pass": {2, nil, false, false},
		"pod lost its lease after deletes": {2, []reviewGCPass{{pod: 1, start: now, deleted: 20}}, false, false},
	} {
		if due, err := restartDue(1, tc.owner, tc.passes, 20); due != tc.due || (err == nil) != tc.ok {
			t.Errorf("%s: due %t, %v, want %t and ok %t", name, due, err, tc.due, tc.ok)
		}
	}
}

func TestReviewGCProblems(t *testing.T) {
	t0 := time.Now()
	at := func(sec int) time.Time { return t0.Add(time.Duration(sec) * time.Second) }
	valid := func() reviewGCRun {
		return reviewGCRun{
			live: 100, dead: 50, stopping: at(20), stopped: at(40), stored: 110, observed: 100, current: 102,
			passes: []reviewGCPass{{pod: 0, start: at(10), deleted: 5}, {pod: 3, start: at(30), end: at(100), deleted: 45}},
			load: pacedResult{
				bots: botResult{ran: span{at(0), at(101)}}, window: 100 * time.Second,
				due: 100, inTime: 95, latency: make([]time.Duration, 96),
			},
		}
	}
	if p := valid().problems(true); len(p) != 0 {
		t.Fatalf("a valid run has problems %q", p)
	}
	for name, tc := range map[string]struct {
		change   func(*reviewGCRun)
		want     string
		fullOnly bool
	}{
		"no restart":          {func(r *reviewGCRun) { r.passes = r.passes[1:] }, "1 passes", false},
		"failed pass between": {func(r *reviewGCRun) { r.passes = append(r.passes, r.passes[1]) }, "3 passes", false},
		"first pass finished": {func(r *reviewGCRun) { r.passes[0].end = at(19) }, "during the deletes", false},
		"no delete before":    {func(r *reviewGCRun) { r.passes[0].deleted = 0 }, "during the deletes", false},
		"all deleted before":  {func(r *reviewGCRun) { r.passes[0].deleted = 50 }, "during the deletes", false},
		"second pass early":   {func(r *reviewGCRun) { r.passes[1].start = at(19) }, "before the restart", false},
		"second unfinished":   {func(r *reviewGCRun) { r.passes[1].end = time.Time{} }, "didn't finish", false},
		"second idle":         {func(r *reviewGCRun) { r.passes[1].deleted = 0 }, "deleted nothing", false},
		"garbage":             {func(r *reviewGCRun) { r.garbage = 1 }, "1 seeded", false},
		"observed node gone":  {func(r *reviewGCRun) { r.observed-- }, "observed index", false},
		"current node gone":   {func(r *reviewGCRun) { r.current = 99 }, "current index", false},
		"stored node gone":    {func(r *reviewGCRun) { r.stored = 101 }, "101 nodes stored", false},
		"no push":             {func(r *reviewGCRun) { r.load.inTime = 0 }, "no push", false},
		"low rate":            {func(r *reviewGCRun) { r.load.inTime = 94 }, "0.940 updates", true},
		"no p95":              {func(r *reviewGCRun) { r.load.latency = r.load.latency[:95] }, "no p95", true},
		"late load":           {func(r *reviewGCRun) { r.load.bots.ran.start = at(11) }, "after the first pass", true},
	} {
		r := valid()
		tc.change(&r)
		if p := strings.Join(r.problems(true), "\n"); !strings.Contains(p, tc.want) {
			t.Errorf("%s: problems %q, want %q", name, p, tc.want)
		}
		if p := strings.Join(r.problems(false), "\n"); strings.Contains(p, tc.want) == tc.fullOnly {
			t.Errorf("%s: problems of a small run %q, want %q: %t", name, p, tc.want, !tc.fullOnly)
		}
	}
}
