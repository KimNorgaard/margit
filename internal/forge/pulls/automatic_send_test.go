package pulls_test

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
)

// claims returns a call of ClaimAutomaticSend that needs only the error.
func claims(t *testing.T, db *sql.DB, m pulls.SourceMove) func() error {
	t.Helper()
	return func() error {
		got, canceled, err := pulls.ClaimAutomaticSend(t.Context(), db, m)
		if err != nil && (got != (pulls.AutomaticRequest{}) || canceled != 0) {
			t.Errorf("got %+v and %d canceled merges with the error %v", got, canceled, err)
		}
		return err
	}
}

// wantClaim claims a send and checks that it gets want and as many canceled merges as m has.
func wantClaim(t *testing.T, db *sql.DB, name string, m pulls.SourceMove, want pulls.AutomaticRequest) {
	t.Helper()
	got, canceled, err := pulls.ClaimAutomaticSend(t.Context(), db, m)
	if err != nil || got != want || canceled != m.CanceledMerges {
		t.Errorf("%s: got %+v, %d canceled merges, %v, want %+v and %d", name, got, canceled, err, want, m.CanceledMerges)
	}
}

// makeDue ends the wait of the only request.
func makeDue(t *testing.T, db *sql.DB) {
	t.Helper()
	exec(t, db, `UPDATE margit_collaboration.automatic_version_requests SET next_send_at = clock_timestamp()`)
}

// Every claim returns the reserved request. The wait doubles from 10 seconds to 15
// minutes and counts from the claim.
func TestClaimAutomaticSend(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	m := sourceMove(pr.ID, pr.Version.ID, 7)
	req := mustReserveAutomatic(t, db, m)
	claim := claims(t, db, m)

	now := func() (at time.Time) {
		t.Helper()
		if err := db.QueryRowContext(t.Context(), `SELECT clock_timestamp()`).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	for _, seconds := range []int{10, 20, 40, 80, 160, 320, 640, 900, 900} {
		makeDue(t, db)
		before := now()
		wantClaim(t, db, "due", m, req)
		after := now()

		var next time.Time
		if err := db.QueryRowContext(t.Context(), `SELECT next_send_at FROM margit_collaboration.automatic_version_requests`).Scan(&next); err != nil {
			t.Fatal(err)
		}
		wait := time.Duration(seconds) * time.Second
		if next.Before(before.Add(wait)) || next.After(after.Add(wait)) {
			t.Errorf("the next send is due at %v, want %v after a time from %v to %v", next, wait, before, after)
		}

		row := automaticRows(t, db)
		if err := claim(); !errors.Is(err, pulls.ErrNotDue) {
			t.Errorf("before the wait of %v passed: got %v, want ErrNotDue", wait, err)
		}
		if got := automaticRows(t, db); got != row {
			t.Errorf("a refused claim changed %s to %s", row, got)
		}
	}
	if got := mustReserveAutomatic(t, db, m); got != req {
		t.Errorf("reserved again: got %+v, want %+v", got, req)
	}
}

// A person's version that was published after the request doesn't change the request.
func TestClaimAutomaticSendLaterVersion(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	first := sourceMove(pr.ID, pr.Version.ID, 7)
	req := mustReserveAutomatic(t, db, first)
	a := refreshes(t, db, refreshing(pr))
	current := mustPublish(t, a, answer(a.mustStart(t)))

	if err := claims(t, db, first)(); !errors.Is(err, pulls.ErrStale) {
		t.Errorf("earlier version: got %v, want ErrStale", err)
	}
	wantClaim(t, db, "current version", sourceMove(pr.ID, current.Version.ID, 7), req)
}

// Two pods claim at once. The second one is refused, because the wait hasn't passed.
func TestConcurrentClaimAutomaticSend(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	m := sourceMove(pr.ID, pr.Version.ID, 7)
	mustReserveAutomatic(t, db, m)
	lock := holding(t, db, `SELECT FROM margit_collaboration.pull_requests WHERE id = $1 FOR UPDATE`, pr.ID)
	first, second := inOrderAfter(t, db, lock, claims(t, db, m), claims(t, db, m))
	if first != nil || !errors.Is(second, pulls.ErrNotDue) {
		t.Errorf("got %v and %v, want one claim and ErrNotDue", first, second)
	}
}

// A claim is allowed if the wait passes while it waits for the lock, as when the claim
// before it is slow to commit.
func TestClaimAutomaticSendDueDuringWait(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	m := sourceMove(pr.ID, pr.Version.ID, 7)
	mustReserveAutomatic(t, db, m)
	if err := claims(t, db, m)(); err != nil {
		t.Fatal(err)
	}
	release := holding(t, db, `SELECT FROM margit_collaboration.pull_requests WHERE id = $1 FOR UPDATE`, pr.ID)
	result := make(chan error, 1)
	claim := claims(t, db, m)
	go func() { result <- claim() }()
	waitForLocks(t, db, 1)
	makeDue(t, db)
	release()
	if err := <-result; err != nil {
		t.Errorf("got %v, want a claim", err)
	}
}

// A claim and a change of the pull request wait for the same row, once in each order. A
// claim that comes second gets the new state, and one that comes first blocks nothing.
func TestClaimAutomaticSendRacesChange(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*testing.T, *sql.DB, pulls.PullRequest) error
		want   error
	}{
		"close": {func(t *testing.T, db *sql.DB, pr pulls.PullRequest) error {
			t.Helper()
			_, err := pulls.Close(t.Context(), db, closing(pr))
			return err
		}, pulls.ErrClosed},
		"merge": {func(t *testing.T, db *sql.DB, pr pulls.PullRequest) error {
			t.Helper()
			return reserve(t.Context(), db, pr)
		}, pulls.ErrMerging},
	} {
		for order, claimFirst := range map[string]bool{"claim first": true, "change first": false} {
			t.Run(name+", "+order, func(t *testing.T) {
				db, _ := newDatabase(t)
				pr := mustOpenRegistered(t, db)
				m := sourceMove(pr.ID, pr.Version.ID, 7)
				mustReserveAutomatic(t, db, m)
				row := automaticRows(t, db)
				lock := holding(t, db, `SELECT FROM margit_collaboration.pull_requests WHERE id = $1 FOR UPDATE`, pr.ID)
				claim, change := claims(t, db, m), func() error { return tt.change(t, db, pr) }
				if claimFirst {
					if claimErr, changeErr := inOrderAfter(t, db, lock, claim, change); claimErr != nil || changeErr != nil {
						t.Errorf("got %v and %v, want both", claimErr, changeErr)
					}
					return
				}
				if changeErr, claimErr := inOrderAfter(t, db, lock, change, claim); changeErr != nil || !errors.Is(claimErr, tt.want) {
					t.Errorf("got %v and %v, want only the change and %v", changeErr, claimErr, tt.want)
				}
				if got := automaticRows(t, db); got != row {
					t.Errorf("a refused claim changed %s to %s", row, got)
				}
			})
		}
	}
}

// A pending merge pauses the request. A canceled merge resumes it with the same wait, and
// a committed one doesn't.
func TestClaimAutomaticSendMerge(t *testing.T) {
	for state, want := range map[string]error{"open": nil, "merged": pulls.ErrMerged} {
		t.Run(state, func(t *testing.T) {
			db, _ := newDatabase(t)
			pr := mustOpenRegistered(t, db)
			m := sourceMove(pr.ID, pr.Version.ID, 7)
			req := mustReserveAutomatic(t, db, m)
			mustReserve(t, db, pr)
			row := automaticRows(t, db)
			if err := claims(t, db, m)(); !errors.Is(err, pulls.ErrMerging) {
				t.Errorf("pending merge: got %v, want ErrMerging", err)
			}
			settle(t, db, pr.ID, state)
			if got := automaticRows(t, db); got != row {
				t.Errorf("the merge changed %s to %s", row, got)
			}
			if want == nil {
				m.CanceledMerges = 1
				wantClaim(t, db, "canceled merge", m, req)
				return
			}
			if err := claims(t, db, m)(); !errors.Is(err, want) {
				t.Errorf("got %v, want %v", err, want)
			}
		})
	}
}

func TestClaimAutomaticSendRefused(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	m := sourceMove(pr.ID, pr.Version.ID, 7)
	if err := claims(t, db, m)(); !errors.Is(err, pulls.ErrNotFound) {
		t.Errorf("no request: got %v, want ErrNotFound", err)
	}
	req := mustReserveAutomatic(t, db, m)

	row := automaticRows(t, db)
	for name, tt := range map[string]struct {
		change func(*pulls.SourceMove)
		want   error
	}{
		"other repository":   {func(m *pulls.SourceMove) { m.Version.RepositoryID = otherRepo }, pulls.ErrNotFound},
		"other pull request": {func(m *pulls.SourceMove) { m.Version.PullRequestID = alice }, pulls.ErrNotFound},
		"unknown version":    {func(m *pulls.SourceMove) { m.Version.VersionID = alice }, pulls.ErrNotFound},
		"other move":         {func(m *pulls.SourceMove) { m.SourceSeq++ }, pulls.ErrNotFound},
		"other marker":       {func(m *pulls.SourceMove) { m.Marker = "initial-01JM0000000000000000000001" }, pulls.ErrOtherMarker},
		"other client":       {func(m *pulls.SourceMove) { m.ForgeClientID = "forge-2" }, pulls.ErrOtherClient},
	} {
		other := m
		tt.change(&other)
		if err := claims(t, db, other)(); !errors.Is(err, tt.want) {
			t.Errorf("%s: got %v, want %v", name, err, tt.want)
		}
	}
	if got := automaticRows(t, db); got != row {
		t.Errorf("a refused claim changed %s to %s", row, got)
	}

	for _, state := range []string{"published", "ended"} {
		setRequestState(t, db, req, state)
		row := automaticRows(t, db)
		if err := claims(t, db, m)(); !errors.Is(err, pulls.ErrNotPending) {
			t.Errorf("%s: got %v, want ErrNotPending", state, err)
		}
		if got := automaticRows(t, db); got != row {
			t.Errorf("%s: a refused claim changed %s to %s", state, row, got)
		}
	}
	setRequestState(t, db, req, "pending")
	wantClaim(t, db, "pending", m, req)
}

// Besides what reserving needs, a claim needs only the two grants that
// docs/architecture.md names.
func TestClaimAutomaticSendRole(t *testing.T) {
	db, cfg := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	m := sourceMove(pr.ID, pr.Version.ID, 7)
	req := mustReserveAutomatic(t, db, m)
	serve := registeringRole(t, db, cfg)
	var role string
	if err := serve.QueryRowContext(t.Context(), `SELECT current_user`).Scan(&role); err != nil {
		t.Fatal(err)
	}
	exec(t, db, "GRANT SELECT, INSERT ON margit_collaboration.automatic_version_requests TO "+role)
	exec(t, db, "GRANT SELECT (org, repo) ON margit_collaboration.pull_requests TO "+role)
	for _, grant := range []string{
		"UPDATE (retry_wait_seconds, next_send_at) ON margit_collaboration.automatic_version_requests",
		"SELECT (repository_id, pull_request_id, version_id, state) ON margit_collaboration.merge_operations",
	} {
		if err := claims(t, serve, m)(); err == nil {
			t.Errorf("claimed a send without %s", grant)
		}
		exec(t, db, "GRANT "+grant+" TO "+role)
	}
	wantClaim(t, serve, "granted", m, req)
}

// A claim whose commit got no reply allows no send, and the recorded wait still counts.
func TestClaimAutomaticSendLostReply(t *testing.T) {
	db, cfg := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	m := sourceMove(pr.ID, pr.Version.ID, 7)
	req := mustReserveAutomatic(t, db, m)
	faulty, lost := losingCommits(t, cfg)
	if err := claims(t, faulty, m)(); err == nil {
		t.Error("got a claim without a reply to the commit")
	}
	if !lost.Load() {
		t.Fatal("no reply to a commit was dropped")
	}
	if err := claims(t, db, m)(); !errors.Is(err, pulls.ErrNotDue) {
		t.Errorf("retry: got %v, want ErrNotDue", err)
	}
	makeDue(t, db)
	wantClaim(t, db, "after the wait", m, req)
}
