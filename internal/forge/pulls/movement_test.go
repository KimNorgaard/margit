package pulls_test

import (
	"bytes"
	"context"
	"database/sql"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
)

var movementFields = []string{"outdated", "source_moved", "target_moved", "fast_forward", "fast_forward_reason"}

// wantNoMovement checks that a version says nothing about its branches.
func wantNoMovement(t *testing.T, version any) {
	t.Helper()
	v, ok := version.(map[string]any)
	if !ok {
		t.Fatalf("got version %v, want an object", version)
	}
	for _, field := range movementFields {
		if got, ok := v[field]; ok {
			t.Errorf("%s is %v, want no such field in %v", field, got, v)
		}
	}
}

func TestHandlerMovement(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	const topic, main = "refs/heads/topic", "refs/heads/main"
	source, target, base := a.branches[topic], a.branches[main], a.base
	branches := maps.Clone(a.branches)
	moved, other, zero := strings.Repeat("4", 40), strings.Repeat("5", 40), strings.Repeat("0", 40)

	// One pull request for each relation that a version can record.
	ids := map[string]string{}
	for mergeBase, key := range map[string]string{base: "diverged", target: "ahead", source: "contained"} {
		a.base = mergeBase
		_, ids[key], _ = a.open(pullsPath, key)
	}
	fail := func(step string, status int) { a.answers[step] = refuse(status, "") }
	tooLarge := func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(bytes.Repeat([]byte(" "), 16<<20+1)) }

	// A field of want that is nil must be null, and never false or missing.
	// The last one is fast_forward_reason.
	type want struct{ outdated, source, target, forward, reason any }
	for name, tt := range map[string]struct {
		pull     string // "diverged" if empty
		change   func()
		compares int
		want     want
		logs     bool
	}{
		// Equal tips don't show that a branch stayed, so both are unknown.
		"unmoved, diverged":  {"diverged", func() {}, 0, want{false, nil, nil, "rebase_needed", nil}, false},
		"unmoved, ahead":     {"ahead", func() {}, 0, want{false, nil, nil, "possible", nil}, false},
		"unmoved, contained": {"contained", func() {}, 0, want{false, nil, nil, "integrated", nil}, false},

		"source moved, ahead":     {"", func() { a.branches[topic], a.base = moved, target }, 1, want{true, true, nil, "possible", nil}, false},
		"source moved, diverged":  {"", func() { a.branches[topic] = moved }, 1, want{true, true, nil, "rebase_needed", nil}, false},
		"source moved, contained": {"", func() { a.branches[topic], a.base = moved, moved }, 1, want{true, true, nil, "integrated", nil}, false},
		"target moved, ahead":     {"", func() { a.branches[main], a.base = moved, moved }, 1, want{true, nil, true, "possible", nil}, false},
		"target moved, diverged":  {"", func() { a.branches[main] = moved }, 1, want{true, nil, true, "rebase_needed", nil}, false},
		"target moved, contained": {"", func() { a.branches[main], a.base = moved, source }, 1, want{true, nil, true, "integrated", nil}, false},
		"both moved":              {"", func() { a.branches[topic], a.branches[main] = moved, other }, 1, want{true, true, true, "rebase_needed", nil}, false},
		"target merged":           {"ahead", func() { a.branches[main], a.base = source, source }, 1, want{true, nil, true, "integrated", nil}, false},
		"both at one commit":      {"", func() { a.branches[topic], a.branches[main], a.base = moved, moved, moved }, 1, want{true, true, true, "integrated", nil}, false},

		"source gone":               {"", func() { delete(a.branches, topic) }, 0, want{true, true, nil, nil, "branch_gone"}, false},
		"target gone":               {"", func() { delete(a.branches, main) }, 0, want{true, nil, true, nil, "branch_gone"}, false},
		"both gone":                 {"", func() { clear(a.branches) }, 0, want{true, true, true, nil, "branch_gone"}, false},
		"source moved, target gone": {"", func() { a.branches[topic] = moved; delete(a.branches, main) }, 0, want{true, true, true, nil, "branch_gone"}, false},

		// The page has shown the move, so a comparison without an answer costs only
		// fast_forward.
		"no merge base":     {"", func() { a.branches[topic] = moved; fail("compare", http.StatusNotFound) }, 1, want{true, true, nil, nil, "not_comparable"}, false},
		"too large":         {"", func() { a.branches[main] = moved; a.answers["compare"] = tooLarge }, 1, want{true, nil, true, nil, "comparison_too_large"}, false},
		"comparison busy":   {"", func() { a.branches[topic] = moved; fail("compare", http.StatusTooManyRequests) }, 1, want{true, true, nil, nil, "comparison_failed"}, true},
		"comparison fails":  {"", func() { a.branches[topic] = moved; fail("compare", http.StatusInternalServerError) }, 1, want{true, true, nil, nil, "comparison_failed"}, true},
		"comparison broken": {"", func() { a.branches[topic] = moved; a.base = "x" }, 1, want{true, true, nil, nil, "comparison_failed"}, true},
		"zero merge base":   {"", func() { a.branches[topic], a.base = moved, zero }, 1, want{true, true, nil, nil, "comparison_failed"}, true},
		"zero source": {"", func() {
			a.branches[topic] = moved
			a.afterRefs = func() { a.branches[topic] = zero }
		}, 1, want{true, true, nil, nil, "comparison_failed"}, true},
		"zero target": {"", func() {
			a.branches[topic] = moved
			a.afterRefs = func() { a.branches[main] = zero }
		}, 1, want{true, true, nil, nil, "comparison_failed"}, true},

		// The first page has neither branch, so only the comparison counts.
		"far, unmoved":      {"ahead", func() { a.addBranches("a"); a.base = target }, 1, want{false, nil, nil, "possible", nil}, false},
		"far, source moved": {"", func() { a.addBranches("a"); a.branches[topic] = moved }, 1, want{true, true, nil, "rebase_needed", nil}, false},
		"far, target moved": {"", func() { a.addBranches("a"); a.branches[main] = moved }, 1, want{true, nil, true, "rebase_needed", nil}, false},
		"far, no answer":    {"", func() { a.addBranches("a"); fail("compare", http.StatusNotFound) }, 1, want{true, nil, nil, nil, "not_comparable"}, false},
		"far, too large":    {"", func() { a.addBranches("a"); a.answers["compare"] = tooLarge }, 1, want{true, nil, nil, nil, "comparison_too_large"}, false},

		// The first page has main, which has moved, and not topic, which is gone.
		"later source gone": {"", func() {
			a.addBranches("n")
			a.branches[main] = moved
			delete(a.branches, topic)
		}, 1, want{true, nil, true, nil, "not_comparable"}, false},

		// The branches change between the page and the comparison. Everything is from
		// the comparison, although the page had another answer.
		"moved back meanwhile": {"ahead", func() {
			a.branches[topic], a.base = moved, target
			a.afterRefs = func() { a.branches[topic] = source }
		}, 1, want{false, nil, nil, "possible", nil}, false},
		"other branch moved meanwhile": {"", func() {
			a.branches[topic] = moved
			a.afterRefs = func() { a.branches[topic], a.branches[main], a.base = source, moved, moved }
		}, 1, want{true, nil, true, "possible", nil}, false},
	} {
		t.Run(name, func(t *testing.T) {
			a.branches, a.answers, a.afterRefs, a.base = maps.Clone(branches), map[string]http.HandlerFunc{}, nil, base
			tt.change()
			clear(a.calls)
			a.log.Reset()
			id := ids[tt.pull]
			if tt.pull == "" {
				id = ids["diverged"]
			}

			// Reading needs no write access.
			got := a.want(a.request("mgt_bob", pullsPath+"/"+id, ""), http.StatusOK)
			v, ok := got["version"].(map[string]any)
			if !ok {
				t.Fatalf("got version %v, want an object", got["version"])
			}
			for i, value := range []any{tt.want.outdated, tt.want.source, tt.want.target, tt.want.forward, tt.want.reason} {
				if got, ok := v[movementFields[i]]; !ok || got != value {
					t.Errorf("%s is %v (present: %v), want %v", movementFields[i], got, ok, value)
				}
			}
			if a.calls["refs"] != 1 || a.calls["compare"] != tt.compares || a.calls["active"] != 0 || a.calls["review"] != 0 {
				t.Errorf("storage calls %v, want 1 refs, %d compare and no active or review", a.calls, tt.compares)
			}
			if logged := strings.Contains(a.log.String(), "fast_forward unknown"); logged != tt.logs {
				t.Errorf("logged %v, want %v: %s", logged, tt.logs, a.log.String())
			}
		})
	}
}

// Only a GET of one pull request looks at the branches.
func TestHandlerMovementOmitted(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	body, id, _ := a.open(pullsPath, "key-1")
	wantNoMovement(t, body["version"])
	first, ok := body["version"].(map[string]any)["id"].(string)
	if !ok {
		t.Fatalf("got version %v, want an ID", body["version"])
	}

	a.branches["refs/heads/topic"] = strings.Repeat("4", 40)
	refreshed := a.want(a.refresh("mgt_alice", "key-2", id, first), http.StatusCreated)
	wantNoMovement(t, refreshed["version"])

	clear(a.calls)
	for path, field := range map[string]string{pullsPath: "pull_requests", pullsPath + "/" + id + "/versions": "versions"} {
		items, ok := a.want(a.request("mgt_bob", path, ""), http.StatusOK)[field].([]any)
		if !ok || len(items) == 0 {
			t.Fatalf("%s: got %v, want items", path, items)
		}
		for _, item := range items {
			if pull, ok := item.(map[string]any); ok && field == "pull_requests" {
				item = pull["version"]
			}
			wantNoMovement(t, item)
		}
	}

	// The page of an earlier version doesn't look at the branches either.
	if _, err := pulls.ReadVersion(t.Context(), db, a.client.WithToken("mgt_bob"), pulls.PageRequest{Org: "acme", Repo: "app", ID: id, Version: first}); err != nil {
		t.Errorf("ReadVersion: %v", err)
	}
	if a.calls["refs"] != 0 || a.calls["compare"] != 0 {
		t.Errorf("storage calls %v, want no refs and no compare", a.calls)
	}
}

// readPull reads the page of a pull request as bob, who can't write.
func (a *api) readPull(ctx context.Context, db *sql.DB, id string) (pulls.PullView, error) {
	return pulls.ReadPull(ctx, db, a.client.WithToken("mgt_bob"), a.askMoved(), pulls.PageRequest{Org: "acme", Repo: "app", ID: id})
}

// Nobody can refresh a pull request that isn't open, so its page makes no comparison to
// tell whether a refresh makes sense.
func TestReadPullNotOpen(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	_, id, _ := a.open(pullsPath, "key-1")
	a.branches["refs/heads/topic"] = strings.Repeat("4", 40)
	for _, state := range []string{"merging", "merged", "closed"} {
		setState(t, db, state)
		clear(a.calls)
		v, err := a.readPull(t.Context(), db, id)
		if err != nil || v.PullRequest.State != state || !v.Outdated || v.Movement != nil || v.Refreshable || a.calls["compare"] != 0 {
			t.Errorf("%s: got %+v, %v and %d comparisons, want an outdated version and none", state, v, err, a.calls["compare"])
		}
	}
}

// The page keeps everything but the comparison if that has no answer in time, and shows
// nothing if access ends meanwhile.
func TestReadPullMovementFails(t *testing.T) {
	db, _ := newDatabase(t)
	setup := newAPI(t, db)
	_, id, _ := setup.open(pullsPath, "key-1")
	stall := func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	for name, answer := range map[string]http.HandlerFunc{"stalls": stall, "fails": refuse(http.StatusInternalServerError, "")} {
		a := newAPI(t, db)
		a.branches["refs/heads/topic"] = strings.Repeat("4", 40)
		a.answers["compare"] = answer
		ctx, cancel := context.WithTimeout(t.Context(), pulls.PageReserve+time.Second)
		v, err := a.readPull(ctx, db, id)
		cancel()
		if a.calls["compare"] != 1 || err != nil || v.CompareErr == nil || !v.Outdated || v.Refreshable || v.Movement == nil || v.Movement.SourceMoved == nil ||
			v.Movement.FastForward != nil || v.Movement.Reason == nil || *v.Movement.Reason != "comparison_failed" {
			t.Errorf("%s: got %+v, %v, want a moved source and a failed comparison", name, v, err)
		}
	}
	for name, tt := range lostAccess {
		t.Run(name, func(t *testing.T) {
			a := newAPI(t, db)
			a.branches["refs/heads/topic"] = strings.Repeat("4", 40)
			a.afterCompare = func() { tt.change(a) }
			v, err := a.readPull(t.Context(), db, id)
			wantNothingShown(t, v.PullRequest.ID != "" || v.Movement != nil, err, tt.status)
		})
	}
}

// setState writes the state of every pull request, as another request would.
func setState(t *testing.T, db *sql.DB, state string) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), `UPDATE margit_collaboration.pull_requests SET state = $1`, state); err != nil {
		t.Errorf("set the state %s: %v", state, err)
	}
}

// A merge can be canceled after the page found it pending. The page then shows an open
// pull request, so it has to say what the branches have done.
func TestReadPullMergeCanceled(t *testing.T) {
	db, _ := newDatabase(t)
	setup := newAPI(t, db)
	_, id, diff := setup.open(pullsPath, "key-1")
	_, version := commentsOf(diff)
	setup.want(setup.comment("mgt_alice", "comment-1", id, version, "Why?"), http.StatusCreated)

	// The second list of branches is the one for the open pull request.
	for name, second := range map[string]func(*api){
		"open": func(*api) {},

		// The movement was read, so another merge needs no third look.
		"merging again": func(*api) { setState(t, db, "merging") },
	} {
		t.Run(name, func(t *testing.T) {
			setState(t, db, "merging")
			a := newAPI(t, db)
			a.branches["refs/heads/topic"] = strings.Repeat("4", 40)
			a.afterRefs = func() {
				setState(t, db, "open")
				a.afterRefs = func() { second(a) }
			}
			v, err := a.readPull(t.Context(), db, id)
			if err != nil || !v.Outdated || !v.Refreshable || v.Movement == nil || v.Movement.FastForward == nil ||
				*v.Movement.FastForward != "rebase_needed" || len(v.Comments) != 1 {
				t.Errorf("got %+v, %v, want a refreshable version that needs a rebase, and its comment", v, err)
			}
			if a.calls["refs"] != 2 || a.calls["compare"] != 1 {
				t.Errorf("storage calls %v, want 2 refs and 1 compare", a.calls)
			}
		})
	}

	// The second pass has the checks of the first.
	for name, tt := range lostAccess {
		t.Run(name, func(t *testing.T) {
			setState(t, db, "merging")
			a := newAPI(t, db)
			a.branches["refs/heads/topic"] = strings.Repeat("4", 40)
			a.afterRefs = func() { setState(t, db, "open") }
			a.afterCompare = func() { tt.change(a) }
			v, err := a.readPull(t.Context(), db, id)
			wantNothingShown(t, v.PullRequest.ID != "" || v.Movement != nil, err, tt.status)
		})
	}
	t.Run("refreshed", func(t *testing.T) {
		setState(t, db, "merging")
		a := newAPI(t, db)
		a.branches["refs/heads/topic"] = strings.Repeat("4", 40)
		a.afterRefs = func() { setState(t, db, "open") }
		a.afterCompare = func() {
			w := httptest.NewRecorder()
			setup.handler.ServeHTTP(w, setup.refresh("mgt_alice", "refresh-1", id, version))
			if w.Code != http.StatusCreated {
				t.Errorf("refresh: status %d, want 201: %s", w.Code, w.Body)
			}
		}
		v, err := a.readPull(t.Context(), db, id)
		wantNothingShown(t, v.PullRequest.ID != "" || v.Movement != nil, err, http.StatusConflict)
	})
}

// The comparison of the branches never uses the time that the recorded diff can need.
func TestReadPullLeavesTimeForDiff(t *testing.T) {
	db, _ := newDatabase(t)
	setup := newAPI(t, db)
	_, id, _ := setup.open(pullsPath, "key-1")
	a := newAPI(t, db)
	a.branches["refs/heads/topic"] = strings.Repeat("4", 40)
	ctx, cancel := context.WithTimeout(t.Context(), pulls.PageReserve-time.Second)
	defer cancel()
	v, err := a.readPull(ctx, db, id)
	if err != nil || v.CompareErr == nil || !v.Outdated || a.calls["compare"] != 0 {
		t.Errorf("got %+v, %v and %d comparisons, want an outdated version and none", v, err, a.calls["compare"])
	}
}

// Access can end during the comparison that a page of branches made necessary.
func TestHandlerMovementLosesAccess(t *testing.T) {
	db, _ := newDatabase(t)
	setup := newAPI(t, db)
	_, id, _ := setup.open(pullsPath, "key-1")
	for name, tt := range lostAccess {
		t.Run(name, func(t *testing.T) {
			a := newAPI(t, db)
			a.branches["refs/heads/topic"] = strings.Repeat("4", 40)
			a.afterCompare = func() { tt.change(a) }
			a.want(a.request("mgt_bob", pullsPath+"/"+id, ""), tt.status)
			if a.calls["compare"] != 1 {
				t.Errorf("%d comparisons, want 1", a.calls["compare"])
			}
		})

		// The warning says that the read succeeded, so a refused one must not log it.
		t.Run(name+" after a failure", func(t *testing.T) {
			a := newAPI(t, db)
			a.branches["refs/heads/topic"] = strings.Repeat("4", 40)
			a.answers["compare"] = func(w http.ResponseWriter, r *http.Request) {
				refuse(http.StatusInternalServerError, "")(w, r)
				tt.change(a)
			}
			a.want(a.request("mgt_bob", pullsPath+"/"+id, ""), tt.status)
			if a.calls["compare"] != 1 || strings.Contains(a.log.String(), "fast_forward unknown") {
				t.Errorf("%d comparisons, want 1 and no warning: %s", a.calls["compare"], a.log.String())
			}
		})
	}
}

// A comparison that the answer doesn't need leaves time for the access check, however
// much of the request's time is gone.
func TestHandlerMovementLeavesTime(t *testing.T) {
	db, _ := newDatabase(t)
	setup := newAPI(t, db)
	_, id, _ := setup.open(pullsPath, "key-1")
	for name, left := range map[string]time.Duration{
		"comparison stalls":  pulls.AccessReserve + time.Second,
		"no time to compare": pulls.AccessReserve - time.Second,
	} {
		t.Run(name, func(t *testing.T) {
			a := newAPI(t, db)
			a.branches["refs/heads/topic"] = strings.Repeat("4", 40)
			a.answers["compare"] = func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
			ctx, cancel := context.WithTimeout(t.Context(), left)
			defer cancel()
			got := a.want(a.request("mgt_bob", pullsPath+"/"+id, "").WithContext(ctx), http.StatusOK)
			v, ok := got["version"].(map[string]any)
			if !ok || v["source_moved"] != any(true) || v["fast_forward"] != nil || v["fast_forward_reason"] != "comparison_failed" {
				t.Errorf("got version %v, want a moved source and a failed comparison", got["version"])
			}
			if left < pulls.AccessReserve && a.calls["compare"] != 0 {
				t.Errorf("%d comparisons, want none", a.calls["compare"])
			}
		})
	}
}
