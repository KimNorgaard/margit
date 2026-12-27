package pulls_test

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/pkg/client"
)

func merging(pr pulls.PullRequest) pulls.MergeRequest {
	return pulls.MergeRequest{
		Version:        pulls.VersionRef{RepositoryID: pr.RepositoryID, PullRequestID: pr.ID, VersionID: pr.Version.ID},
		Actor:          pulls.Actor{AccountID: bob, Subject: issuer + "bob\x00\\000"},
		IdempotencyKey: "merge-1",
		Org:            "acme", Repo: "app", ForgeClientID: "forge-1",
	}
}

// reserve is ReserveMerge for a caller that needs only the error.
func reserve(ctx context.Context, db *sql.DB, pr pulls.PullRequest) error {
	_, err := pulls.ReserveMerge(ctx, db, merging(pr))
	return err
}

func mustReserve(t *testing.T, db *sql.DB, pr pulls.PullRequest) {
	t.Helper()
	if err := reserve(t.Context(), db, pr); err != nil {
		t.Fatalf("reserve: %v", err)
	}
}

// settle ends the pending merge of a pull request without a receipt. state is open
// for a canceled one.
func settle(t *testing.T, db *sql.DB, id, state string) {
	t.Helper()
	outcome := "committed"
	if state == "open" {
		outcome = "cancelled" //nolint:misspell // The receipt's spelling.
	}
	exec(t, db, `
WITH settled AS (
	UPDATE margit_collaboration.merge_operations SET state = $3
	WHERE pull_request_id = $1 AND state = 'pending'
	RETURNING pull_request_id
)
UPDATE margit_collaboration.pull_requests SET state = $2
WHERE id = (SELECT pull_request_id FROM settled) AND state = 'merging'`, id, state, outcome)
	if got := mustGet(t, db, id); got.State != state {
		t.Fatalf("state %s, want %s", got.State, state)
	}
}

// changes are the requests that need an open pull request. Each function returns
// a call that repeats one request.
var changes = map[string]func(t *testing.T, db *sql.DB, pr pulls.PullRequest) func(*sql.DB) error{
	"close": func(t *testing.T, _ *sql.DB, pr pulls.PullRequest) func(*sql.DB) error {
		t.Helper()
		return func(db *sql.DB) error {
			_, err := pulls.Close(t.Context(), db, closing(pr))
			return err
		}
	},
	"refresh": func(t *testing.T, _ *sql.DB, pr pulls.PullRequest) func(*sql.DB) error {
		t.Helper()
		return func(db *sql.DB) error {
			_, err := pulls.Refresh(t.Context(), db, refreshing(pr))
			return err
		}
	},
	"publication": func(t *testing.T, db *sql.DB, pr pulls.PullRequest) func(*sql.DB) error {
		t.Helper()
		reg := refreshes(t, db, refreshing(pr)).mustStart(t)
		return func(db *sql.DB) error {
			_, err := refreshes(t, db, refreshing(pr)).publish(answer(reg))
			return err
		}
	},
}

// Each change and the reservation wait for the row of the pull request, once in
// each order, and only the first one succeeds. A change that lost can succeed
// with the same key after the merge is canceled.
func TestMergeRacesChange(t *testing.T) {
	lost := map[string]error{"close": pulls.ErrClosed, "refresh": pulls.ErrStale, "publication": pulls.ErrStale}
	for name, prepare := range changes {
		for order, mergeFirst := range map[string]bool{"merge first": true, "change first": false} {
			t.Run(name+", "+order, func(t *testing.T) {
				db, _ := newDatabase(t)
				pr := mustOpenRegistered(t, db)
				change := prepare(t, db, pr)
				lock := holding(t, db, `SELECT FROM margit_collaboration.pull_requests WHERE id = $1 FOR UPDATE`, pr.ID)
				merge := func() error { return reserve(t.Context(), db, pr) }
				run := func() error { return change(db) }
				if !mergeFirst {
					changeErr, mergeErr := inOrderAfter(t, db, lock, run, merge)
					if changeErr != nil || !errors.Is(mergeErr, lost[name]) {
						t.Errorf("got %v and %v, want only the change", changeErr, mergeErr)
					}
					wantOperations(t, db, "")
					return
				}
				mergeErr, changeErr := inOrderAfter(t, db, lock, merge, run)
				if mergeErr != nil || !errors.Is(changeErr, pulls.ErrMerging) {
					t.Fatalf("got %v and %v, want only the merge", mergeErr, changeErr)
				}
				want := pr
				want.State = "merging"
				if got := mustGet(t, db, pr.ID); got != want {
					t.Errorf("got %+v, want %+v", got, want)
				}
				wantOperations(t, db, "pending")
				wantVersions(t, db, 1)

				settle(t, db, pr.ID, "open")
				if err := run(); err != nil {
					t.Errorf("after the cancellation: %v", err)
				}
			})
		}
	}
}

// readsReason ends the first query that reads why a change was refused.
const readsReason = "p.id = $2 AND v.id = $3"

// The merge is canceled after a change was refused because of it, and before the
// change reads why. The pull request then looks as if nothing was in the way.
func TestMergeCanceledBeforeReason(t *testing.T) {
	run := func(t *testing.T, reason string, prepare func(*testing.T, *sql.DB, pulls.PullRequest) func(*sql.DB) error) {
		t.Helper()
		db, cfg := newDatabase(t)
		pr := mustOpenRegistered(t, db)
		change := prepare(t, db, pr)
		mustReserve(t, db, pr)

		canceled := false
		traced := cfg.Copy()
		traced.Tracer = queryHook(func(sql string) {
			if !canceled && strings.HasSuffix(sql, reason) {
				canceled = true
				settle(t, db, pr.ID, "open")
			}
		})
		if err := change(connect(t, traced)); !errors.Is(err, pulls.ErrMerging) || !canceled {
			t.Fatalf("got %v, canceled %v, want ErrMerging", err, canceled)
		}
		if err := change(db); err != nil {
			t.Errorf("retry: %v", err)
		}
	}
	for name, prepare := range changes {
		t.Run(name, func(t *testing.T) { run(t, readsReason, prepare) })
	}
	t.Run("send", func(t *testing.T) {
		run(t, "r.version_id = $3", func(t *testing.T, db *sql.DB, pr pulls.PullRequest) func(*sql.DB) error {
			t.Helper()
			a := refreshes(t, db, refreshing(pr))
			reg := a.mustStart(t)
			return func(db *sql.DB) error {
				_, err := pulls.StartSend(t.Context(), db, reg, a.author)
				return err
			}
		})
	})
}

// The merge is canceled between the two reads of StartRefresh, which then returns
// the pull request as the second one found it.
func TestStartRefreshMergeCanceled(t *testing.T) {
	db, cfg := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	mustReserve(t, db, pr)

	canceled := false
	traced := cfg.Copy()
	traced.Tracer = queryHook(func(sql string) {
		if !canceled && strings.HasSuffix(sql, "v.id = p.current_version_id") {
			canceled = true
			settle(t, db, pr.ID, "open")
		}
	})
	got, done, err := pulls.StartRefresh(t.Context(), connect(t, traced), refreshing(pr))
	if err != nil || done || !canceled || got != pr {
		t.Errorf("got %+v, %v, %v, canceled %v, want %+v, not done", got, done, err, canceled, pr)
	}
}

// The merge is canceled as in TestMergeCanceledBeforeReason, and the same request
// succeeds on another pod before the refused one reads why. Its key then has a
// result, which counts more than the reason.
func TestMergeCanceledSameKey(t *testing.T) {
	for name, versions := range map[string]int{"close": 1, "refresh": 2} {
		t.Run(name, func(t *testing.T) {
			db, cfg := newDatabase(t)
			pr := mustOpenRegistered(t, db)
			change := changes[name](t, db, pr)
			mustReserve(t, db, pr)

			succeeded := false
			traced := cfg.Copy()
			traced.Tracer = queryHook(func(sql string) {
				if !succeeded && strings.HasSuffix(sql, readsReason) {
					succeeded = true
					settle(t, db, pr.ID, "open")
					if err := change(db); err != nil {
						t.Errorf("other pod: %v", err)
					}
				}
			})
			if err := change(connect(t, traced)); err != nil || !succeeded {
				t.Errorf("got %v, other pod succeeded %v, want its result", err, succeeded)
			}
			wantKeys(t, db, 3)
			wantVersions(t, db, versions)
		})
	}
}

// A refused request leaves its key free, and one that succeeded before the merge
// still gets its result.
func TestMergeStatesRefuse(t *testing.T) {
	for state, want := range map[string]error{"merging": pulls.ErrMerging, "merged": pulls.ErrMerged} {
		t.Run(state, func(t *testing.T) {
			db, _ := newDatabase(t)
			first := mustOpenRegistered(t, db)
			earlier := refreshing(first)
			a := refreshes(t, db, earlier)
			pr := mustPublish(t, a, answer(a.mustStart(t)))
			mustReserve(t, db, pr)
			if state == "merged" {
				settle(t, db, pr.ID, state)
			}

			next, end := refreshing(pr), closing(pr)
			next.IdempotencyKey = "refresh-2"
			wantRefused(t, db, state, next, want)
			if got, err := refreshes(t, db, next).start(); !errors.Is(err, want) {
				t.Errorf("start: got %+v, %v, want %v", got, err, want)
			}
			if got, err := pulls.Close(t.Context(), db, end); !errors.Is(err, want) {
				t.Errorf("Close: got %+v, %v, want %v", got, err, want)
			}
			reused := end
			reused.IdempotencyKey = earlier.IdempotencyKey
			if got, err := pulls.Close(t.Context(), db, reused); !errors.Is(err, pulls.ErrConflict) {
				t.Errorf("Close with a used key: got %+v, %v, want ErrConflict", got, err)
			}
			if got := mustRefresh(t, db, earlier); got != pr {
				t.Errorf("retry: got %+v, want %+v", got, pr)
			}
			wantKeys(t, db, 3)
			wantVersions(t, db, 2)
			wantRegistrations(t, db, 0)
			if state == "merged" {
				return
			}

			settle(t, db, pr.ID, "open")
			end.Version.VersionID = mustRefresh(t, db, next).Version.ID
			mustClose(t, db, end)
		})
	}
}

// Nothing is sent while a merge is pending. The attempt goes on after a
// cancellation, and never after a merge.
func TestDispatchMerging(t *testing.T) {
	for name, tt := range map[string]struct {
		answer  http.HandlerFunc // to a send before the merge, nil for no send
		sends   string           // the state and the unresolved sends during the merge
		lookups int              // of the retry after the merge
	}{
		"no send":      {nil, "pending 0", 0},
		"unknown send": {refuse(http.StatusServiceUnavailable, client.CodeOutcomeUnknown), "pending 1", 1},
	} {
		for _, end := range []string{"open", "merged"} {
			t.Run(name+", "+end, func(t *testing.T) {
				db, _ := newDatabase(t)
				pr := mustOpenRegistered(t, db)
				_, x := newRefreshDispatch(t, db, pr)
				sent := 0
				if tt.answer != nil {
					x.answers = []http.HandlerFunc{tt.answer}
					x.fails(t, "first try", pulls.ErrUnpublished)
					sent = 1
				}

				mustReserve(t, db, pr)
				without := x
				without.d.Credential = ""
				for range 2 {
					x.fails(t, "merging", pulls.ErrMerging)
					without.fails(t, "merging, without the credential", pulls.ErrUnpublished)
				}
				x.want("merging", 0, sent, 0)
				wantSends(t, db, "merging", x.reg, tt.sends)
				wantHidden(t, db, x.reg)

				settle(t, db, pr.ID, end)
				if end == "open" {
					x.must(t, db)
					x.want("canceled", tt.lookups, sent+1, 1)
					return
				}
				x.fails(t, "merged", pulls.ErrSuperseded)
				without.fails(t, "merged, without the credential", pulls.ErrSuperseded)
				x.want("merged", tt.lookups, sent, 0)
				wantHidden(t, db, x.reg)
			})
		}
	}
}

// The merge is reserved while storage registers the version, so storage has it
// and the forge can't publish it yet.
func TestDispatchMergingDuringSend(t *testing.T) {
	for _, end := range []string{"open", "merged"} {
		t.Run(end, func(t *testing.T) {
			db, _ := newDatabase(t)
			pr := mustOpenRegistered(t, db)
			_, x := newRefreshDispatch(t, db, pr)
			x.answers = []http.HandlerFunc{func(w http.ResponseWriter, r *http.Request) {
				if err := reserve(r.Context(), db, pr); err != nil {
					t.Errorf("reserve: %v", err)
				}
				x.commit(w, r)
			}}
			for range 2 {
				x.fails(t, "merging", pulls.ErrMerging)
			}
			x.want("merging", 0, 1, 1)
			wantSends(t, db, "merging", x.reg, "pending 1")
			wantHidden(t, db, x.reg)

			settle(t, db, pr.ID, end)
			if end == "open" {
				x.must(t, db)
				wantSends(t, db, "canceled", x.reg, "published 1")
			} else {
				x.fails(t, "merged", pulls.ErrSuperseded)
				wantSends(t, db, "merged", x.reg, "superseded 1")
				wantHidden(t, db, x.reg)
			}
			x.want(end, 1, 1, 1)
		})
	}
}

// The merge is reserved during a send that fails. Only the failure decides what
// becomes of the attempt.
func TestDispatchMergingDuringFailure(t *testing.T) {
	for name, tt := range map[string]struct {
		answer  http.HandlerFunc
		want    error
		sends   string
		lookups int // of the retry after a cancellation
	}{
		"unknown":   {refuse(http.StatusServiceUnavailable, client.CodeOutcomeUnknown), pulls.ErrUnpublished, "pending 1", 1},
		"conflict":  {refuse(http.StatusConflict, client.CodeRegistrationConflict), pulls.ErrUnpublished, "pending 0", 0},
		"too large": {refuse(http.StatusConflict, client.CodeManifestTooLarge), pulls.ErrNotPending, "refused 0", 0},
	} {
		t.Run(name, func(t *testing.T) {
			db, _ := newDatabase(t)
			pr := mustOpenRegistered(t, db)
			_, x := newRefreshDispatch(t, db, pr)
			x.answers = []http.HandlerFunc{func(w http.ResponseWriter, r *http.Request) {
				if err := reserve(r.Context(), db, pr); err != nil {
					t.Errorf("reserve: %v", err)
				}
				tt.answer(w, r)
			}}
			x.fails(t, "merging", tt.want)
			wantSends(t, db, "merging", x.reg, tt.sends)
			wantHidden(t, db, x.reg)

			settle(t, db, pr.ID, "open")
			if errors.Is(tt.want, pulls.ErrNotPending) {
				x.fails(t, "canceled", tt.want)
				x.want("canceled", 0, 1, 0)
				return
			}
			x.must(t, db)
			x.want("canceled", tt.lookups, 2, 1)
		})
	}
}

// The merge is reserved while storage looks an earlier send up and finds nothing.
// This request then makes no send, and leaves none counted.
func TestDispatchMergingDuringLookup(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	a, x := newRefreshDispatch(t, db, pr)
	mustSend(t, db, a, x.reg)
	during := x
	during.duringLookup(t, func(ctx context.Context) {
		if err := reserve(ctx, db, pr); err != nil {
			t.Errorf("reserve: %v", err)
		}
	})
	during.fails(t, "merging", pulls.ErrMerging)
	x.want("merging", 1, 0, 0)
	wantSends(t, db, "merging", x.reg, "pending 1")

	settle(t, db, pr.ID, "open")
	x.must(t, db)
	x.want("canceled", 2, 1, 1)
}

// Each state has a message of its own, and the documented role can read all that
// the answers need.
func TestHandlerMergeStates(t *testing.T) {
	const (
		merging    = "a merge of the pull request is pending"
		merged     = "the pull request is already merged"
		superseded = "the pull request was closed, merged or refreshed before the new version was published"
	)
	db, cfg := newDatabase(t)
	registering, s := newRegistering(t, db)
	id, version := registering.openAlice("open")
	pr := mustGet(t, db, id)
	s.want("open", 0, 1)
	s.answers = []http.HandlerFunc{refuse(http.StatusConflict, client.CodeRegistrationConflict)}
	registering.want(registering.refresh(aliceToken, "pending", id, version), http.StatusServiceUnavailable)
	s.want("before the merge", 0, 1)

	pod := newAPI(t, documentedRole(t, db, cfg))
	conflict := func(a *api, r *http.Request, message string) {
		t.Helper()
		if got := a.want(r, http.StatusConflict); got["message"] != message {
			t.Errorf("%s: got %v, want %q", r.URL.Path, got["message"], message)
		}
	}
	for state, message := range map[string]string{"merging": merging, "merged": merged} {
		exec(t, db, `UPDATE margit_collaboration.pull_requests SET state = $1`, state)
		if got := pod.want(pod.request("mgt_bob", pullsPath+"/"+id, ""), http.StatusOK); got["state"] != state {
			t.Errorf("state %v, want %s", got["state"], state)
		}
		conflict(pod, pod.close("mgt_alice", "close", id, version), message)
		conflict(pod, pod.refresh("mgt_alice", "refresh", id, version), message)
		if state == "merging" {
			conflict(registering, registering.refresh(aliceToken, "pending", id, version), merging)
			pod.want(pod.refresh("mgt_alice", "pending", id, version), http.StatusServiceUnavailable)
		} else {
			conflict(registering, registering.refresh(aliceToken, "pending", id, version), superseded)
			conflict(pod, pod.refresh("mgt_alice", "pending", id, version), superseded)
		}
	}
	s.want("retries", 0, 0)
	if pod.calls["compare"] != 0 {
		t.Errorf("%d comparisons, want none", pod.calls["compare"])
	}

	exec(t, db, `UPDATE margit_collaboration.pull_requests SET state = 'open'`)
	if got := mustGet(t, db, id); got != pr {
		t.Errorf("got %+v, want %+v", got, pr)
	}
	pod.want(pod.close("mgt_alice", "close", id, version), http.StatusOK)
}
