package pulls_test

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
)

// movingStorage answers as storage does, from the sequence of each registration and of the
// last move of each branch.
type movingStorage struct {
	registered     map[string]uint64 // by version ID, 10 if missing
	source, target map[string]uint64 // by pull request ID, 5 if missing
	asked          map[pulls.MovedScope][]pulls.VersionRef

	// before runs at the start of a question, and its error is the answer.
	before func(context.Context, pulls.MovedScope) error

	// change edits a report.
	change func(pulls.MovedScope, *pulls.MovedReport)
}

func newMovingStorage() *movingStorage {
	return &movingStorage{registered: map[string]uint64{}, source: map[string]uint64{}, target: map[string]uint64{}}
}

func (s *movingStorage) moved(ctx context.Context, scope pulls.MovedScope, versions []pulls.VersionRef) (pulls.MovedReport, error) {
	if s.asked == nil {
		s.asked = map[pulls.MovedScope][]pulls.VersionRef{}
	}
	s.asked[scope] = append(s.asked[scope], versions...)
	if s.before != nil {
		if err := s.before(ctx, scope); err != nil {
			return pulls.MovedReport{}, err
		}
	}
	seq := func(seqs map[string]uint64, id string, missing uint64) uint64 {
		if n, ok := seqs[id]; ok {
			return n
		}
		return missing
	}
	report := pulls.MovedReport{Marker: scope.Marker}
	for _, v := range versions {
		registered := seq(s.registered, v.VersionID, 10)
		source, target := seq(s.source, v.PullRequestID, 5), seq(s.target, v.PullRequestID, 5)
		report.Versions = append(report.Versions, pulls.MovedVersion{
			Version: v, SourceMoved: source > registered, TargetMoved: target > registered, SourceSeq: source, TargetSeq: target,
		})
	}
	if s.change != nil {
		s.change(scope, &report)
	}
	return report, nil
}

// page polls one page as forge-1, and forgets the earlier questions.
func (s *movingStorage) page(ctx context.Context, db *sql.DB, after pulls.OpenVersionCursor, limit int) (pulls.OpenVersionCursor, error) {
	s.asked = nil
	return pulls.SourcePoll{ForgeClientID: "forge-1", Moved: s.moved}.Page(ctx, db, after, limit)
}

// wantMoves checks that the pending requests are exactly those for want.
func wantMoves(t *testing.T, db *sql.DB, name string, want ...pulls.SourceMove) {
	t.Helper()
	reqs, _, err := pulls.PendingAutomaticRequests(t.Context(), db, "forge-1", pulls.AutomaticCursor{}, 100)
	if err != nil {
		t.Fatal(err)
	}
	got := map[pulls.SourceMove]bool{}
	for _, r := range reqs {
		got[pulls.SourceMove{
			Version: pulls.VersionRef{RepositoryID: r.RepositoryID, PullRequestID: r.PullRequestID, VersionID: r.PreviousVersionID},
			Marker:  r.Marker, ForgeClientID: r.ForgeClientID, SourceSeq: r.SourceSeq,
		}] = true
	}
	wanted := map[pulls.SourceMove]bool{}
	for _, m := range want {
		wanted[m] = true
	}
	if len(reqs) != len(want) || !maps.Equal(got, wanted) {
		t.Errorf("%s: got the requests %+v, want those for %+v", name, reqs, want)
	}
}

// Each repository, path and marker gets one question, and only a move of the source gets a
// request, for its last sequence. The pool has one connection, so a transaction that stayed
// open during a question would make the query in it time out.
func TestSourcePoll(t *testing.T) {
	db, _ := newDatabase(t)
	burst, targetOnly, still := openNumbered(t, db, 1), openNumbered(t, db, 2), openNumbered(t, db, 3)
	renamed, remarked := openNumbered(t, db, 4), openNumbered(t, db, 5)
	exec(t, db, `UPDATE margit_collaboration.pull_requests SET repo = 'app-2' WHERE id = $1`, renamed.ID)
	const otherMarker = "initial-01JM0000000000000000000001"
	exec(t, db, `UPDATE margit_collaboration.pull_request_registrations SET marker = $1 WHERE version_id = $2`, otherMarker, remarked.Version.ID)
	open := request()
	open.RepositoryID = otherRepo
	a := opens(t, db, open)
	elsewhere := mustPublish(t, a, answer(a.mustStart(t)))

	db.SetMaxOpenConns(1)
	s := newMovingStorage()
	s.before = func(ctx context.Context, _ pulls.MovedScope) error {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		_, err := db.ExecContext(ctx, `SELECT 1`)
		return err
	}
	poll := func() {
		t.Helper()
		if next, err := s.page(t.Context(), db, pulls.OpenVersionCursor{}, 10); err != nil || next != (pulls.OpenVersionCursor{}) {
			t.Fatalf("got %+v, %v, want the end of the round", next, err)
		}
	}
	poll()
	wantMoves(t, db, "no move")

	ref := func(pr pulls.PullRequest) pulls.VersionRef { return openVersionOf(pr, pr.Version.ID).Version }
	same := []pulls.OpenVersion{openVersionOf(burst, burst.Version.ID), openVersionOf(targetOnly, targetOnly.Version.ID), openVersionOf(still, still.Version.ID)}
	byNewest(same)
	want := map[pulls.MovedScope][]pulls.VersionRef{
		{RepositoryID: repo, Org: "acme", Repo: "app", Marker: marker}:      {same[0].Version, same[1].Version, same[2].Version},
		{RepositoryID: repo, Org: "acme", Repo: "app-2", Marker: marker}:    {ref(renamed)},
		{RepositoryID: repo, Org: "acme", Repo: "app", Marker: otherMarker}: {ref(remarked)},
		{RepositoryID: otherRepo, Org: "acme", Repo: "app", Marker: marker}: {ref(elsewhere)},
	}
	if !maps.EqualFunc(s.asked, want, slices.Equal) {
		t.Errorf("asked %+v, want %+v", s.asked, want)
	}

	// The source of burst moved at 11 and 12, and away and back at 13 and 14. Storage
	// names only the last move.
	s.source[burst.ID], s.target[targetOnly.ID] = 14, 14
	s.source[renamed.ID], s.target[renamed.ID] = 15, 15
	s.source[remarked.ID], s.source[elsewhere.ID] = 16, 11
	poll()
	moves := []pulls.SourceMove{
		sourceMove(burst.ID, burst.Version.ID, 14), sourceMove(renamed.ID, renamed.Version.ID, 15),
		sourceMove(remarked.ID, remarked.Version.ID, 16), sourceMove(elsewhere.ID, elsewhere.Version.ID, 11),
	}
	moves[2].Marker, moves[3].Version.RepositoryID = otherMarker, otherRepo
	wantMoves(t, db, "moves", moves...)

	before := automaticRows(t, db)
	poll()
	if after := automaticRows(t, db); after != before {
		t.Errorf("the next round changed the requests from %s to %s", before, after)
	}
}

// A question that fails and a report with one wrong version record nothing for their
// scopes, and neither keeps the poll from the other scopes and the next page.
func TestSourcePollFailures(t *testing.T) {
	db, _ := newDatabase(t)
	s := newMovingStorage()
	moves := map[string][]pulls.SourceMove{}
	for i, name := range []string{"fails", "fails", "wrong", "wrong", "works", "works"} {
		pr := openNumbered(t, db, i)
		exec(t, db, `UPDATE margit_collaboration.pull_requests SET repo = $1 WHERE id = $2`, name, pr.ID)
		s.source[pr.ID] = 11
		moves[name] = append(moves[name], sourceMove(pr.ID, pr.Version.ID, 11))
	}
	s.before = func(_ context.Context, scope pulls.MovedScope) error {
		if scope.Repo == "fails" {
			return errors.New("secret " + scope.RepositoryID)
		}
		return nil
	}
	s.change = func(scope pulls.MovedScope, r *pulls.MovedReport) {
		if scope.Repo == "wrong" {
			r.Versions[1].Version.VersionID = alice
		}
	}

	// The page is full, so its cursor differs from that of the call.
	next, err := s.page(t.Context(), db, pulls.OpenVersionCursor{}, 6)
	if next == (pulls.OpenVersionCursor{}) || err == nil || !strings.Contains(err.Error(), "2 failures") ||
		strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), repo) {
		t.Errorf("got %+v, %v, want the next page and two failures without their texts", next, err)
	}
	if len(s.asked) != 3 {
		t.Errorf("asked %+v, want all three scopes", s.asked)
	}
	wantMoves(t, db, "failures", moves["works"]...)

	cursor := next
	if next, err = s.page(t.Context(), db, cursor, 6); err != nil || next != (pulls.OpenVersionCursor{}) || s.asked != nil {
		t.Errorf("last page: got %+v, %v and asked %+v, want the end of the round", next, err, s.asked)
	}
	s.before, s.change = nil, nil
	if _, err := s.page(t.Context(), db, next, 6); err != nil {
		t.Error(err)
	}
	wantMoves(t, db, "next round", slices.Concat(moves["fails"], moves["wrong"], moves["works"])...)

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if next, err := s.page(t.Context(), db, cursor, 6); err == nil || err.Error() != "pulls: the database failed" || next != cursor || s.asked != nil {
		t.Errorf("no database: got %+v, %v and asked %+v, want only the cursor of the call and a fixed error", next, err, s.asked)
	}
}

// A cancellation keeps the requests so far and the cursor of the call, so the same page
// finds the rest.
func TestSourcePollCanceled(t *testing.T) {
	db, _ := newDatabase(t)
	s := newMovingStorage()
	byRepo := map[string]pulls.SourceMove{}
	for i, name := range []string{"app", "app-2"} {
		pr := openNumbered(t, db, i)
		exec(t, db, `UPDATE margit_collaboration.pull_requests SET repo = $1 WHERE id = $2`, name, pr.ID)
		s.source[pr.ID] = 11
		byRepo[name] = sourceMove(pr.ID, pr.Version.ID, 11)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var firstAsked string
	s.before = func(ctx context.Context, scope pulls.MovedScope) error {
		if firstAsked == "" {
			firstAsked = scope.Repo
			return nil
		}
		cancel()
		return ctx.Err()
	}
	next, err := s.page(ctx, db, pulls.OpenVersionCursor{}, 2)
	if !errors.Is(err, context.Canceled) || next != (pulls.OpenVersionCursor{}) {
		t.Errorf("got %+v, %v, want the cursor of the call and the cancellation", next, err)
	}
	wantMoves(t, db, "canceled", byRepo[firstAsked])

	s.before = nil
	if next, err := s.page(t.Context(), db, next, 2); err != nil || next == (pulls.OpenVersionCursor{}) {
		t.Errorf("again: got %+v, %v, want the next page", next, err)
	}
	wantMoves(t, db, "again", byRepo["app"], byRepo["app-2"])
}

// A refresh during the question makes the report stale. That is no failure, doesn't wait
// for the poll, and leaves the other pull request in the report alone. The next move
// belongs to the new version.
func TestSourcePollRacesRefresh(t *testing.T) {
	db, _ := newDatabase(t)
	pr, other := openNumbered(t, db, 0), openNumbered(t, db, 1)
	s := newMovingStorage()
	s.source[pr.ID], s.source[other.ID] = 11, 11
	var refreshed pulls.PullRequest
	s.before = func(context.Context, pulls.MovedScope) error {
		refreshed = refreshRegistered(t, db, pr, pr.Version.ID)
		return nil
	}
	poll := func() {
		t.Helper()
		if _, err := s.page(t.Context(), db, pulls.OpenVersionCursor{}, 10); err != nil {
			t.Fatal(err)
		}
	}
	poll()
	otherMove := sourceMove(other.ID, other.Version.ID, 11)
	wantMoves(t, db, "refreshed", otherMove)

	// Storage registered the new version after the first move.
	s.before = nil
	s.registered[refreshed.Version.ID] = 12
	poll()
	wantMoves(t, db, "not moved again", otherMove)
	s.source[pr.ID] = 13
	poll()
	wantMoves(t, db, "moved again", otherMove, sourceMove(pr.ID, refreshed.Version.ID, 13))
}
