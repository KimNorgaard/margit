package pulls_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/pkg/client"
)

// wantRoundError checks that err counts the failures and quotes neither storage nor an ID.
func wantRoundError(t *testing.T, err error, failures string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "pulls: "+failures+" pages or requests failed") ||
		strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), repo) {
		t.Errorf("got %v, want %s failures without their texts", err, failures)
	}
}

// Every pull request and every request is a page of its own, so the failures are in
// several pages of both lists. The later rounds have only what the database kept.
func TestSourcePollRound(t *testing.T) {
	db, _ := newDatabase(t)
	s := newRegisteringStorage()
	burst, targetOnly, lost := openNumbered(t, db, 0), openNumbered(t, db, 1), openNumbered(t, db, 2)
	broken := []pulls.PullRequest{openNumbered(t, db, 3), openNumbered(t, db, 4)}
	note := comment(burst)
	c := mustComment(t, db, note)

	// The source of burst moved at 11 and 12, and away and back at 13 and 14.
	s.source[burst.ID], s.target[targetOnly.ID], s.source[lost.ID] = 14, 14, 11
	for _, pr := range broken {
		exec(t, db, `UPDATE margit_collaboration.pull_requests SET repo = 'broken' WHERE id = $1`, pr.ID)
		s.source[pr.ID] = 11
	}
	s.before = func(_ context.Context, scope pulls.MovedScope) error {
		if scope.Repo == "broken" {
			return errors.New("secret " + scope.RepositoryID)
		}
		return nil
	}
	s.during = func(_ context.Context, req pulls.AutomaticRequest) error {
		if req.PullRequestID == lost.ID {
			return client.ErrOutcomeUnknown
		}
		return nil
	}
	sentFor := func(pr pulls.PullRequest) pulls.AutomaticRequest {
		t.Helper()
		i := slices.IndexFunc(s.sent, func(r pulls.AutomaticRequest) bool { return r.PullRequestID == pr.ID })
		if i < 0 {
			t.Fatalf("no request for %s in %+v", pr.ID, s.sent)
		}
		return s.sent[i]
	}

	wantRoundError(t, s.poll().Round(t.Context(), db, 1), "3")
	if len(s.sent) != 2 {
		t.Errorf("sent %+v, want one request each for two pull requests", s.sent)
	}
	req := sentFor(burst)
	if req.SourceSeq != 14 {
		t.Errorf("sent the move at %d, want the last one", req.SourceSeq)
	}
	current := wantAutomaticCurrent(t, db, burst, req)
	wantComments(t, db, note.Version, c)
	wantComments(t, db, comment(current).Version)
	for _, pr := range append(broken, targetOnly, lost) {
		if got := mustGet(t, db, pr.ID); got != pr {
			t.Errorf("the pull request changed from %+v to %+v", pr, got)
		}
	}

	// The failed pull requests get their versions, and the lost reply waits. The wait from
	// the claim could pass during a slow test.
	exec(t, db, `UPDATE margit_collaboration.automatic_version_requests SET next_send_at = clock_timestamp() + interval '1 day' WHERE state = 'pending'`)
	s.before, s.during = nil, nil
	if err := s.poll().Round(t.Context(), db, 1); err != nil {
		t.Error(err)
	}
	for _, pr := range broken {
		wantAutomaticCurrent(t, db, pr, sentFor(pr))
	}
	unknown := sentFor(lost)
	wantRequestState(t, db, "not due", unknown, "pending")
	if len(s.sent) != 4 {
		t.Errorf("sent %+v, want two more requests", s.sent)
	}

	makeDue(t, db)
	if err := s.poll().Round(t.Context(), db, 1); err != nil {
		t.Error(err)
	}
	if len(s.sent) != 5 || s.sent[4] != unknown {
		t.Errorf("sent %+v, want the same request again", s.sent)
	}
	wantAutomaticCurrent(t, db, lost, unknown)

	rows := publicationRows(t, db)
	if err := s.poll().Round(t.Context(), db, 1); err != nil {
		t.Error(err)
	}
	if got := publicationRows(t, db); got != rows || len(s.sent) != 5 {
		t.Errorf("a round without a move sent %+v and changed the rows from %s to %s", s.sent[5:], rows, got)
	}
	wantVersions(t, db, 9)
	wantComments(t, db, note.Version, c)
}

// Both requests are in one page, and the failure of the first one doesn't skip the second.
func TestSourcePollRoundRequestFails(t *testing.T) {
	db, _ := newDatabase(t)
	s := newRegisteringStorage()
	prs := map[string]pulls.PullRequest{}
	for i := range 2 {
		pr := openNumbered(t, db, i)
		prs[pr.ID] = pr
		s.source[pr.ID] = 11
	}
	s.during = func(context.Context, pulls.AutomaticRequest) error {
		if len(s.sent) == 1 {
			return errors.New("secret")
		}
		return nil
	}

	wantRoundError(t, s.poll().Round(t.Context(), db, len(prs)), "1")
	if len(s.sent) != 2 || s.sent[0].PullRequestID == s.sent[1].PullRequestID {
		t.Fatalf("sent %+v, want one request for each pull request", s.sent)
	}
	failed, later := s.sent[0], s.sent[1]
	wantRequestState(t, db, "failed", failed, "pending")
	if got := mustGet(t, db, failed.PullRequestID); got != prs[failed.PullRequestID] {
		t.Errorf("the pull request changed from %+v to %+v", prs[failed.PullRequestID], got)
	}
	wantAutomaticCurrent(t, db, prs[later.PullRequestID], later)
}

// A cancellation during the first question or the first send starts nothing more, and a
// later round finishes the work.
func TestSourcePollRoundCanceled(t *testing.T) {
	for name, wantSent := range map[string]int{"question": 0, "send": 1} {
		t.Run(name, func(t *testing.T) {
			db, _ := newDatabase(t)
			s := newRegisteringStorage()
			for i := range 2 {
				s.source[openNumbered(t, db, i).ID] = 11
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			questions := 0
			s.before = func(ctx context.Context, _ pulls.MovedScope) error {
				questions++
				if name == "question" {
					cancel()
				}
				return ctx.Err()
			}
			s.during = func(ctx context.Context, _ pulls.AutomaticRequest) error {
				cancel()
				return ctx.Err()
			}
			if err := s.poll().Round(ctx, db, 1); !errors.Is(err, context.Canceled) {
				t.Errorf("got %v, want the cancellation", err)
			}
			if len(s.sent) != wantSent || name == "question" && questions != 1 {
				t.Errorf("asked %d questions and sent %+v after the cancellation, want %d sends", questions, s.sent, wantSent)
			}
			wantVersions(t, db, 2)

			s.before, s.during = nil, nil
			makeDue(t, db)
			if err := s.poll().Round(t.Context(), db, 1); err != nil {
				t.Error(err)
			}
			wantVersions(t, db, 4)
			wantMoves(t, db, "finished")
		})
	}
}

// The database fails after the first page, so the cursor of the second one stays where it
// was. The round ends.
func TestSourcePollRoundListFails(t *testing.T) {
	db, _ := newDatabase(t)
	s := newRegisteringStorage()
	openNumbered(t, db, 0)
	openNumbered(t, db, 1)
	questions := 0
	s.before = func(context.Context, pulls.MovedScope) error {
		questions++
		return db.Close()
	}
	wantRoundError(t, s.poll().Round(t.Context(), db, 1), "2")
	if questions != 1 {
		t.Errorf("asked %d questions, want 1", questions)
	}
}

// Without a database, each list fails once and the round ends.
func TestSourcePollRoundNoDatabase(t *testing.T) {
	db := stdlib.OpenDB(pgx.ConnConfig{})
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s := newRegisteringStorage()
	for _, limit := range []int{0, -1} {
		if err := s.poll().Round(t.Context(), db, limit); err == nil || !strings.Contains(err.Error(), "isn't positive") {
			t.Errorf("limit %d: got %v, want a refusal", limit, err)
		}
	}
	wantRoundError(t, s.poll().Round(t.Context(), db, 1), "2")
	if s.asked != nil || s.sent != nil {
		t.Errorf("asked %+v and sent %+v without a database", s.asked, s.sent)
	}
}
