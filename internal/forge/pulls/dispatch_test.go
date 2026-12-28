package pulls_test

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	dispatchToken = "mgt_xQ"
	reviewPath    = "/-/api/v1/repos/acme/app/review/pull-requests"
)

var forgeCredential = "forge:" + secret

// registry answers storage's registration routes for one version.
type registry struct {
	t   *testing.T
	reg pulls.Registration

	mu             sync.Mutex
	registered     bool
	entries        int // in the WAL
	lookups, sends int

	// answers has the answer to each send, in order. Later ones commit.
	answers []http.HandlerFunc
}

func (s *registry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+dispatchToken || r.Header.Get("Margit-Forge-Client") != forgeCredential {
		s.t.Errorf("%s %s: wrong credentials", r.Method, r.URL.Path)
	}
	path, id := reviewPath, s.reg.Version.ID
	if r.Method == http.MethodGet {
		path += "/" + s.reg.PullRequestID + "/versions/" + id
	} else if s.reg.ExpectedVersionID != "" {
		path += "/" + s.reg.PullRequestID + "/versions"
	}
	if r.URL.Path != path {
		s.t.Errorf("%s %s, want %s", r.Method, r.URL.Path, path)
	}

	s.mu.Lock()
	answer := s.commit
	if r.Method == http.MethodGet {
		s.lookups++
		if !s.registered {
			answer = refuse(http.StatusNotFound, client.CodeNotRegistered)
		}
	} else {
		var in struct {
			VersionID string `json:"version_id"`
		}
		if err := json.UnmarshalRead(r.Body, &in); err != nil || in.VersionID != id {
			s.t.Errorf("sent version %q, %v, want %s", in.VersionID, err, id)
		}
		if s.sends < len(s.answers) {
			answer = s.answers[s.sends]
		}
		s.sends++
	}
	s.mu.Unlock()
	answer(w, r)
}

// commit registers the version, unless it is registered, and answers with it.
func (s *registry) commit(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	if !s.registered {
		s.registered = true
		s.entries++
	}
	s.mu.Unlock()
	reply(w, http.StatusOK, answer(s.reg))
}

// commitLost is commit with an answer that a proxy replaced.
func (s *registry) commitLost(_ http.ResponseWriter, r *http.Request) {
	s.commit(httptest.NewRecorder(), r)
	panic(http.ErrAbortHandler)
}

// want checks the requests so far and the number of entries.
func (s *registry) want(name string, lookups, sends, entries int) {
	s.t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lookups != lookups || s.sends != sends || s.entries != entries {
		s.t.Errorf("%s: %d lookups, %d sends and %d entries, want %d, %d and %d", name, s.lookups, s.sends, s.entries, lookups, sends, entries)
	}
}

// dispatch is one attempt with its storage.
type dispatch struct {
	*registry
	d   pulls.Dispatcher
	run func(pulls.Dispatcher) (pulls.PullRequest, error)
}

// eachDispatch is eachAttempt with a pending registration.
func eachDispatch(t *testing.T, f func(t *testing.T, db *sql.DB, a attempt, x dispatch)) {
	t.Helper()
	t.Run("first version", func(t *testing.T) {
		db, _ := newDatabase(t)
		r := request()
		a := opens(t, db, r)
		f(t, db, a, newDispatch(t, a.mustStart(t), func(d pulls.Dispatcher) (pulls.PullRequest, error) {
			return d.Open(t.Context(), db, r)
		}))
	})
	t.Run("later version", func(t *testing.T) {
		db, _ := newDatabase(t)
		r := refreshing(mustOpenRegistered(t, db))
		a := refreshes(t, db, r)
		f(t, db, a, newDispatch(t, a.mustStart(t), func(d pulls.Dispatcher) (pulls.PullRequest, error) {
			return d.Refresh(t.Context(), db, r)
		}))
	})
}

func newDispatch(t *testing.T, reg pulls.Registration, run func(pulls.Dispatcher) (pulls.PullRequest, error)) dispatch {
	t.Helper()
	s := &registry{t: t, reg: reg}
	srv := httptest.NewTLSServer(s)
	t.Cleanup(srv.Close)
	return dispatch{s, pulls.Dispatcher{
		Storage:    client.New(srv.URL, nil, srv.Client()).WithToken(dispatchToken),
		Credential: forgeCredential, Org: "acme", Repo: "app",
		CheckWrite: func(context.Context) error { return nil },
	}, run}
}

// must publishes the registration.
func (x dispatch) must(t *testing.T, db *sql.DB) pulls.PullRequest {
	t.Helper()
	pr, err := x.run(x.d)
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	wantPublished(t, db, pr, x.reg)
	return pr
}

// fails checks the error of a dispatch, and that it holds no credential.
func (x dispatch) fails(t *testing.T, name string, want error) {
	t.Helper()
	pr, err := x.run(x.d)
	if pr != (pulls.PullRequest{}) || !errors.Is(err, want) {
		t.Fatalf("%s: got %+v, %v, want %v", name, pr, err, want)
	}
	for _, s := range []string{dispatchToken, secret, "sentinel"} {
		if strings.Contains(err.Error(), s) {
			t.Errorf("%s: %q in the error %v", name, s, err)
		}
	}
}

type result struct {
	pr  pulls.PullRequest
	err error
}

// begin dispatches in the background, and returns once storage has closed
// arrived.
func (x dispatch) begin(t *testing.T, arrived <-chan struct{}) <-chan result {
	t.Helper()
	done := make(chan result, 1)
	go func() {
		pr, err := x.run(x.d)
		done <- result{pr, err}
	}()
	select {
	case <-arrived:
	case r := <-done:
		t.Fatalf("the send never arrived: %v", r.err)
	}
	return done
}

func TestDispatch(t *testing.T) {
	eachDispatch(t, func(t *testing.T, db *sql.DB, _ attempt, x dispatch) {
		t.Helper()
		pr := x.must(t, db)
		x.want("first try", 0, 1, 1)
		wantSends(t, db, "published", x.reg, "published 1")
		if got := x.must(t, db); got != pr {
			t.Errorf("retry: got %+v, want %+v", got, pr)
		}
		x.want("retry", 0, 1, 1)
	})
}

// Each case is the answer to the first send, and what a second try then does.
func TestDispatchOutcomes(t *testing.T) {
	for name, tt := range map[string]struct {
		answer  http.HandlerFunc
		sends   string // the state and the unresolved sends after the answer
		lookups int    // of the second try
	}{
		"refused":          {refuse(http.StatusConflict, client.CodeRegistrationRefused), "refused 0", 0},
		"too large":        {refuse(http.StatusConflict, client.CodeManifestTooLarge), "refused 0", 0},
		"conflict":         {refuse(http.StatusConflict, client.CodeRegistrationConflict), "pending 0", 0},
		"other values":     {refuse(http.StatusConflict, client.CodeRegistrationMismatch), "pending 0", 0},
		"unknown":          {refuse(http.StatusServiceUnavailable, client.CodeOutcomeUnknown), "pending 1", 1},
		"409 without code": {refuse(http.StatusConflict, ""), "pending 1", 1},
		"token refused":    {refuse(http.StatusUnauthorized, ""), "pending 1", 1},
	} {
		t.Run(name, func(t *testing.T) {
			eachDispatch(t, func(t *testing.T, db *sql.DB, _ attempt, x dispatch) {
				t.Helper()
				x.answers = []http.HandlerFunc{tt.answer}
				setRepositoryName(t, db, "old", "name")
				before := repositoryName(t, db, x.reg.PullRequestID)
				ended := tt.sends == "refused 0"
				want := pulls.ErrUnpublished
				if ended {
					want = pulls.ErrNotPending
				}
				x.fails(t, "first try", want)
				wantSends(t, db, "first try", x.reg, tt.sends)
				wantHidden(t, db, x.reg)
				if got := repositoryName(t, db, x.reg.PullRequestID); got != before {
					t.Errorf("first try: repository name %q, want %q", got, before)
				}
				if ended {
					x.fails(t, "second try", want)
					x.want("second try", 0, 1, 0)
					return
				}
				x.must(t, db)
				x.want("second try", tt.lookups, 2, 1)
			})
		})
	}
}

// A request that the client refuses isn't sent, so it leaves no unresolved send.
func TestDispatchNotSent(t *testing.T) {
	eachDispatch(t, func(t *testing.T, db *sql.DB, _ attempt, x dispatch) {
		t.Helper()
		bad := x
		bad.d.Credential = secret
		bad.fails(t, "malformed credential", pulls.ErrUnpublished)
		wantSends(t, db, "malformed credential", x.reg, "pending 0")
		x.must(t, db)
		x.want("repaired", 0, 1, 1)
	})
}

// The retry finds the registration, so it sends nothing, and another login of the
// account can finish it.
func TestDispatchLostReply(t *testing.T) {
	db, _ := newDatabase(t)
	r := request()
	run := func(d pulls.Dispatcher) (pulls.PullRequest, error) { return d.Open(t.Context(), db, r) }
	x := newDispatch(t, opens(t, db, r).mustStart(t), run)
	x.answers = []http.HandlerFunc{x.commitLost}
	x.fails(t, "lost reply", pulls.ErrUnpublished)
	wantSends(t, db, "lost reply", x.reg, "pending 1")
	wantHidden(t, db, x.reg)

	r.Opener.Subject = issuer + "alice-2"
	x.must(t, db)
	x.want("retry", 1, 1, 1)
}

// Without the forge's credential nothing is sent, so nothing may be counted either.
// Every write on this connection fails.
func TestDispatchWithoutCredential(t *testing.T) {
	db, cfg := newDatabase(t)
	readOnly := cfg.Copy()
	readOnly.RuntimeParams["default_transaction_read_only"] = "on"
	serve := connect(t, readOnly)

	r := request()
	a := opens(t, db, r)
	x := newDispatch(t, a.mustStart(t), func(d pulls.Dispatcher) (pulls.PullRequest, error) { return d.Open(t.Context(), serve, r) })
	x.d.Credential = ""
	x.fails(t, "pending open", pulls.ErrUnpublished)
	wantSends(t, db, "pending open", x.reg, "pending 0")
	mustRefuse(t, db, mustSend(t, db, a, x.reg), true)
	x.fails(t, "refused open", pulls.ErrNotPending)
	x.want("open", 0, 0, 0)

	r.IdempotencyKey = "open-registered"
	a = opens(t, db, r)
	pr := mustPublish(t, a, answer(a.mustStart(t)))
	next := refreshing(pr)
	b := refreshes(t, db, next)
	y := newDispatch(t, b.mustStart(t), func(d pulls.Dispatcher) (pulls.PullRequest, error) { return d.Refresh(t.Context(), serve, next) })
	y.d.Credential = ""
	mustSend(t, db, b, y.reg)
	y.fails(t, "pending refresh", pulls.ErrUnpublished)
	mustClose(t, db, closing(pr))
	y.fails(t, "closed", pulls.ErrSuperseded)
	wantSends(t, db, "closed", y.reg, "pending 1")
	y.want("refresh", 0, 0, 0)
}

func TestDispatchOtherLogin(t *testing.T) {
	db, _ := newDatabase(t)
	r := request()
	reg := opens(t, db, r).mustStart(t)
	r.Opener.Subject = issuer + "alice-2"
	x := newDispatch(t, reg, func(d pulls.Dispatcher) (pulls.PullRequest, error) { return d.Open(t.Context(), db, r) })
	x.fails(t, "another login", pulls.ErrOtherLogin)
	x.want("another login", 0, 0, 0)
	wantSends(t, db, "another login", reg, "pending 0")
}

// A lookup that fails says nothing about the registration, so nothing is sent.
func TestDispatchLookupFails(t *testing.T) {
	eachDispatch(t, func(t *testing.T, db *sql.DB, a attempt, x dispatch) {
		t.Helper()
		mustSend(t, db, a, x.reg)
		down := x
		srv := httptest.NewTLSServer(refuse(http.StatusConflict, ""))
		defer srv.Close()
		down.d.Storage = client.New(srv.URL, nil, srv.Client()).WithToken(dispatchToken)
		down.fails(t, "lookup refused", pulls.ErrUnpublished)
		wantSends(t, db, "lookup refused", x.reg, "pending 1")

		x.must(t, db)
		x.want("lookup finds nothing", 1, 1, 1)
	})
}

// An automatic version under the ID of a person's is never published, whether
// storage answers the send with it or the lookup of a retry.
func TestDispatchAutomaticAnswer(t *testing.T) {
	eachDispatch(t, func(t *testing.T, db *sql.DB, _ attempt, x dispatch) {
		t.Helper()
		var mu sync.Mutex
		var methods []string
		wrong := x
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			methods = append(methods, r.Method)
			mu.Unlock()
			reply(w, http.StatusOK, automatic(answer(x.reg)))
		}))
		defer srv.Close()
		wrong.d.Storage = client.New(srv.URL, nil, srv.Client()).WithToken(dispatchToken)
		for _, try := range []string{"send", "first retry", "second retry"} {
			wrong.fails(t, try, pulls.ErrUnpublished)
			wantSends(t, db, try, x.reg, "pending 1")
			wantHidden(t, db, x.reg)
		}
		mu.Lock()
		got := slices.Clone(methods)
		mu.Unlock()
		if want := []string{http.MethodPost, http.MethodGet, http.MethodGet}; !slices.Equal(got, want) {
			t.Errorf("requests %v, want %v", got, want)
		}

		x.must(t, db)
		x.want("valid retry", 1, 1, 1)
	})
}

// A refusal after an unknown outcome leaves the registration pending, because the
// first send can still commit.
func TestDispatchRefusedAfterUnknown(t *testing.T) {
	eachDispatch(t, func(t *testing.T, db *sql.DB, _ attempt, x dispatch) {
		t.Helper()
		x.answers = []http.HandlerFunc{
			refuse(http.StatusServiceUnavailable, client.CodeOutcomeUnknown),
			refuse(http.StatusConflict, client.CodeManifestTooLarge),
		}
		x.fails(t, "unknown", pulls.ErrUnpublished)
		x.fails(t, "too large", pulls.ErrUnpublished)
		wantSends(t, db, "too large", x.reg, "pending 1")

		// The first send lands.
		x.commit(httptest.NewRecorder(), nil)
		x.must(t, db)
		x.want("landed", 2, 2, 1)
	})
}

// Two pods send one registration, and storage holds the answer to the first until
// the second pod is done.
func TestDispatchOverlap(t *testing.T) {
	tooLarge := refuse(http.StatusConflict, client.CodeManifestTooLarge)
	for name, tt := range map[string]struct {
		held, second          func(*registry) http.HandlerFunc
		heldErr, secondErr    error
		entries               int
		afterSecond, atTheEnd string
	}{
		"the held one registers": {
			held: func(s *registry) http.HandlerFunc { return s.commit }, second: func(*registry) http.HandlerFunc { return tooLarge },
			secondErr: pulls.ErrUnpublished, entries: 1, afterSecond: "pending 1", atTheEnd: "published 1",
		},
		"both are refused": {
			held: func(*registry) http.HandlerFunc { return tooLarge }, second: func(*registry) http.HandlerFunc { return tooLarge },
			heldErr: pulls.ErrNotPending, secondErr: pulls.ErrUnpublished, afterSecond: "pending 1", atTheEnd: "refused 0",
		},
		"the held one is refused after the publication": {
			held: func(*registry) http.HandlerFunc { return tooLarge }, second: func(s *registry) http.HandlerFunc { return s.commit },
			entries: 1, afterSecond: "published 2", atTheEnd: "published 1",
		},
	} {
		t.Run(name, func(t *testing.T) {
			eachDispatch(t, func(t *testing.T, db *sql.DB, _ attempt, x dispatch) {
				t.Helper()
				arrived, release := make(chan struct{}), make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				defer unblock()
				x.answers = []http.HandlerFunc{func(w http.ResponseWriter, r *http.Request) {
					close(arrived)
					<-release
					tt.held(x.registry)(w, r)
				}, tt.second(x.registry)}

				held := x.begin(t, arrived)
				if tt.secondErr != nil {
					x.fails(t, "second pod", tt.secondErr)
				} else {
					x.must(t, db)
				}
				wantSends(t, db, "second pod", x.reg, tt.afterSecond)
				unblock()

				r := <-held
				if !errors.Is(r.err, tt.heldErr) || (r.err == nil) != (r.pr.ID == x.reg.PullRequestID) {
					t.Errorf("held pod: got %+v, %v, want %v", r.pr, r.err, tt.heldErr)
				}
				wantSends(t, db, "both pods", x.reg, tt.atTheEnd)
				x.want("both pods", 1, 2, tt.entries)
			})
		})
	}
}

// The second pod registers the version, but gets its answer only after the first
// pod is refused.
func TestDispatchRefusedBeforeAnswer(t *testing.T) {
	eachDispatch(t, func(t *testing.T, db *sql.DB, _ attempt, x dispatch) {
		t.Helper()
		arrived, refuseFirst := make(chan struct{}), make(chan struct{})
		committed, answerSecond := make(chan struct{}), make(chan struct{})
		unblockFirst := sync.OnceFunc(func() { close(refuseFirst) })
		unblockSecond := sync.OnceFunc(func() { close(answerSecond) })
		defer unblockFirst()
		defer unblockSecond()
		x.answers = []http.HandlerFunc{func(w http.ResponseWriter, r *http.Request) {
			close(arrived)
			<-refuseFirst
			refuse(http.StatusConflict, client.CodeManifestTooLarge)(w, r)
		}, func(w http.ResponseWriter, r *http.Request) {
			x.commit(httptest.NewRecorder(), r)
			close(committed)
			<-answerSecond
			x.commit(w, r)
		}}

		first := x.begin(t, arrived)
		second := x.begin(t, committed)
		x.want("registered", 1, 2, 1)
		wantSends(t, db, "registered", x.reg, "pending 2")

		unblockFirst()
		if r := <-first; r.pr != (pulls.PullRequest{}) || !errors.Is(r.err, pulls.ErrUnpublished) {
			t.Errorf("first pod: got %+v, %v, want ErrUnpublished", r.pr, r.err)
		}
		wantSends(t, db, "first pod", x.reg, "pending 1")
		wantHidden(t, db, x.reg)

		unblockSecond()
		r := <-second
		if r.err != nil {
			t.Fatalf("second pod: %v", r.err)
		}
		wantPublished(t, db, r.pr, x.reg)
		if got := x.must(t, db); got != r.pr {
			t.Errorf("retry: got %+v, want %+v", got, r.pr)
		}
		wantSends(t, db, "retry", x.reg, "published 1")
		x.want("retry", 1, 2, 1)
	})
}

// Another send ends the attempt right after this one recorded a conflict. The
// conflict didn't end it, so it must not come with ErrNotPending.
func TestDispatchEndedByOther(t *testing.T) {
	eachDispatch(t, func(t *testing.T, db *sql.DB, a attempt, x dispatch) {
		t.Helper()
		mustSend(t, db, a, x.reg)
		arrived, release := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		x.answers = []http.HandlerFunc{func(w http.ResponseWriter, r *http.Request) {
			close(arrived)
			<-release
			refuse(http.StatusConflict, client.CodeRegistrationConflict)(w, r)
		}}
		done := x.begin(t, arrived)

		// The table lock queues behind the conflict and ahead of any later read, so
		// the dispatch can't read the registration between the two refusals.
		// RecordRefusal takes no such lock, so this makes its change directly.
		conflictErr, endErr := inOrder(t, db, x.reg, func() error {
			unblock()
			return (<-done).err
		}, func() error {
			tx, err := db.BeginTx(t.Context(), nil)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			if _, err := tx.ExecContext(t.Context(), `LOCK TABLE margit_collaboration.pull_request_registrations IN ACCESS EXCLUSIVE MODE`); err != nil {
				return err
			}
			if _, err := tx.ExecContext(t.Context(), `
UPDATE margit_collaboration.pull_request_registrations
SET unresolved_sends = unresolved_sends - 1, state = 'refused'
WHERE repository_id = $1 AND pull_request_id = $2 AND version_id = $3 AND unresolved_sends = 1`,
				x.reg.RepositoryID, x.reg.PullRequestID, x.reg.Version.ID); err != nil {
				return err
			}
			return tx.Commit()
		})
		if endErr != nil {
			t.Fatalf("end the attempt: %v", endErr)
		}
		if !errors.Is(conflictErr, pulls.ErrUnpublished) || errors.Is(conflictErr, pulls.ErrNotPending) {
			t.Errorf("conflict: got %v, want only ErrUnpublished", conflictErr)
		}
		wantSends(t, db, "ended", x.reg, "refused 0")

		// The retry learns that the attempt ended, without an error of storage.
		_, err := x.run(x.d)
		if _, ok := errors.AsType[*client.Error](err); ok || !errors.Is(err, pulls.ErrNotPending) {
			t.Errorf("retry: got %v, want ErrNotPending without an error of the client", err)
		}
		x.want("retry", 1, 1, 0)
	})
}

// The attempt ends after a pod has read it as pending and before that pod counts
// its send.
func TestDispatchEndedBeforeSend(t *testing.T) {
	eachDispatch(t, func(t *testing.T, db *sql.DB, a attempt, x dispatch) {
		t.Helper()
		refused := mustSend(t, db, a, x.reg)
		refusal, err := inOrder(t, db, x.reg, refusing(t, db, refused, true), func() error {
			_, err := x.run(x.d)
			return err
		})
		if refusal != nil || !errors.Is(err, pulls.ErrNotPending) {
			t.Errorf("RecordRefusal got %v and the dispatch %v, want ErrNotPending", refusal, err)
		}
		x.want("ended", 0, 0, 0)
		wantSends(t, db, "ended", x.reg, "refused 0")
	})
}

// Access that ends while storage registers stops the publication, and a retry
// with access finishes it.
func TestDispatchAccessLost(t *testing.T) {
	eachDispatch(t, func(t *testing.T, db *sql.DB, _ attempt, x dispatch) {
		t.Helper()
		lost := errors.New("access lost")
		revoked := x
		revoked.d.CheckWrite = func(context.Context) error { return lost }
		revoked.fails(t, "access lost", lost)
		x.want("access lost", 0, 1, 1)
		wantHidden(t, db, x.reg)
		wantSends(t, db, "access lost", x.reg, "pending 1")

		revoked.fails(t, "access lost after the lookup", lost)
		wantHidden(t, db, x.reg)
		x.must(t, db)
		x.want("access back", 2, 1, 1)
	})
}

// setRepositoryName changes the stored name on every pull request, and nil makes it
// unknown.
func setRepositoryName(t *testing.T, db *sql.DB, org, name any) {
	t.Helper()
	exec(t, db, `UPDATE margit_collaboration.pull_requests SET org = $1, repo = $2`, org, name)
}

// repositoryName returns the stored name, or "" if it is unknown or there is no such
// pull request.
func repositoryName(t *testing.T, db *sql.DB, id string) string {
	t.Helper()
	var name string
	if err := db.QueryRowContext(t.Context(), `
SELECT coalesce(max(org || '/' || repo), '') FROM margit_collaboration.pull_requests
WHERE repository_id = $1 AND id = $2`, repo, id).Scan(&name); err != nil {
		t.Fatal(err)
	}
	return name
}

// Only a new publication stores the name, after the last write check. A retry with
// the same key doesn't change it, so it can't bring back an older name.
func TestDispatchRepositoryName(t *testing.T) {
	eachDispatch(t, func(t *testing.T, db *sql.DB, _ attempt, x dispatch) {
		t.Helper()
		setRepositoryName(t, db, nil, nil)
		want := func(name, want string) {
			t.Helper()
			if got := repositoryName(t, db, x.reg.PullRequestID); got != want {
				t.Errorf("%s: repository name %q, want %q", name, got, want)
			}
		}
		lost := errors.New("access lost")
		revoked := x
		revoked.d.CheckWrite = func(context.Context) error {
			want("before the write check", "")
			return lost
		}
		revoked.fails(t, "access lost", lost)
		want("access lost", "")

		x.must(t, db)
		want("published", "acme/app")
		setRepositoryName(t, db, "new", "name")
		x.must(t, db)
		want("retry", "new/name")
	})
}

// Only registration confirms where the name leads, so opening and refreshing without it
// leave the name as it is.
func TestUnregisteredRepositoryName(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpen(t, db, request())
	if got := repositoryName(t, db, pr.ID); got != "" {
		t.Errorf("open: repository name %q, want none", got)
	}
	setRepositoryName(t, db, "old", "name")
	mustRefresh(t, db, refreshing(pr))
	if got := repositoryName(t, db, pr.ID); got != "old/name" {
		t.Errorf("refresh: repository name %q, want the earlier one", got)
	}
}

// Another pod changes the row while this one waits to count its send. The other
// pod's send commits and loses its reply, so this one has to look it up and send
// nothing.
func TestDispatchLooksUpOverlappingSend(t *testing.T) {
	for name, tt := range map[string]struct {
		earlier bool // an unresolved send that this pod reads before it waits

		// started is added to the count. 0 is one send refused and another started.
		started int
		want    string
	}{
		"first send":                       {false, 1, "published 1"},
		"another send":                     {true, 1, "published 2"},
		"one refused and another one sent": {true, 0, "published 1"},
	} {
		t.Run(name, func(t *testing.T) {
			eachDispatch(t, func(t *testing.T, db *sql.DB, a attempt, x dispatch) {
				t.Helper()
				if tt.earlier {
					mustSend(t, db, a, x.reg)
				}
				tx, err := db.BeginTx(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback() }()
				if _, err := tx.ExecContext(t.Context(), `
UPDATE margit_collaboration.pull_request_registrations
SET unresolved_sends = unresolved_sends + $4
WHERE repository_id = $1 AND pull_request_id = $2 AND version_id = $3`,
					x.reg.RepositoryID, x.reg.PullRequestID, x.reg.Version.ID, tt.started); err != nil {
					t.Fatal(err)
				}

				done := make(chan result, 1)
				go func() {
					pr, err := x.run(x.d)
					done <- result{pr, err}
				}()
				waitForLocks(t, db, 1)
				x.commit(httptest.NewRecorder(), nil)
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				r := <-done
				if r.err != nil {
					t.Fatalf("dispatch: %v", r.err)
				}
				wantPublished(t, db, r.pr, x.reg)
				wantSends(t, db, "looked up", x.reg, tt.want)
				x.want("looked up", 1, 0, 1)
			})
		})
	}
}

// duringLookup makes storage run f before it answers a lookup.
func (x *dispatch) duringLookup(t *testing.T, f func(context.Context)) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			f(r.Context())
		}
		x.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	x.d.Storage = client.New(srv.URL, nil, srv.Client()).WithToken(dispatchToken)
}

// The earlier send is refused for good while this pod looks it up. This pod's own
// send is counted by then, so the attempt doesn't end under it.
func TestDispatchRefusedDuringLookup(t *testing.T) {
	eachDispatch(t, func(t *testing.T, db *sql.DB, a attempt, x dispatch) {
		t.Helper()
		earlier := mustSend(t, db, a, x.reg)
		x.duringLookup(t, func(ctx context.Context) {
			if state, err := earlier.RecordRefusal(ctx, db, true); state != "pending" || err != nil {
				t.Errorf("RecordRefusal: got %q, %v, want pending", state, err)
			}
		})
		x.must(t, db)
		x.want("refused during the lookup", 1, 1, 1)
		wantSends(t, db, "refused during the lookup", x.reg, "published 1")
	})
}

// newRefreshDispatch returns the dispatch of a pending refresh of pr.
func newRefreshDispatch(t *testing.T, db *sql.DB, pr pulls.PullRequest) (attempt, dispatch) {
	t.Helper()
	r := refreshing(pr)
	a := refreshes(t, db, r)
	return a, newDispatch(t, a.mustStart(t), func(d pulls.Dispatcher) (pulls.PullRequest, error) {
		return d.Refresh(t.Context(), db, r)
	})
}

// After a close or another refresh, every retry fails and sends nothing. A first
// try with an unknown outcome stays pending until a lookup finds it.
func TestDispatchSupersededBeforeRetry(t *testing.T) {
	for change, commit := range map[string]func(*testing.T, *sql.DB, pulls.PullRequest){
		"close": func(t *testing.T, db *sql.DB, pr pulls.PullRequest) {
			t.Helper()
			mustClose(t, db, closing(pr))
		},
		"refresh": func(t *testing.T, db *sql.DB, pr pulls.PullRequest) {
			t.Helper()
			r := refreshing(pr)
			r.IdempotencyKey = "refresh-2"
			mustRefresh(t, db, r)
		},
	} {
		for name, tt := range map[string]struct {
			answer  http.HandlerFunc
			sends   string
			lookups int // of each retry
			landed  string
		}{
			"conflict": {refuse(http.StatusConflict, client.CodeRegistrationConflict), "pending 0", 0, "pending 0"},
			"unknown":  {refuse(http.StatusServiceUnavailable, client.CodeOutcomeUnknown), "pending 1", 1, "superseded 1"},
		} {
			t.Run(change+" after "+name, func(t *testing.T) {
				db, _ := newDatabase(t)
				pr := mustOpenRegistered(t, db)
				_, x := newRefreshDispatch(t, db, pr)
				x.answers = []http.HandlerFunc{tt.answer}
				x.fails(t, "first try", pulls.ErrUnpublished)
				commit(t, db, pr)
				before := mustGet(t, db, pr.ID)
				for range 2 {
					x.fails(t, "retry", pulls.ErrSuperseded)
				}
				x.want("retries", 2*tt.lookups, 1, 0)
				wantSends(t, db, "retries", x.reg, tt.sends)

				// An outage of storage doesn't change the answer.
				down := x
				srv := httptest.NewTLSServer(refuse(http.StatusServiceUnavailable, ""))
				defer srv.Close()
				down.d.Storage = client.New(srv.URL, nil, srv.Client()).WithToken(dispatchToken)
				down.fails(t, "storage down", pulls.ErrSuperseded)
				wantSends(t, db, "storage down", x.reg, tt.sends)

				if tt.lookups > 0 {
					x.commit(httptest.NewRecorder(), nil) // The first send lands.
				}
				for range 2 {
					x.fails(t, "landed", pulls.ErrSuperseded)
				}
				x.want("landed", 3*tt.lookups, 1, tt.lookups)
				wantSends(t, db, "landed", x.reg, tt.landed)
				wantHidden(t, db, x.reg)
				if got := mustGet(t, db, pr.ID); got != before {
					t.Errorf("a retry changed %+v to %+v", before, got)
				}
			})
		}
	}
}

// The close commits while storage answers the lookup, which finds nothing.
func TestDispatchSupersededDuringLookup(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	a, x := newRefreshDispatch(t, db, pr)
	mustSend(t, db, a, x.reg)
	x.duringLookup(t, func(ctx context.Context) {
		if _, err := pulls.Close(ctx, db, closing(pr)); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	x.fails(t, "closed during the lookup", pulls.ErrSuperseded)
	x.want("closed during the lookup", 1, 0, 0)
	wantSends(t, db, "closed during the lookup", x.reg, "pending 1")
}

// The attempt ends while another login looks it up, which finds nothing. The
// answer is what became of the attempt, because the recorded login has nothing to
// finish.
func TestDispatchEndedDuringLookupOfOtherLogin(t *testing.T) {
	start := func(t *testing.T) (*sql.DB, attempt, *pulls.Send, dispatch) {
		t.Helper()
		db, _ := newDatabase(t)
		r := request()
		a := opens(t, db, r)
		reg := a.mustStart(t)
		earlier := mustSend(t, db, a, reg)
		r.Opener.Subject = issuer + "alice-2"
		return db, a, earlier, newDispatch(t, reg, func(d pulls.Dispatcher) (pulls.PullRequest, error) { return d.Open(t.Context(), db, r) })
	}
	t.Run("refused", func(t *testing.T) {
		db, _, earlier, x := start(t)
		x.duringLookup(t, func(ctx context.Context) {
			if state, err := earlier.RecordRefusal(ctx, db, true); state != "refused" || err != nil {
				t.Errorf("RecordRefusal: got %q, %v, want refused", state, err)
			}
		})
		x.fails(t, "refused during the lookup", pulls.ErrNotPending)
		x.want("refused during the lookup", 1, 0, 0)
		wantSends(t, db, "refused during the lookup", x.reg, "refused 0")
	})
	t.Run("published", func(t *testing.T) {
		db, a, _, x := start(t)
		x.duringLookup(t, func(context.Context) {
			if _, err := a.publish(answer(x.reg)); err != nil {
				t.Errorf("publish: %v", err)
			}
		})
		x.must(t, db)
		x.want("published during the lookup", 1, 0, 0)
	})
}

// A close or another refresh commits while storage refuses a request, fails to
// answer it or finds nothing. No retry can publish the version then, but an
// unresolved send stays counted, because it can still register the version.
func TestDispatchSupersededDuringFailure(t *testing.T) {
	conflict := refuse(http.StatusConflict, client.CodeRegistrationConflict)
	unknown := refuse(http.StatusServiceUnavailable, client.CodeOutcomeUnknown)
	missing := refuse(http.StatusNotFound, client.CodeNotRegistered)
	for change, commit := range map[string]func(context.Context, *sql.DB, pulls.PullRequest) error{
		"close": func(ctx context.Context, db *sql.DB, pr pulls.PullRequest) error {
			_, err := pulls.Close(ctx, db, closing(pr))
			return err
		},
		"refresh": func(ctx context.Context, db *sql.DB, pr pulls.PullRequest) error {
			r := refreshing(pr)
			r.IdempotencyKey = "refresh-2"
			_, err := pulls.Refresh(ctx, db, r)
			return err
		},
	} {
		for name, tt := range map[string]struct {
			earlier bool   // an unresolved send of another pod
			login   string // of the request, if it isn't the recorded one
			method  string // of the request that fails
			answer  http.HandlerFunc
			sends   string // the state and the unresolved sends, also after a retry
			lookups int    // that storage answered, with the one of the retry
		}{
			"conflict":                       {false, "", http.MethodPost, conflict, "pending 0", 0},
			"unknown":                        {false, "", http.MethodPost, unknown, "pending 1", 1},
			"no answer":                      {false, "", http.MethodPost, func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, "pending 1", 1},
			"conflict after an earlier send": {true, "", http.MethodPost, conflict, "pending 1", 2},
			"unknown after an earlier send":  {true, "", http.MethodPost, unknown, "pending 2", 2},
			"failed lookup":                  {true, "", http.MethodGet, unknown, "pending 1", 1},
			"failed lookup of another login": {true, issuer + "bob-2", http.MethodGet, unknown, "pending 1", 1},
			"empty lookup of another login":  {true, issuer + "bob-2", http.MethodGet, missing, "pending 1", 1},
		} {
			t.Run(change+" during "+name, func(t *testing.T) {
				db, _ := newDatabase(t)
				pr := mustOpenRegistered(t, db)
				r := refreshing(pr)
				a := refreshes(t, db, r)
				reg := a.mustStart(t)
				if tt.earlier {
					mustSend(t, db, a, reg)
				}
				if tt.login != "" {
					r.Author.Subject = tt.login
				}
				x := newDispatch(t, reg, func(d pulls.Dispatcher) (pulls.PullRequest, error) { return d.Refresh(t.Context(), db, r) })

				failing := x
				srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					if req.Method != tt.method {
						x.ServeHTTP(w, req)
						return
					}
					if err := commit(req.Context(), db, pr); err != nil {
						t.Errorf("%s: %v", change, err)
					}
					tt.answer(w, req)
				}))
				defer srv.Close()
				failing.d.Storage = client.New(srv.URL, nil, srv.Client()).WithToken(dispatchToken)
				failing.fails(t, "first try", pulls.ErrSuperseded)
				wantSends(t, db, "first try", reg, tt.sends)

				x.fails(t, "retry", pulls.ErrSuperseded)
				wantSends(t, db, "retry", reg, tt.sends)
				x.want("retry", tt.lookups, 0, 0)
				wantHidden(t, db, reg)
			})
		}
	}
}

func TestDispatchSuperseded(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	r := refreshing(pr)
	x := newDispatch(t, refreshes(t, db, r).mustStart(t), func(d pulls.Dispatcher) (pulls.PullRequest, error) {
		return d.Refresh(t.Context(), db, r)
	})
	x.answers = []http.HandlerFunc{func(w http.ResponseWriter, req *http.Request) {
		if _, err := pulls.Close(req.Context(), db, closing(pr)); err != nil {
			t.Errorf("Close: %v", err)
		}
		x.commit(w, req)
	}}
	setRepositoryName(t, db, "old", "name")
	x.fails(t, "closed during the send", pulls.ErrSuperseded)
	x.fails(t, "retry", pulls.ErrSuperseded)
	if got := repositoryName(t, db, pr.ID); got != "old/name" {
		t.Errorf("superseded: repository name %q, want the earlier one", got)
	}
	x.want("retry", 0, 1, 1)
	if got := mustGet(t, db, pr.ID); got.Version != pr.Version || got.State != "closed" {
		t.Errorf("got %+v, want the closed pull request at its first version", got)
	}
}

// Storage can't register a version of a pull request that it doesn't know.
func TestDispatchUnregisteredPullRequest(t *testing.T) {
	db, _ := newDatabase(t)
	r := refreshing(mustOpen(t, db, request()))
	x := newDispatch(t, refreshes(t, db, r).mustStart(t), func(d pulls.Dispatcher) (pulls.PullRequest, error) {
		return d.Refresh(t.Context(), db, r)
	})
	x.fails(t, "unregistered pull request", pulls.ErrMismatch)
	x.want("unregistered pull request", 0, 0, 0)
}

// Nothing is started or sent for a request without a registration.
func TestDispatchNotStarted(t *testing.T) {
	db, _ := newDatabase(t)
	for _, credential := range []string{"", forgeCredential} {
		d := pulls.Dispatcher{Credential: credential}
		if got, err := d.Open(t.Context(), db, request()); !errors.Is(err, pulls.ErrNotFound) {
			t.Errorf("Open: got %+v, %v, want ErrNotFound", got, err)
		}
		r := refreshing(pulls.PullRequest{RepositoryID: repo, ID: repo, Version: pulls.Version{ID: repo}})
		if got, err := d.Refresh(t.Context(), db, r); !errors.Is(err, pulls.ErrNotFound) {
			t.Errorf("Refresh: got %+v, %v, want ErrNotFound", got, err)
		}
	}
	wantKeys(t, db, 0)
}

func TestDispatchInvalid(t *testing.T) {
	var d pulls.Dispatcher
	if _, err := d.Open(t.Context(), nil, pulls.OpenRequest{}); !errors.Is(err, pulls.ErrInvalid) {
		t.Errorf("Open: got %v, want ErrInvalid", err)
	}
	if _, err := d.Refresh(t.Context(), nil, pulls.RefreshRequest{}); !errors.Is(err, pulls.ErrInvalid) {
		t.Errorf("Refresh: got %v, want ErrInvalid", err)
	}
}
