package pulls_test

import (
	"database/sql"
	"encoding/json/v2"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// The client sends a registration only with a token that storage can decode. Both
// logins are of one account.
const (
	aliceToken  = dispatchToken
	secondLogin = "mgt_xg"
)

var reviewOn, reviewOff = map[string]any{"marker": marker}, map[string]any{"marker": nil}

// reviews answers storage's registration routes for any version. Like storage, it
// refuses every request once review has ended, and a new registration unless both
// branches are at its commits.
type reviews struct {
	a *api

	mu             sync.Mutex
	versions       map[string]storageapiv1.Registration // by version ID
	first          map[string]storageapiv1.Registration // by pull request ID
	lookups, sends int

	// answers has the answer to each send, in order. Later ones commit.
	answers []http.HandlerFunc
}

func (s *reviews) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Margit-Forge-Client") != forgeCredential {
		s.a.t.Errorf("%s %s: wrong forge credential", r.Method, r.URL.Path)
	}
	s.mu.Lock()
	if r.Method == http.MethodGet {
		s.lookups++
		reg, ok := s.versions[path.Base(r.URL.Path)]
		s.mu.Unlock()
		s.a.mu.Lock()
		takes := s.takes(r.URL.Query().Get("marker"))
		s.a.mu.Unlock()
		if !takes {
			refuse(http.StatusConflict, "")(w, r)
			return
		}
		if !ok {
			refuse(http.StatusNotFound, client.CodeNotRegistered)(w, r)
			return
		}
		reply(w, http.StatusOK, reg)
		return
	}
	answer := s.commit
	if s.sends < len(s.answers) {
		answer = s.answers[s.sends]
	}
	s.sends++
	s.mu.Unlock()
	answer(w, r)
}

// takes reports whether the repository takes review requests with marker. The
// caller holds s.a.mu.
func (s *reviews) takes(marker string) bool {
	review, ok := s.a.review.(map[string]any)
	return ok && review["marker"] == marker
}

// commit registers the version that r names, for the caller, or refuses it.
func (s *reviews) commit(w http.ResponseWriter, r *http.Request) {
	var in storageapiv1.RegisterPullRequestRequest
	if err := json.UnmarshalRead(r.Body, &in); err != nil {
		s.a.t.Errorf("%s: %v", r.URL.Path, err)
	}
	s.a.mu.Lock()
	defer s.a.mu.Unlock()
	who := s.a.callers[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	account, okAccount := who["account_id"].(string)
	subject, okSubject := who["subject"].(string)
	if !okAccount || !okSubject {
		s.a.t.Errorf("%s: sent by %v, want a person with an account", r.URL.Path, who)
	}

	refused := refuse(http.StatusConflict, client.CodeRegistrationRefused)
	if !s.takes(in.Marker) {
		refused(w, r)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	reg := storageapiv1.Registration{
		RepositoryId: in.RepositoryId, Marker: in.Marker, PullRequestId: in.PullRequestId, VersionId: in.VersionId,
		OpenerAccountId: account, OpenerSubject: subject, FirstVersionId: in.VersionId,
		AuthorAccountId: account, AuthorSubject: subject,
		SourceRefRaw: in.SourceRefRaw, TargetRefRaw: in.TargetRefRaw,
		SourceOid: in.SourceOid, TargetOid: in.TargetOid, MergeBase: in.MergeBase,
	}
	rest := strings.TrimPrefix(r.URL.Path, reviewPath)
	if rest != "" {
		reg.PullRequestId = path.Base(path.Dir(rest))
		first, ok := s.first[reg.PullRequestId]
		if !ok {
			refuse(http.StatusNotFound, client.CodeNotRegistered)(w, r)
			return
		}
		reg.OpenerAccountId, reg.OpenerSubject, reg.FirstVersionId = first.OpenerAccountId, first.OpenerSubject, first.VersionId
		reg.SourceRefRaw, reg.TargetRefRaw = first.SourceRefRaw, first.TargetRefRaw
	}
	if _, ok := s.versions[reg.VersionId]; !ok &&
		(s.a.branches[string(reg.SourceRefRaw)] != reg.SourceOid || s.a.branches[string(reg.TargetRefRaw)] != reg.TargetOid) {
		refused(w, r)
		return
	}
	if rest == "" {
		s.first[reg.PullRequestId] = reg
	}
	s.versions[reg.VersionId] = reg
	reply(w, http.StatusOK, reg)
}

// commitLost is commit with a reply that never arrives.
func (s *reviews) commitLost(_ http.ResponseWriter, r *http.Request) {
	s.commit(httptest.NewRecorder(), r)
	panic(http.ErrAbortHandler)
}

// want checks the requests since the last call.
func (s *reviews) want(name string, lookups, sends int) {
	s.a.t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lookups != lookups || s.sends != sends {
		s.a.t.Errorf("%s: %d lookups and %d sends, want %d and %d", name, s.lookups, s.sends, lookups, sends)
	}
	s.lookups, s.sends, s.answers = 0, 0, nil
}

// newRegistering is newAPI with a forge credential and storage that registers.
func newRegistering(t *testing.T, db *sql.DB) (*api, *reviews) {
	t.Helper()
	a := newAPI(t, db)
	for tok, like := range map[string]string{aliceToken: "mgt_alice", secondLogin: "mgt_alice-cli"} {
		a.callers[tok], a.writers[tok] = a.callers[like], true
	}
	s := &reviews{a: a, versions: map[string]storageapiv1.Registration{}, first: map[string]storageapiv1.Registration{}}
	a.review, a.registrations, a.forge = reviewOn, s, forgeCredential
	a.useKey(db, csrfKey)
	return a, s
}

// openAlice opens a pull request as alice, and returns its ID and that of its version.
func (a *api) openAlice(key string) (id, version string) {
	a.t.Helper()
	r := a.request(aliceToken, pullsPath, openBody)
	r.Header.Set("Idempotency-Key", key)
	return idsOf(a.t, a.want(r, http.StatusCreated))
}

func idsOf(t *testing.T, body map[string]any) (id, version string) {
	t.Helper()
	id, okPull := body["id"].(string)
	v, okObject := body["version"].(map[string]any)
	version, okVersion := v["id"].(string)
	if !okPull || !okObject || !okVersion {
		t.Fatalf("no IDs in %v", body)
	}
	return id, version
}

// route is the route to open or to refresh.
type route struct {
	a *api
	s *reviews

	// post makes the same request each time, except for the token and the key.
	post func(tok, key string) *http.Request

	// before is the version that is current until post succeeds, and "" to open.
	before string
}

// eachRoute runs f in a new database for both routes. The pull request to refresh
// is registered, and its branches have moved.
func eachRoute(t *testing.T, f func(t *testing.T, db *sql.DB, x route)) {
	t.Helper()
	t.Run("open", func(t *testing.T) {
		db, _ := newDatabase(t)
		a, s := newRegistering(t, db)
		f(t, db, route{a, s, func(tok, key string) *http.Request {
			r := a.request(tok, pullsPath, openBody)
			r.Header.Set("Idempotency-Key", key)
			return r
		}, ""})
	})
	t.Run("refresh", func(t *testing.T) {
		db, _ := newDatabase(t)
		a, s := newRegistering(t, db)
		id, version := a.openAlice("setup")
		s.want("setup", 0, 1)
		a.move()
		clear(a.calls)
		f(t, db, route{a, s, func(tok, key string) *http.Request { return a.refresh(tok, key, id, version) }, version})
	})
}

// wantAttempts checks the state and the unresolved sends of every registration
// but the one of the setup, oldest first.
func (x route) wantAttempts(t *testing.T, db *sql.DB, name, want string) {
	t.Helper()
	var got string
	if err := db.QueryRowContext(t.Context(), `
SELECT coalesce(string_agg(state || ' ' || unresolved_sends, ', ' ORDER BY created_at, version_id), '')
FROM margit_collaboration.pull_request_registrations WHERE version_id <> $1`, x.before).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("%s: the registrations are %q, want %q", name, got, want)
	}
}

// wantUnseen checks that the attempts so far published nothing.
func (x route) wantUnseen(t *testing.T, db *sql.DB) {
	t.Helper()
	n := 0
	if x.before != "" {
		n = 1
	}
	wantRows(t, db, n)
	wantVersions(t, db, n)
}

func TestHandlerRegisters(t *testing.T) {
	eachRoute(t, func(t *testing.T, db *sql.DB, x route) {
		t.Helper()
		setRepositoryName(t, db, nil, nil)
		first := x.a.want(x.post(aliceToken, "key-1"), http.StatusCreated)
		if calls := map[string]int{"caller": 1, "repo": 2, "active": 3, "compare": 1, "review": 1}; !maps.Equal(x.a.calls, calls) {
			t.Errorf("storage calls %v, want %v", x.a.calls, calls)
		}
		x.s.want("first try", 0, 1)
		x.wantAttempts(t, db, "first try", "published 1")
		id, version := idsOf(t, first)
		if got := repositoryName(t, db, id); got != "acme/app" {
			t.Errorf("repository name %q, want acme/app", got)
		}
		pr := mustGet(t, db, id)
		if reg := x.s.versions[version]; pr.Version.ID != version || reg.PullRequestId != id || reg.SourceOid != pr.Version.SourceOID ||
			reg.TargetOid != pr.Version.TargetOID || reg.MergeBase != pr.Version.MergeBaseOID {
			t.Errorf("storage registered %+v, and the forge shows %+v", reg, pr)
		}

		// A retry sends nothing, and has the description of now (ADR 0105).
		x.a.want(x.a.edit(aliceToken, "edit", id, "Why", 1), http.StatusOK)
		clear(x.a.branches)
		clear(x.a.calls)
		retry := x.a.want(x.post(secondLogin, "key-1"), http.StatusCreated)
		if retry["description"] != "Why" || retry["description_revision"] != 2.0 {
			t.Errorf("retry: got the description %v at revision %v", retry["description"], retry["description_revision"])
		}
		for _, field := range []string{"description", "description_revision", "description_edited_at"} {
			delete(first, field)
			delete(retry, field)
		}
		if !reflect.DeepEqual(retry, first) {
			t.Errorf("retry: got %v, want %v", retry, first)
		}
		if x.a.calls["compare"] != 0 {
			t.Errorf("%d comparisons for a retry, want none", x.a.calls["compare"])
		}
		x.s.want("retry", 0, 0)
	})
}

// A refresh of a pull request with two openings starts nothing. In particular, it
// doesn't go on without registration, as for a pull request that has none.
func TestHandlerRefreshTwoOpenings(t *testing.T) {
	db, _ := newDatabase(t)
	a, s := newRegistering(t, db)
	id, version := a.openAlice("setup")
	s.want("setup", 0, 1)
	a.move()
	clear(a.calls)

	addOpening(t, db, version)
	refused := func(name string) {
		t.Helper()
		a.want(a.refresh(aliceToken, "refresh", id, version), http.StatusServiceUnavailable)
		s.want(name, 0, 0)
		if a.calls["compare"] != 0 {
			t.Errorf("%s: %d comparisons, want none", name, a.calls["compare"])
		}
		wantVersions(t, db, 1)
		wantKeys(t, db, 1)
	}
	refused("other marker")
	exec(t, db, `UPDATE margit_collaboration.pull_request_registrations SET marker = $1`, marker)
	refused("same marker")

	exec(t, db, `DELETE FROM margit_collaboration.pull_request_registrations WHERE version_id <> $1`, version)
	a.want(a.refresh(aliceToken, "refresh", id, version), http.StatusCreated)
	s.want("one opening", 0, 1)
}

// wantEligible checks independent_review_eligible in the response got.
func (a *api) wantEligible(name string, got map[string]any, want bool) {
	a.t.Helper()
	if got["independent_review_eligible"] != want {
		a.t.Errorf("%s: independent_review_eligible is %v, want %v", name, got["independent_review_eligible"], want)
	}
}

// wantShown is wantEligible for both routes that read the pull request id.
func (a *api) wantShown(name, id string, want bool) {
	a.t.Helper()
	a.wantEligible(name+", GET", a.want(a.request("mgt_alice", pullsPath+"/"+id, ""), http.StatusOK), want)
	list, ok := a.want(a.request("mgt_alice", pullsPath, ""), http.StatusOK)["pull_requests"].([]any)
	if !ok {
		a.t.Fatalf("%s: no list", name)
	}
	for _, item := range list {
		if pr, ok := item.(map[string]any); ok && pr["id"] == id {
			a.wantEligible(name+", list", pr, want)
			return
		}
	}
	a.t.Errorf("%s: the list lacks %s", name, id)
}

// The field is true only for a version that was registered.
func TestHandlerEligible(t *testing.T) {
	db, _ := newDatabase(t)
	a, _ := newRegistering(t, db)
	want, shown := a.wantEligible, a.wantShown
	open := func(key string) *http.Request {
		r := a.request(aliceToken, pullsPath, openBody)
		r.Header.Set("Idempotency-Key", key)
		return r
	}

	// Without a registration, the rows are those of a pull request from before
	// registrations existed. Review that starts later changes nothing.
	a.review = reviewOff
	opened := a.want(open("eligible-1"), http.StatusCreated)
	id, version := idsOf(t, opened)
	want("unregistered, open", opened, false)
	a.review = reviewOn
	want("unregistered, retry", a.want(open("eligible-1"), http.StatusCreated), false)
	shown("unregistered", id, false)
	want("unregistered, refresh", a.want(a.refresh(aliceToken, "eligible-2", id, version), http.StatusCreated), false)
	shown("unregistered, refreshed", id, false)

	opened = a.want(open("eligible-3"), http.StatusCreated)
	id, version = idsOf(t, opened)
	want("registered, open", opened, true)
	shown("registered", id, true)
	want("registered, edit", a.want(a.edit(aliceToken, "eligible-4", id, "Why", 1), http.StatusOK), true)
	refreshed := a.want(a.refresh(aliceToken, "eligible-5", id, version), http.StatusCreated)
	want("registered, refresh", refreshed, true)
	shown("registered, refreshed", id, true)

	// Review has ended, so the third version isn't registered. Retries return the
	// versions from before.
	a.review = reviewOff
	_, second := idsOf(t, refreshed)
	refreshed = a.want(a.refresh(aliceToken, "eligible-6", id, second), http.StatusCreated)
	_, third := idsOf(t, refreshed)
	want("review ended, refresh", refreshed, false)
	shown("review ended", id, false)
	want("review ended, retry of open", a.want(open("eligible-3"), http.StatusCreated), true)
	want("review ended, retry of refresh", a.want(a.refresh(aliceToken, "eligible-5", id, version), http.StatusCreated), true)
	want("review ended, close", a.want(a.close(aliceToken, "eligible-7", id, third), http.StatusOK), false)

	a.review = reviewOn
	id, version = idsOf(t, a.want(open("eligible-8"), http.StatusCreated))
	want("registered, close", a.want(a.close(aliceToken, "eligible-9", id, version), http.StatusOK), true)
	shown("registered, closed", id, true)

	// A forge without the credential registers no version, but one that has it again
	// does.
	id, version = idsOf(t, a.want(open("eligible-10"), http.StatusCreated))
	a.forge = ""
	a.useKey(db, csrfKey)
	shown("no credential", id, true)
	refreshed = a.want(a.refresh(aliceToken, "eligible-11", id, version), http.StatusCreated)
	want("no credential, refresh", refreshed, false)
	a.forge = forgeCredential
	a.useKey(db, csrfKey)
	_, second = idsOf(t, refreshed)
	want("credential again, refresh", a.want(a.refresh(aliceToken, "eligible-12", id, second), http.StatusCreated), true)
	want("credential again, retry of refresh", a.want(a.refresh(aliceToken, "eligible-11", id, version), http.StatusCreated), false)
}

// Another pod starts the same request during the comparison, and its send gets no
// certain answer. This request then makes all nine calls to storage.
func TestHandlerRegisterRacesSameKey(t *testing.T) {
	eachRoute(t, func(t *testing.T, db *sql.DB, x route) {
		t.Helper()
		other, sent := newRegistering(t, db)
		other.branches = maps.Clone(x.a.branches)
		sent.answers = []http.HandlerFunc{refuse(http.StatusServiceUnavailable, client.CodeOutcomeUnknown)}
		first := x.post(aliceToken, "key-1")
		x.a.afterCompare = func() { other.want(first, http.StatusServiceUnavailable) }

		x.a.want(x.post(aliceToken, "key-1"), http.StatusCreated)
		sent.want("other pod", 0, 1)
		if calls := map[string]int{"caller": 1, "repo": 2, "active": 3, "compare": 1, "review": 1}; !maps.Equal(x.a.calls, calls) {
			t.Errorf("storage calls %v, want %v", x.a.calls, calls)
		}
		x.s.want("this pod", 1, 1)
		x.wantAttempts(t, db, "this pod", "published 2")
	})
}

// Without a marker both routes work as they do without the forge's credential. A
// retry returns that result even if storage registers by then.
func TestHandlerRegistersNothing(t *testing.T) {
	eachRoute(t, func(t *testing.T, db *sql.DB, x route) {
		t.Helper()
		x.a.review = reviewOff
		first := x.a.want(x.post(aliceToken, "key-1"), http.StatusCreated)
		x.s.want("null marker", 0, 0)
		x.wantAttempts(t, db, "null marker", "")

		x.a.review = reviewOn
		clear(x.a.branches)
		retry := x.a.want(x.post(secondLogin, "key-1"), http.StatusCreated)
		eligible, ok := retry["independent_review_eligible"].(bool)
		if !reflect.DeepEqual(retry, first) || !ok || eligible {
			t.Errorf("retry: got %v, want %v, which isn't eligible", retry, first)
		}
		x.s.want("retry", 0, 0)
		x.wantAttempts(t, db, "retry", "")
	})

	// Storage would refuse a version of a pull request that it doesn't know, so
	// the forge doesn't ask for the marker.
	db, _ := newDatabase(t)
	a, s := newRegistering(t, db)
	a.review = reviewOff
	id, version := a.openAlice("open")
	a.review = reviewOn
	clear(a.calls)
	a.want(a.refresh(aliceToken, "refresh", id, version), http.StatusCreated)
	if a.calls["review"] != 0 {
		t.Error("asked for the marker of an unregistered pull request")
	}
	s.want("unregistered pull request", 0, 0)
	wantRegistrations(t, db, 0)
}

// A comparison that doesn't say whether storage registers leaves the key free, and
// never opens or refreshes without registration.
func TestHandlerRegisterCompareFails(t *testing.T) {
	eachRoute(t, func(t *testing.T, db *sql.DB, x route) {
		t.Helper()
		for name, tt := range map[string]struct {
			change func(*api)
			status int
		}{
			"older storage":    {func(a *api) { a.review = nil }, http.StatusServiceUnavailable},
			"malformed marker": {func(a *api) { a.review = map[string]any{"marker": "x"} }, http.StatusServiceUnavailable},
			"busy":             {func(a *api) { a.answers["compare"] = refuse(http.StatusTooManyRequests, "") }, http.StatusTooManyRequests},
			"branch gone":      {func(a *api) { a.answers["compare"] = refuse(http.StatusNotFound, "") }, http.StatusUnprocessableEntity},
			"lost access":      {func(a *api) { a.afterCompare = func() { a.writers[aliceToken] = false } }, http.StatusForbidden},
		} {
			tt.change(x.a)
			x.a.want(x.post(aliceToken, "key-1"), tt.status)
			x.s.want(name, 0, 0)
			x.wantAttempts(t, db, name, "")
			x.wantUnseen(t, db)
			x.a.review, x.a.afterCompare, x.a.writers[aliceToken] = reviewOn, nil, true
			delete(x.a.answers, "compare")
		}
		x.a.want(x.post(aliceToken, "key-1"), http.StatusCreated)
	})
}

// After a lost reply, a pod without the credential neither publishes nor opens or
// refreshes without registration. One with it finds the registration, so it needs
// neither the branches nor the recorded login.
func TestHandlerRegisterLostReply(t *testing.T) {
	eachRoute(t, func(t *testing.T, db *sql.DB, x route) {
		t.Helper()
		source := x.a.branches[topic]
		x.s.answers = []http.HandlerFunc{x.s.commitLost}
		x.a.want(x.post(aliceToken, "key-1"), http.StatusServiceUnavailable)
		x.s.want("lost reply", 0, 1)
		x.wantAttempts(t, db, "lost reply", "pending 1")
		x.wantUnseen(t, db)

		x.a.forge = ""
		x.a.useKey(db, csrfKey)
		x.a.want(x.post(aliceToken, "key-1"), http.StatusServiceUnavailable)
		x.s.want("no credential", 0, 0)
		x.wantAttempts(t, db, "no credential", "pending 1")
		x.wantUnseen(t, db)

		// The branches are gone, and another login of the account finishes it.
		x.a.forge = forgeCredential
		x.a.useKey(db, csrfKey)
		clear(x.a.branches)
		clear(x.a.calls)
		got := x.a.want(x.post(secondLogin, "key-1"), http.StatusCreated)
		id, _ := idsOf(t, got)
		if pr := mustGet(t, db, id); pr.Version.SourceOID != source || pr.Version.Author.Subject != issuer+"alice" {
			t.Errorf("published %+v, want the commit %s and the first login", pr.Version, source)
		}
		if x.a.calls["compare"] != 0 {
			t.Errorf("%d comparisons for a retry, want none", x.a.calls["compare"])
		}
		x.s.want("retry", 1, 0)
		x.wantAttempts(t, db, "retry", "published 1")
	})
}

// Review ends after a lost reply. Storage refuses to look the registration up, so
// it stays pending, and no pod opens or refreshes without it.
func TestHandlerRegisterReviewEnded(t *testing.T) {
	eachRoute(t, func(t *testing.T, db *sql.DB, x route) {
		t.Helper()
		x.s.answers = []http.HandlerFunc{x.s.commitLost}
		x.a.want(x.post(aliceToken, "key-1"), http.StatusServiceUnavailable)
		x.s.want("lost reply", 0, 1)

		x.a.review = reviewOff
		for _, tok := range []string{aliceToken, secondLogin} {
			x.a.want(x.post(tok, "key-1"), http.StatusServiceUnavailable)
			x.s.want("review ended", 1, 0)
		}
		x.a.forge = ""
		x.a.useKey(db, csrfKey)
		x.a.want(x.post(aliceToken, "key-1"), http.StatusServiceUnavailable)
		x.s.want("no credential", 0, 0)
		x.wantAttempts(t, db, "review ended", "pending 1")
		x.wantUnseen(t, db)
	})
}

// The first send gets no certain answer and has registered nothing when the
// branches are deleted. Storage refuses the second one, but the attempt can't end,
// because the first can still commit for all that the forge knows.
func TestHandlerRegisterBranchesGone(t *testing.T) {
	eachRoute(t, func(t *testing.T, db *sql.DB, x route) {
		t.Helper()
		x.s.answers = []http.HandlerFunc{refuse(http.StatusServiceUnavailable, client.CodeOutcomeUnknown)}
		x.a.want(x.post(aliceToken, "key-1"), http.StatusServiceUnavailable)
		x.s.want("unknown outcome", 0, 1)

		clear(x.a.branches)
		x.a.want(x.post(secondLogin, "key-1"), http.StatusConflict)
		x.s.want("second login", 1, 0)
		x.a.want(x.post(aliceToken, "key-1"), http.StatusServiceUnavailable)
		x.s.want("first login", 1, 1)
		x.wantAttempts(t, db, "branches gone", "pending 1")
		x.wantUnseen(t, db)
	})
}

func TestHandlerRegisterRefused(t *testing.T) {
	eachRoute(t, func(t *testing.T, db *sql.DB, x route) {
		t.Helper()
		x.s.answers = []http.HandlerFunc{refuse(http.StatusConflict, client.CodeRegistrationRefused)}
		x.a.want(x.post(aliceToken, "key-1"), http.StatusConflict)
		x.s.want("refused", 0, 1)
		x.a.want(x.post(aliceToken, "key-1"), http.StatusConflict)
		x.s.want("same key", 0, 0)
		x.wantAttempts(t, db, "same key", "refused 0")
		x.wantUnseen(t, db)

		x.a.want(x.post(aliceToken, "key-2"), http.StatusCreated)
		x.s.want("new key", 0, 1)
		x.wantAttempts(t, db, "new key", "refused 0, published 1")
	})
}

// Storage registers the subject too, so a second login can't send what the first
// one started.
func TestHandlerRegisterOtherLogin(t *testing.T) {
	eachRoute(t, func(t *testing.T, db *sql.DB, x route) {
		t.Helper()
		x.s.answers = []http.HandlerFunc{refuse(http.StatusConflict, client.CodeRegistrationConflict)}
		x.a.want(x.post(aliceToken, "key-1"), http.StatusServiceUnavailable)
		x.s.want("conflict", 0, 1)
		const want = "another login of this account started the request, and only that login can finish it"
		if got := x.a.want(x.post(secondLogin, "key-1"), http.StatusConflict)["message"]; got != want {
			t.Errorf("second login: got %q, want %q", got, want)
		}
		x.s.want("second login", 0, 0)
		x.wantAttempts(t, db, "second login", "pending 0")
		x.wantUnseen(t, db)

		x.a.want(x.post(aliceToken, "key-1"), http.StatusCreated)
		x.s.want("first login", 0, 1)
	})
}

// The caller loses write access while storage registers. Nothing is published
// until they have it again, and then nothing is sent.
func TestHandlerRegisterLosesAccess(t *testing.T) {
	eachRoute(t, func(t *testing.T, db *sql.DB, x route) {
		t.Helper()
		setAccess := func(write bool) {
			x.a.mu.Lock()
			defer x.a.mu.Unlock()
			x.a.writers[aliceToken] = write
		}
		x.s.answers = []http.HandlerFunc{func(w http.ResponseWriter, r *http.Request) {
			setAccess(false)
			x.s.commit(w, r)
		}}
		x.a.want(x.post(aliceToken, "key-1"), http.StatusForbidden)
		x.s.want("lost access", 0, 1)
		x.wantAttempts(t, db, "lost access", "pending 1")
		x.wantUnseen(t, db)

		setAccess(true)
		x.a.want(x.post(aliceToken, "key-1"), http.StatusCreated)
		x.s.want("access again", 1, 0)
	})
}

// A close commits while storage registers a later version.
func TestHandlerRegisterSuperseded(t *testing.T) {
	db, _ := newDatabase(t)
	a, s := newRegistering(t, db)
	other := newAPI(t, db)
	id, version := a.openAlice("open")
	s.want("open", 0, 1)
	s.answers = []http.HandlerFunc{func(w http.ResponseWriter, r *http.Request) {
		other.want(other.close("mgt_alice", "close", id, version), http.StatusOK)
		s.commit(w, r)
	}}
	for range 2 {
		a.want(a.refresh(aliceToken, "refresh", id, version), http.StatusConflict)
	}
	s.want("refresh and retry", 0, 1)
	if got := mustGet(t, db, id); got.Version.ID != version || got.State != "closed" {
		t.Errorf("got %+v, want the closed pull request at version %s", got, version)
	}
}

// A close commits after storage answered with a conflict. The retries get 409
// without another request to register, also without the forge's credential.
func TestHandlerRegisterSupersededBeforeRetry(t *testing.T) {
	db, _ := newDatabase(t)
	a, s := newRegistering(t, db)
	id, version := a.openAlice("open")
	s.want("open", 0, 1)
	s.answers = []http.HandlerFunc{refuse(http.StatusConflict, client.CodeRegistrationConflict)}
	a.want(a.refresh(aliceToken, "refresh", id, version), http.StatusServiceUnavailable)
	s.want("conflict", 0, 1)

	a.want(a.close(aliceToken, "close", id, version), http.StatusOK)
	a.want(a.refresh(aliceToken, "refresh", id, version), http.StatusConflict)
	a.forge = ""
	a.useKey(db, csrfKey)
	a.want(a.refresh(aliceToken, "refresh", id, version), http.StatusConflict)
	s.want("retries", 0, 0)
	if got := mustGet(t, db, id); got.Version.ID != version || got.State != "closed" {
		t.Errorf("got %+v, want the closed pull request at version %s", got, version)
	}
}

// Two published openings keep a pending refresh from being sent or published. Once the
// pull request is closed, the answer is final, so every retry gets 409 and not 503.
func TestHandlerRegisterSupersededTwoOpenings(t *testing.T) {
	for name, tt := range map[string]struct {
		answer   func(*reviews) http.HandlerFunc
		attempts string
	}{
		"conflict": {
			func(*reviews) http.HandlerFunc {
				return refuse(http.StatusConflict, client.CodeRegistrationConflict)
			},
			"pending 0, published 0",
		},
		"lost answer": {func(s *reviews) http.HandlerFunc { return s.commitLost }, "pending 1, published 0"},
	} {
		t.Run(name, func(t *testing.T) {
			db, _ := newDatabase(t)
			a, s := newRegistering(t, db)
			id, version := a.openAlice("open")
			s.want("open", 0, 1)
			s.answers = []http.HandlerFunc{tt.answer(s)}
			a.want(a.refresh(aliceToken, "refresh", id, version), http.StatusServiceUnavailable)
			s.want("first try", 0, 1)

			retry := func(name string, status int) {
				t.Helper()
				for _, tok := range []string{aliceToken, secondLogin} {
					a.want(a.refresh(tok, "refresh", id, version), status)
				}
				s.want(name, 0, 0)
				route{before: version}.wantAttempts(t, db, name, tt.attempts)
				wantVersions(t, db, 1)
			}
			addOpening(t, db, version)
			retry("open", http.StatusServiceUnavailable)

			a.want(a.close(aliceToken, "close", id, version), http.StatusOK)
			retry("closed", http.StatusConflict)
			exec(t, db, `UPDATE margit_collaboration.pull_request_registrations SET marker = $1`, marker)
			retry("closed, same marker", http.StatusConflict)
			if got := mustGet(t, db, id); got.Version.ID != version || got.State != "closed" {
				t.Errorf("got %+v, want the closed pull request at version %s", got, version)
			}
		})
	}
}

// A pod with only the documented grants and without the forge's credential gives
// the same final answers as the pod that registers, and changes no registration.
func TestHandlerRegisterOutcomeWithDocumentedGrants(t *testing.T) {
	db, cfg := newDatabase(t)
	owner, s := newRegistering(t, db)
	pod := newAPI(t, documentedRole(t, db, cfg))
	const (
		refused    = "storage refused to register the version, so a new request needs a new Idempotency-Key"
		superseded = "the pull request was closed, merged or refreshed before the new version was published"
		reused     = "the Idempotency-Key was used for another request"
	)
	refusal := refuse(http.StatusConflict, client.CodeRegistrationRefused)
	conflict := refuse(http.StatusConflict, client.CodeRegistrationConflict)

	registrations := func() string {
		t.Helper()
		var got string
		if err := db.QueryRowContext(t.Context(), `
SELECT coalesce(string_agg(r::text, ', ' ORDER BY version_id), '')
FROM margit_collaboration.pull_request_registrations r`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	// retry sends the request to the restricted pod twice. message is "" for a 503.
	retry := func(t *testing.T, r func(a *api, tok string) *http.Request, message string) {
		t.Helper()
		before := registrations()
		for range 2 {
			if message == "" {
				pod.want(r(pod, "mgt_alice"), http.StatusServiceUnavailable)
			} else if got := pod.want(r(pod, "mgt_alice"), http.StatusConflict); got["message"] != message {
				t.Errorf("restricted pod: got %v, want %q", got["message"], message)
			}
		}
		if after := registrations(); after != before {
			t.Errorf("the retries changed the registrations from %s to %s", before, after)
		}
		if message == "" {
			return
		}
		if got := owner.want(r(owner, aliceToken), http.StatusConflict); got["message"] != message {
			t.Errorf("registering pod: got %v, want %q", got["message"], message)
		}
	}

	for name, tt := range map[string]struct {
		answer  http.HandlerFunc
		status  int
		message string
	}{
		"open refused":            {refusal, http.StatusConflict, refused},
		"open pending":            {conflict, http.StatusServiceUnavailable, ""},
		"open with a lost answer": {s.commitLost, http.StatusServiceUnavailable, ""},
	} {
		t.Run(name, func(t *testing.T) {
			open := func(a *api, tok string) *http.Request {
				r := a.request(tok, pullsPath, openBody)
				r.Header.Set("Idempotency-Key", strings.ReplaceAll(name, " ", "-"))
				return r
			}
			s.answers = []http.HandlerFunc{tt.answer}
			owner.want(open(owner, aliceToken), tt.status)
			s.want("first try", 0, 1)
			retry(t, open, tt.message)
			s.want("retries", 0, 0)
		})
	}

	closePull := func(t *testing.T, id, version string) {
		t.Helper()
		if _, err := pulls.Close(t.Context(), db, pulls.CloseRequest{
			Version: pulls.VersionRef{RepositoryID: repo, PullRequestID: id, VersionID: version},
			Closer:  pulls.Actor{AccountID: alice, Subject: issuer + "alice"}, IdempotencyKey: "close-" + id,
		}); err != nil {
			t.Errorf("close: %v", err)
		}
	}
	refreshPull := func(t *testing.T, id, version string) {
		t.Helper()
		r := request()
		if _, err := pulls.Refresh(t.Context(), db, pulls.RefreshRequest{
			Version: pulls.VersionRef{RepositoryID: repo, PullRequestID: id, VersionID: version},
			Author:  r.Opener, IdempotencyKey: "other-" + id,
			SourceOID: r.SourceOID, TargetOID: r.TargetOID, MergeBaseOID: r.MergeBaseOID,
		}); err != nil {
			t.Errorf("refresh: %v", err)
		}
	}
	for name, tt := range map[string]struct {
		answer http.HandlerFunc

		// change commits after the first try, or before storage answers it if during
		// is set.
		change func(t *testing.T, id, version string)
		during bool

		// status and state are those after the first try.
		status  int
		state   string
		lookups int // of the registering pod's retry
		message string
	}{
		"refused":                       {refusal, nil, false, http.StatusConflict, "refused", 0, refused},
		"refused and then closed":       {refusal, closePull, false, http.StatusConflict, "refused", 0, refused},
		"superseded by a close":         {s.commit, closePull, true, http.StatusConflict, "superseded", 0, superseded},
		"superseded by a refresh":       {s.commit, refreshPull, true, http.StatusConflict, "superseded", 0, superseded},
		"conflict during a close":       {conflict, closePull, true, http.StatusConflict, "pending", 0, superseded},
		"conflict during a refresh":     {conflict, refreshPull, true, http.StatusConflict, "pending", 0, superseded},
		"lost answer during a close":    {s.commitLost, closePull, true, http.StatusConflict, "pending", 1, superseded},
		"pending and then closed":       {conflict, closePull, false, http.StatusServiceUnavailable, "pending", 0, superseded},
		"pending and then refreshed":    {conflict, refreshPull, false, http.StatusServiceUnavailable, "pending", 0, superseded},
		"lost answer and then closed":   {s.commitLost, closePull, false, http.StatusServiceUnavailable, "pending", 1, superseded},
		"pending":                       {conflict, nil, false, http.StatusServiceUnavailable, "pending", 0, ""},
		"lost answer, not yet resolved": {s.commitLost, nil, false, http.StatusServiceUnavailable, "pending", 0, ""},
	} {
		t.Run(name, func(t *testing.T) {
			key := strings.ReplaceAll(name, " ", "-")
			id, version := owner.openAlice(key + "-open")
			s.want("open", 0, 1)
			s.answers = []http.HandlerFunc{func(w http.ResponseWriter, r *http.Request) {
				if tt.during {
					tt.change(t, id, version)
				}
				tt.answer(w, r)
			}}
			owner.want(owner.refresh(aliceToken, key, id, version), tt.status)
			s.want("first try", 0, 1)
			var state string
			if err := db.QueryRowContext(t.Context(), `
SELECT state FROM margit_collaboration.pull_request_registrations
WHERE pull_request_id = $1 AND expected_version_id = $2`, id, version).Scan(&state); err != nil || state != tt.state {
				t.Fatalf("first try: the registration is %q, %v, want %q", state, err, tt.state)
			}
			if tt.change != nil && !tt.during {
				tt.change(t, id, version)
			}

			retry(t, func(a *api, tok string) *http.Request { return a.refresh(tok, key, id, version) }, tt.message)
			s.want("retries", tt.lookups, 0)

			// Another request under the key learns nothing about the registration.
			if got := pod.want(pod.refresh("mgt_alice", key, id, repo), http.StatusConflict); got["message"] != reused {
				t.Errorf("another request: got %v, want %q", got["message"], reused)
			}
		})
	}
}

// registeringRole is documentedRole with the documented grants to register.
func registeringRole(t *testing.T, db *sql.DB, cfg *pgx.ConnConfig) *sql.DB {
	t.Helper()
	serve := documentedRole(t, db, cfg)
	grantDocumented(t, db, serve, "GRANT INSERT (created_at) ON ")
	return serve
}

// grantDocumented runs the transaction in docs/deployment.md that begins with start
// as db, for the role of serve.
func grantDocumented(t *testing.T, db, serve *sql.DB, start string) {
	t.Helper()
	exec(t, db, documentedFor(t, serve, "BEGIN;\n"+start))
}

// documentedFor returns the SQL block in docs/how-to/deploy-forge.md that begins with start,
// for the role of serve. A block in a list is indented there.
func documentedFor(t *testing.T, serve *sql.DB, start string) string {
	t.Helper()
	var role string
	if err := serve.QueryRowContext(t.Context(), `SELECT current_user`).Scan(&role); err != nil {
		t.Fatal(err)
	}
	doc, err := os.ReadFile("../../../docs/how-to/deploy-forge.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, indent := range []string{"", "  ", "   "} {
		_, block, _ := strings.Cut(string(doc), indent+"```sql\n"+indent+strings.ReplaceAll(start, "\n", "\n"+indent))
		if block, _, ok := strings.Cut(block, "```\n"); ok {
			return strings.ReplaceAll(start+block, "forge_serve", role)
		}
	}
	t.Fatalf("docs/how-to/deploy-forge.md has no block that begins with %q", start)
	return ""
}

// Without INSERT, nothing is recorded under the key, so a pod without the
// credential opens the pull request unregistered. Without UPDATE, the registration
// is pending before the first send, and the same retry opens nothing.
func TestHandlerRegisterMissingGrants(t *testing.T) {
	for _, tt := range []struct {
		privilege, recorded string
		retry               int
	}{
		{"INSERT", "0 0", http.StatusCreated},
		{"UPDATE", "1 1", http.StatusServiceUnavailable},
	} {
		t.Run(tt.privilege, func(t *testing.T) {
			db, cfg := newDatabase(t)
			serve := registeringRole(t, db, cfg)
			var role string
			if err := serve.QueryRowContext(t.Context(), `SELECT current_user`).Scan(&role); err != nil {
				t.Fatal(err)
			}
			exec(t, db, "REVOKE "+tt.privilege+" ON margit_collaboration.pull_request_registrations FROM "+role)

			open := func(a *api, tok string, status int) map[string]any {
				t.Helper()
				r := a.request(tok, pullsPath, openBody)
				r.Header.Set("Idempotency-Key", "open")
				return a.want(r, status)
			}
			a, s := newRegistering(t, serve)
			open(a, aliceToken, http.StatusServiceUnavailable)
			s.want("without the grant", 0, 0)
			wantRows(t, db, 0)
			var recorded string
			if err := db.QueryRowContext(t.Context(), `
SELECT (SELECT count(*) FROM margit_collaboration.idempotency_keys) || ' ' ||
	(SELECT count(*) FROM margit_collaboration.pull_request_registrations WHERE state = 'pending')`).Scan(&recorded); err != nil {
				t.Fatal(err)
			}
			if recorded != tt.recorded {
				t.Errorf("%q keys and pending registrations, want %q", recorded, tt.recorded)
			}

			pod := newAPI(t, serve)
			got := open(pod, "mgt_alice", tt.retry)
			if tt.retry == http.StatusCreated {
				pod.wantEligible("retry without the credential", got, false)
			} else {
				wantRows(t, db, 0)
			}
		})
	}
}

// The documented grants are enough for every outcome of a registration, and the
// role can't change what one names or insert a published one.
func TestHandlerRegistersWithDocumentedGrants(t *testing.T) {
	db, cfg := newDatabase(t)
	serve := registeringRole(t, db, cfg)
	a, s := newRegistering(t, serve)
	id, first := a.openAlice("open")
	s.want("open", 0, 1)
	a.wantShown("open", id, true)

	a.move()
	refresh := func(key string, status int) map[string]any {
		t.Helper()
		return a.want(a.refresh(aliceToken, key, id, first), status)
	}
	s.answers = []http.HandlerFunc{refuse(http.StatusConflict, client.CodeRegistrationRefused)}
	refresh("refused", http.StatusConflict)
	s.want("refused", 0, 1)
	s.answers = []http.HandlerFunc{refuse(http.StatusConflict, client.CodeRegistrationConflict), s.commitLost}
	refresh("refresh", http.StatusServiceUnavailable)
	refresh("refresh", http.StatusServiceUnavailable)
	refreshed := refresh("refresh", http.StatusCreated)
	s.want("conflict, lost reply and retry", 1, 2)
	a.wantEligible("refresh", refreshed, true)
	_, second := idsOf(t, refreshed)

	other := newAPI(t, serve)
	s.answers = []http.HandlerFunc{func(w http.ResponseWriter, r *http.Request) {
		other.want(other.close("mgt_alice", "close", id, second), http.StatusOK)
		s.commit(w, r)
	}}
	a.want(a.refresh(aliceToken, "superseded", id, second), http.StatusConflict)
	s.want("superseded", 0, 1)

	var states string
	if err := db.QueryRowContext(t.Context(), `
SELECT string_agg(state || ' ' || unresolved_sends, ', ' ORDER BY state, unresolved_sends)
FROM margit_collaboration.pull_request_registrations`).Scan(&states); err != nil {
		t.Fatal(err)
	}
	if want := "published 1, published 1, refused 0, superseded 1"; states != want {
		t.Errorf("the registrations are %q, want %q", states, want)
	}

	const registrations = "margit_collaboration.pull_request_registrations"
	denied := map[string]string{
		"insert a state":              `INSERT INTO ` + registrations + ` (state) VALUES ('published')`,
		"insert sends":                `INSERT INTO ` + registrations + ` (unresolved_sends) VALUES (1)`,
		"insert a time":               `INSERT INTO ` + registrations + ` (created_at) VALUES (now())`,
		"delete a registration":       `DELETE FROM ` + registrations,
		"truncate the registrations":  `TRUNCATE ` + registrations,
		"insert a closed state":       `INSERT INTO margit_collaboration.pull_requests (state) VALUES ('closed')`,
		"change the time of a pull":   `UPDATE margit_collaboration.pull_requests SET created_at = now()`,
		"change the opener":           `UPDATE margit_collaboration.pull_requests SET opener_subject = opener_subject`,
		"read a repository name":      `SELECT org, repo FROM margit_collaboration.pull_requests`,
		"insert an automatic request": `INSERT INTO margit_collaboration.automatic_version_requests (version_id) VALUES ('x')`,
		"insert an automatic version": `INSERT INTO margit_collaboration.pull_request_versions (automatic_source_seq) VALUES (2)`,
		"change a version":            `UPDATE margit_collaboration.pull_request_versions SET source_oid = target_oid`,
		"change a key's registration": `UPDATE margit_collaboration.idempotency_keys SET registration_version_id = NULL`,
		"change a key's version":      `UPDATE margit_collaboration.idempotency_keys SET version_id = NULL`,
		"delete a key":                `DELETE FROM margit_collaboration.idempotency_keys`,
	}
	for _, column := range []string{
		"repository_id", "pull_request_id", "version_id", "expected_version_id", "marker", "author_account_id", "author_subject",
		"source_ref", "target_ref", "source_oid", "target_oid", "merge_base_oid", "created_at",
	} {
		denied["change "+column] = `UPDATE ` + registrations + ` SET ` + column + ` = ` + column
	}
	for name, query := range denied {
		_, err := serve.ExecContext(t.Context(), query)
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != "42501" {
			t.Errorf("%s: got %v, want insufficient_privilege", name, err)
		}
	}
}
