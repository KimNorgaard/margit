package pulls_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const movedPath = "/-/api/v1/repos/acme/app/review/moved-versions"

// movedRoute answers storage's route for moved versions.
type movedRoute struct {
	t *testing.T

	source, target       bool
	sourceSeq, targetSeq uint64

	// answer replaces the answer, and after runs once one was sent.
	answer http.HandlerFunc
	after  func()

	// mu guards asked, because a handler can outlive the request that timed out on it.
	mu    sync.Mutex
	asked []storageapiv1.MovedVersionsRequest
}

// lookups returns how many requests arrived.
func (m *movedRoute) lookups() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.asked)
}

func (m *movedRoute) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.Header.Values("Authorization") != nil || r.Header.Get("Margit-Forge-Client") != forgeCredential {
		m.t.Errorf("%s %s: wrong method or credentials", r.Method, r.URL.Path)
	}
	var in storageapiv1.MovedVersionsRequest
	if err := json.UnmarshalRead(r.Body, &in); err != nil {
		m.t.Error(err)
	}
	m.mu.Lock()
	m.asked = append(m.asked, in)
	m.mu.Unlock()
	if m.answer != nil {
		m.answer(w, r)
	} else {
		out := storageapiv1.MovedVersions{RepositoryId: in.RepositoryId, Marker: in.Marker}
		for _, v := range in.Versions {
			out.Versions = append(out.Versions, storageapiv1.MovedVersion{
				PullRequestId: v.PullRequestId, VersionId: v.VersionId,
				SourceMoved: m.source, SourceSeq: m.sourceSeq, TargetMoved: m.target, TargetSeq: m.targetSeq,
			})
		}
		reply(w, http.StatusOK, out)
	}
	if m.after != nil {
		m.after()
	}
}

// reviewAt is the review of a comparison from a manifest with these sequences.
func reviewAt(source, target any) map[string]any {
	return map[string]any{"marker": marker, "source_seq": source, "target_seq": target}
}

// newMatching is newRegistering with automatic versions. In storage's record, the source
// last moved at 9 and the target at 7, and neither has moved since the registration.
func newMatching(t *testing.T, db *sql.DB) (*api, *movedRoute) {
	t.Helper()
	a, _ := newRegistering(t, db)
	m := &movedRoute{t: t, sourceSeq: 9, targetSeq: 7}
	a.moved, a.review, a.automatic = m, reviewAt(9, 7), true
	a.useKey(db, csrfKey)
	return a, m
}

// askMoved is what the web UI of a's forge asks with.
func (a *api) askMoved() pulls.MovedFunc {
	if !a.automatic {
		return nil
	}
	return pulls.AskMoved(a.client, a.forge)
}

// matching is newMatching for a pull request that is already open.
func matching(t *testing.T, db *sql.DB, source, target bool) (*api, *movedRoute) {
	t.Helper()
	a, m := newMatching(t, db)
	m.source, m.target = source, target
	return a, m
}

// wantMovement gets the pull request as bob, who can only read, and checks the values of
// movementFields. A nil value must be null.
func (a *api) wantMovement(id string, want ...any) {
	a.t.Helper()
	a.wantMovementWithin(a.t.Context(), id, want...)
}

func (a *api) wantMovementWithin(ctx context.Context, id string, want ...any) {
	a.t.Helper()
	got := a.want(a.request("mgt_bob", pullsPath+"/"+id, "").WithContext(ctx), http.StatusOK)
	v, ok := got["version"].(map[string]any)
	if !ok {
		a.t.Fatalf("got version %v, want an object", got["version"])
	}
	for i, field := range movementFields {
		if got, ok := v[field]; !ok || got != want[i] {
			a.t.Errorf("%s is %v (present: %v), want %v", field, got, ok, want[i])
		}
	}
}

// A move that the tips don't show appears only if storage reports it and a comparison has
// the same marker and sequences. Everything else keeps the answer of the tips.
func TestHandlerMatchedMovement(t *testing.T) {
	db, _ := newDatabase(t)
	setup, _ := newMatching(t, db)
	const topic, main = "refs/heads/topic", "refs/heads/main"
	setup.base = setup.branches[main]
	id, version := setup.openAlice("key-1")
	base := setup.base
	other := strings.Repeat("4", 40)
	tooLarge := func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(bytes.Repeat([]byte(" "), 16<<20+1)) }

	type movement = []any // the values of movementFields
	unmoved := movement{false, nil, nil, "possible", nil}
	for name, tt := range map[string]struct {
		source, target bool // what storage reports
		change         func(*api, *movedRoute)
		asked, reviews int
		want           movement
		logs           bool
	}{
		"no move":               {false, false, nil, 1, 0, unmoved, false},
		"source away and back":  {true, false, nil, 1, 1, movement{true, true, nil, "possible", nil}, false},
		"target away and back":  {false, true, nil, 1, 1, movement{true, nil, true, "possible", nil}, false},
		"both away and back":    {true, true, nil, 1, 1, movement{true, true, true, "possible", nil}, false},
		"source elsewhere only": {true, false, func(a *api, _ *movedRoute) { a.branches[topic] = other }, 1, 0, movement{true, true, nil, "possible", nil}, false},
		"source elsewhere, target away and back": {
			true, true, func(a *api, _ *movedRoute) { a.branches[topic] = other },
			1, 1,
			movement{true, true, true, "possible", nil},
			false,
		},
		"both elsewhere": {
			true, true, func(a *api, _ *movedRoute) { a.branches[topic], a.branches[main] = other, strings.Repeat("5", 40) },
			0, 0,
			movement{true, true, true, "rebase_needed", nil},
			false,
		},

		// The first page has neither branch.
		"far, source away and back": {true, false, func(a *api, _ *movedRoute) { a.addBranches("a") }, 1, 1, movement{true, true, nil, "possible", nil}, false},

		// The target moves after the page, so its tip and the merge base have to come
		// from the matching comparison.
		"target moves after the page": {true, true, func(a *api, _ *movedRoute) {
			a.afterRefs = func() { a.branches[main], a.base = other, base }
		}, 1, 1, movement{true, true, true, "rebase_needed", nil}, false},

		"source sequence differs once": {true, false, func(a *api, _ *movedRoute) {
			a.review = reviewAt(8, 7)
			a.afterCompare = func() { a.review = reviewAt(9, 7) }
		}, 2, 2, movement{true, true, nil, "possible", nil}, false},
		"target sequence differs once": {false, true, func(a *api, m *movedRoute) {
			m.targetSeq = 6
			m.after = func() { m.targetSeq = 7 }
		}, 2, 2, movement{true, nil, true, "possible", nil}, false},
		"source sequence always differs": {true, false, func(a *api, _ *movedRoute) { a.review = reviewAt(10, 7) }, 2, 2, unmoved, false},
		"target sequence always differs": {true, false, func(a *api, _ *movedRoute) { a.review = reviewAt(9, 8) }, 2, 2, unmoved, false},

		"source sequence unknown": {true, false, func(a *api, _ *movedRoute) { a.review = reviewAt(nil, 7) }, 1, 1, unmoved, false},
		"target sequence unknown": {true, false, func(a *api, _ *movedRoute) { a.review = reviewAt(9, nil) }, 1, 1, unmoved, false},
		"other marker": {true, false, func(a *api, _ *movedRoute) {
			a.review = map[string]any{"marker": "initial-" + otherRepo, "source_seq": 9, "target_seq": 7}
		}, 1, 1, unmoved, false},
		"review ended": {true, false, func(a *api, _ *movedRoute) {
			a.review = map[string]any{"marker": nil, "source_seq": 9, "target_seq": 7}
		}, 1, 1, unmoved, false},
		"no review": {true, false, func(a *api, _ *movedRoute) { a.review = nil }, 1, 1, unmoved, true},

		"no permission":    {true, false, func(_ *api, m *movedRoute) { m.answer = refuse(http.StatusForbidden, "") }, 1, 0, unmoved, true},
		"lookup fails":     {true, false, func(_ *api, m *movedRoute) { m.answer = refuse(http.StatusInternalServerError, "") }, 1, 0, unmoved, true},
		"lookup malformed": {true, false, func(_ *api, m *movedRoute) { m.sourceSeq = 1 }, 1, 0, unmoved, true},
		"second lookup fails": {true, false, func(a *api, m *movedRoute) {
			a.review = reviewAt(8, 7)
			m.after = func() { m.answer = refuse(http.StatusInternalServerError, "") }
		}, 2, 1, unmoved, true},

		// These answer before the fake counts a review.
		"comparison too large": {true, false, func(a *api, _ *movedRoute) { a.answers["compare"] = tooLarge }, 1, 0, unmoved, true},
		"comparison fails": {
			true, false, func(a *api, _ *movedRoute) { a.answers["compare"] = refuse(http.StatusInternalServerError, "") },
			1, 0, unmoved, true,
		},
		"damaged comparison": {true, false, func(a *api, _ *movedRoute) { a.base = strings.Repeat("0", 40) }, 1, 1, unmoved, true},

		// No comparison can succeed, so there is nothing to ask for.
		"source gone": {true, true, func(a *api, _ *movedRoute) { delete(a.branches, topic) }, 0, 0, movement{true, true, nil, nil, "branch_gone"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			a, m := matching(t, db, tt.source, tt.target)
			a.base = base
			if tt.change != nil {
				tt.change(a, m)
			}
			a.wantMovement(id, tt.want...)
			if len(m.asked) != tt.asked || a.calls["review"] != tt.reviews || a.calls["active"] != 0 {
				t.Errorf("%d lookups and storage calls %v, want %d and %d reviews", len(m.asked), a.calls, tt.asked, tt.reviews)
			}
			for _, in := range m.asked {
				if in.RepositoryId != repo || in.Marker != marker || len(in.Versions) != 1 ||
					in.Versions[0] != (storageapiv1.RegisteredVersion{PullRequestId: id, VersionId: version}) {
					t.Errorf("asked %+v, want only the current version", in)
				}
			}
			if logged := strings.Contains(a.log.String(), "branch moves unknown"); logged != tt.logs {
				t.Errorf("logged %v, want %v: %s", logged, tt.logs, a.log.String())
			}
		})
	}
}

// A comparison that the tips made necessary can fail before a later one succeeds. The
// answer is then complete, and nothing says that it isn't.
func TestHandlerMatchedAfterFailure(t *testing.T) {
	db, _ := newDatabase(t)
	setup, _ := newMatching(t, db)
	id, _ := setup.openAlice("key-1")
	a, _ := matching(t, db, true, true)
	a.branches["refs/heads/topic"] = strings.Repeat("4", 40)
	a.answers["compare"] = func(w http.ResponseWriter, r *http.Request) {
		delete(a.answers, "compare")
		refuse(http.StatusInternalServerError, "")(w, r)
	}
	a.wantMovement(id, true, true, true, "rebase_needed", nil)
	if a.calls["compare"] != 2 || a.log.Len() != 0 {
		t.Errorf("%d comparisons, want 2 and no log: %s", a.calls["compare"], a.log.String())
	}
}

// The forge asks only with automatic versions, and only about the current version of an
// open pull request that is registered. An automatic version has the marker of the opening.
func TestHandlerMatchedScope(t *testing.T) {
	db, _ := newDatabase(t)
	setup, _ := newMatching(t, db)
	id, version := setup.openAlice("key-1")
	setup.registrations, setup.review, setup.forge = nil, reviewOff, ""
	setup.useKey(db, csrfKey)
	r := setup.request("mgt_alice", pullsPath, openBody)
	r.Header.Set("Idempotency-Key", "key-2")
	unregistered, _ := idsOf(t, setup.want(r, http.StatusCreated))

	get := func(name, id string, want []any, asked int, change func(*api)) *movedRoute {
		t.Helper()
		a, m := matching(t, db, true, false)
		if change != nil {
			change(a)
		}
		a.wantMovement(id, want...)
		if len(m.asked) != asked || a.calls["review"] != asked || a.log.Len() != 0 {
			t.Errorf("%s: %d lookups and storage calls %v, want %d of each and no log: %s", name, len(m.asked), a.calls, asked, a.log.String())
		}
		return m
	}
	unmoved, moved := []any{false, nil, nil, "rebase_needed", nil}, []any{true, true, nil, "rebase_needed", nil}
	get("on", id, moved, 1, nil)
	get("off", id, unmoved, 0, func(a *api) {
		a.automatic = false
		a.useKey(db, csrfKey)
	})
	get("unregistered", unregistered, unmoved, 0, nil)
	for _, state := range []string{"merging", "merged", "closed"} {
		setState(t, db, "open")
		get(state+" meanwhile", id, unmoved, 0, func(a *api) { a.afterRefs = func() { setState(t, db, state) } })
		get(state, id, unmoved, 0, nil)
	}
	setState(t, db, "open")

	publishAutomatic(t, db, mustGet(t, db, id))
	m := get("automatic", id, moved, 1, func(a *api) { a.branches["refs/heads/topic"] = strings.Repeat("4", 40) })
	if in := m.asked[0]; in.Marker != marker || in.Versions[0].VersionId != automaticVersion || version == automaticVersion {
		t.Errorf("asked %+v, want the automatic version with the marker of the opening", in)
	}
}

// The reader can lose the repository while storage answers either call.
func TestHandlerMatchedLosesAccess(t *testing.T) {
	db, _ := newDatabase(t)
	setup, _ := newMatching(t, db)
	id, _ := setup.openAlice("key-1")
	for name, tt := range lostAccess {
		for step, during := range map[string]func(*api, *movedRoute, func()){
			"lookup": func(a *api, m *movedRoute, change func()) {
				m.after = func() {
					a.mu.Lock()
					defer a.mu.Unlock()
					change()
				}
			},
			"comparison": func(a *api, _ *movedRoute, change func()) { a.afterCompare = change },
		} {
			t.Run(name+" during "+step, func(t *testing.T) {
				a, m := matching(t, db, true, false)
				during(a, m, func() { tt.change(a) })
				a.want(a.request("mgt_bob", pullsPath+"/"+id, ""), tt.status)
				if len(m.asked) != 1 || strings.Contains(a.log.String(), "branch moves unknown") {
					t.Errorf("%d lookups, want 1 and no warning: %s", len(m.asked), a.log.String())
				}
			})
		}
	}
}

// Every optional call ends in time for the last access check, and the answer of the tips
// stays.
func TestHandlerMatchedLeavesTime(t *testing.T) {
	db, _ := newDatabase(t)
	setup, _ := newMatching(t, db)
	id, _ := setup.openAlice("key-1")

	// Without a deadline on the call, the stall ends late enough to fail the check of the
	// time left, but it does end.
	stall := func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}
	for name, tt := range map[string]struct {
		left   time.Duration
		change func(*api, *movedRoute)
		asked  int
	}{
		"lookup stalls":     {time.Second, func(_ *api, m *movedRoute) { m.answer = stall }, 1},
		"comparison stalls": {time.Second, func(a *api, _ *movedRoute) { a.answers["compare"] = stall }, 1},
		"retry stalls": {time.Second, func(a *api, m *movedRoute) {
			a.review = reviewAt(8, 7)
			m.after = func() { m.answer = stall }
		}, 2},
		"no time": {-time.Second, func(*api, *movedRoute) {}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			a, m := matching(t, db, true, false)
			tt.change(a, m)
			ctx, cancel := context.WithTimeout(t.Context(), pulls.AccessReserve+tt.left)
			defer cancel()
			a.wantMovementWithin(ctx, id, false, nil, nil, "rebase_needed", nil)
			if n := m.lookups(); n != tt.asked {
				t.Errorf("%d lookups, want %d", n, tt.asked)
			}
			if end, _ := ctx.Deadline(); time.Until(end) < pulls.AccessReserve-2*time.Second {
				t.Errorf("answered with %s left, want about %s", time.Until(end), pulls.AccessReserve)
			}
		})
	}
}

// HEAD doesn't ask, and neither does a new version through the API, which always adds one.
func TestMatchedOnlyOnGet(t *testing.T) {
	db, _ := newDatabase(t)
	a, m := newMatching(t, db)
	id, version := a.openAlice("key-1")
	m.source = true
	head := a.request("mgt_bob", pullsPath+"/"+id, "")
	head.Method = http.MethodHead
	a.want(head, http.StatusOK)
	a.want(a.refresh(aliceToken, "key-2", id, version), http.StatusCreated)
	if n := m.lookups(); n != 0 {
		t.Errorf("%d lookups, want none", n)
	}
}

// The page shows a move that the tips don't, and offers a refresh only where the table
// then allows one. Without a match it is the page of the tips.
func TestReadPullMatched(t *testing.T) {
	db, _ := newDatabase(t)
	setup, _ := newMatching(t, db)
	id, _ := setup.openAlice("key-1")
	for name, tt := range map[string]struct {
		source, target                bool // what storage reports
		change                        func(*api, *movedRoute)
		asked                         int
		outdated, refreshable, failed bool
	}{
		"no move":                        {false, false, nil, 1, false, false, false},
		"source away and back":           {true, false, nil, 1, true, true, false},
		"target away and back, diverged": {false, true, nil, 1, true, false, false},
		"target away and back, ahead":    {false, true, func(a *api, _ *movedRoute) { a.base = a.branches[main] }, 1, true, true, false},
		"off":                            {true, true, func(a *api, _ *movedRoute) { a.automatic = false }, 0, false, false, false},
		"sequence differs":               {true, false, func(a *api, _ *movedRoute) { a.review = reviewAt(9, 8) }, 2, false, false, false},
		"no permission":                  {true, false, func(_ *api, m *movedRoute) { m.answer = refuse(http.StatusForbidden, "") }, 1, false, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			a, m := matching(t, db, tt.source, tt.target)
			if tt.change != nil {
				tt.change(a, m)
			}
			v, err := a.readPull(t.Context(), db, id)
			if err != nil || v.Movement == nil {
				t.Fatalf("got %+v, %v, want the movement", v, err)
			}
			if v.Outdated != tt.outdated || v.Refreshable != tt.refreshable || (v.MatchErr != nil) != tt.failed || m.lookups() != tt.asked {
				t.Errorf("got %+v and %d lookups, want %+v", v, m.lookups(), tt)
			}
			if (v.Movement.SourceMoved != nil) != (tt.source && tt.outdated) || (v.Movement.TargetMoved != nil) != (tt.target && tt.outdated) {
				t.Errorf("got the movement %+v", *v.Movement)
			}
		})
	}
	for name, tt := range lostAccess {
		t.Run(name, func(t *testing.T) {
			a, _ := matching(t, db, true, false)
			a.afterCompare = func() { tt.change(a) }
			v, err := a.readPull(t.Context(), db, id)
			wantNothingShown(t, v.PullRequest.ID != "" || v.Movement != nil, err, tt.status)
		})
	}
	t.Run("lookup stalls", func(t *testing.T) {
		a, m := matching(t, db, true, false)
		m.answer = func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
		ctx, cancel := context.WithTimeout(t.Context(), pulls.PageReserve+time.Second)
		defer cancel()
		v, err := a.readPull(ctx, db, id)
		if end, _ := ctx.Deadline(); err != nil || v.Outdated || v.MatchErr == nil || time.Until(end) < pulls.PageReserve-2*time.Second {
			t.Errorf("got %+v, %v with %s left, want the tips and the time for the diff", v, err, time.Until(end))
		}
	})
}

// newMatchingPost is newUnmoved with automatic versions, as in newMatching.
func newMatchingPost(t *testing.T) (posting, *movedRoute, string) {
	t.Helper()
	x, id := newUnmoved(t)
	m := &movedRoute{t: t, sourceSeq: 9, targetSeq: 7}
	x.a.moved, x.a.review, x.a.automatic = m, reviewAt(9, 7), true
	return x, m, id
}

// The form records the same tips again only for a move that storage reports and that the
// comparison with the commits to register confirms. Otherwise the refusal of the tips stays.
func TestPostRefreshMatched(t *testing.T) {
	other := strings.Repeat("4", 40)

	// during runs f while storage answers each lookup.
	during := func(x posting, m *movedRoute, f func()) {
		m.after = func() {
			x.a.mu.Lock()
			defer x.a.mu.Unlock()
			f()
		}
	}
	for name, tt := range map[string]struct {
		source, target bool // what storage reports
		change         func(posting, *movedRoute)
		asked, reviews int
		status         int // 0 if the form adds a version
		reason         error
	}{
		"no move":                                {false, false, nil, 1, 1, 422, pulls.ErrUnchanged},
		"source away and back":                   {true, false, nil, 1, 1, 0, nil},
		"both away and back":                     {true, true, nil, 1, 1, 0, nil},
		"target away and back, diverged":         {false, true, nil, 1, 1, 422, pulls.ErrRebaseNeeded},
		"target away and back, ahead":            {false, true, func(x posting, _ *movedRoute) { x.a.base = x.a.branches[main] }, 1, 1, 0, nil},
		"source away and back, target elsewhere": {true, true, func(x posting, _ *movedRoute) { x.a.branches[main] = other }, 1, 1, 0, nil},

		// No lookup can change these.
		"source elsewhere":                {true, false, func(x posting, _ *movedRoute) { x.a.branches[topic] = other }, 0, 1, 0, nil},
		"contained":                       {true, true, func(x posting, _ *movedRoute) { x.a.integrate() }, 0, 1, 422, pulls.ErrIntegrated},
		"source away and back, contained": {true, false, func(x posting, _ *movedRoute) { x.a.base = x.a.branches[topic] }, 0, 1, 422, pulls.ErrUnchanged},
		"off":                             {true, false, func(x posting, _ *movedRoute) { x.a.automatic = false }, 0, 1, 422, pulls.ErrUnchanged},

		// The second comparison names the commits.
		"source moves meanwhile": {true, false, func(x posting, m *movedRoute) {
			m.sourceSeq = 10
			during(x, m, func() { x.a.branches[topic], x.a.review = other, reviewAt(10, 7) })
		}, 2, 2, 0, nil},
		"target moves meanwhile": {true, true, func(x posting, m *movedRoute) {
			m.targetSeq = 8
			during(x, m, func() { x.a.branches[main], x.a.base, x.a.review = other, x.a.branches[topic], reviewAt(9, 8) })
		}, 2, 2, 422, pulls.ErrIntegrated},

		"source sequence differs": {true, false, func(x posting, _ *movedRoute) { x.a.review = reviewAt(8, 7) }, 2, 2, 422, pulls.ErrUnchanged},
		"target sequence differs": {true, false, func(x posting, _ *movedRoute) { x.a.review = reviewAt(9, 8) }, 2, 2, 422, pulls.ErrUnchanged},
		"sequence unknown":        {true, false, func(x posting, _ *movedRoute) { x.a.review = reviewAt(nil, 7) }, 1, 1, 422, pulls.ErrUnchanged},
		"no permission": {true, false, func(_ posting, m *movedRoute) {
			m.answer = refuse(http.StatusForbidden, "")
		}, 1, 1, 422, pulls.ErrUnchanged},
		"lookup fails, target elsewhere": {true, true, func(x posting, m *movedRoute) {
			x.a.branches[main], m.answer = other, refuse(http.StatusInternalServerError, "")
		}, 1, 1, 422, pulls.ErrRebaseNeeded},

		// The fake answers before it counts a review.
		"second comparison fails": {true, false, func(x posting, m *movedRoute) {
			m.sourceSeq = 10
			during(x, m, func() { x.a.answers["compare"] = refuse(http.StatusInternalServerError, "") })
		}, 2, 1, 422, pulls.ErrUnchanged},

		"loses write access": {true, false, func(x posting, m *movedRoute) {
			during(x, m, func() { x.a.writers[aliceSession.token] = false })
		}, 1, 1, 403, nil},
		"closed meanwhile": {true, false, func(x posting, m *movedRoute) {
			during(x, m, func() { setState(t, x.db, "closed") })
		}, 1, 1, 409, nil},
	} {
		t.Run(name, func(t *testing.T) {
			x, m, id := newMatchingPost(t)
			m.source, m.target = tt.source, tt.target
			if tt.change != nil {
				tt.change(x, m)
			}
			if tt.status == 0 {
				x.must(t, aliceSession, "key-1")
				wantVersions(t, x.db, 2)
				if v := mustGet(t, x.db, id).Version; v.SourceOID != x.a.branches[topic] || v.TargetOID != x.a.branches[main] || v.MergeBaseOID != x.a.base {
					t.Errorf("registered %+v, want the commits of the last comparison", v)
				}
			} else {
				x.fails(t, aliceSession, tt.status, tt.reason)
				x.s.want(name, 0, 0)
				x.wantAttempts(t, x.db, name, "")
				wantVersions(t, x.db, 1)
			}
			if m.lookups() != tt.asked || x.a.calls["review"] != tt.reviews {
				t.Errorf("%d lookups and storage calls %v, want %d and %d reviews", m.lookups(), x.a.calls, tt.asked, tt.reviews)
			}
		})
	}
}

// A lookup that stalls leaves the time to register and for the last checks.
func TestPostRefreshMatchedLeavesTime(t *testing.T) {
	x, m, id := newMatchingPost(t)
	m.source = true
	m.answer = func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	ctx, cancel := context.WithTimeout(t.Context(), pulls.RegisterReserve+time.Second)
	defer cancel()
	_, err := x.refreshWithin(ctx, aliceSession, refreshPost(id, x.before, "key-1"))
	if end, _ := ctx.Deadline(); !errors.Is(err, pulls.ErrUnchanged) || m.lookups() != 1 || time.Until(end) < pulls.RegisterReserve-2*time.Second {
		t.Errorf("got %v after %d lookups with %s left, want ErrUnchanged", err, m.lookups(), time.Until(end))
	}
}

// The page offers a refresh for a moved source, which returns to the recorded commit before
// the form is sent. The form records the same tips. The earlier version keeps its comments, and a retry after a lost reply finishes the registration without a lookup.
func TestPostRefreshMatchedLater(t *testing.T) {
	x, m, id := newMatchingPost(t)
	x.a.want(x.a.comment(aliceToken, "comment-1", id, x.before, "Why?"), http.StatusCreated)
	recorded := mustGet(t, x.db, id).Version

	x.a.branches[topic] = strings.Repeat("4", 40)
	m.source, m.sourceSeq, x.a.review = true, 10, reviewAt(10, 7)
	v, err := x.a.readPull(t.Context(), x.db, id)
	if err != nil || !v.Refreshable || v.Movement == nil || v.Movement.SourceMoved == nil {
		t.Fatalf("got %+v, %v, want a page with a moved source and the form", v, err)
	}

	x.a.branches[topic] = recorded.SourceOID
	m.sourceSeq, x.a.review = 11, reviewAt(11, 7)
	before := m.lookups()
	x.s.answers = []http.HandlerFunc{x.s.commitLost}
	x.fails(t, aliceSession, http.StatusServiceUnavailable, nil)
	asked := m.lookups()
	if asked != before+1 {
		t.Errorf("%d lookups for the form, want 1", asked-before)
	}
	x.must(t, aliceSignedIn, "key-1")
	x.must(t, aliceSession, "key-1")
	if n := m.lookups(); n != asked {
		t.Errorf("%d lookups for the retries, want none", n-asked)
	}
	wantVersions(t, x.db, 2)
	now := mustGet(t, x.db, id)
	if !now.Registered || now.Version.ID == x.before || now.Version.SourceOID != recorded.SourceOID ||
		now.Version.TargetOID != recorded.TargetOID || now.Version.MergeBaseOID != recorded.MergeBaseOID {
		t.Errorf("got %+v, want a new registered version with the commits of %+v", now, recorded)
	}
	comments, _, err := pulls.ListComments(t.Context(), x.db, pulls.VersionRef{RepositoryID: repo, PullRequestID: id, VersionID: x.before}, "", 10)
	if err != nil || len(comments) != 1 {
		t.Errorf("got the comments %v, %v, want the one on the earlier version", comments, err)
	}
}
