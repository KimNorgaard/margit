package pulls_test

import (
	"database/sql"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/forge/reviewers"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	unconfirmed = "doesn't confirm the registration"
	reusedKey   = "the Idempotency-Key was used for another request"
)

// merge returns a request to merge as tok, with the current intent value.
func (a *api) merge(tok, key, pull, version string) *http.Request {
	r := a.request(tok, pullsPath+"/"+pull+"/merge", fmt.Sprintf(`{"version_id":%q}`, version))
	r.Header.Set("Idempotency-Key", key)
	return r
}

// serveMerge is useKey for a pod that also reserves merges, and sends none.
func (a *api) serveMerge(db *sql.DB, key [32]byte) {
	a.useKey(db, key)
	pulls.ServeReserveMerge(a.handler)
}

// preflight is a registered pull request of alice and the pod that merges it.
type preflight struct {
	db          *sql.DB
	a           *api
	s           *reviews
	id, version string
}

func newPreflight(t *testing.T, db *sql.DB) preflight {
	t.Helper()
	a, s := newRegistering(t, db)
	a.serveMerge(db, csrfKey)

	// Storage commits only a fast-forward, so the target is at the merge base of
	// every comparison.
	a.branches[main] = strings.Repeat("3", 40)
	id, version := a.openAlice("setup")
	s.want("setup", 0, 1)
	return preflight{db, a, s, id, version}
}

func (x preflight) request(key string) *http.Request {
	return x.a.merge(aliceToken, key, x.id, x.version)
}

// must reserves or replays a merge, and returns its operation ID.
func (x preflight) must(r *http.Request, state string, lookups int) string {
	x.a.t.Helper()
	got := x.a.want(r, http.StatusOK)
	id, ok := got["operation"].(string)
	if !ok || id == "" || got["state"] != state {
		x.a.t.Fatalf("got %v, want an operation that is %s", got, state)
	}
	x.s.want(state, lookups, 0)
	return id
}

// refuses checks that r changes no row. For 409 and 422 the exact message
// must reach the client, even if the log also names the cause.
func (x preflight) refuses(name string, r *http.Request, status int, message string, lookups int) {
	x.a.t.Helper()
	before := mergeRows(x.a.t, x.db)
	logged := x.a.log.Len()
	got, ok := x.a.want(r, status)["message"].(string)
	if status == http.StatusConflict || status == http.StatusUnprocessableEntity {
		if got != message {
			x.a.t.Errorf("%s: got %q, want %q", name, got, message)
		}
	} else if log := x.a.log.String()[logged:]; !ok || !strings.Contains(got+log, message) {
		x.a.t.Errorf("%s: got %q and the log %q, want %q", name, got, log, message)
	}
	x.s.want(name, lookups, 0)
	if after := mergeRows(x.a.t, x.db); after != before {
		x.a.t.Errorf("%s: the rows changed from %s to %s", name, before, after)
	}
}

// during runs f when storage gets the next lookup, before it answers.
func (x preflight) during(f func()) {
	done := false
	x.a.registrations = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !done {
			done = true
			f()
		}
		x.s.ServeHTTP(w, r)
	})
}

// Without a database, a request that got past the intent value would panic.
func TestMergeIntent(t *testing.T) {
	a, s := newRegistering(t, nil)
	a.serveMerge(nil, csrfKey)
	valid := pulls.WriteIntent(csrfKey, alice, repo)
	send := func(tok string, values ...string) *http.Request {
		r := a.merge(tok, "merge-1", repo, repo)
		r.Header["Margit-Write-Intent"] = values
		return r
	}
	for _, values := range [][]string{nil, {""}, {valid, valid}, {valid[1:]}} {
		a.want(send(aliceToken, values...), http.StatusBadRequest)
	}
	for _, value := range []string{
		pulls.WriteIntent(newKey, alice, repo),
		pulls.WriteIntent(csrfKey, bob, repo),
		pulls.WriteIntent(csrfKey, alice, otherRepo),
		reviewers.ConsentValue(csrfKey, alice, repo),
	} {
		a.wantStale(send(aliceToken, value))
	}
	a.want(send("mgt_bob", "x"), http.StatusForbidden)
	a.want(a.merge("mgt_ci", "merge-1", repo, repo), http.StatusForbidden)
	a.want(a.merge("mgt_nobody", "merge-1", repo, repo), http.StatusUnauthorized)
	a.want(a.merge(aliceToken, "a b", repo, repo), http.StatusUnprocessableEntity)
	a.want(a.merge(aliceToken, "merge-1", "x", repo), http.StatusNotFound)
	s.want("refused", 0, 0)
}

// A handler has the route only if its caller asks for it.
func TestMergeNotServed(t *testing.T) {
	a := newAPI(t, nil)
	a.want(a.merge("mgt_alice", "merge-1", repo, repo), http.StatusNotFound)
}

// The first request asks storage once. A retry asks nothing, whatever storage would
// say now, and returns the operation as it is.
func TestMergePreflight(t *testing.T) {
	db, _ := newDatabase(t)
	x := newPreflight(t, db)
	clear(x.a.calls)
	op := x.must(x.request("merge-1"), "pending", 1)
	if x.a.calls["active"] != 2 || x.a.calls["compare"] != 0 {
		t.Errorf("storage calls %v, want two checks of write access and no comparison", x.a.calls)
	}
	stored := mustPendingOnly(t, db)
	if b := stored.Binding; stored.Org != "acme" || stored.Repo != "app" || b.OperationId != op || b.ForgeClientId != "forge" ||
		b.Marker != marker || b.VersionId != x.version || b.ActorAccountId != alice || b.ActorSubject != issuer+"alice" {
		t.Errorf("reserved %+v", stored)
	}

	x.a.review = reviewOff
	before := mergeRows(t, db)
	for name, tok := range map[string]string{"retry": aliceToken, "another login": secondLogin} {
		if got := x.must(x.a.merge(tok, "merge-1", x.id, x.version), "pending", 0); got != op {
			t.Errorf("%s: got the operation %s, want %s", name, got, op)
		}
	}
	if after := mergeRows(t, db); after != before {
		t.Errorf("the rows changed from %s to %s", before, after)
	}
	x.refuses("another key", x.request("merge-2"), http.StatusConflict, "a merge of the pull request is pending", 0)
	x.refuses("used key", x.request("setup"), http.StatusConflict, reusedKey, 0)

	mustSettle(t, db, receipt(stored, receiptCanceled))
	if got := x.must(x.request("merge-1"), string(receiptCanceled), 0); got != op {
		t.Errorf("canceled: got the operation %s, want %s", got, op)
	}
	x.refuses("new merge without review", x.request("merge-2"), http.StatusServiceUnavailable, unconfirmed, 1)
	x.a.review = reviewOn
	if got := x.must(x.request("merge-2"), "pending", 1); got == op {
		t.Error("another key returned the canceled operation")
	}
}

func mustPendingOnly(t *testing.T, db *sql.DB) pulls.MergeOperation {
	t.Helper()
	ops, _ := mustPending(t, db, pulls.MergeCursor{}, 2)
	if len(ops) != 1 {
		t.Fatalf("got %d pending merges, want 1", len(ops))
	}
	return ops[0]
}

// The opener of the pull request isn't the author of its later version, and the
// check needs both.
func TestMergePreflightLaterVersion(t *testing.T) {
	db, _ := newDatabase(t)
	x := newPreflight(t, db)
	x.a.move()
	_, version := idsOf(t, x.a.want(x.a.refresh(secondLogin, "refresh", x.id, x.version), http.StatusCreated))
	x.s.want("refresh", 0, 1)
	x.refuses("old version", x.request("merge-1"), http.StatusConflict, "version_id is not the current version of the pull request", 0)
	x.version = version
	x.must(x.request("merge-1"), "pending", 1)
}

// Nothing tells which of two openings storage has, even if both have the same marker, so
// a merge of a later version stops before storage is asked.
func TestMergePreflightTwoOpenings(t *testing.T) {
	db, _ := newDatabase(t)
	x := newPreflight(t, db)
	first := x.version
	x.a.move()
	_, x.version = idsOf(t, x.a.want(x.a.refresh(aliceToken, "refresh", x.id, first), http.StatusCreated))
	x.s.want("refresh", 0, 1)

	addOpening(t, db, first)
	x.refuses("other marker", x.request("merge-1"), http.StatusServiceUnavailable, "contradict each other", 0)
	exec(t, db, `UPDATE margit_collaboration.pull_request_registrations SET marker = $1`, marker)
	x.refuses("same marker", x.request("merge-1"), http.StatusServiceUnavailable, "contradict each other", 0)
}

func TestMergePreflightRefused(t *testing.T) {
	db, _ := newDatabase(t)
	x := newPreflight(t, db)
	registered := x.s.versions[x.version]

	delete(x.s.versions, x.version)
	x.refuses("not registered", x.request("merge-1"), http.StatusServiceUnavailable, unconfirmed, 1)
	other := registered
	other.OpenerSubject += "-2"
	x.s.versions[x.version] = other
	x.refuses("other values", x.request("merge-1"), http.StatusServiceUnavailable, unconfirmed, 1)
	x.s.versions[x.version] = registered

	answers := func(h http.HandlerFunc) {
		x.a.registrations = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			x.s.mu.Lock()
			x.s.lookups++
			x.s.mu.Unlock()
			h(w, r)
		})
	}
	answers(refuse(http.StatusForbidden, client.CodeInvalidForgeClient))
	x.refuses("forge credential", x.request("merge-1"), http.StatusServiceUnavailable, "refused the forge credential", 1)

	// The transport can send a GET again after a dropped connection, so the number of
	// lookups isn't fixed, and x.s doesn't count them.
	var asked atomic.Bool
	x.a.registrations = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Store(true)
		dropped(w, r)
	})
	x.refuses("no answer", x.request("merge-1"), http.StatusServiceUnavailable, "no valid answer", 0)
	if !asked.Load() {
		t.Error("no answer: storage wasn't asked for the registration")
	}
	x.a.registrations = x.s

	// A forge without its credential can't ask, so it reserves nothing.
	x.a.forge = ""
	x.a.serveMerge(db, csrfKey)
	x.refuses("no credential", x.request("merge-1"), http.StatusServiceUnavailable, "no valid answer", 0)
	x.a.forge = forgeCredential
	x.a.serveMerge(db, csrfKey)

	unregistered := mustOpen(t, db, func() pulls.OpenRequest {
		r := request()
		r.IdempotencyKey = "unregistered"
		return r
	}())
	x.refuses("opened without registration", x.a.merge(aliceToken, "merge-1", unregistered.ID, unregistered.Version.ID),
		http.StatusServiceUnavailable, "the version isn't registered", 0)
	x.refuses("unknown pull request", x.a.merge(aliceToken, "merge-1", repo, x.version), http.StatusNotFound, "not found", 0)

	x.must(x.request("merge-1"), "pending", 1)
}

// Storage's answer comes before the transaction, which decides alone.
func TestMergePreflightRaces(t *testing.T) {
	t.Run("person", func(t *testing.T) { mergePreflightRaces(t, newPreflight) })
	t.Run("automatic", func(t *testing.T) { mergePreflightRaces(t, newAutomaticPreflight) })
}

func mergePreflightRaces(t *testing.T, prepare func(*testing.T, *sql.DB) preflight) {
	t.Helper()
	direct := func(x preflight, key string) pulls.MergeRequest {
		return pulls.MergeRequest{
			Version: pulls.VersionRef{RepositoryID: repo, PullRequestID: x.id, VersionID: x.version},
			Actor:   pulls.Actor{AccountID: alice, Subject: issuer + "alice"}, IdempotencyKey: key,
			Org: "acme", Repo: "app", ForgeClientID: "forge",
		}
	}
	t.Run("same key", func(t *testing.T) {
		db, _ := newDatabase(t)
		x := prepare(t, db)
		var op pulls.MergeOperation
		x.during(func() {
			var err error
			if op, err = pulls.ReserveMerge(t.Context(), db, direct(x, "merge-1")); err != nil {
				t.Errorf("other pod: %v", err)
			}
		})
		if got := x.must(x.request("merge-1"), "pending", 1); got != op.Binding.OperationId {
			t.Errorf("got the operation %s, want %s", got, op.Binding.OperationId)
		}
		wantOperations(t, db, "pending")
	})
	t.Run("another key", func(t *testing.T) {
		db, _ := newDatabase(t)
		x := prepare(t, db)
		x.during(func() {
			if _, err := pulls.ReserveMerge(t.Context(), db, direct(x, "merge-2")); err != nil {
				t.Errorf("other pod: %v", err)
			}
		})
		x.a.want(x.request("merge-1"), http.StatusConflict)
		wantOperations(t, db, "pending")
		wantKeys(t, db, 2)
	})
	t.Run("close", func(t *testing.T) {
		db, _ := newDatabase(t)
		x := prepare(t, db)
		pr := mustGet(t, db, x.id)
		x.during(func() {
			if _, err := pulls.Close(t.Context(), db, closing(pr)); err != nil {
				t.Errorf("other pod: %v", err)
			}
		})
		x.a.want(x.request("merge-1"), http.StatusConflict)
		wantOperations(t, db, "")
		wantKeys(t, db, 2)
	})
	t.Run("refresh", func(t *testing.T) {
		db, _ := newDatabase(t)
		x := prepare(t, db)
		pr := mustGet(t, db, x.id)
		var refreshed pulls.PullRequest
		x.during(func() {
			var err error
			if refreshed, err = pulls.Refresh(t.Context(), db, refreshing(pr)); err != nil {
				t.Errorf("other pod: %v", err)
			}
		})
		x.a.want(x.request("merge-1"), http.StatusConflict)
		if got := mustGet(t, db, x.id); got != refreshed {
			t.Errorf("got %+v, want %+v", got, refreshed)
		}
		wantOperations(t, db, "")
		wantKeys(t, db, 2)
	})
	t.Run("write access lost", func(t *testing.T) {
		db, _ := newDatabase(t)
		x := prepare(t, db)
		writes := func(can bool) {
			x.a.mu.Lock()
			defer x.a.mu.Unlock()
			x.a.writers[aliceToken] = can
		}
		x.during(func() { writes(false) })
		x.refuses("write access lost", x.request("merge-1"), http.StatusForbidden, "forbidden", 1)
		writes(true)
		x.must(x.request("merge-1"), "pending", 1)
	})
}

// The reservation stays when the caller can't read its answer, and a retry gets it.
func TestMergePreflightLosesRead(t *testing.T) {
	db, _ := newDatabase(t)
	x := newPreflight(t, db)
	reads := 0
	x.a.answers["repo"] = func(w http.ResponseWriter, r *http.Request) {
		if reads++; reads > 1 {
			refuse(http.StatusNotFound, "")(w, r)
			return
		}
		reply(w, http.StatusOK, map[string]string{"id": repo, "org": "acme", "name": "app", "visibility": "private", "default_branch": main})
	}
	x.a.want(x.request("merge-1"), http.StatusNotFound)
	x.s.want("lost read access", 1, 0)
	wantOperations(t, db, "pending")
	delete(x.a.answers, "repo")
	x.must(x.request("merge-1"), "pending", 0)
}

// Storage refuses reviews after every kind of restore, and the operator replaces the
// CSRF key. A merge that the person confirms again with a new value then reserves
// nothing, and the pull request can still be closed.
func TestMergeAfterRestore(t *testing.T) {
	for name, restoresDatabase := range map[string]bool{"database": true, "bucket or manifest": false} {
		t.Run(name, func(t *testing.T) {
			db, cfg := newDatabase(t)
			x := newPreflight(t, db)
			held := x.request("merge-1")
			_ = db.Close()

			restored := cfg
			if restoresDatabase {
				// The merge is reserved after the backup, so it lacks the operation.
				restored = backUp(t, cfg)
				live := connect(t, cfg)
				x.a.serveMerge(live, csrfKey)
				x.must(x.request("merge-1"), "pending", 1)
				_ = live.Close()
			}

			db = connect(t, restored)
			x.db = db
			x.a.review = reviewOff
			x.a.serveMerge(db, newKey)
			x.refuses("held request", held, http.StatusConflict, staleIntent, 0)
			for range 2 {
				x.refuses("new value", x.request("merge-1"), http.StatusServiceUnavailable, unconfirmed, 1)
			}
			if got := mustGet(t, db, x.id); got.State != "open" {
				t.Errorf("got the state %s, want open", got.State)
			}
			x.a.want(x.a.close(aliceToken, "close", x.id, x.version), http.StatusOK)
			wantOperations(t, db, "")
		})
	}
}

// The old CSRF key lets a held merge through while storage still takes reviews, so
// the restore needs a new one.
func TestMergeHeldOldKey(t *testing.T) {
	db, _ := newDatabase(t)
	x := newPreflight(t, db)
	held := func() *http.Request {
		r := x.request("merge-1")
		r.Header.Set("Margit-Write-Intent", pulls.WriteIntent(csrfKey, alice, repo))
		return r
	}
	x.a.serveMerge(db, newKey)
	x.refuses("new CSRF key", held(), http.StatusConflict, staleIntent, 0)
	x.a.serveMerge(db, csrfKey)
	x.must(held(), "pending", 1)
}

// A restore that keeps the reservation leaves it pending. A stale value changes
// nothing, and a new one gets the operation back until its receipt settles it.
func TestMergeReservedBeforeRestore(t *testing.T) {
	db, _ := newDatabase(t)
	x := newPreflight(t, db)
	op := x.must(x.request("merge-1"), "pending", 1)
	stale := x.request("merge-1")
	x.a.review = reviewOff
	x.a.serveMerge(db, newKey)
	x.refuses("stale value", stale, http.StatusConflict, staleIntent, 0)
	if got := x.must(x.request("merge-1"), "pending", 0); got != op {
		t.Errorf("got the operation %s, want %s", got, op)
	}
	wantOperations(t, db, "pending")
	x.refuses("another key", x.request("merge-2"), http.StatusConflict, "a merge of the pull request is pending", 0)

	mustSettle(t, db, receipt(mustPendingOnly(t, db), storageapiv1.Committed))
	if got := x.must(x.request("merge-1"), "committed", 0); got != op {
		t.Errorf("settled: got the operation %s, want %s", got, op)
	}
}
