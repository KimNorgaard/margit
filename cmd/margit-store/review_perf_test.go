//go:build e2e && perf

package main

import (
	"bytes"
	"context"
	"crypto/sha512"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	reviewPullRequests = 1000
	reviewRuns         = 10
	reviewWriters      = 20
)

// perfID returns the ULID that a test gives to its n-th pull request or operation.
func perfID(n int) string { return fmt.Sprintf("01JF%022d", n) }

// fastImport runs the fast-import commands of in on the repository in dir. It
// returns an error if a branch would lose commits.
func fastImport(t *testing.T, dir string, in io.Reader) error {
	t.Helper()
	cmd := gitCommand(t, dir, "fast-import", "--quiet")
	cmd.Stdin = in
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("fast-import: %w\n%s", err, out)
	}
	return nil
}

// importCommits adds n commits on top of base to the repository in dir, each with a
// change to one file, and returns their IDs, oldest first.
func importCommits(t *testing.T, dir, base string, n int) []string {
	t.Helper()
	var in bytes.Buffer

	// Dates that run backwards from base would change how far rev-list walks.
	now := time.Now().Unix()
	for i := range n {
		fmt.Fprintf(&in, "commit refs/heads/history\ncommitter t <t@example.com> %d +0000\ndata 0\n", now)
		if i == 0 {
			fmt.Fprintf(&in, "from %s\n", base)
		}
		fmt.Fprintf(&in, "M 100644 inline history\ndata %d\n%d\n", len(strconv.Itoa(i)), i)
	}
	if err := fastImport(t, dir, &in); err != nil {
		t.Fatal(err)
	}
	oids := strings.Fields(mustGit(t, dir, "rev-list", "--topo-order", "--reverse", base+"..refs/heads/history"))
	if len(oids) != n {
		t.Fatalf("imported %d commits, want %d", len(oids), n)
	}
	return oids
}

// reviewPerf is a repository with a full review index, and the people who work in it.
type reviewPerf struct {
	*perfEnv
	seed       *crashSeed
	alice, bob registrant

	// requests builds the requests to the review routes. It has no pods.
	requests *crashEnv

	// next holds the commits that follow the target branch topic, oldest first.
	next []string

	// podFlags turn on accounts and review.
	podFlags []string
}

// newReviewPerf fills the review index through a pod without store latency:
// reviewPullRequests registered pull requests, and introducers commits that alice
// pushed to topic. Then it compacts the repository, and topic gets a policy that
// requires one approval. It leaves extra commits to push, and starts no other pod.
func newReviewPerf(t *testing.T, introducers, extra int) *reviewPerf {
	t.Helper()
	isolate(t)
	seed, alice, bob := newCrashSeed(t).review(t).withAccounts(t)
	seed.target = "refs/heads/topic"
	e := &perfEnv{t: t, purl: s3Endpoint(), env: seed.env}
	e.bucket, e.store = seed.store(t)
	r := &reviewPerf{
		perfEnv: e, seed: seed, alice: alice, bob: bob,
		requests: &crashEnv{T: t, seed: seed, bucket: e.bucket, store: e.store},
		podFlags: append(slices.Clone(seed.flags), "-review-markers-file="+seed.markers),
	}

	// The token of the seed has no account, and those of accountToken expire within
	// minutes.
	e.token = perfToken(t, alice.subject, "acme/widgets:write")

	// A push to a repository with a review index is refused if a repack commits
	// before it, because its retry needs the merged pack in the cache.
	release := holdMaintenance(t, e.store)
	e.startPod(r.podFlags...)

	// The seed has a branch for each pull request. They are registered before topic
	// moves, because each registration walks the history of its target.
	proposed := mustGit(t, seed.work, "commit-tree", "-p", seed.base, "-m", "proposed", seed.base+"^{tree}")
	r.pushBranches(proposed, "refs/heads/%04d", reviewPullRequests)
	for i := range reviewPullRequests {
		s := *seed
		s.pullRequest, s.source, s.next = perfID(i), fmt.Sprintf("refs/heads/%04d", i), proposed
		reg := alice.first(&s)
		r.requests.checkAnswer(r.requests.reviewRequest(alice, e.pods[0].addr, reg.path, reg.body), reg.want)
	}

	oids := importCommits(t, seed.work, seed.base, introducers+extra)
	for c := range slices.Chunk(oids[:introducers], wal.MaxIntroduced) {
		mustGit(t, seed.work, "push", "-q", e.url(0, "widgets"), c[len(c)-1]+":"+seed.target)
	}
	seed.base, r.next = oids[introducers-1], oids[introducers:]

	// The pods of the measurement would otherwise start with the compaction that
	// the lease held back. No writer is left, so every entry can be folded.
	e.stopPods()
	snap, err := compact.New(e.store, gitexectest.Runner(), t.TempDir(), time.Now).Compact(t.Context(), seed.repoID, math.MaxUint64, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d packs and %d entries after the compaction", len(snap.Manifest.GetPacks()), len(snap.Manifest.GetEntries()))

	// SetRefPolicy doesn't retry, so no pod may compact before it returns.
	waltest.SetRefPolicy(t, e.store, seed.signer, seed.repoID, &margitv1.RefPolicy{
		Revision: perfID(0), Rules: []*margitv1.RefPolicyRule{{Ref: []byte(seed.target), RequiredApprovals: 1}},
	})

	release()

	// The pull requests share one proposed commit.
	r.checkIndex(introducers+1, reviewPullRequests)
	return r
}

// checkIndex fails the test unless the stored index is complete and has exactly
// these numbers of records, and logs them.
func (r *reviewPerf) checkIndex(introducers, pullRequests int) {
	r.t.Helper()
	m := r.requests.manifest().Manifest
	if through := m.GetReview().GetThroughSeq(); through != m.GetSeq() {
		r.t.Fatalf("the index is complete through seq %d of %d", through, m.GetSeq())
	}
	gotIntroducers, gotPullRequests := countReviewRecords(r.t, r.store, r.seed.repoID, m)
	if gotIntroducers != introducers || gotPullRequests != pullRequests {
		r.t.Fatalf("the index has %d introducer records and %d pull requests, want %d and %d", gotIntroducers, gotPullRequests, introducers, pullRequests)
	}
	r.t.Logf("the index has %d introducer records and %d pull requests", gotIntroducers, gotPullRequests)
}

// countReviewRecords reads the whole index of repoID and counts its introducer
// records and its pull requests.
func countReviewRecords(t *testing.T, g objectstore.Getter, repoID string, m *margitv1.Manifest) (introducers, pullRequests int) {
	t.Helper()
	pullRequest, err := reviewindex.PullRequestKey(perfID(0))
	if err != nil {
		t.Fatal(err)
	}
	for key := range reviewRecords(t, g, repoID, m) {
		switch {
		case reviewindex.IsIntroducerKey([]byte(key)):
			introducers++

		// The first byte of a key is the kind of its record.
		case key[0] == pullRequest[0]:
			pullRequests++
		}
	}
	return introducers, pullRequests
}

// checkedNodes keeps the bytes of each node that reviewindex has checked, by key.
type checkedNodes struct {
	objectstore.Getter
	nodes map[string][]byte
}

// Keep is called by reviewindex.
func (c *checkedNodes) Keep(key string, b []byte) { c.nodes[key] = b }

// walkReview reads the whole index of repoID, each node once, and calls visit with
// each node, in the order of reviewindex.Walk.
func walkReview(t *testing.T, g objectstore.Getter, repoID string, m *margitv1.Manifest, visit func(n *margitv1.ReviewNode)) {
	t.Helper()
	checked := &checkedNodes{g, map[string][]byte{}}
	if err := reviewindex.Walk(t.Context(), checked, reviewindex.Tree{RepoID: repoID, ManifestVersion: m.GetSchemaVersion(), Review: m.GetReview()}, func(key string) error {
		b, ok := checked.nodes[key]
		if !ok {
			return fmt.Errorf("node %s wasn't kept", key)
		}
		delete(checked.nodes, key)
		n := &margitv1.ReviewNode{}
		if err := proto.Unmarshal(b, n); err != nil {
			return err
		}
		visit(n)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// reviewRecords reads the whole index of repoID and returns its records by key.
func reviewRecords(t *testing.T, g objectstore.Getter, repoID string, m *margitv1.Manifest) map[string]*margitv1.ReviewRecord {
	t.Helper()
	records := map[string]*margitv1.ReviewRecord{}
	walkReview(t, g, repoID, m, func(n *margitv1.ReviewNode) {
		for _, rec := range n.GetRecords() {
			records[string(rec.GetKey())] = rec
		}
	})
	return records
}

// sameReviewRecords reports whether a and b hold the same records, including
// their values.
func sameReviewRecords(a, b map[string]*margitv1.ReviewRecord) bool {
	return maps.EqualFunc(a, b, func(x, y *margitv1.ReviewRecord) bool { return proto.Equal(x, y) })
}

// readOnce returns an empty object when a key is read again.
type readOnce struct {
	objectstore.Getter
	seen map[string]bool
}

func (r *readOnce) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	o, err := r.Getter.Get(ctx, key, ifNoneMatch)
	if err != nil {
		return nil, err
	}
	if r.seen[key] {
		_ = o.Body.Close()
		o.Body = http.NoBody
	}
	if r.seen == nil {
		r.seen = map[string]bool{}
	}
	r.seen[key] = true
	return o, nil
}

// The index has several leaves and records of a third kind.
func TestCountReviewRecords(t *testing.T) {
	const introducers, pullRequests = 1000, 7
	s := fake.New(nil)
	put := func(ref *margitv1.ObjectRef, b []byte) {
		t.Helper()
		if _, err := s.Put(t.Context(), ref.GetKey(), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
			t.Fatal(err)
		}
	}
	packed, err := reviewindex.NewRoot(markerRepo).Pack()
	if err != nil {
		t.Fatal(err)
	}
	sum := sha512.Sum384(packed[0].Bytes)
	root := &margitv1.ObjectRef{Key: "repos/" + markerRepo + "/review/" + perfID(0), Size: uint64(len(packed[0].Bytes)), Sha384: sum[:]}
	put(root, packed[0].Bytes)

	var records []reviewindex.Record
	add := func(rec reviewindex.Record, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, rec)
	}
	for i := range introducers {
		key, err := reviewindex.IntroducerKey(fmt.Sprintf("%040x", i+1), perfID(0))
		add(reviewindex.Record{Key: key, Seq: 2}, err)
	}
	for i := range pullRequests {
		add(reviewindex.PullRequestRecord(perfID(i), &margitv1.ReviewPullRequest{
			OpenerAccountId: perfID(0), OpenerSubject: authn.HumanSubject("https://idp.example.com", "alice"), SourceRef: []byte("refs/heads/dev"), TargetRef: []byte("refs/heads/main"), FirstVersionId: perfID(0),
		}))
	}
	key, err := reviewindex.RefKey([]byte("refs/heads/main"))
	add(reviewindex.Record{Key: key, Seq: 2}, err)

	root, nodes, err := reviewindex.Update(t.Context(), s, reviewindex.Tree{RepoID: markerRepo, ManifestVersion: manifest.ReviewSchemaVersion, Review: &margitv1.ReviewState{Root: root, ThroughSeq: 1}}, records)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range nodes {
		put(n.Ref, n.Bytes)
	}
	if len(nodes) < 3 {
		t.Fatalf("%d nodes, want a root and several leaves", len(nodes))
	}
	m := &margitv1.Manifest{SchemaVersion: manifest.ReviewSchemaVersion, Review: &margitv1.ReviewState{ThroughSeq: 2, Root: root}}
	if i, p := countReviewRecords(t, &readOnce{Getter: s}, markerRepo, m); i != introducers || p != pullRequests {
		t.Errorf("counted %d introducer records and %d pull requests, want %d and %d", i, p, introducers, pullRequests)
	}

	want := map[string]*margitv1.ReviewRecord{}
	for _, rec := range records {
		want[string(rec.Key)] = &margitv1.ReviewRecord{Key: rec.Key, Seq: rec.Seq, Value: rec.UncheckedValue}
	}
	got := reviewRecords(t, &readOnce{Getter: s}, markerRepo, m)
	if !sameReviewRecords(got, want) {
		t.Errorf("read %d records that differ from the %d written", len(got), len(want))
	}

	// Another source branch changes only the value of a pull request record.
	changed, err := reviewindex.PullRequestRecord(perfID(0), &margitv1.ReviewPullRequest{
		OpenerAccountId: perfID(0), OpenerSubject: authn.HumanSubject("https://idp.example.com", "alice"), SourceRef: []byte("refs/heads/other"), TargetRef: []byte("refs/heads/main"), FirstVersionId: perfID(0),
	})
	if err != nil {
		t.Fatal(err)
	}
	want[string(changed.Key)].Value = changed.UncheckedValue
	if sameReviewRecords(got, want) {
		t.Error("a changed value in a pull request record isn't found")
	}
}

// warm clones the repository once from each pod, so its cache has every pack.
func (r *reviewPerf) warm() {
	r.t.Helper()
	for i := range r.pods {
		mustGit(r.t, r.t.TempDir(), "clone", "-q", "--bare", r.url(i, "widgets"), "c")
	}
}

// pushBranches points n branches at oid with one push. format makes a full ref from
// the number of the branch.
func (r *reviewPerf) pushBranches(oid, format string, n int) {
	r.t.Helper()
	mustGit(r.t, r.seed.work, r.branchPush(oid, format, n)...)
}

// branchPush returns the arguments of git for the push of pushBranches.
func (r *reviewPerf) branchPush(oid, format string, n int) []string {
	push := append(make([]string, 0, n+3), "push", "-q", r.url(0, "widgets"))
	for i := range n {
		push = append(push, oid+":"+fmt.Sprintf(format, i))
	}
	return push
}

// answer sends req, fails the test unless the status is 200, and returns how long
// the answer took.
func (r *reviewPerf) answer(req *http.Request) time.Duration {
	r.t.Helper()
	start := time.Now()
	status, b, err := roundTrip(req)
	d := time.Since(start)
	if err != nil || status != http.StatusOK {
		r.t.Fatalf("%s %s: %d %s, %v", req.Method, req.URL.Path, status, b, err)
	}
	return d
}

// pushRetries returns how many times the pods have retried a push after a lost
// manifest CAS.
func (r *reviewPerf) pushRetries() float64 {
	r.t.Helper()
	scrapes := make([]string, len(r.pods))
	for i, p := range r.pods {
		scrapes[i] = adminGet(r.t, p.admin, "/metrics")
	}
	n, err := counterTotal(scrapes, "margit_push_retries_total")
	if err != nil {
		r.t.Fatal(err)
	}
	return n
}

// heapSample is the memory that the Go heap objects of a pod took at one moment. It
// includes dead objects that the garbage collector hasn't freed yet.
type heapSample struct {
	Taken time.Time
	Bytes uint64
}

// heapPoll is well below the second between two samples of a pod, so none is missed
// unless the test itself stalls. heapWait limits the wait for the last sample.
const (
	heapPoll = 200 * time.Millisecond
	heapWait = 30 * time.Second
)

// collectHeap polls read and keeps each new sample. After it receives the end of the
// burst, it goes on until it has a later sample, because a pod can publish one long
// after it took it. It returns an error if none comes within heapWait.
func collectHeap(read func() (podStats, error), ended <-chan time.Time) ([]heapSample, error) {
	var samples []heapSample
	var end, last time.Time
	var timeout <-chan time.Time
	tick := time.NewTicker(heapPoll)
	defer tick.Stop()
	for {
		st, err := read()
		if err != nil {
			return nil, err
		}
		if st.Taken.After(last) {
			last = st.Taken
			samples = append(samples, heapSample{st.Taken, st.Memory["heap/objects"]})
		}
		if !end.IsZero() && last.After(end) {
			return samples, nil
		}
		select {
		case end = <-ended:
			timeout = time.After(heapWait)
		case <-timeout:
			return nil, fmt.Errorf("no heap sample from after the burst within %s", heapWait)
		case <-tick.C:
		}
	}
}

// heapUse sums up the heap samples of one pod.
type heapUse struct {
	baseline, peak uint64
	samples        int // those that peak covers

	// gap is the longest time without a sample, which can hide a higher peak.
	gap time.Duration
}

// in reports whether s was taken in w, limits included.
func (s heapSample) in(w span) bool { return !s.Taken.Before(w.start) && !s.Taken.After(w.end) }

// heapPeak returns the highest sample in w, without a baseline. It returns an error if w
// has no sample.
func heapPeak(samples []heapSample, w span) (heapUse, error) {
	var u heapUse
	last := w.start
	for _, s := range samples {
		if s.in(w) {
			u.peak = max(u.peak, s.Bytes)
			u.samples++
			u.gap = max(u.gap, s.Taken.Sub(last))
			last = s.Taken
		}
	}
	u.gap = max(u.gap, w.end.Sub(last))

	// The heap of a running pod is never empty.
	if u.peak == 0 {
		return u, fmt.Errorf("no heap peak in %d samples", u.samples)
	}
	return u, nil
}

// heapDuring returns the highest sample in burst, and as the baseline the last one in
// idle, which ends before burst. It returns an error if either has no sample.
func heapDuring(samples []heapSample, idle, burst span) (heapUse, error) {
	u, err := heapPeak(samples, burst)
	for _, s := range samples {
		if s.in(idle) {
			u.baseline = s.Bytes
		}
	}
	if err != nil || u.baseline == 0 {
		return u, fmt.Errorf("incomplete heap measurement: baseline %d bytes, peak %d bytes in %d samples", u.baseline, u.peak, u.samples)
	}
	return u, nil
}

func TestHeapDuring(t *testing.T) {
	t0 := time.Now()
	at := func(sec int) time.Time { return t0.Add(time.Duration(sec) * time.Second) }
	idle, burst := span{at(10), at(12)}, span{at(13), at(20)}
	older, newer := heapSample{at(9), 900}, heapSample{at(21), 800}
	for _, tc := range []struct {
		name    string
		samples []heapSample
		want    heapUse
		ok      bool
	}{
		{"samples outside are ignored", []heapSample{older, {at(11), 70}, {at(12), 50}, {at(14), 60}, {at(15), 90}, {at(19), 40}, newer}, heapUse{50, 90, 3, 4 * time.Second}, true},
		{"the limits belong to the burst", []heapSample{{at(10), 50}, {at(13), 60}, {at(20), 70}}, heapUse{50, 70, 2, 7 * time.Second}, true},
		{"samples between idle and burst are ignored", []heapSample{{at(12), 50}, {t0.Add(12500 * time.Millisecond), 95}, {at(14), 60}}, heapUse{50, 60, 1, 6 * time.Second}, true},
		{"a peak below the baseline", []heapSample{{at(12), 50}, {at(14), 30}}, heapUse{50, 30, 1, 6 * time.Second}, true},
		{"a late first sample", []heapSample{{at(12), 50}, {at(18), 60}}, heapUse{50, 60, 1, 5 * time.Second}, true},
		{"no baseline", []heapSample{older, {at(14), 60}}, heapUse{0, 60, 1, 6 * time.Second}, false},
		{"no sample in the burst", []heapSample{{at(12), 50}, newer}, heapUse{50, 0, 0, 7 * time.Second}, false},
	} {
		got, err := heapDuring(tc.samples, idle, burst)
		if got != tc.want || (err == nil) != tc.ok {
			t.Errorf("%s: %+v, %v, want %+v", tc.name, got, err, tc.want)
		}

		// The peak alone is valid without a baseline.
		peak := tc.want
		peak.baseline = 0
		if got, err := heapPeak(tc.samples, burst); got != peak || (err == nil) != (peak.peak > 0) {
			t.Errorf("%s: peak %+v, %v, want %+v", tc.name, got, err, peak)
		}
	}

	// A pod that doesn't report the metric gives samples of 0 bytes.
	if u, err := heapPeak([]heapSample{{at(14), 0}}, burst); err == nil {
		t.Errorf("%+v from a sample without a heap, want an error", u)
	}
}

// The pod takes a sample every second. It publishes the one from second 5, which has
// the peak, only 3 seconds later, when the burst has been over for 2.5 seconds.
func TestCollectHeap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t0 := time.Now()
		read := func() (podStats, error) {
			n := time.Since(t0) / time.Second
			if n >= 5 && n < 8 {
				n = 4
			} else if n == 8 {
				n = 5
			}
			b := uint64(10 + n)
			if n == 5 {
				b = 90
			}
			return podStats{Taken: t0.Add(n * time.Second), Memory: map[string]uint64{"heap/objects": b}}, nil
		}
		ended := make(chan time.Time, 1)
		time.AfterFunc(5500*time.Millisecond, func() { ended <- time.Now() })
		samples, err := collectHeap(read, ended)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]uint64, len(samples))
		for i, s := range samples {
			got[i] = s.Bytes
		}
		if want := []uint64{10, 11, 12, 13, 14, 90, 19}; !slices.Equal(got, want) {
			t.Errorf("samples %d, want %d", got, want)
		}
	})
}

func TestCollectHeapGivesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t0 := time.Now()
		ended := make(chan time.Time, 1)
		ended <- t0
		_, err := collectHeap(func() (podStats, error) { return podStats{Taken: t0}, nil }, ended)
		if took := time.Since(t0); err == nil || took != heapWait {
			t.Errorf("%v after %s, want an error after %s", err, took, heapWait)
		}
	})
}

func TestWriteStatsTaken(t *testing.T) {
	p := &perfPod{stats: t.TempDir() + "/stats"}
	before := time.Now()
	if err := writeStats(p.stats); err != nil {
		t.Fatal(err)
	}
	st := p.readStats(t)
	if st.Memory["heap/objects"] == 0 || st.Taken.Before(before) || st.Taken.After(time.Now()) {
		t.Errorf("heap of %d bytes taken at %s, want a sample from after %s", st.Memory["heap/objects"], st.Taken, before)
	}
}

// watchHeap starts to collect the heap samples of each pod. The function that it
// returns waits for the last ones and logs the heapUse of each pod.
func (r *reviewPerf) watchHeap() func(idle, burst span) {
	type result struct {
		samples []heapSample
		err     error
	}
	ended, results := make([]chan time.Time, len(r.pods)), make([]chan result, len(r.pods))
	for i, p := range r.pods {
		// With the buffers, a test that stops early leaves no collector blocked. It
		// ends when the directory of the stats is gone.
		ended[i], results[i] = make(chan time.Time, 1), make(chan result, 1)
		go func() {
			samples, err := collectHeap(p.loadStats, ended[i])
			results[i] <- result{samples, err}
		}()
	}
	return func(idle, burst span) {
		r.t.Helper()
		for _, c := range ended {
			c <- burst.end
		}
		r.t.Logf("Go heap objects during the burst, %.1f s with the updates that ended after the deadline", burst.end.Sub(burst.start).Seconds())
		r.t.Logf("| Pod | Baseline MiB | Sampled peak MiB | Samples | Longest gap s |")
		r.t.Logf("|---|---|---|---|---|")
		for i, c := range results {
			res := <-c
			if res.err != nil {
				r.t.Errorf("pod %d: %v", i, res.err)
				continue
			}
			u, err := heapDuring(res.samples, idle, burst)
			if err != nil {
				r.t.Errorf("pod %d: %v", i, err)
				continue
			}
			r.t.Logf("| %d | %.1f | %.1f | %d | %.1f |", i, float64(u.baseline)/(1<<20), float64(u.peak)/(1<<20), u.samples, u.gap.Seconds())
		}
	}
}

// A push, an approval and a merge of the most commits that one push may introduce,
// and then a burst of bots, in a repository with 1,000 pull requests and 100,000
// introducer records. MARGIT_PERF_INTRODUCERS sets another number of records. The
// commits have random IDs, so the test doesn't cover pushes into full leaves.
func TestPerfReview(t *testing.T) {
	introducers := 100_000
	if v := os.Getenv("MARGIT_PERF_INTRODUCERS"); v != "" {
		var err error
		if introducers, err = strconv.Atoi(v); err != nil || introducers < 1 {
			t.Fatalf("MARGIT_PERF_INTRODUCERS: %q isn't a positive number", v)
		}
	}
	r := newReviewPerf(t, introducers, reviewRuns*wal.MaxIntroduced)
	r.proxy, r.purl = startLatencyProxy(t, s3Endpoint(), storeDelay(t))
	for range 3 {
		r.startPod(r.podFlags...)
	}
	r.warm()

	steps := []string{"Push", "Approval", "Merge"}
	took, requests := make([][]time.Duration, len(steps)), make([]int64, len(steps))
	measure := func(step int, fn func() time.Duration) {
		before := r.proxy.total()
		took[step] = append(took[step], fn())
		requests[step] += r.proxy.total() - before
	}
	addr := r.pods[0].addr
	run := 0
	for commits := range slices.Chunk(r.next, wal.MaxIntroduced) {
		s := *r.seed
		s.pullRequest, s.source, s.next = perfID(reviewPullRequests+run), fmt.Sprintf("refs/heads/proposed-%d", run), commits[len(commits)-1]
		measure(0, func() time.Duration {
			d, _ := timeGit(t, s.work, "push", "-q", r.url(0, "widgets"), s.next+":"+s.source)
			return d
		})
		reg := r.alice.first(&s)
		r.requests.checkAnswer(r.requests.reviewRequest(r.alice, addr, reg.path, reg.body), reg.want)

		// The answer has the seq of the approval, which answer doesn't check.
		approval := r.requests.send(r.bob.approve(&s, perfID(run), 0, 0), addr)
		measure(1, func() time.Duration { return r.answer(approval) })
		merge, _ := r.bob.settlements(&s, perfID(run))
		req := r.requests.settle(merge, addr)
		measure(2, func() time.Duration { return r.answer(req) })
		if got := r.requests.ref("topic"); got != s.next {
			t.Fatalf("topic is at %s after the merge, want %s", got, s.next)
		}
		r.seed.base = s.next
		run++
	}

	t.Logf("store delay %s", storeDelay(t))
	t.Logf("| %d commits | Runs | p50 ms | max ms | Store requests, mean |", wal.MaxIntroduced)
	t.Logf("|---|---|---|---|---|")
	for i, step := range steps {
		slices.Sort(took[i])
		t.Logf("| %s | %d | %s | %s | %.1f |", step, run, ms(pct(took[i], 0.5)), ms(pct(took[i], 1)), float64(requests[i])/float64(run))
	}

	// The bots start from a commit without history, so that their first fetch doesn't
	// download the repository.
	root := mustGit(t, r.seed.work, "commit-tree", "-m", "bots", r.seed.base+"^{tree}")
	r.pushBranches(root, "refs/heads/bot-%d", reviewWriters)

	// Each run added its commits and a pull request, and the branches of the bots
	// added root. Only the first pod has served these pushes.
	r.checkIndex(introducers+1+len(r.next)+1, reviewPullRequests+run)
	r.warm()

	// A pod samples its heap once a second, so each has a baseline after this.
	logHeap := r.watchHeap()
	idle := span{start: time.Now()}
	time.Sleep(3 * time.Second)
	idle.end = time.Now()

	dur := perfDuration(t)
	t.Logf("store delay %s, %s per row", storeDelay(t), dur)
	logBurstHeader(t)
	const scenario = "review, 3 pods, own branch"
	retries := r.pushRetries()
	sum := r.burst(scenario, "widgets", reviewWriters, true, dur)
	t.Logf("push retries inside the pods during the burst: %.0f", r.pushRetries()-retries)

	// Markdown needs a blank line between two tables.
	t.Log("")
	t.Logf("| Scenario | Bots | Stage | Count | Total ms | p50 ms | p95 ms | max ms |")
	t.Logf("|---|---|---|---|---|---|---|---|")
	for _, row := range stageRows(scenario, reviewWriters, sum) {
		t.Log(row)
	}
	t.Log("")
	logHeap(idle, sum.ran)
}
