package pulls_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/pkg/client"
)

const sessionPath = "/-/sessions/"

var sessionDigest = strings.Repeat("A", 43)

// visitor is a browser session with its read token.
type visitor struct{ id, token string }

// The first two are of one login, and the third is of another login of the account.
var (
	aliceSession  = visitor{"01JS0000000000000000000001", "mgt_yA"}
	aliceSignedIn = visitor{"01JS0000000000000000000002", "mgt_yQ"}
	aliceCLI      = visitor{"01JS0000000000000000000003", "mgt_yg"}
)

// posting is a route for the web UI. Only before of the embedded route is set
// besides its storage.
type posting struct {
	route
	db       *sql.DB
	sessions *client.Sessions

	// send makes the same request each time, except for the session and the key.
	send func(v visitor, key string) (id string, err error)
}

// newPosting is newRegistering with storage's session routes. Storage refuses to
// register with the read token of a session.
func newPosting(t *testing.T, db *sql.DB) posting {
	t.Helper()
	a, s := newRegistering(t, db)
	tokens := map[string]string{}
	for v, like := range map[visitor]string{aliceSession: "mgt_alice", aliceSignedIn: "mgt_alice", aliceCLI: "mgt_alice-cli"} {
		a.callers[v.token], a.writers[v.token], tokens[v.id] = a.callers[like], true, v.token
	}
	a.registrations = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && strings.HasPrefix(r.Header.Get("Authorization"), "Bearer mgt_y") {
			t.Errorf("%s %s: sent with a read token", r.Method, r.URL.Path)
		}
		s.ServeHTTP(w, r)
	})
	a.sessions = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		var in struct {
			ID            string `json:"id"`
			Digest        string `json:"digest"`
			Repo          string `json:"repo"`
			AccountID     string `json:"account_id"`
			PullRequestID string `json:"pull_request_id"`
		}
		if err := json.Unmarshal(b, &in); err != nil {
			t.Errorf("%s: %v", r.URL.Path, err)
		}
		tok := tokens[in.ID]
		if r.Header.Get("Authorization") != "Bearer "+secret || tok == "" || in.Digest != sessionDigest {
			t.Errorf("%s: wrong session or session secret", r.URL.Path)
		}
		route := strings.TrimPrefix(r.URL.Path, sessionPath)
		a.mu.Lock()
		a.calls[route]++
		answer, writes, id, account := a.answers[route], a.writers[tok], a.repos[in.Repo], a.callers[tok]["account_id"]
		a.mu.Unlock()

		path := reviewPath
		switch route {
		case "write-access":
			switch {
			case answer != nil:
				answer(w, r)
			case !writes:
				refuse(http.StatusForbidden, client.CodeWriteDenied)(w, r)
			default:
				reply(w, http.StatusOK, map[string]string{"repository_id": id})
			}
			return
		case "register-version":
			path += "/" + in.PullRequestID + "/versions"
		case "register-pull-request":
		default:
			t.Errorf("unexpected request to %s", r.URL.Path)
		}
		if in.AccountID != account {
			t.Errorf("%s: for account %s, want %v", r.URL.Path, in.AccountID, account)
		}

		// The rest is that of the token routes.
		r = r.Clone(r.Context())
		r.URL.Path, r.Body = path, io.NopCloser(bytes.NewReader(b))
		r.Header.Set("Authorization", "Bearer "+tok)
		s.ServeHTTP(w, r)
	})
	return posting{route: route{a: a, s: s}, db: db, sessions: client.NewSessions(a.srv.URL, secret, a.srv.Client())}
}

func confirmed(string, string) error { return nil }

func (x posting) open(v visitor, p pulls.OpenPost) (string, error) {
	p.Org, p.Repo, p.Sessions, p.SessionID, p.SessionDigest = "acme", "app", x.sessions, v.id, sessionDigest
	return pulls.PostOpen(x.a.t.Context(), x.db, x.a.client.WithToken(v.token), x.a.forge, p)
}

func (x posting) refresh(v visitor, p pulls.RefreshPost) (string, error) {
	return x.refreshWithin(x.a.t.Context(), v, p)
}

func (x posting) refreshWithin(ctx context.Context, v visitor, p pulls.RefreshPost) (string, error) {
	p.Org, p.Repo, p.Sessions, p.SessionID, p.SessionDigest = "acme", "app", x.sessions, v.id, sessionDigest
	p.Moved = x.a.askMoved()
	err := pulls.PostRefresh(ctx, x.db, x.a.client.WithToken(v.token), x.a.forge, p)
	if err != nil {
		return "", err
	}
	return p.PullRequestID, nil
}

func openPost(key string) pulls.OpenPost {
	return pulls.OpenPost{IdempotencyKey: key, Title: "Add search", Description: "Why", SourceRef: topic, TargetRef: main, Confirm: confirmed}
}

func refreshPost(id, version, key string) pulls.RefreshPost {
	return pulls.RefreshPost{PullRequestID: id, VersionID: version, IdempotencyKey: key, Confirm: confirmed}
}

// eachPosting is eachRoute for the web UI.
func eachPosting(t *testing.T, f func(t *testing.T, x posting)) {
	t.Helper()
	t.Run("open", func(t *testing.T) {
		db, _ := newDatabase(t)
		x := newPosting(t, db)
		x.send = func(v visitor, key string) (string, error) { return x.open(v, openPost(key)) }
		f(t, x)
	})
	t.Run("refresh", func(t *testing.T) {
		db, _ := newDatabase(t)
		x := newPosting(t, db)
		id, version := x.a.openAlice("setup")
		x.s.want("setup", 0, 1)
		x.a.move()
		clear(x.a.calls)
		x.before = version
		x.send = func(v visitor, key string) (string, error) { return x.refresh(v, refreshPost(id, version, key)) }
		f(t, x)
	})
}

func (x posting) must(t *testing.T, v visitor, key string) (id string) {
	t.Helper()
	id, err := x.send(v, key)
	if err != nil || id == "" {
		t.Fatalf("got %q, %v, want a pull request", id, err)
	}
	return id
}

// fails sends key-1, and checks the status and that the error wraps reason and no
// other one.
func (x posting) fails(t *testing.T, v visitor, status int, reason error) {
	t.Helper()
	id, err := x.send(v, "key-1")
	wantNothingShown(t, id != "", err, status)
	for _, e := range []error{pulls.ErrNotPending, pulls.ErrOtherLogin, pulls.ErrUnregistrable, pulls.ErrUnchanged, pulls.ErrRebaseNeeded, pulls.ErrIntegrated, pulls.ErrMerging} {
		if errors.Is(err, e) != (e == reason) { //nolint:errorlint // reason is one of the listed values or nil.
			t.Errorf("got %v, want the reason %v", err, reason)
		}
	}
}

func TestPostRegisters(t *testing.T) {
	eachPosting(t, func(t *testing.T, x posting) {
		t.Helper()
		setRepositoryName(t, x.db, nil, nil)
		id := x.must(t, aliceSession, "key-1")
		if got := repositoryName(t, x.db, id); got != "acme/app" {
			t.Errorf("repository name %q, want acme/app", got)
		}
		send := "register-pull-request"
		if x.before != "" {
			send = "register-version"
		}
		if calls := map[string]int{"caller": 1, "repo": 2, "write-access": 3, "compare": 1, "review": 1, send: 1}; !maps.Equal(x.a.calls, calls) {
			t.Errorf("storage calls %v, want %v", x.a.calls, calls)
		}
		x.s.want("first try", 0, 1)
		x.wantAttempts(t, x.db, "first try", "published 1")
		pr := mustGet(t, x.db, id)
		if reg := x.s.versions[pr.Version.ID]; !pr.Registered || pr.Version.ID == x.before ||
			reg.AuthorSubject != issuer+"alice" || reg.SourceOid != pr.Version.SourceOID {
			t.Errorf("storage registered %+v, and the forge shows %+v", reg, pr)
		}
		if x.before == "" && (pr.Title != "Add search" || pr.Description != "Why") {
			t.Errorf("got the title %q and the description %q", pr.Title, pr.Description)
		}

		// The branches are gone, and the visitor signed in with another login.
		clear(x.a.branches)
		if got := x.must(t, aliceCLI, "key-1"); got != id {
			t.Errorf("retry: got %s, want %s", got, id)
		}
		x.s.want("retry", 0, 0)
	})
}

// No answer to the send tells what became of the registration, so it isn't the
// answer to the visitor. A retry from a new session of the login asks for the
// registration first.
func TestPostRegisterUnknown(t *testing.T) {
	for name, tt := range map[string]struct {
		answer func(*reviews) http.HandlerFunc
		sends  int // of the retry
		after  string
	}{
		"lost reply":    {func(s *reviews) http.HandlerFunc { return s.commitLost }, 0, "published 1"},
		"unknown":       {func(*reviews) http.HandlerFunc { return refuse(503, client.CodeOutcomeUnknown) }, 1, "published 2"},
		"session ended": {func(*reviews) http.HandlerFunc { return refuse(401, "") }, 1, "published 2"},
		"write denied":  {func(*reviews) http.HandlerFunc { return refuse(403, client.CodeWriteDenied) }, 1, "published 2"},
		"older storage": {func(*reviews) http.HandlerFunc { return refuse(404, "") }, 1, "published 2"},
	} {
		t.Run(name, func(t *testing.T) {
			eachPosting(t, func(t *testing.T, x posting) {
				t.Helper()
				x.s.answers = []http.HandlerFunc{tt.answer(x.s)}
				x.fails(t, aliceSession, http.StatusServiceUnavailable, nil)
				x.s.want("first try", 0, 1)
				x.wantAttempts(t, x.db, "first try", "pending 1")
				x.wantUnseen(t, x.db)

				// Storage finds a registration without its branches, but makes none.
				if tt.sends == 0 {
					clear(x.a.branches)
				}
				x.must(t, aliceSignedIn, "key-1")
				x.s.want("retry", 1, tt.sends)
				x.wantAttempts(t, x.db, "retry", tt.after)
			})
		})
	}
}

// Storage refuses the retry of an unknown outcome. That doesn't tell what became
// of the first send, so the registration stays pending.
func TestPostRegisterUnknownThenRefused(t *testing.T) {
	unknown := func(*reviews) http.HandlerFunc { return refuse(503, client.CodeOutcomeUnknown) }
	branchesGone := func(x posting) {
		clear(x.a.branches)
		x.s.answers = []http.HandlerFunc{refuse(http.StatusConflict, client.CodeRegistrationRefused)}
	}

	// Storage then answers no lookup, whether it has the registration or not. Only
	// lookups go through registrations, because sends use the session routes.
	reviewEnded := func(x posting) {
		x.a.review = reviewOff
		x.a.registrations = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			x.s.ServeHTTP(httptest.NewRecorder(), r) // Counts the lookup.
			refuse(http.StatusConflict, "")(w, r)
		})
	}
	for name, tt := range map[string]struct {
		answer func(*reviews) http.HandlerFunc
		change func(posting)
		sends  int // of the retry
	}{
		"branches gone":            {unknown, branchesGone, 1},
		"review ended":             {unknown, reviewEnded, 0},
		"review ended, registered": {func(s *reviews) http.HandlerFunc { return s.commitLost }, reviewEnded, 0},
	} {
		t.Run(name, func(t *testing.T) {
			eachPosting(t, func(t *testing.T, x posting) {
				t.Helper()
				x.s.answers = []http.HandlerFunc{tt.answer(x.s)}
				x.fails(t, aliceSession, http.StatusServiceUnavailable, nil)
				x.s.want("first try", 0, 1)

				tt.change(x)
				x.fails(t, aliceSignedIn, http.StatusServiceUnavailable, nil)
				x.s.want("retry", 1, tt.sends)
				x.wantAttempts(t, x.db, "retry", "pending 1")
				x.wantUnseen(t, x.db)
			})
		})
	}
}

func TestPostRegisterRefused(t *testing.T) {
	eachPosting(t, func(t *testing.T, x posting) {
		t.Helper()
		x.s.answers = []http.HandlerFunc{refuse(http.StatusConflict, client.CodeManifestTooLarge)}
		x.fails(t, aliceSession, http.StatusConflict, pulls.ErrNotPending)
		x.s.want("refused", 0, 1)
		x.fails(t, aliceSession, http.StatusConflict, pulls.ErrNotPending)
		x.s.want("same key", 0, 0)
		x.wantUnseen(t, x.db)
		x.must(t, aliceSession, "key-2")
		x.wantAttempts(t, x.db, "new key", "refused 0, published 1")
	})
}

// After an unknown outcome, a refusal keeps the key, because the first send can
// still commit.
func TestPostRegisterRefusedAfterUnknown(t *testing.T) {
	eachPosting(t, func(t *testing.T, x posting) {
		t.Helper()
		x.s.answers = []http.HandlerFunc{
			refuse(http.StatusServiceUnavailable, client.CodeOutcomeUnknown),
			refuse(http.StatusConflict, client.CodeManifestTooLarge),
		}
		x.fails(t, aliceSession, http.StatusServiceUnavailable, nil)
		x.fails(t, aliceSession, http.StatusServiceUnavailable, nil)
		x.s.want("refused", 1, 2)
		x.wantAttempts(t, x.db, "refused", "pending 1")
	})
}

func TestPostRegisterOtherLogin(t *testing.T) {
	eachPosting(t, func(t *testing.T, x posting) {
		t.Helper()
		x.s.answers = []http.HandlerFunc{refuse(http.StatusConflict, client.CodeRegistrationConflict)}
		x.fails(t, aliceSession, http.StatusServiceUnavailable, nil)
		x.fails(t, aliceCLI, http.StatusConflict, pulls.ErrOtherLogin)
		x.s.want("another login", 0, 1)
		x.wantAttempts(t, x.db, "another login", "pending 0")
		x.must(t, aliceSignedIn, "key-1")
	})
}

// The visitor loses write access while storage registers.
func TestPostRegisterLosesAccess(t *testing.T) {
	eachPosting(t, func(t *testing.T, x posting) {
		t.Helper()
		setAccess := func(write bool) {
			x.a.mu.Lock()
			defer x.a.mu.Unlock()
			x.a.writers[aliceSession.token] = write
		}
		x.s.answers = []http.HandlerFunc{func(w http.ResponseWriter, r *http.Request) {
			setAccess(false)
			x.s.commit(w, r)
		}}
		x.fails(t, aliceSession, http.StatusForbidden, nil)
		x.wantAttempts(t, x.db, "lost access", "pending 1")
		x.wantUnseen(t, x.db)
		x.s.want("lost access", 0, 1)

		// Without access, a retry learns nothing.
		x.fails(t, aliceSession, http.StatusForbidden, nil)
		x.s.want("still without access", 0, 0)

		setAccess(true)
		x.must(t, aliceSession, "key-1")
		x.s.want("access again", 1, 0)
	})
}

// The web UI never opens or refreshes without registration, where the API does.
func TestPostUnregistrable(t *testing.T) {
	eachPosting(t, func(t *testing.T, x posting) {
		t.Helper()
		x.a.review = reviewOff
		x.fails(t, aliceSession, http.StatusUnprocessableEntity, pulls.ErrUnregistrable)
		x.a.review, x.a.forge = reviewOn, ""
		x.fails(t, aliceSession, http.StatusUnprocessableEntity, pulls.ErrUnregistrable)
		x.wantAttempts(t, x.db, "unregistrable", "")
		x.wantUnseen(t, x.db)

		x.a.afterCompare = func() { x.a.writers[aliceSession.token] = false }
		x.fails(t, aliceSession, http.StatusForbidden, nil)
		x.a.afterCompare, x.a.writers[aliceSession.token] = nil, true

		// The key is still free.
		x.a.forge = forgeCredential
		x.must(t, aliceSession, "key-1")
	})

	// Storage refuses a later version of a pull request that it doesn't know.
	db, _ := newDatabase(t)
	x := newPosting(t, db)
	x.a.review = reviewOff
	id, version := x.a.openAlice("open")
	x.a.review = reviewOn
	x.send = func(v visitor, key string) (string, error) { return x.refresh(v, refreshPost(id, version, key)) }
	x.fails(t, aliceSession, http.StatusUnprocessableEntity, pulls.ErrUnregistrable)
	x.s.want("unregistered pull request", 0, 0)
	wantVersions(t, db, 1)
}

// newUnmoved is the refresh of eachPosting before the branches move.
func newUnmoved(t *testing.T) (x posting, id string) {
	t.Helper()
	db, _ := newDatabase(t)
	x = newPosting(t, db)
	id, x.before = x.a.openAlice("setup")
	x.s.want("setup", 0, 1)
	clear(x.a.calls)
	x.send = func(v visitor, key string) (string, error) { return x.refresh(v, refreshPost(id, x.before, key)) }
	return x, id
}

// The web UI records the same commits only once, where the API does it again.
func TestPostRefreshUnchanged(t *testing.T) {
	x, id := newUnmoved(t)
	x.fails(t, aliceSession, http.StatusUnprocessableEntity, pulls.ErrUnchanged)
	if x.a.calls["compare"] != 1 || x.a.calls["refs"] != 0 {
		t.Errorf("storage calls %v, want one comparison and no list of branches", x.a.calls)
	}
	x.s.want("unchanged", 0, 0)
	x.wantAttempts(t, x.db, "unchanged", "")
	x.wantUnseen(t, x.db)

	// The key is still free. After a lost reply, the branch moves back.
	recorded := x.a.branches[topic]
	x.a.branches[topic] = strings.Repeat("4", 40)
	x.s.answers = []http.HandlerFunc{x.s.commitLost}
	x.fails(t, aliceSession, http.StatusServiceUnavailable, nil)
	x.a.branches[topic] = recorded
	x.must(t, aliceSignedIn, "key-1")
	x.must(t, aliceSession, "key-1")
	pr := mustGet(t, x.db, id)
	if pr.Version.SourceOID != strings.Repeat("4", 40) {
		t.Errorf("got the source %s, want the one of the first request", pr.Version.SourceOID)
	}
	wantVersions(t, x.db, 2)

	x.a.branches[topic] = pr.Version.SourceOID
	x.a.want(x.a.refresh(aliceToken, "api", id, pr.Version.ID), http.StatusCreated)
	wantVersions(t, x.db, 3)
}

// The page offers a refresh exactly where the form is accepted, because the form checks
// the same rule again.
func TestPostRefreshMovement(t *testing.T) {
	moved, other := strings.Repeat("4", 40), strings.Repeat("5", 40)
	tooLarge := func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(bytes.Repeat([]byte(" "), 16<<20+1)) }
	for name, tt := range map[string]struct {
		change func(a *api, source, target string)
		status int // 0 if the form adds a version
		reason error
	}{
		"unmoved":                 {func(*api, string, string) {}, 422, pulls.ErrUnchanged},
		"source moved, ahead":     {func(a *api, _, target string) { a.branches[topic], a.base = moved, target }, 0, nil},
		"source moved, diverged":  {func(a *api, _, _ string) { a.branches[topic] = moved }, 0, nil},
		"source moved, contained": {func(a *api, _, _ string) { a.branches[topic], a.base = moved, moved }, 422, pulls.ErrIntegrated},
		"target moved, ahead":     {func(a *api, _, _ string) { a.branches[main], a.base = other, other }, 0, nil},
		"target moved, diverged":  {func(a *api, _, _ string) { a.branches[main] = other }, 422, pulls.ErrRebaseNeeded},
		"target moved, contained": {func(a *api, source, _ string) { a.branches[main], a.base = other, source }, 422, pulls.ErrIntegrated},
		"both moved, diverged":    {func(a *api, _, _ string) { a.branches[topic], a.branches[main] = moved, other }, 0, nil},
		"source gone":             {func(a *api, _, _ string) { delete(a.branches, topic) }, 422, nil},
		"target gone":             {func(a *api, _, _ string) { delete(a.branches, main) }, 422, nil},
		"no merge base": {func(a *api, _, _ string) {
			a.branches[topic], a.answers["compare"] = moved, refuse(http.StatusNotFound, "")
		}, 422, nil},
		"too large":          {func(a *api, _, _ string) { a.branches[topic], a.answers["compare"] = moved, tooLarge }, 422, nil},
		"comparison fails":   {func(a *api, _, _ string) { a.branches[topic], a.answers["compare"] = moved, refuse(500, "") }, 503, nil},
		"comparison damaged": {func(a *api, _, _ string) { a.branches[topic], a.base = moved, strings.Repeat("0", 40) }, 503, nil},
	} {
		t.Run(name, func(t *testing.T) {
			x, id := newUnmoved(t)
			tt.change(x.a, x.a.branches[topic], x.a.branches[main])
			v, err := x.a.readPull(t.Context(), x.db, id)
			if err != nil || v.Refreshable != (tt.status == 0) {
				t.Errorf("the page has refreshable %v, %v, want %v", v.Refreshable, err, tt.status == 0)
			}
			if tt.status == 0 {
				x.must(t, aliceSession, "key-1")
				wantVersions(t, x.db, 2)
				return
			}
			x.fails(t, aliceSession, tt.status, tt.reason)
			x.s.want(name, 0, 0)
			x.wantAttempts(t, x.db, name, "")
			x.wantUnseen(t, x.db)
			wantVersions(t, x.db, 1)
		})
	}
}

// integrate makes the target contain the source.
func (a *api) integrate() { a.branches[main], a.base = strings.Repeat("5", 40), a.branches[topic] }

// The refusal says something about the branches and the pull request, so losing access or
// a close during the comparison comes first.
func TestPostRefreshRefusedLate(t *testing.T) {
	for name, tt := range map[string]struct {
		during func(x posting, id string)
		status int
	}{
		"lost write access": {func(x posting, _ string) { x.a.writers[aliceSession.token] = false }, http.StatusForbidden},
		"lost read access":  {func(x posting, _ string) { x.a.answers["repo"] = refuse(http.StatusForbidden, "") }, http.StatusForbidden},
		"closed": {func(x posting, id string) {
			if _, err := x.db.ExecContext(x.a.t.Context(), `UPDATE margit_collaboration.pull_requests SET state = 'closed' WHERE id = $1`, id); err != nil {
				x.a.t.Error(err)
			}
		}, http.StatusConflict},
	} {
		t.Run(name, func(t *testing.T) {
			x, id := newUnmoved(t)
			x.a.integrate()
			x.a.afterCompare = func() { tt.during(x, id) }
			x.fails(t, aliceSession, tt.status, nil)
			x.wantAttempts(t, x.db, name, "")
			wantVersions(t, x.db, 1)
		})
	}
}

// A retry finishes what the first request recorded, although the target contains the
// source by then and a new form would be refused.
func TestPostRefreshRetryIntegrated(t *testing.T) {
	x, id := newUnmoved(t)
	x.a.move()
	source := x.a.branches[topic]
	x.s.answers = []http.HandlerFunc{x.s.commitLost}
	x.fails(t, aliceSession, http.StatusServiceUnavailable, nil)
	x.a.integrate()
	for range 2 {
		x.must(t, aliceSignedIn, "key-1")
	}
	if pr := mustGet(t, x.db, id); pr.Version.SourceOID != source {
		t.Errorf("got the source %s, want %s of the first request", pr.Version.SourceOID, source)
	}
	wantVersions(t, x.db, 2)
}

// Another request with the key records moved branches while this one compares them and
// would be refused. This one then finishes the registration.
func TestPostRefreshUnchangedRace(t *testing.T) {
	for name, before := range map[string]func(*api){
		"unmoved":       func(*api) {},
		"rebase needed": func(a *api) { a.branches[main] = strings.Repeat("5", 40) },
		"integrated":    (*api).integrate,
	} {
		t.Run(name, func(t *testing.T) { testRefreshRace(t, before) })
	}
}

func testRefreshRace(t *testing.T, before func(*api)) {
	t.Helper()
	x, id := newUnmoved(t)
	before(x.a)
	x.a.afterCompare = func() {
		x.a.move()
		_, err := pulls.StartRefreshRegistration(t.Context(), x.db, pulls.RefreshRequest{
			Version:        pulls.VersionRef{RepositoryID: repo, PullRequestID: id, VersionID: x.before},
			Author:         pulls.Actor{AccountID: alice, Subject: issuer + "alice"},
			IdempotencyKey: "key-1",
			SourceOID:      x.a.branches[topic], TargetOID: x.a.branches[main], MergeBaseOID: strings.Repeat("3", 40),
		}, marker)
		if err != nil {
			t.Error(err)
		}
	}
	x.must(t, aliceSession, "key-1")
	x.s.want("race", 0, 1)
	x.wantAttempts(t, x.db, "race", "published 1")
}

// A forge that lost its credential only reads what became of the attempt, and
// changes nothing.
func TestPostWithoutCredential(t *testing.T) {
	eachPosting(t, func(t *testing.T, x posting) {
		t.Helper()
		x.s.answers = []http.HandlerFunc{refuse(http.StatusConflict, client.CodeRegistrationConflict)}
		x.fails(t, aliceSession, http.StatusServiceUnavailable, nil)
		x.s.want("conflict", 0, 1)
		x.a.forge = ""
		x.fails(t, aliceSession, http.StatusServiceUnavailable, nil)
		x.fails(t, aliceCLI, http.StatusServiceUnavailable, nil)
		x.s.want("pending", 0, 0)
		x.wantAttempts(t, x.db, "pending", "pending 0")

		x.a.forge = forgeCredential
		x.s.answers = []http.HandlerFunc{refuse(http.StatusConflict, client.CodeRegistrationRefused)}
		x.fails(t, aliceSession, http.StatusConflict, pulls.ErrNotPending)
		x.s.want("refused", 0, 1)
		x.a.forge = ""
		x.fails(t, aliceSession, http.StatusConflict, pulls.ErrNotPending)
		x.wantUnseen(t, x.db)

		x.a.forge = forgeCredential
		id := x.must(t, aliceSession, "key-2")
		x.s.want("new key", 0, 1)
		x.a.forge = ""
		if got := x.must(t, aliceSession, "key-2"); got != id {
			t.Errorf("retry: got %s, want %s", got, id)
		}
		x.s.want("without the credential", 0, 0)
		x.wantAttempts(t, x.db, "without the credential", "refused 0, published 1")
	})
}

// A close commits before storage answers, and every retry gets 409. An unresolved
// send stays pending until storage has the registration.
func TestPostRefreshSuperseded(t *testing.T) {
	for name, tt := range map[string]struct {
		answer       func(*reviews) http.HandlerFunc
		first, retry string // the attempt after each request
		lookups      int    // of the retry
	}{
		"registered": {func(s *reviews) http.HandlerFunc { return s.commit }, "superseded 1", "superseded 1", 0},
		"lost reply": {func(s *reviews) http.HandlerFunc { return s.commitLost }, "pending 1", "superseded 1", 1},
		"unknown":    {func(*reviews) http.HandlerFunc { return refuse(503, client.CodeOutcomeUnknown) }, "pending 1", "pending 1", 1},
		"conflict":   {func(*reviews) http.HandlerFunc { return refuse(409, client.CodeRegistrationConflict) }, "pending 0", "pending 0", 0},
	} {
		t.Run(name, func(t *testing.T) {
			db, _ := newDatabase(t)
			x := newPosting(t, db)
			other := newAPI(t, db)
			id, version := x.a.openAlice("open")
			x.before = version
			x.s.want("open", 0, 1)
			x.a.move()
			x.s.answers = []http.HandlerFunc{func(w http.ResponseWriter, r *http.Request) {
				other.want(other.close("mgt_alice", "close", id, version), http.StatusOK)
				tt.answer(x.s)(w, r)
			}}
			x.send = func(v visitor, key string) (string, error) { return x.refresh(v, refreshPost(id, version, key)) }
			x.fails(t, aliceSession, http.StatusConflict, nil)
			x.s.want("first try", 0, 1)
			x.wantAttempts(t, db, "first try", tt.first)
			x.fails(t, aliceSession, http.StatusConflict, nil)
			x.s.want("retry", tt.lookups, 0)
			x.wantAttempts(t, db, "retry", tt.retry)
			if got := mustGet(t, db, id); got.Version.ID != version || got.State != "closed" {
				t.Errorf("got %+v, want the closed pull request at version %s", got, version)
			}
		})
	}
}

// A pending merge refuses the refresh with a reason of its own, because the same key
// succeeds after a cancellation. After a merge, the 409 is final.
func TestPostRefreshMerging(t *testing.T) {
	for name, tt := range map[string]struct {
		duringSend bool
		attempt    string // while the merge is pending
		lookups    int    // of the retry after it
		sends      int    // of the retry after a cancellation
		merged     string // the attempt after a merge
	}{
		"before the request": {false, "", 0, 1, ""},
		"during the send":    {true, "pending 1", 1, 0, "superseded 1"},
	} {
		for _, end := range []string{"open", "merged"} {
			t.Run(name+", "+end, func(t *testing.T) {
				db, _ := newDatabase(t)
				x := newPosting(t, db)
				id, version := x.a.openAlice("open")
				x.before = version
				x.s.want("open", 0, 1)
				x.a.move()
				x.send = func(v visitor, key string) (string, error) { return x.refresh(v, refreshPost(id, version, key)) }
				pr, sends := mustGet(t, db, id), 0
				if tt.duringSend {
					sends = 1
					x.s.answers = []http.HandlerFunc{func(w http.ResponseWriter, r *http.Request) {
						if err := reserve(r.Context(), db, pr); err != nil {
							t.Errorf("reserve: %v", err)
						}
						x.s.commit(w, r)
					}}
				} else {
					mustReserve(t, db, pr)
				}
				x.fails(t, aliceSession, http.StatusConflict, pulls.ErrMerging)
				x.s.want("first try", 0, sends)
				x.fails(t, aliceSession, http.StatusConflict, pulls.ErrMerging)
				x.s.want("still merging", 0, 0)
				x.wantAttempts(t, db, "merging", tt.attempt)
				x.wantUnseen(t, db)

				settle(t, db, id, end)
				if end == "open" {
					x.must(t, aliceSignedIn, "key-1")
					x.s.want("canceled", tt.lookups, tt.sends)
					x.wantAttempts(t, db, "canceled", "published 1")
					return
				}
				x.fails(t, aliceSession, http.StatusConflict, nil)
				x.s.want("merged", tt.lookups, 0)
				x.wantAttempts(t, db, "merged", tt.merged)
				x.wantUnseen(t, db)
			})
		}
	}
}

// Nothing here reaches the database, which is nil.
func TestPostRegisterNotStarted(t *testing.T) {
	refused := errors.New("not this form")
	for name, tt := range map[string]struct {
		confirm error
		answer  http.HandlerFunc // of the write check
		repo    string           // what the name leads to, or "" for repo
		open    func(*pulls.OpenPost)
		refresh func(*pulls.RefreshPost)
		status  int
	}{
		"another form":       {confirm: refused},
		"write denied":       {answer: refuse(403, client.CodeWriteDenied), status: 403},
		"session ended":      {answer: refuse(401, ""), status: 401},
		"wrong forge secret": {answer: refuse(403, ""), status: 503},
		"older storage":      {answer: refuse(404, ""), status: 503},
		"write check busy":   {answer: refuse(429, ""), status: 429},
		"another repository": {answer: func(w http.ResponseWriter, _ *http.Request) {
			reply(w, http.StatusOK, map[string]string{"repository_id": otherRepo})
		}, status: 503},
		"no key": {
			open:    func(p *pulls.OpenPost) { p.IdempotencyKey = "" },
			refresh: func(p *pulls.RefreshPost) { p.IdempotencyKey = "" }, status: 422,
		},
		"no title":          {open: func(p *pulls.OpenPost) { p.Title = "" }, status: 422},
		"long title":        {open: func(p *pulls.OpenPost) { p.Title = strings.Repeat("ø", 257) }, status: 422},
		"NUL":               {open: func(p *pulls.OpenPost) { p.Description = "a\x00" }, status: 422},
		"one branch":        {open: func(p *pulls.OpenPost) { p.SourceRef = p.TargetRef }, status: 422},
		"long branch":       {open: func(p *pulls.OpenPost) { p.SourceRef = "refs/heads/" + strings.Repeat("a", 990) }, status: 422},
		"NUL in source":     {open: func(p *pulls.OpenPost) { p.SourceRef = "refs/heads/sentinel\x00" }, status: 422},
		"short target":      {open: func(p *pulls.OpenPost) { p.TargetRef = "sentinel" }, status: 422},
		"malformed version": {refresh: func(p *pulls.RefreshPost) { p.VersionID = "x" }, status: 422},
		"malformed pull":    {refresh: func(p *pulls.RefreshPost) { p.PullRequestID = "x" }, status: 404},
	} {
		t.Run(name, func(t *testing.T) {
			x := newPosting(t, nil)
			if tt.answer != nil {
				x.a.answers["write-access"] = tt.answer
			}
			confirm := func(accountID, repositoryID string) error {
				if accountID != alice || repositoryID != repo {
					t.Errorf("confirm got %s and %s", accountID, repositoryID)
				}
				return tt.confirm
			}
			check := func(route, id string, err error) {
				t.Helper()
				if tt.confirm == nil {
					wantNothingShown(t, id != "", err, tt.status)
				} else if !errors.Is(err, refused) || id != "" || x.a.calls["write-access"] != 0 {
					t.Errorf("%s: got %q, %v after %v, want only the error from Confirm", route, id, err, x.a.calls)
				}
				x.s.want(route, 0, 0)
			}
			if tt.open != nil || tt.refresh == nil {
				p := openPost("key-1")
				p.Confirm = confirm
				if tt.open != nil {
					tt.open(&p)
				}
				id, err := x.open(aliceSession, p)
				check("open", id, err)
			}
			if tt.refresh != nil || tt.open == nil {
				p := refreshPost(repo, repo, "key-1")
				p.Confirm = confirm
				if tt.refresh != nil {
					tt.refresh(&p)
				}
				id, err := x.refresh(aliceSession, p)
				check("refresh", id, err)
			}
		})
	}
}

// noDeadline fails the test for a request that nothing ends.
type noDeadline struct {
	t     *testing.T
	calls int
}

func (d *noDeadline) RoundTrip(r *http.Request) (*http.Response, error) {
	d.calls++
	if end, ok := r.Context().Deadline(); !ok || time.Until(end) > 90*time.Second {
		d.t.Errorf("%s has the deadline %v, %t, want one within 90 seconds", r.URL.Path, end, ok)
	}
	return nil, errors.New("sentinel")
}

func TestPostRegisterDeadline(t *testing.T) {
	d := &noDeadline{t: t}
	x := posting{
		route:    route{a: &api{fakeStorage: &fakeStorage{t: t}, client: client.New("https://storage.test", nil, &http.Client{Transport: d})}},
		sessions: client.NewSessions("https://storage.test", secret, &http.Client{Transport: d}),
	}
	id, err := x.open(aliceSession, openPost("key-1"))
	wantNothingShown(t, id != "", err, http.StatusServiceUnavailable)
	id, err = x.refresh(aliceSession, refreshPost(repo, repo, "key-1"))
	wantNothingShown(t, id != "", err, http.StatusServiceUnavailable)
	if d.calls != 2 {
		t.Errorf("%d requests, want one from each", d.calls)
	}
}
