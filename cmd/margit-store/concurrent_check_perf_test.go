//go:build e2e && perf

package main

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// concurrentChecks is how many checks report on the one commit. Each sends a pending and
// a success.
const concurrentChecks = 20

// manifestWrites counts the conditional replacements of a manifest that a proxy received,
// and the answers to them that came back from the store. An attempt can end without either
// answer, for example when the store can't be reached.
type manifestWrites struct {
	attempts atomic.Int64

	// ok has the 200s, and failed the 409s and 412s, which margit both takes as a failed
	// precondition.
	ok, failed atomic.Int64
}

// countManifestWrites starts a proxy to backend that counts manifest writes, and returns
// its URL.
func countManifestWrites(t *testing.T, backend string) (*manifestWrites, string) {
	t.Helper()
	u, err := url.Parse(backend)
	if err != nil {
		t.Fatal(err)
	}
	counted := func(r *http.Request) bool {
		return r.Method == http.MethodPut && r.Header.Get("If-Match") != "" && strings.HasSuffix(r.URL.Path, "/manifest")
	}
	w := &manifestWrites{}

	// As in startLatencyProxy, the Host header has to stay the one that SigV4 signed.
	rp := httputil.NewSingleHostReverseProxy(u)
	rp.ModifyResponse = func(resp *http.Response) error {
		if !counted(resp.Request) {
			return nil
		}
		switch resp.StatusCode {
		case http.StatusOK:
			w.ok.Add(1)
		case http.StatusConflict, http.StatusPreconditionFailed:
			w.failed.Add(1)
		}
		return nil
	}
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if counted(r) {
			w.attempts.Add(1)
		}
		rp.ServeHTTP(rw, r)
	}))
	t.Cleanup(srv.Close)
	return w, srv.URL
}

// checkOutcome is what the reports of one check allow storage to have.
type checkOutcome struct {
	// acked is the last acknowledged result, or zero if there is none.
	acked storageapiv1.CheckResult

	// unknown is the state of the report after acked whose outcome is unknown, or empty.
	unknown storageapiv1.CheckState
}

// allows reports whether storage may list got as the only result of the check.
func (o checkOutcome) allows(got storageapiv1.CheckResult) bool {
	if o.acked != (storageapiv1.CheckResult{}) && got == o.acked {
		return true
	}
	if o.unknown == "" || got.Id == "" || got.Id == o.acked.Id || got.Seq <= o.acked.Seq {
		return false
	}

	// The reporter doesn't keep the ID of a report without a result, and no reply gave its
	// seq, so only the other values can be compared.
	want := storageapiv1.CheckResult{
		Context: got.Context, Reporter: "serviceaccount:ci", State: o.unknown, After: o.acked.Seq, Id: got.Id, Seq: got.Seq,
	}
	return got == want
}

func checkName(check int) string { return fmt.Sprintf("ci/%d", check) }

// checkProblems compares the results that storage lists with the outcomes of the checks,
// which are in the order of checkName, and says what the outcomes don't allow.
func checkProblems(outcomes []checkOutcome, listed []storageapiv1.CheckResult) []string {
	var problems []string
	results := map[string]storageapiv1.CheckResult{}
	for _, r := range listed {
		if _, twice := results[r.Context]; twice {
			problems = append(problems, fmt.Sprintf("%s has a second result, %+v", r.Context, r))
			continue
		}
		results[r.Context] = r
	}
	for check, o := range outcomes {
		name := checkName(check)
		got, has := results[name]
		delete(results, name)
		switch {
		case has && !o.allows(got):
			problems = append(problems, fmt.Sprintf("%s is %+v, which its reports don't allow: %+v", name, got, o))
		case !has && o.acked != (storageapiv1.CheckResult{}):
			problems = append(problems, fmt.Sprintf("%s has no result, but %+v was acknowledged", name, o.acked))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(results)) {
		problems = append(problems, fmt.Sprintf("%s has the result %+v, but isn't one of the checks", name, results[name]))
	}
	return problems
}

// reportPair sends the same reports as checkReporter.pair, and returns their outcome.
// c.current alone doesn't have it, because an unknown success removes the pending.
func reportPair(c *checkReporter, addr, commit, name string) checkOutcome {
	key, unknown := [2]string{commit, name}, c.unknown
	seq, ok := c.report(addr, commit, name, storageapiv1.CheckStatePending, 0)
	if !ok {
		c.unsent++
		if c.unknown > unknown {
			return checkOutcome{unknown: storageapiv1.CheckStatePending}
		}
		return checkOutcome{}
	}
	pending := c.current[key]
	c.report(addr, commit, name, storageapiv1.CheckStateSuccess, seq)
	if c.unknown > unknown {
		return checkOutcome{acked: pending, unknown: storageapiv1.CheckStateSuccess}
	}

	// A refused success leaves the pending here.
	return checkOutcome{acked: c.current[key]}
}

type checkTrial struct {
	reporters int
	retryBusy bool
}

// reportConcurrently splits the checks evenly between reporters. Each check
// uses the same pod across trials, regardless of which reporter sends it.
func reportConcurrently(t *testing.T, repoID, commit string, addrs []string, run checkTrial) ([]*checkReporter, []checkOutcome) {
	t.Helper()
	n := run.reporters
	reporters := make([]*checkReporter, n)
	for i := range reporters {
		reporters[i] = newCheckReporter(t, repoID)
		reporters[i].retryBusy = run.retryBusy
	}
	outcomes := make([]checkOutcome, concurrentChecks)
	var wg sync.WaitGroup
	for i, c := range reporters {
		wg.Go(func() {
			for check := i; check < concurrentChecks; check += n {
				outcomes[check] = reportPair(c, addrs[check%len(addrs)], commit, checkName(check))
			}
		})
	}
	wg.Wait()
	return reporters, outcomes
}

// One and then four clients of the same service account report 20 checks of one commit,
// without any push. Repeat the four-client run with bounded contention retries.
// Each run starts from the same objects in a fresh bucket. Refused and
// unknown reports are results of the measurement, so they don't fail the test.
func TestPerfConcurrentCheckReports(t *testing.T) {
	isolate(t)
	seed, alice, _ := newCrashSeed(t).review(t).withAccounts(t)
	t.Logf("store delay %s, %d checks", storeDelay(t), concurrentChecks)
	for _, run := range []checkTrial{{1, false}, {4, false}, {4, true}} {
		e := &perfEnv{t: t, env: seed.env, token: perfToken(t, alice.subject, "acme/widgets:write")}
		e.bucket, e.store = seed.store(t)
		r := &reviewPerf{perfEnv: e, seed: seed, podFlags: append(slices.Clone(seed.flags), "-review-markers-file="+seed.markers)}

		// The pods would otherwise start with the compaction that the seed held back.
		if _, err := compact.New(e.store, gitexectest.Runner(), t.TempDir(), time.Now).Compact(t.Context(), seed.repoID, math.MaxUint64, true); err != nil {
			t.Fatal(err)
		}
		writes, backend := countManifestWrites(t, s3Endpoint())
		e.proxy, e.purl = startLatencyProxy(t, backend, storeDelay(t))
		for range 3 {
			r.startPod(r.podFlags...)
		}
		r.warm()
		r.measureConcurrentChecks(writes, run)
		e.stopPods()
	}
}

// measureConcurrentChecks runs the reporters, logs what they measured, and fails the test if
// storage has a result that the reports don't allow, or lacks an acknowledged one.
func (r *reviewPerf) measureConcurrentChecks(writes *manifestWrites, run checkTrial) {
	r.t.Helper()
	addrs := make([]string, len(r.pods))
	for i, p := range r.pods {
		addrs[i] = p.addr
	}
	requests, attempts, ok, failed := r.proxy.total(), writes.attempts.Load(), writes.ok.Load(), writes.failed.Load()
	start := time.Now()
	reporters, outcomes := reportConcurrently(r.t, r.seed.repoID, r.seed.base, addrs, run)
	took := time.Since(start)
	requests = r.proxy.total() - requests
	attempts, ok, failed = writes.attempts.Load()-attempts, writes.ok.Load()-ok, writes.failed.Load()-failed

	const planned = 2 * concurrentChecks
	var latency []time.Duration
	var refused, unknown, unsent, resent int
	answers := map[string]int{}
	for _, c := range reporters {
		latency = append(latency, c.latency...)
		refused, unknown, unsent, resent = refused+c.refused, unknown+c.unknown, unsent+c.unsent, resent+c.resent
		for answer, times := range c.answers {
			answers[answer] += times
		}
	}
	slices.Sort(latency)
	recorded := len(latency)
	r.t.Logf("| Reporters | Retry check_busy | Reports planned | Recorded | Refused | Unknown | Not sent | HTTP requests | Resent requests | p50 ms | p95 ms | max ms | Manifest write attempts | Manifest writes answered 200 | Manifest precondition failures | Store requests | Store requests per recorded report | Total s |")
	r.t.Logf("|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|")
	r.t.Logf("| %d | %t | %d | %d | %d | %d | %d | %d | %d | %s | %d | %d | %d | %d | %s | %.1f |",
		run.reporters, run.retryBusy, planned, recorded, refused, unknown, unsent, recorded+refused+unknown+resent, resent, quantiles(latency),
		attempts, ok, failed, requests, ratio(float64(requests), recorded, ""), took.Seconds())
	for _, answer := range slices.Sorted(maps.Keys(answers)) {
		r.t.Logf("%d answers without a result: %s", answers[answer], answer)
	}

	if got := recorded + refused + unknown + unsent; got != planned {
		r.t.Errorf("%d reports counted, want %d", got, planned)
	}
	if recorded == 0 {
		r.t.Error("no report was recorded")
	}

	status, b, err := reporters[0].send(r.t.Context(), http.MethodGet, addrs[0], "/"+r.seed.base+"?limit=100&repository_id="+r.seed.repoID, nil)
	var list storageapiv1.CheckResultList
	if err != nil || status != http.StatusOK || json.Unmarshal(b, &list) != nil {
		r.t.Fatalf("list the checks: %d %s, %v", status, b, err)
	}
	for _, problem := range checkProblems(outcomes, list.Results) {
		r.t.Error(problem)
	}
}

// Every check reports once in each state, and always to the same pod.
func TestReportConcurrently(t *testing.T) {
	for _, n := range []int{1, 4} {
		var mu sync.Mutex
		got := map[string][]storageapiv1.CheckState{}
		addrs := make([]string, 3)
		for pod := range addrs {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req storageapiv1.CheckReport
				if err := json.UnmarshalRead(r.Body, &req); err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				key := fmt.Sprintf("%s on %d", req.Context, pod)
				got[key] = append(got[key], req.State)
				mu.Unlock()
				if err := json.MarshalWrite(w, storageapiv1.CheckResult{Context: req.Context, Id: req.Id, State: req.State, Seq: 7}); err != nil {
					t.Error(err)
				}
			}))
			t.Cleanup(srv.Close)
			addrs[pod] = srv.Listener.Addr().String()
		}
		reporters, outcomes := reportConcurrently(t, markerRepo, "c", addrs, checkTrial{reporters: n})
		for check, o := range outcomes {
			if o.acked.Context != checkName(check) || o.acked.State != storageapiv1.CheckStateSuccess || o.unknown != "" {
				t.Errorf("the outcome of check %d of %d reporters is %+v, want its success", check, n, o)
			}
		}
		for i, c := range reporters {
			if want := concurrentChecks / n; len(c.current) != want || len(c.latency) != 2*want {
				t.Errorf("reporter %d of %d has %d checks and %d reports, want %d and %d", i, n, len(c.current), len(c.latency), want, 2*want)
			}
		}
		want := map[string][]storageapiv1.CheckState{}
		for check := range concurrentChecks {
			want[fmt.Sprintf("ci/%d on %d", check, check%3)] = []storageapiv1.CheckState{storageapiv1.CheckStatePending, storageapiv1.CheckStateSuccess}
		}
		if !maps.EqualFunc(got, want, slices.Equal) {
			t.Errorf("%d reporters sent %v, want %v", n, got, want)
		}
	}
}

// The outcome of a check keeps the acknowledged pending when the success is unknown.
func TestReportPair(t *testing.T) {
	const (
		conflict = `{"code": "check_conflict", "message": "m", "request_id": "r"}`

		// A 409 without a code of the route ends a report, but doesn't show what it did.
		unclear = `{"message": "m", "request_id": "r"}`
	)
	const none, pending, success = storageapiv1.CheckState(""), storageapiv1.CheckStatePending, storageapiv1.CheckStateSuccess
	for name, tc := range map[string]struct {
		refusals       map[storageapiv1.CheckState]string
		acked, unknown storageapiv1.CheckState
		unsent         int
	}{
		"both recorded":   {nil, success, none, 0},
		"success unknown": {map[storageapiv1.CheckState]string{success: unclear}, pending, success, 0},
		"success refused": {map[storageapiv1.CheckState]string{success: conflict}, pending, none, 0},
		"pending unknown": {map[storageapiv1.CheckState]string{pending: unclear}, none, pending, 1},
		"pending refused": {map[storageapiv1.CheckState]string{pending: conflict}, none, none, 1},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req storageapiv1.CheckReport
				if err := json.UnmarshalRead(r.Body, &req); err != nil {
					t.Error(err)
					return
				}
				if refusal, ok := tc.refusals[req.State]; ok {
					w.WriteHeader(http.StatusConflict)
					_, _ = io.WriteString(w, refusal)
					return
				}
				if err := json.MarshalWrite(w, storageapiv1.CheckResult{Context: req.Context, Id: req.Id, State: req.State, Seq: *req.After + 7, After: *req.After}); err != nil {
					t.Error(err)
				}
			}))
			defer srv.Close()

			c := newCheckReporter(t, markerRepo)
			got := reportPair(c, srv.Listener.Addr().String(), "c", "ci/0")
			if got.acked.State != tc.acked || got.unknown != tc.unknown || c.unsent != tc.unsent {
				t.Errorf("%+v and %d unsent, want acknowledged %q, unknown %q and %d unsent", got, c.unsent, tc.acked, tc.unknown, tc.unsent)
			}
		})
	}
}

// Each check has to match its own outcome, so an unknown report of one check doesn't excuse
// what storage has or lacks of another.
func TestCheckProblems(t *testing.T) {
	result := func(name string, state storageapiv1.CheckState, id string, seq, after uint64) storageapiv1.CheckResult {
		return storageapiv1.CheckResult{Context: name, Reporter: "serviceaccount:ci", State: state, Id: id, Seq: seq, After: after}
	}
	const pending, success = storageapiv1.CheckStatePending, storageapiv1.CheckStateSuccess
	done := result("ci/0", success, "a", 5, 4)
	started := result("ci/1", pending, "b", 6, 0)
	finished := result("ci/1", success, "c", 9, 6)
	first := result("ci/2", pending, "d", 7, 0)
	outcomes := []checkOutcome{
		{acked: done},
		{acked: started, unknown: success},
		{unknown: pending},
		{}, // The pending was refused.
	}
	otherReporter := finished
	otherReporter.Reporter = "serviceaccount:other"
	for name, tc := range map[string]struct {
		listed []storageapiv1.CheckResult
		want   []string // The context of each problem.
	}{
		"nothing unknown was recorded":     {[]storageapiv1.CheckResult{started, done}, nil},
		"everything unknown was recorded":  {[]storageapiv1.CheckResult{done, finished, first}, nil},
		"acknowledged pending is missing":  {[]storageapiv1.CheckResult{done}, []string{"ci/1"}},
		"missing, but another is unknown":  {[]storageapiv1.CheckResult{done, first}, []string{"ci/1"}},
		"acknowledged success is missing":  {[]storageapiv1.CheckResult{started}, []string{"ci/0"}},
		"acknowledged success is replaced": {[]storageapiv1.CheckResult{result("ci/0", success, "z", 8, 5), started}, []string{"ci/0"}},
		"unrelated context":                {[]storageapiv1.CheckResult{done, started, result("other", pending, "e", 8, 0)}, []string{"other"}},
		"refused pending was recorded":     {[]storageapiv1.CheckResult{done, started, result("ci/3", pending, "e", 8, 0)}, []string{"ci/3"}},
		"unknown success replaces another": {[]storageapiv1.CheckResult{done, result("ci/1", success, "c", 9, 5)}, []string{"ci/1"}},
		"unknown success isn't newer":      {[]storageapiv1.CheckResult{done, result("ci/1", success, "c", 6, 6)}, []string{"ci/1"}},
		"unknown pending is a success":     {[]storageapiv1.CheckResult{done, started, result("ci/2", success, "d", 7, 0)}, []string{"ci/2"}},
		"result of another reporter":       {[]storageapiv1.CheckResult{done, otherReporter}, []string{"ci/1"}},
		"two results of one context":       {[]storageapiv1.CheckResult{done, started, finished}, []string{"ci/1"}},
	} {
		var got []string
		for _, problem := range checkProblems(outcomes, tc.listed) {
			context, _, _ := strings.Cut(problem, " ")
			got = append(got, context)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: problems with %q, want %q", name, got, tc.want)
		}
	}
}

// Only a conditional PUT of a manifest counts, and only an answer of the store is a success
// or a failed precondition.
func TestCountManifestWrites(t *testing.T) {
	statuses := map[string]int{"old": http.StatusPreconditionFailed, "raced": http.StatusConflict, "down": http.StatusServiceUnavailable}
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status, ok := statuses[r.Header.Get("If-Match")]; ok {
			w.WriteHeader(status)
		}
	}))
	defer store.Close()
	writes, addr := countManifestWrites(t, store.URL)
	send := func(method, path, match string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, addr+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if match != "" {
			req.Header.Set("If-Match", match)
		}
		if _, _, err := roundTrip(req); err != nil {
			t.Fatal(err)
		}
	}
	check := func(attempts, ok, failed int64) {
		t.Helper()
		if a, o, f := writes.attempts.Load(), writes.ok.Load(), writes.failed.Load(); a != attempts || o != ok || f != failed {
			t.Errorf("%d attempts, %d successes and %d failed preconditions, want %d, %d and %d", a, o, f, attempts, ok, failed)
		}
	}
	const manifest = "/b/repos/r/manifest"
	send(http.MethodPut, manifest, "current")
	send(http.MethodPut, manifest, "old")
	send(http.MethodPut, manifest, "raced")
	send(http.MethodPut, manifest, "down")
	send(http.MethodPut, manifest, "")
	send(http.MethodGet, manifest, "current")
	send(http.MethodPut, "/b/repos/r/wal/1", "old")
	check(4, 1, 2)

	// The proxy answers 502 itself, and the attempt never reached the store.
	store.Close()
	send(http.MethodPut, manifest, "current")
	check(5, 1, 2)
}
