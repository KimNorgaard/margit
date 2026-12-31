//go:build e2e && perf

package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/ulid"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	checkRounds = 10

	// checkPairs is how many checks report on each pushed commit. Each sends a pending
	// and a success, which makes the 20 reports per push of ADR 0098.
	checkPairs = 10

	// checkReports and checkUpdates are what a run has to reach to be complete.
	checkUpdates = checkRounds * reviewWriters
	checkReports = 2 * checkPairs * checkUpdates
)

// perfToken returns an access token of subject that outlives a measurement.
func perfToken(t *testing.T, subject string, scopes ...string) string {
	t.Helper()
	keys, err := token.LoadKeys(tokenKeyDir)
	if err != nil {
		t.Fatal(err)
	}
	tok, _, err := token.Issue(keys[tokenKeyID(t)], token.Claims{Subject: subject, Scopes: scopes}, time.Now(), 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// refusalCodes has every code of a 409 to a report in Spec 13, section 4.9.1.
var refusalCodes = []string{"check_busy", "check_conflict", "check_refused", "manifest_too_large"}

// checkReporter sends check reports as a CI system does, one at a time, and counts how
// each ended.
type checkReporter struct {
	t             *testing.T
	token, repoID string
	retryBusy     bool

	// latency runs from the first request of a recorded report to its 200. written has
	// the requests that certainly wrote their report, which are those of the reports
	// recorded without a resend. A resend can return what an earlier request wrote.
	latency []time.Duration
	written []span

	// A refused report recorded nothing. An unknown one may be recorded, and an unsent
	// success had no recorded pending to replace.
	refused, unknown, unsent int

	// resent counts the requests after the first one of a report, and answers those that
	// didn't return a result, by their text.
	resent  int
	answers map[string]int

	// current has the last recorded result of each check, by commit and name. A check
	// with an unknown report has none.
	current map[[2]string]storageapiv1.CheckResult
}

func newCheckReporter(t *testing.T, repoID string) *checkReporter {
	t.Helper()
	return &checkReporter{
		t: t, repoID: repoID, token: perfToken(t, "serviceaccount:ci", "acme/widgets:check", "acme/widgets:read"),
		answers: map[string]int{}, current: map[[2]string]storageapiv1.CheckResult{},
	}
}

// pair reports pending for a check of commit, and then success in its place.
func (c *checkReporter) pair(addr, commit, name string) {
	seq, ok := c.report(addr, commit, name, storageapiv1.CheckStatePending, 0)
	if !ok {
		c.unsent++
		return
	}
	c.report(addr, commit, name, storageapiv1.CheckStateSuccess, seq)
}

// report sends one report to the pod at addr, and returns the seq of the result if it is
// recorded. It resends the identical request with the backoff of a bot, up to maxAttempts
// requests in all. Only the contention trial also resends on check_busy (ADR 0137).
// Every other 409 ends the report except for manifest_too_large (ADR 0119).
func (c *checkReporter) report(addr, commit, name string, state storageapiv1.CheckState, after uint64) (uint64, bool) {
	id := ulid.New(time.Now())
	body, err := json.Marshal(storageapiv1.CheckReport{
		RepositoryId: c.repoID, Marker: crashMarker, Commit: commit, Context: name, State: state, Id: id, After: &after,
	})
	if err != nil {
		c.t.Error(err)
	}
	ctx := c.t.Context()
	if c.retryBusy {
		// All attempts share the original report deadline.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
	}
	busyRetries := 0
	start, unsure := time.Now(), false
	for a := 1; ; a++ {
		status, b, err := c.send(ctx, http.MethodPost, addr, "", body)
		var got storageapiv1.CheckResult
		if err == nil && status == http.StatusOK && json.Unmarshal(b, &got) == nil && got.Id == id && got.State == state {
			now := time.Now()
			c.latency = append(c.latency, now.Sub(start))
			if a == 1 {
				c.written = append(c.written, span{start, now})
			}
			c.current[[2]string{commit, name}] = got
			return got.Seq, true
		}

		var refusal storageapiv1.Error
		code, answer := "", "no answer"
		if err == nil {
			// A body of another form leaves the code empty, so it proves nothing.
			if json.Unmarshal(b, &refusal) == nil && refusal.Code != nil {
				code = *refusal.Code
			}
			answer = fmt.Sprintf("%d %s: %s", status, code, refusal.Message)
		}
		switch {
		// The answer can be lost after storage recorded the report, so the resend decides.
		case err != nil:
			c.t.Logf("report %s of %s: %v", state, name, err)
		case status != http.StatusConflict && status != http.StatusTooManyRequests && status != http.StatusServiceUnavailable:
			c.t.Errorf("report %s of %s: %d %s", state, name, status, b)
		}

		// Only a 409 with a code of the route proves that its request recorded nothing,
		// and it settles no earlier request.
		unsure = unsure || err != nil || status != http.StatusConflict || !slices.Contains(refusalCodes, code)
		c.answers[answer]++
		delay := rand.N(min(backoffCap, backoffBase<<(a-1)))
		retry := err != nil || status != http.StatusConflict || code == "manifest_too_large"
		if c.retryBusy && err == nil && status == http.StatusConflict && code == "check_busy" && busyRetries < 2 {
			// Count only contention resends, even when a reply is lost between them.
			base := backoffBase << busyRetries
			delay = base + rand.N(base)
			busyRetries++
			retry = true
		}
		if retry && a < maxAttempts {
			select {
			case <-time.After(delay):
				c.resent++
				continue
			case <-ctx.Done():
			}
		}
		if unsure {
			c.unknown++
			delete(c.current, [2]string{commit, name})
		} else {
			c.refused++
		}
		return 0, false
	}
}

// send sends a request to the routes for check results of the pod at addr.
func (c *checkReporter) send(ctx context.Context, method, addr, path string, body []byte) (int, []byte, error) {
	// The server's own limits are shorter, so an answer after this doesn't come.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, "http://"+addr+"/-/api/v1/repos/acme/widgets/review/checks"+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return roundTrip(req)
}

// verify fails the test unless storage lists every result in current.
func (c *checkReporter) verify(addr string) {
	c.t.Helper()
	listed := map[string]map[string]storageapiv1.CheckResult{}
	for key, want := range c.current {
		commit, name := key[0], key[1]
		if listed[commit] == nil {
			status, b, err := c.send(c.t.Context(), http.MethodGet, addr, "/"+commit+"?limit=100&repository_id="+c.repoID, nil)
			var list storageapiv1.CheckResultList
			if err != nil || status != http.StatusOK || json.Unmarshal(b, &list) != nil {
				c.t.Fatalf("list the checks of %s: %d %s, %v", commit, status, b, err)
			}
			listed[commit] = map[string]storageapiv1.CheckResult{}
			for _, r := range list.Results {
				listed[commit][r.Context] = r
			}
		}
		if got := listed[commit][name]; got != want {
			c.t.Errorf("%s of %s is %+v, want the recorded %+v", name, commit, got, want)
		}
	}
}

// Bots push to a repository with a review index, 20 at a time and each to its own branch,
// first without check reports and then with 20 reports for each push. Both runs start from
// the same objects in a fresh bucket and have to make the same number of updates. A run
// that falls short fails the test, and its row says that it is incomplete.
func TestPerfCheckReports(t *testing.T) {
	isolate(t)
	seed, alice, _ := newCrashSeed(t).review(t).withAccounts(t)
	t.Logf("store delay %s, %d rounds of %d updates", storeDelay(t), checkRounds, reviewWriters)
	for _, reports := range []bool{false, true} {
		e := &perfEnv{t: t, env: seed.env, token: perfToken(t, alice.subject, "acme/widgets:write")}
		e.bucket, e.store = seed.store(t)
		r := &reviewPerf{
			perfEnv: e, seed: seed, requests: &crashEnv{T: t, seed: seed, bucket: e.bucket, store: e.store},
			podFlags: append(slices.Clone(seed.flags), "-review-markers-file="+seed.markers),
		}

		// The pods would otherwise start with the compaction that the seed held back.
		if _, err := compact.New(e.store, gitexectest.Runner(), t.TempDir(), time.Now).Compact(t.Context(), seed.repoID, math.MaxUint64, true); err != nil {
			t.Fatal(err)
		}
		e.proxy, e.purl = startLatencyProxy(t, s3Endpoint(), storeDelay(t))
		for range 3 {
			r.startPod(r.podFlags...)
		}
		root := mustGit(t, seed.work, "commit-tree", "-m", "bots", seed.base+"^{tree}")
		r.pushBranches(root, "refs/heads/bot-%d", reviewWriters)
		r.warm()
		r.measureChecks(reports)
		e.stopPods()
	}
}

// workload is what a run of measureChecks reached.
type workload struct {
	updates, reports int

	// overlapped is how many of the pushes ran while a request in written was in flight.
	pushes, overlapped int
}

// missing says what the run lacks to be a complete measurement, or returns "".
func (w workload) missing(reports bool) string {
	var lacks []string
	if w.updates != checkUpdates {
		lacks = append(lacks, fmt.Sprintf("%d of %d updates", w.updates, checkUpdates))
	}
	if reports && w.reports != checkReports {
		lacks = append(lacks, fmt.Sprintf("%d of %d reports recorded", w.reports, checkReports))
	}
	if reports && (w.pushes == 0 || w.overlapped != w.pushes) {
		lacks = append(lacks, fmt.Sprintf("%d of %d pushes overlapped a report", w.overlapped, w.pushes))
	}
	return strings.Join(lacks, ", ")
}

// overlapping returns how many of a ran at the same time as one of b.
func overlapping(a, b []span) int {
	n := 0
	for _, x := range a {
		if slices.ContainsFunc(b, func(y span) bool { return x.start.Before(y.end) && y.start.Before(x.end) }) {
			n++
		}
	}
	return n
}

// ratio formats n for each of d, or returns "-" if d is 0.
func ratio(n float64, d int, unit string) string {
	if d == 0 {
		return "-" + unit
	}
	return fmt.Sprintf("%.1f%s", n/float64(d), unit)
}

// quantiles returns the cells for the p50, p95 and maximum of sorted latencies, or "-" in
// each if there are none.
func quantiles(d []time.Duration) string {
	if len(d) == 0 {
		return "- | - | -"
	}
	return fmt.Sprintf("%s | %s | %s", ms(pct(d, 0.5)), ms(pct(d, 0.95)), ms(pct(d, 1)))
}

// measureChecks runs one round that isn't measured and then checkRounds that are, and logs
// the results. In each round every bot makes one update. With reports, the checks of the
// commits from the round before report meanwhile, and the round ends when both are done.
// The reports go out one at a time, because storage retries a report only a few times
// after a lost CAS, and many at once would refuse each other.
func (r *reviewPerf) measureChecks(reports bool) {
	r.t.Helper()
	c := newCheckReporter(r.t, r.seed.repoID)
	var commits []string
	var results []botResult
	var start time.Time
	var requests int64
	var conflicts, retries float64
	planned := 0
	tips := refTips(r.requests.manifest().Manifest)
	for round := range checkRounds + 1 {
		if round == 1 {
			conflicts, retries = r.metric("margit_pushes_total", `result="conflict"`), r.pushRetries()
			requests, start = r.proxy.total(), time.Now()
		}
		var checks sync.WaitGroup
		if reports {
			checks.Go(func() {
				for i, commit := range commits {
					for n := range checkPairs {
						c.pair(r.pods[(i+n)%len(r.pods)].addr, commit, fmt.Sprintf("ci/%d", n))
					}
				}
			})
			planned += 2 * checkPairs * len(commits)
		}
		updates := r.updateOnce()
		checks.Wait()
		if round > 0 {
			results = append(results, updates...)
		}

		// A bot that gave up leaves its branch, and its old commit has its reports.
		next := refTips(r.requests.manifest().Manifest)
		commits = nil
		for i := range reviewWriters {
			if ref := fmt.Sprintf("refs/heads/bot-%d", i); next[ref] != tips[ref] {
				commits = append(commits, next[ref])
			}
		}
		tips = next
	}
	took := time.Since(start)
	requests = r.proxy.total() - requests
	conflicts = r.metric("margit_pushes_total", `result="conflict"`) - conflicts
	retries = r.pushRetries() - retries

	// Without an accepted update, sumBots also returns an error. The row says it instead.
	sum, _ := sumBots(results)
	reached := workload{updates: len(sum.latency), reports: len(c.latency), pushes: len(sum.pushes), overlapped: overlapping(sum.pushes, c.written)}
	row, missing := updateRow(reached, reports, sum, conflicts, retries, requests, took)
	if missing != "" {
		r.t.Errorf("incomplete measurement: %s", missing)
	}
	r.t.Logf("| Scenario | Updates | Attempts per update | p50 ms | p95 ms | max ms | Gave up | 429 | CAS conflicts | Push retries in pods | Store requests | Store requests per update | Total s |")
	r.t.Logf("|---|---|---|---|---|---|---|---|---|---|---|---|---|")
	r.t.Log(row)
	if !reports {
		return
	}

	slices.Sort(c.latency)
	r.t.Logf("| Reports planned | Recorded | Refused | Unknown | Not sent | Resent requests | Overlapped a push | Pushes that overlapped a report | p50 ms | p95 ms | max ms | Recorded per s |")
	r.t.Logf("|---|---|---|---|---|---|---|---|---|---|---|---|")
	r.t.Logf("| %d | %d | %d | %d | %d | %d | %d | %d of %d | %s | %.2f |",
		planned, len(c.latency), c.refused, c.unknown, c.unsent, c.resent, overlapping(c.written, sum.pushes), reached.overlapped, reached.pushes,
		quantiles(c.latency), float64(len(c.latency))/took.Seconds())
	for _, answer := range slices.Sorted(maps.Keys(c.answers)) {
		r.t.Logf("%d answers without a result: %s", c.answers[answer], answer)
	}
	if got := len(c.latency) + c.refused + c.unknown + c.unsent; got != planned {
		r.t.Errorf("%d reports counted, want %d", got, planned)
	}
	c.verify(r.pods[0].addr)
}

// updateRow returns the row of a run in the first table, and what the run lacks to be
// complete, or "".
//
//nolint:revive // argument-limit: the cells of one row.
func updateRow(w workload, reports bool, sum botResult, conflicts, retries float64, requests int64, took time.Duration) (row, missing string) {
	scenario := "no reports"
	if reports {
		scenario = ratio(float64(w.reports), w.updates, " reports per push")
	}
	if missing = w.missing(reports); missing != "" {
		scenario += ", incomplete"
	}
	attempts := "-"
	if w.updates > 0 {
		attempts = fmt.Sprintf("%.2f", float64(sum.attempts)/float64(w.updates))
	}
	return fmt.Sprintf("| %s | %d of %d | %s | %s | %d | %d | %.0f | %.0f | %d | %s | %.1f |",
		scenario, w.updates, checkUpdates, attempts, quantiles(sum.latency), sum.gaveUp, sum.busy,
		conflicts, retries, requests, ratio(float64(requests), w.updates, ""), took.Seconds()), missing
}

// updateOnce makes one update by each of reviewWriters bots at once, spread over the
// pods. Each bot starts with an empty clone.
func (r *reviewPerf) updateOnce() []botResult {
	r.t.Helper()
	results := make([]botResult, reviewWriters)
	var wg sync.WaitGroup
	for i := range results {
		wg.Go(func() {
			done := false
			results[i] = runBot(r.t, r.url(i%len(r.pods), "widgets"), fmt.Sprintf("bot-%d", i), fmt.Sprintf("bot-%d.yaml", i),
				func() bool { return done }, func(time.Duration, bool) { done = true })
		})
	}
	wg.Wait()
	return results
}

// A run is complete only with every update and report, and with every push overlapped.
func TestCheckWorkload(t *testing.T) {
	at := func(from, to int64) span { return span{time.Unix(from, 0), time.Unix(to, 0)} }
	pushes := []span{at(10, 20), at(30, 40)}
	for name, tc := range map[string]struct {
		reports []span
		want    int
	}{
		"none":                        {nil, 0},
		"before, between and after":   {[]span{at(1, 10), at(20, 30), at(40, 50)}, 0},
		"across a start and an end":   {[]span{at(9, 11), at(39, 41)}, 2},
		"inside a push, twice":        {[]span{at(12, 13), at(14, 15)}, 1},
		"one report over both pushes": {[]span{at(1, 50)}, 2},
	} {
		if got := overlapping(pushes, tc.reports); got != tc.want {
			t.Errorf("%s: %d pushes overlap, want %d", name, got, tc.want)
		}
	}

	full := workload{updates: checkUpdates, reports: checkReports, pushes: 210, overlapped: 210}
	for name, tc := range map[string]struct {
		workload workload
		reports  bool
		want     string
	}{
		"complete":              {full, true, ""},
		"complete, no reports":  {workload{updates: checkUpdates, pushes: 200}, false, ""},
		"an update is missing":  {workload{updates: 199, pushes: 210}, false, "199 of 200 updates"},
		"reports are missing":   {workload{checkUpdates, 2100, 210, 210}, true, "2100 of 4000 reports recorded"},
		"a push ran alone":      {workload{checkUpdates, checkReports, 210, 209}, true, "209 of 210 pushes overlapped a report"},
		"no push was recorded":  {workload{checkUpdates, checkReports, 0, 0}, true, "0 of 0 pushes overlapped a report"},
		"everything is missing": {workload{1, 2, 3, 0}, true, "1 of 200 updates, 2 of 4000 reports recorded, 0 of 3 pushes overlapped a report"},
	} {
		if got := tc.workload.missing(tc.reports); got != tc.want {
			t.Errorf("%s: missing %q, want %q", name, got, tc.want)
		}
	}
}

// A run without an accepted update still has a row, which says that it is incomplete.
func TestUpdateRow(t *testing.T) {
	ran := []span{{time.Unix(1, 0), time.Unix(2, 0)}}
	none, err := sumBots([]botResult{{pushes: ran, attempts: 10, busy: 3, gaveUp: 1}})
	if err == nil {
		t.Fatal("no error without an accepted update")
	}
	some := botResult{latency: []time.Duration{time.Second, 2 * time.Second}, attempts: 250}
	for name, tc := range map[string]struct {
		workload     workload
		reports      bool
		sum          botResult
		row, missing string
	}{
		"complete": {
			workload{checkUpdates, checkReports, 250, 250},
			true, some,
			"| 20.0 reports per push | 200 of 200 | 1.25 | 2000 | 2000 | 2000 | 0 | 0 | 4 | 5 | 600 | 3.0 | 7.0 |", "",
		},
		"no update": {
			workload{pushes: 1},
			false, none,
			"| no reports, incomplete | 0 of 200 | - | - | - | - | 1 | 3 | 4 | 5 | 600 | - | 7.0 |", "0 of 200 updates",
		},
		"no update, with reports": {
			workload{reports: 400, pushes: 1},
			true, none,
			"| - reports per push, incomplete | 0 of 200 | - | - | - | - | 1 | 3 | 4 | 5 | 600 | - | 7.0 |",
			"0 of 200 updates, 400 of 4000 reports recorded, 0 of 1 pushes overlapped a report",
		},
	} {
		row, missing := updateRow(tc.workload, tc.reports, tc.sum, 4, 5, 600, 7*time.Second)
		if row != tc.row || missing != tc.missing {
			t.Errorf("%s:\n got %s, missing %q\nwant %s, missing %q", name, row, missing, tc.row, tc.missing)
		}
	}
}

// The reporter follows ADR 0119, so a refused or unknown report isn't counted as recorded.
func TestCheckReporter(t *testing.T) {
	const recorded = "recorded"

	// lost records the report like recorded, and then closes the connection.
	const lost = "lost"
	refusal := func(code string) string { return `{"code": "` + code + `", "message": "m", "request_id": "r"}` }
	type answer struct {
		status int
		body   string
	}
	ok := answer{http.StatusOK, recorded}
	noReply := answer{http.StatusOK, lost}
	conflict := answer{http.StatusConflict, refusal("check_conflict")}
	contention := answer{http.StatusConflict, refusal("check_busy")}
	refused := answer{http.StatusConflict, refusal("check_refused")}
	proxy := answer{http.StatusConflict, refusal("proxy_conflict")}
	tooLarge := answer{http.StatusConflict, refusal("manifest_too_large")}
	unknown := answer{http.StatusServiceUnavailable, refusal("outcome_unknown")}
	busy := answer{http.StatusTooManyRequests, `{"message": "m", "request_id": "r"}`}
	for name, tc := range map[string]struct {
		retryBusy                                   bool
		answers                                     []answer
		recorded, written, refused, unknown, unsent int
	}{
		"both recorded":                {false, []answer{ok, ok}, 2, 2, 0, 0, 0},
		"resent until recorded":        {false, []answer{unknown, tooLarge, busy, ok, ok}, 2, 1, 0, 0, 0},
		"baseline stops on contention": {false, []answer{contention}, 0, 0, 1, 0, 1},
		"busy after no reply":          {false, []answer{noReply, contention}, 0, 0, 0, 1, 1},
		"pending refused":              {false, []answer{conflict}, 0, 0, 1, 0, 1},
		"success refused":              {false, []answer{ok, tooLarge, conflict}, 1, 1, 1, 0, 0},
		"refused after a 503":          {false, []answer{ok, unknown, conflict}, 1, 1, 0, 1, 0},
		"a 409 without a code":         {false, []answer{{http.StatusConflict, "proxy"}}, 0, 0, 0, 1, 1},
		"pending refused as busy":      {false, []answer{busy, conflict}, 0, 0, 0, 1, 1},
		"check_refused":                {false, []answer{refused}, 0, 0, 1, 0, 1},
		"a 409 with another code":      {false, []answer{ok, proxy}, 1, 1, 0, 1, 0},
		"a lost reply":                 {false, []answer{noReply, ok, noReply, ok}, 2, 0, 0, 0, 0},
		"refused after no reply":       {false, []answer{noReply, conflict}, 0, 0, 0, 1, 1},
		"retry each report":            {true, []answer{contention, contention, ok, contention, ok}, 2, 0, 0, 0, 0},
		"busy then stale":              {true, []answer{ok, contention, conflict}, 1, 1, 1, 0, 0},
		"exhausted":                    {true, []answer{contention, contention, contention}, 0, 0, 1, 0, 1},
		"lost between retries":         {true, []answer{contention, noReply, contention, contention}, 0, 0, 0, 1, 1},
	} {
		t.Run(name, func(t *testing.T) {
			var bodies []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				bodies = append(bodies, string(b))
				if len(bodies) > len(tc.answers) {
					t.Errorf("request %d after the last answer", len(bodies))
					w.WriteHeader(http.StatusConflict)
					return
				}
				a := tc.answers[len(bodies)-1]
				if a.body == lost {
					panic(http.ErrAbortHandler)
				}
				if a.body == recorded {
					var req storageapiv1.CheckReport
					if err := json.Unmarshal(b, &req); err != nil {
						t.Error(err)
					}
					out, err := json.Marshal(storageapiv1.CheckResult{Id: req.Id, State: req.State, Seq: 7, After: *req.After})
					if err != nil {
						t.Error(err)
					}
					a.body = string(out)
				}
				w.WriteHeader(a.status)
				_, _ = io.WriteString(w, a.body)
			}))
			defer srv.Close()

			c := newCheckReporter(t, markerRepo)
			c.retryBusy = tc.retryBusy
			c.pair(srv.Listener.Addr().String(), "c", "ci/0")
			if len(c.latency) != tc.recorded || len(c.written) != tc.written || c.refused != tc.refused || c.unknown != tc.unknown || c.unsent != tc.unsent {
				t.Errorf("recorded %d, written %d, refused %d, unknown %d, unsent %d, want %+v", len(c.latency), len(c.written), c.refused, c.unknown, c.unsent, tc)
			}
			if len(bodies) != len(tc.answers) {
				t.Errorf("%d requests, want %d", len(bodies), len(tc.answers))
			}
			if _, has := c.current[[2]string{"c", "ci/0"}]; has != (tc.recorded > 0 && tc.unknown == 0) {
				t.Errorf("a current result is kept: %v", has)
			}

			// A pending and a success differ, so every other request is a resend.
			if distinct := len(slices.Compact(slices.Clone(bodies))); distinct != 2-tc.unsent {
				t.Errorf("%d distinct requests, want %d", distinct, 2-tc.unsent)
			}
		})
	}
}
