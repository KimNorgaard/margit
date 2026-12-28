//go:build e2e && perf

package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/usecases/register"
	"github.com/KimNorgaard/margit/internal/wal"
)

const (
	// roundPullRequests is how many pull requests a movementPerf needs so that the source
	// of 1,000 hasn't moved, because it moves every fourth source.
	roundPullRequests = 1334
	roundRuns         = 10
	roundClient       = "forge"
)

// question is one question to storage.
type question struct {
	gets  int64
	limit time.Duration // the time that the forge gave it
	took  time.Duration
}

// roundPerf answers a source poll from the index of a movementPerf, in this process, and
// records the questions of one round.
type roundPerf struct {
	f         *movementPerf
	gets      *delayedGets
	registrar register.Registrar

	questions []question
	asked     []register.Movement // the answers, which name the versions
	sent      []pulls.AutomaticRequest
}

func newRoundPerf(f *movementPerf) *roundPerf {
	gets := &delayedGets{Getter: f.store}
	return &roundPerf{f: f, gets: gets, registrar: register.Registrar{
		WAL: wal.NewWriter(f.store, wal.NewGuard(gets, nil), nil, time.Now).WithReviewMarkers(map[string]string{markerRepo: movementMarker}),
	}}
}

func (r *roundPerf) moved(ctx context.Context, scope pulls.MovedScope, versions []pulls.VersionRef) (pulls.MovedReport, error) {
	start, before := time.Now(), r.gets.n.Load()
	deadline, ok := ctx.Deadline()
	if !ok {
		return pulls.MovedReport{}, errors.New("a question to storage has no time limit")
	}
	defer func() {
		r.questions = append(r.questions, question{gets: r.gets.n.Load() - before, limit: deadline.Sub(start), took: time.Since(start)})
	}()
	if want := (pulls.MovedScope{RepositoryID: markerRepo, Org: "acme", Repo: "app", Marker: movementMarker}); scope != want {
		return pulls.MovedReport{}, fmt.Errorf("asked about %+v, want %+v", scope, want)
	}
	ids := make([]register.ID, len(versions))
	for i, v := range versions {
		ids[i] = register.ID{RepositoryID: v.RepositoryID, Marker: scope.Marker, PullRequestID: v.PullRequestID, VersionID: v.VersionID}
	}
	got, err := r.registrar.Movements(ctx, scope.RepositoryID, r.f.m, ids)
	if err != nil {
		return pulls.MovedReport{}, err
	}
	r.asked = append(r.asked, got...)
	report := pulls.MovedReport{Marker: scope.Marker, Versions: make([]pulls.MovedVersion, len(got))}
	for i, m := range got {
		report.Versions[i] = pulls.MovedVersion{
			Version:     pulls.VersionRef{RepositoryID: scope.RepositoryID, PullRequestID: m.PullRequestID, VersionID: m.VersionID},
			SourceMoved: m.Source.Moved, SourceSeq: m.Source.Seq, TargetMoved: m.Target.Moved, TargetSeq: m.Target.Seq,
		}
	}
	return report, nil
}

// register is synthetic. It answers with fixed commits and registers nothing.
func (r *roundPerf) register(_ context.Context, req pulls.AutomaticRequest) (pulls.AutomaticAnswer, error) {
	r.sent = append(r.sent, req)
	return pulls.AutomaticAnswer{SourceOID: strings.Repeat("4", 40), TargetOID: strings.Repeat("5", 40), MergeBaseOID: strings.Repeat("6", 40)}, nil
}

func (r *roundPerf) poll() pulls.SourcePoll {
	return pulls.SourcePoll{ForgeClientID: roundClient, Moved: r.moved, Register: r.register}
}

// roundCost is what one round took.
type roundCost struct {
	questions            []question
	took, lookups, other time.Duration
}

func (c roundCost) gets() int64 {
	var n int64
	for _, q := range c.questions {
		n += q.gets
	}
	return n
}

// storeWait calculates the wait for a store that takes delay for each GET. total is that
// of the whole round and slowest that of one question. late counts the questions that
// reach their own time limit through this wait alone. If there are any, total describes no
// round that can succeed.
func (c roundCost) storeWait(delay time.Duration) (total, slowest time.Duration, late int) {
	for _, q := range c.questions {
		wait := time.Duration(q.gets) * delay
		total += wait
		slowest = max(slowest, wait)
		if wait >= q.limit {
			late++
		}
	}
	return total, slowest, late
}

// round runs one round, and fails the test unless it asked for exactly want, in that
// order, and got the right answers.
func (r *roundPerf) round(t *testing.T, db *sql.DB, size int, want []register.Movement) roundCost {
	t.Helper()
	r.questions, r.asked, r.sent = nil, nil, nil
	start := time.Now()
	err := r.poll().Round(t.Context(), db, size)
	took := time.Since(start)
	if err != nil {
		t.Fatalf("%d versions per page: %v", size, err)
	}
	if !slices.Equal(r.asked, want) {
		t.Fatalf("%d versions per page: %d answers in %d questions aren't the %d wanted ones", size, len(r.asked), len(r.questions), len(want))
	}
	var lookups time.Duration
	for _, q := range r.questions {
		lookups += q.took
	}
	return roundCost{questions: r.questions, took: took, lookups: lookups, other: took - lookups}
}

// versionRefs returns the versions that ms are about.
func versionRefs(ms []register.Movement) []pulls.VersionRef {
	refs := make([]pulls.VersionRef, len(ms))
	for i, m := range ms {
		refs[i] = pulls.VersionRef{RepositoryID: markerRepo, PullRequestID: m.PullRequestID, VersionID: m.VersionID}
	}
	return refs
}

// open returns the movement of the current version of each pull request that isOpen
// selects, in the order of a round.
func (r *roundPerf) open(isOpen func(i int) bool) []register.Movement {
	var want []register.Movement
	for i, m := range slices.Backward(r.f.want) {
		if isOpen(i) {
			want = append(want, m)
		}
	}
	return want
}

// insertRound stores the pull requests of f as published by the forge. Those whose source
// has moved since their current version are closed. PostgreSQL gets the same IDs as the
// index, which the functions of pulls would choose themselves. The commits differ from
// those in the index, because a round doesn't read them.
func insertRound(t *testing.T, db *sql.DB, f *movementPerf) {
	t.Helper()

	// The numbers are those of perfID in newMovementPerf. The third pull request has an
	// automatic version, and its source hasn't moved since.
	const id = `'01JF' || lpad((%s)::text, 22, '0')`
	replace := strings.NewReplacer(
		"$pull", fmt.Sprintf(id, "i"),
		"$first", fmt.Sprintf(id, fmt.Sprintf("%d + i", len(f.want))),
		"$automatic", fmt.Sprintf(id, fmt.Sprintf("%d + i", 2*len(f.want))),
		"$all", fmt.Sprintf("generate_series(0, %d) AS i", len(f.want)-1),
		"$repo", "'"+markerRepo+"'", "$marker", "'"+movementMarker+"'", "$client", "'"+roundClient+"'",
		"$account", "'"+perfID(0)+"'", "$subject", "'oidc-0123456789abcdef0123456789abcdef:alice'",
		"$source_ref", "convert_to('refs/heads/' || lpad(i::text, 4, '0'), 'UTF8')", "$target_ref", "'refs/heads/main'",
		"$commits", "repeat('1', 40), repeat('2', 40), repeat('3', 40)",
		"$seq", fmt.Sprint(f.want[2].Source.Seq),
	)
	_, err := db.ExecContext(t.Context(), replace.Replace(`
BEGIN;
INSERT INTO margit_collaboration.pull_requests
	(repository_id, id, opener_account_id, opener_subject, title, state, current_version_id, org, repo)
SELECT $repo, $pull, $account, $subject, 'Change', CASE WHEN i % 4 = 0 THEN 'closed' ELSE 'open' END,
	CASE WHEN i % 2 = 0 THEN $automatic ELSE $first END, 'acme', 'app'
FROM $all;
INSERT INTO margit_collaboration.pull_request_versions
	(repository_id, pull_request_id, id, author_account_id, author_subject, source_ref, target_ref, source_oid, target_oid, merge_base_oid)
SELECT $repo, $pull, $first, $account, $subject, $source_ref, $target_ref, $commits
FROM $all;
INSERT INTO margit_collaboration.pull_request_registrations
	(repository_id, pull_request_id, version_id, marker, author_account_id, author_subject,
	 source_ref, target_ref, source_oid, target_oid, merge_base_oid, state)
SELECT $repo, $pull, $first, $marker, $account, $subject, $source_ref, $target_ref, $commits, 'published'
FROM $all;
INSERT INTO margit_collaboration.automatic_version_requests
	(repository_id, pull_request_id, version_id, previous_version_id, source_seq, org, repo, marker, forge_client_id, state)
SELECT $repo, $pull, $automatic, $first, $seq, 'acme', 'app', $marker, $client, 'published'
FROM $all WHERE i % 2 = 0;
INSERT INTO margit_collaboration.pull_request_versions
	(repository_id, pull_request_id, id, source_ref, target_ref, source_oid, target_oid, merge_base_oid, automatic_source_seq)
SELECT $repo, $pull, $automatic, $source_ref, $target_ref, $commits, $seq
FROM $all WHERE i % 2 = 0;
COMMIT;
ANALYZE margit_collaboration.pull_requests, margit_collaboration.pull_request_versions,
	margit_collaboration.pull_request_registrations, margit_collaboration.automatic_version_requests;`))
	if err != nil {
		t.Fatal(err)
	}
}

// wantRequests checks the number of recorded requests, and that all of them are published
// and have a version. A round without a move must leave it unchanged.
func wantRequests(t *testing.T, db *sql.DB, name string, want int) {
	t.Helper()
	var all, published int
	if err := db.QueryRowContext(t.Context(), `
SELECT count(*), count(*) FILTER (WHERE r.state = 'published' AND v.id IS NOT NULL)
FROM margit_collaboration.automatic_version_requests r
LEFT JOIN margit_collaboration.pull_request_versions v
	ON v.repository_id = r.repository_id AND v.pull_request_id = r.pull_request_id AND v.id = r.version_id`).Scan(&all, &published); err != nil {
		t.Fatal(err)
	}
	if all != want || published != want {
		t.Fatalf("%s: %d requests, %d of them published, want %d", name, all, published, want)
	}
}

// checkUnresponsive runs a round in which every question fails as if its time had run
// out, without the wait, and returns the sum of those waits. It fails the test unless the
// round still asks about exactly want, in that order, sends nothing and reports the
// failures.
func (r *roundPerf) checkUnresponsive(t *testing.T, db *sql.DB, size int, want []pulls.VersionRef) time.Duration {
	t.Helper()
	questions := (len(want) + size - 1) / size
	var asked int
	var versions []pulls.VersionRef
	var waits time.Duration
	r.sent = nil
	p := r.poll()
	p.Moved = func(ctx context.Context, _ pulls.MovedScope, page []pulls.VersionRef) (pulls.MovedReport, error) {
		asked++
		versions = append(versions, page...)
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Error("a question to storage has no time limit")
		}
		waits += time.Until(deadline).Round(time.Second)
		return pulls.MovedReport{}, context.DeadlineExceeded
	}
	err := p.Round(t.Context(), db, size)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("%d pages or requests failed", questions)) || asked != questions || len(r.sent) != 0 {
		t.Fatalf("unresponsive storage: asked %d questions, sent %d requests and got %v, want %d failed pages", asked, len(r.sent), err, questions)
	}
	if !slices.Equal(versions, want) {
		t.Fatalf("unresponsive storage: the %d versions in %d questions aren't the %d wanted ones", len(versions), asked, len(want))
	}
	return waits
}

// checkCanceled cancels a round while its second question waits for storage, which answers
// only then. It fails the test unless the round ends with the cancellation and starts
// nothing more.
func (r *roundPerf) checkCanceled(t *testing.T, db *sql.DB, size int) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var canceled time.Time
	asked := 0
	r.sent = nil
	p := r.poll()
	p.Moved = func(ctx context.Context, scope pulls.MovedScope, versions []pulls.VersionRef) (pulls.MovedReport, error) {
		if asked++; asked == 1 {
			return r.moved(ctx, scope, versions)
		}
		canceled = time.Now()
		cancel()
		<-ctx.Done()
		return pulls.MovedReport{}, ctx.Err()
	}
	err := p.Round(ctx, db, size)
	if !errors.Is(err, context.Canceled) || asked != 2 || len(r.sent) != 0 {
		t.Fatalf("canceled round: asked %d questions, sent %d requests and got %v, want 2, 0 and the cancellation", asked, len(r.sent), err)
	}
	t.Logf("a round canceled during its second question returned after %s", time.Since(canceled))
}

// logRounds prints a row of the table with the costs of rounds of one kind.
func logRounds(t *testing.T, kind string, size int, costs []roundCost, delay time.Duration) {
	t.Helper()
	first := costs[0]
	column := func(of func(roundCost) time.Duration) []time.Duration {
		d := make([]time.Duration, len(costs))
		for i, c := range costs {
			d[i] = of(c)
		}
		slices.Sort(d)
		return d
	}
	for _, c := range costs {
		if !slices.EqualFunc(c.questions, first.questions, func(a, b question) bool { return a.gets == b.gets }) {
			t.Fatalf("%s, %d versions per page: questions with %v GETs in one round, and %v in another", kind, size, first.questions, c.questions)
		}
	}
	took := column(func(c roundCost) time.Duration { return c.took })
	lookups := column(func(c roundCost) time.Duration { return c.lookups })
	other := column(func(c roundCost) time.Duration { return c.other })
	total, slowest, late := first.storeWait(delay)
	t.Logf("| %s | %d | %d | %d | %d | %s | %s | %s | %s | %s | %s | %d |", kind, size, len(costs), len(first.questions), first.gets(),
		ms(pct(took, 0.5)), ms(took[len(took)-1]), ms(pct(lookups, 0.5)), ms(pct(other, 0.5)), ms(total), ms(slowest), late)
}

// pageRow is the row of a page size in the table of page comparisons. In a round without a
// change, each question compares one page. The GETs are those of one round, because
// logRounds checks that every round has the same.
func pageRow(size int, costs []roundCost) string {
	var took []time.Duration
	for _, c := range costs {
		for _, q := range c.questions {
			took = append(took, q.took)
		}
	}
	slices.Sort(took)
	var most int64
	for _, q := range costs[0].questions {
		most = max(most, q.gets)
	}
	msec := func(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
	return fmt.Sprintf("| %d | %d | %.1f | %.1f | %.1f | %d |", size, len(took), msec(pct(took, 0.5)), msec(took[len(took)-1]),
		float64(costs[0].gets())/float64(len(costs[0].questions)), most)
}

// The calculated wait must flag exactly the questions that time out. This asks them on a
// simulated clock that only the store delay advances, so it needs neither PostgreSQL nor
// the real wait. The time limit is a fixed one here, and that of the forge in a round.
func TestRoundStoreWait(t *testing.T) {
	const history, limit = 100_000, 90 * time.Second
	r := newRoundPerf(newMovementPerf(t, roundPullRequests, history))
	still := versionRefs(r.open(func(i int) bool { return i%4 != 0 }))
	for _, tc := range []struct {
		delay time.Duration
		size  int
		late  bool
	}{
		{20 * time.Millisecond, reviewPullRequests, false},
		{time.Second, 100, false}, // The whole round waits longer than the limit of a question.
		{time.Second, reviewPullRequests, true},
	} {
		// ask returns how many questions timed out.
		ask := func(t *testing.T, delay time.Duration) (timedOut int) {
			t.Helper()
			r.gets.delay, r.questions = delay, nil
			for page := range slices.Chunk(still, tc.size) {
				ctx, cancel := context.WithTimeout(t.Context(), limit)
				_, err := r.moved(ctx, pulls.MovedScope{RepositoryID: markerRepo, Org: "acme", Repo: "app", Marker: movementMarker}, page)
				cancel()
				if errors.Is(err, context.DeadlineExceeded) {
					timedOut++
				} else if err != nil {
					t.Fatal(err)
				}
			}
			return timedOut
		}
		synctest.Test(t, func(t *testing.T) {
			if n := ask(t, 0); n != 0 {
				t.Fatalf("%d questions timed out without a delay", n)
			}
			total, slowest, late := roundCost{questions: r.questions}.storeWait(tc.delay)
			if timedOut := ask(t, tc.delay); late != timedOut || (late > 0) != tc.late {
				t.Errorf("delay %s, %d versions per page: %d questions calculated as late and %d timed out, want late %t", tc.delay, tc.size, late, timedOut, tc.late)
			}
			for _, q := range r.questions {
				if want := time.Duration(q.gets) * tc.delay; q.took != want {
					t.Errorf("delay %s, %d versions per page: a page with %d GETs took %s, want %s", tc.delay, tc.size, q.gets, q.took, want)
				}
			}
			t.Logf("delay %s, %d versions per page: calculated wait %s per round and at most %s per question, %d late", tc.delay, tc.size, total, slowest, late)
			if tc.size < len(still) && tc.delay == time.Second && total <= limit {
				t.Errorf("the round waits %s, want more than %s to tell it from the wait of a question", total, limit)
			}
		})
	}

	// The time limits of two questions differ by the time between setting a limit and
	// asking. 61 GETs wait 89.9994 seconds, which is between these two.
	const short, delay = limit - time.Millisecond, 1475400 * time.Microsecond
	for _, tc := range []struct {
		questions []question
		late      int
	}{
		{[]question{{gets: 59, limit: short}, {gets: 61, limit: limit}}, 0},
		{[]question{{gets: 59, limit: limit}, {gets: 61, limit: short}}, 1},
	} {
		if _, _, late := (roundCost{questions: tc.questions}).storeWait(delay); late != tc.late {
			t.Errorf("GETs and time limits %v: %d questions calculated as late, want %d", tc.questions, late, tc.late)
		}
	}
}

// Full rounds of the forge's source poll over 1,000 open pull requests of one repository,
// by the number of versions per page. PostgreSQL is real. Storage is only
// (Registrar).Movements on an in-memory store, called in this process, so no time here
// includes HTTP, authentication or the read of a manifest.
//
// The last round has 10 more pull requests whose source has moved. Its registrations are
// synthetic, so it measures the forge's part and the lookups, and no commit in storage.
func TestPerfAutomaticRound(t *testing.T) {
	const (
		history, changes, changeSize = 100_000, 10, 100
		kindStill, kindMoved         = "No change", "10 moves, synthetic registration"
	)
	db := newForgeDatabase(t)
	f := newMovementPerf(t, roundPullRequests, history)
	insertRound(t, db, f)
	r, delay := newRoundPerf(f), storeDelay(t)
	recorded := roundPullRequests / 2
	wantRequests(t, db, "new database", recorded)

	still := r.open(func(i int) bool { return i%4 != 0 })
	if len(still) != reviewPullRequests || slices.ContainsFunc(still, func(m register.Movement) bool { return m.Source.Moved }) {
		t.Fatalf("%d open pull requests, want %d without a move of the source", len(still), reviewPullRequests)
	}
	var version string
	if err := db.QueryRowContext(t.Context(), `SHOW server_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	t.Logf("PostgreSQL %s, store delay %s for the calculated wait", version, delay)
	t.Logf("| Round | Versions per page | Runs | Questions | Node GETs | Round p50 ms | Round max ms | Branch lookups p50 ms | PostgreSQL and forge p50 ms | Store wait per round ms, calculated | Store wait per question, max ms, calculated | Questions over their time limit, calculated |")
	t.Logf("|---|---|---|---|---|---|---|---|---|---|---|---|")
	sizes := []int{10, 25, 50, 100, 250, 500, reviewPullRequests}
	pages, unresponsive := make([]string, 0, len(sizes)), make([]string, 0, len(sizes))
	for _, size := range sizes {
		questions := (len(still) + size - 1) / size

		// The first round isn't measured, because it can fill PostgreSQL's cache.
		r.round(t, db, size, still)
		costs := make([]roundCost, 0, roundRuns)
		for range roundRuns {
			c := r.round(t, db, size, still)
			if len(c.questions) != questions || slices.ContainsFunc(c.questions, func(q question) bool { return q.gets == 0 }) || len(r.sent) != 0 {
				t.Fatalf("%d versions per page: %d questions with %d GETs and %d requests sent, want %d questions and nothing sent", size, len(c.questions), c.gets(), len(r.sent), questions)
			}
			costs = append(costs, c)
		}
		logRounds(t, kindStill, size, costs, delay)
		pages = append(pages, pageRow(size, costs))
		unresponsive = append(unresponsive, fmt.Sprintf("| %d | %s |", size, r.checkUnresponsive(t, db, size, versionRefs(still))))
		wantRequests(t, db, fmt.Sprintf("%d versions per page, no change", size), recorded)
	}
	r.checkCanceled(t, db, changeSize)
	wantRequests(t, db, "canceled round", recorded)

	// This comes last, because the index doesn't get the versions that it publishes.
	if _, err := db.ExecContext(t.Context(), `
UPDATE margit_collaboration.pull_requests SET state = 'open' WHERE state = 'closed' AND id < $1`, perfID(4*changes)); err != nil {
		t.Fatal(err)
	}
	want := r.open(func(i int) bool { return i%4 != 0 || i < 4*changes })
	for _, m := range r.open(func(i int) bool { return i%4 == 0 && i < 4*changes }) {
		want = append(want, m, m) // Again before the send and before the publication.
	}
	cost := r.round(t, db, changeSize, want)
	if len(r.sent) != changes {
		t.Fatalf("sent %d requests, want %d", len(r.sent), changes)
	}
	wantRequests(t, db, "moves", recorded+changes)
	for _, req := range r.sent {
		pr, err := pulls.Get(t.Context(), db, req.RepositoryID, req.PullRequestID)
		if err != nil || pr.Version.ID != req.VersionID || !pr.Registered {
			t.Errorf("got %+v, %v, want the published version %s", pr, err, req.VersionID)
		}
	}
	logRounds(t, kindMoved, changeSize, []roundCost{cost}, delay)

	t.Logf("| Versions per page | Page comparisons | Page comparison p50 ms | Page comparison max ms | Node GETs per page, mean | Node GETs per page, max |")
	t.Logf("|---|---|---|---|---|---|")
	for _, row := range pages {
		t.Log(row)
	}
	t.Logf("| Versions per page | Wait for storage that never answers, calculated |")
	t.Logf("|---|---|")
	for _, row := range unresponsive {
		t.Log(row)
	}
}
