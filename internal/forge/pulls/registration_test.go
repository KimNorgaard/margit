package pulls_test

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const marker = "initial-01JM0000000000000000000000"

// attempt is a request that registers a version.
type attempt struct {
	author      pulls.Actor
	start, load func() (pulls.Registration, error)
	publish     func(storageapiv1.Registration) (pulls.PullRequest, error)
}

func opens(t *testing.T, db *sql.DB, r pulls.OpenRequest) attempt {
	t.Helper()
	return attempt{
		author: r.Opener,
		start:  func() (pulls.Registration, error) { return pulls.StartOpenRegistration(t.Context(), db, r, marker) },
		load:   func() (pulls.Registration, error) { return pulls.LoadOpenRegistration(t.Context(), db, r) },
		publish: func(got storageapiv1.Registration) (pulls.PullRequest, error) {
			return pulls.PublishOpen(t.Context(), db, r, pulls.Publication{Registration: got, Org: "acme", Repo: "app"})
		},
	}
}

func refreshes(t *testing.T, db *sql.DB, r pulls.RefreshRequest) attempt {
	t.Helper()
	return attempt{
		author: r.Author,
		start: func() (pulls.Registration, error) {
			return pulls.StartRefreshRegistration(t.Context(), db, r, marker)
		},
		load: func() (pulls.Registration, error) { return pulls.LoadRefreshRegistration(t.Context(), db, r) },
		publish: func(got storageapiv1.Registration) (pulls.PullRequest, error) {
			return pulls.PublishRefresh(t.Context(), db, r, pulls.Publication{Registration: got, Org: "acme", Repo: "app"})
		},
	}
}

// eachAttempt runs f in a new database for a first version and for a later one.
func eachAttempt(t *testing.T, f func(t *testing.T, db *sql.DB, a attempt)) {
	t.Helper()
	t.Run("first version", func(t *testing.T) {
		db, _ := newDatabase(t)
		f(t, db, opens(t, db, request()))
	})
	t.Run("later version", func(t *testing.T) {
		db, _ := newDatabase(t)
		f(t, db, refreshes(t, db, refreshing(mustOpenRegistered(t, db))))
	})
}

func (a attempt) mustStart(t *testing.T) pulls.Registration {
	t.Helper()
	reg, err := a.start()
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	return reg
}

// want checks what both functions return for a.
func (a attempt) want(t *testing.T, name string, want pulls.Registration, wantErr error) {
	t.Helper()
	for step, f := range map[string]func() (pulls.Registration, error){"start": a.start, "load": a.load} {
		if got, err := f(); got != want || !errors.Is(err, wantErr) {
			t.Errorf("%s, %s: got %+v, %v, want %+v, %v", name, step, got, err, want, wantErr)
		}
	}
}

func mustSend(t *testing.T, db *sql.DB, a attempt, reg pulls.Registration) *pulls.Send {
	t.Helper()
	s, err := pulls.StartSend(t.Context(), db, reg, a.author)
	if err != nil {
		t.Fatalf("StartSend: %v", err)
	}
	return s
}

func mustRefuse(t *testing.T, db *sql.DB, s *pulls.Send, final bool) {
	t.Helper()
	if err := refusing(t, db, s, final)(); err != nil {
		t.Fatalf("RecordRefusal: %v", err)
	}
}

// refusing returns a call of RecordRefusal for inOrder.
func refusing(t *testing.T, db *sql.DB, s *pulls.Send, final bool) func() error {
	t.Helper()
	return func() error {
		_, err := s.RecordRefusal(t.Context(), db, final)
		return err
	}
}

// wantSends checks the state and the number of unresolved sends of reg.
func wantSends(t *testing.T, db *sql.DB, name string, reg pulls.Registration, want string) {
	t.Helper()
	var got string
	err := db.QueryRowContext(t.Context(), `
SELECT concat_ws(' ', state, unresolved_sends) FROM margit_collaboration.pull_request_registrations
WHERE repository_id = $1 AND pull_request_id = $2 AND version_id = $3`,
		reg.RepositoryID, reg.PullRequestID, reg.Version.ID).Scan(&got)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("%s: state and unresolved sends are %s, want %s", name, got, want)
	}
}

// wantRegistrations checks the number of pending registrations.
func wantRegistrations(t *testing.T, db *sql.DB, want int) {
	t.Helper()
	var got int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM margit_collaboration.pull_request_registrations WHERE state = 'pending'`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("%d pending registrations, want %d", got, want)
	}
}

// inOrder makes both calls wait for the row of reg, first before second, and
// returns their errors. PostgreSQL gives a row to its waiters in order.
func inOrder(t *testing.T, db *sql.DB, reg pulls.Registration, first, second func() error) (firstErr, secondErr error) {
	t.Helper()
	return inOrderAfter(t, db, holding(t, db, `
SELECT FROM margit_collaboration.pull_request_registrations
WHERE repository_id = $1 AND pull_request_id = $2 AND version_id = $3 FOR UPDATE`,
		reg.RepositoryID, reg.PullRequestID, reg.Version.ID), first, second)
}

// inOrderAfter is inOrder for the row that holding locked before it returned
// release.
func inOrderAfter(t *testing.T, db *sql.DB, release func(), first, second func() error) (firstErr, secondErr error) {
	t.Helper()
	var results [2]chan error
	for i, call := range []func() error{first, second} {
		results[i] = make(chan error, 1)
		go func() { results[i] <- call() }()
		waitForLocks(t, db, i+1)
	}
	release()
	return <-results[0], <-results[1]
}

// holding runs the query lock in a transaction that stays open until release or
// the end of the test.
func holding(t *testing.T, db *sql.DB, lock string, args ...any) (release func()) {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	res, err := tx.ExecContext(t.Context(), lock, args...)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("locked %d rows, %v, want 1", n, err)
	}
	return func() {
		t.Helper()
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
}

// waitForLocks returns when want calls wait for a lock.
func waitForLocks(t *testing.T, db *sql.DB, want int) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		var waiting int
		if err := db.QueryRowContext(t.Context(), `
SELECT count(*) FROM pg_stat_activity
WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d calls wait for a lock, want %d", waiting, want)
		}
	}
}

func TestStartOpenRegistration(t *testing.T) {
	db, _ := newDatabase(t)
	r := request()
	a := opens(t, db, r)
	if got, err := a.load(); !errors.Is(err, pulls.ErrNotFound) {
		t.Errorf("load before the start: got %+v, %v, want ErrNotFound", got, err)
	}
	reg := a.mustStart(t)
	want := pulls.Registration{
		RepositoryID: repo, PullRequestID: reg.PullRequestID, Marker: marker, State: "pending",
		Version: pulls.Version{
			ID: reg.Version.ID, Author: r.Opener, SourceRef: r.SourceRef, TargetRef: r.TargetRef,
			SourceOID: r.SourceOID, TargetOID: r.TargetOID, MergeBaseOID: r.MergeBaseOID, CreatedAt: reg.Version.CreatedAt,
		},
	}
	if reg != want {
		t.Errorf("got %+v, want %+v", reg, want)
	}
	a.want(t, "same request", reg, nil)
	opens(t, db, moved(r)).want(t, "moved branches", reg, nil)
	login := r
	login.Opener.Subject = issuer + "alice-2"
	opens(t, db, login).want(t, "second login", reg, nil)

	for name, change := range map[string]func(*pulls.OpenRequest){
		"title":       func(r *pulls.OpenRequest) { r.Title = "Other" },
		"description": func(r *pulls.OpenRequest) { r.Description = "Other" },
		"source":      func(r *pulls.OpenRequest) { r.SourceRef = "refs/heads/other" },
	} {
		other := r
		change(&other)
		opens(t, db, other).want(t, "other "+name, pulls.Registration{}, pulls.ErrConflict)
	}
	other := r
	other.Opener.AccountID = bob
	if got, err := opens(t, db, other).load(); !errors.Is(err, pulls.ErrNotFound) {
		t.Errorf("another account: got %+v, %v, want ErrNotFound", got, err)
	}

	// Nothing that existed before registrations shows this one.
	if prs, _, err := pulls.List(t.Context(), db, repo, "", 10); len(prs) != 0 || err != nil {
		t.Errorf("List: got %+v, %v", prs, err)
	}
	if got, err := pulls.Get(t.Context(), db, repo, reg.PullRequestID); !errors.Is(err, pulls.ErrNotFound) {
		t.Errorf("Get: got %+v, %v, want ErrNotFound", got, err)
	}
	if got, err := pulls.Replay(t.Context(), db, r); got != (pulls.PullRequest{}) || !errors.Is(err, pulls.ErrUnpublished) {
		t.Errorf("Replay: got %+v, %v, want only ErrUnpublished", got, err)
	}
	if got, err := pulls.Open(t.Context(), db, r); got != (pulls.PullRequest{}) || !errors.Is(err, pulls.ErrUnpublished) {
		t.Errorf("Open: got %+v, %v, want only ErrUnpublished", got, err)
	}
	wantRows(t, db, 0)
	wantKeys(t, db, 1)

	mustPublish(t, a, answer(reg))
	a.want(t, "published", pulls.Registration{}, pulls.ErrPublished)
	if got, err := pulls.Replay(t.Context(), db, r); err != nil || got.ID != reg.PullRequestID || got.Version.ID != reg.Version.ID {
		t.Errorf("Replay after publication: got %+v, %v, want the registered version", got, err)
	}
}

func TestStartRefreshRegistration(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpen(t, db, request())
	r := refreshing(pr)
	a := refreshes(t, db, r)
	reg := a.mustStart(t)
	want := pulls.Registration{
		RepositoryID: repo, PullRequestID: pr.ID, ExpectedVersionID: pr.Version.ID, Marker: marker, State: "pending",
		Version: pulls.Version{
			ID: reg.Version.ID, Author: r.Author, SourceRef: pr.Version.SourceRef, TargetRef: pr.Version.TargetRef,
			SourceOID: r.SourceOID, TargetOID: r.TargetOID, MergeBaseOID: r.MergeBaseOID, CreatedAt: reg.Version.CreatedAt,
		},
	}
	if reg != want {
		t.Errorf("got %+v, want %+v", reg, want)
	}
	a.want(t, "same request", reg, nil)

	wantRefused(t, db, "same key without registration", r, pulls.ErrUnpublished)
	if got, err := pulls.GetVersion(t.Context(), db, repo, pr.ID, reg.Version.ID); !errors.Is(err, pulls.ErrNotFound) {
		t.Errorf("GetVersion: got %+v, %v, want ErrNotFound", got, err)
	}
	c := comment(pr)
	c.Version.VersionID = reg.Version.ID
	if got, err := pulls.AddComment(t.Context(), db, c); !errors.Is(err, pulls.ErrNotFound) {
		t.Errorf("AddComment: got %+v, %v, want ErrNotFound", got, err)
	}
	end := closing(pr)
	end.Closer, end.IdempotencyKey = r.Author, r.IdempotencyKey
	if got, err := pulls.Close(t.Context(), db, end); !errors.Is(err, pulls.ErrConflict) {
		t.Errorf("Close with the key: got %+v, %v, want ErrConflict", got, err)
	}
	if got := mustGet(t, db, pr.ID); got != pr {
		t.Errorf("got %+v, want the unchanged %+v", got, pr)
	}
	wantVersions(t, db, 1)

	// A pending refresh blocks no other one, and stays readable after it.
	r.IdempotencyKey = "refresh-2"
	current := mustRefresh(t, db, r)
	a.want(t, "after another refresh", reg, nil)
	r.IdempotencyKey = "refresh-3"
	stale := refreshes(t, db, r)
	if got, err := stale.start(); !errors.Is(err, pulls.ErrStale) {
		t.Errorf("stale version: got %+v, %v, want ErrStale", got, err)
	}
	mustClose(t, db, closing(current))
	a.want(t, "after a close", reg, nil)
	if got, err := stale.start(); !errors.Is(err, pulls.ErrClosed) {
		t.Errorf("closed: got %+v, %v, want ErrClosed", got, err)
	}
	r.Version.VersionID = reg.Version.ID
	if got, err := refreshes(t, db, r).start(); !errors.Is(err, pulls.ErrNotFound) {
		t.Errorf("a pending version as the expected one: got %+v, %v, want ErrNotFound", got, err)
	}
	r.IdempotencyKey = "refresh-1"
	refreshes(t, db, r).want(t, "key of another version", pulls.Registration{}, pulls.ErrConflict)
	wantRegistrations(t, db, 1)
}

// A request that got its result without registration never starts one.
func TestRegistrationAfterResult(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpen(t, db, request())
	mustRefresh(t, db, refreshing(pr))
	opens(t, db, request()).want(t, "open", pulls.Registration{}, pulls.ErrPublished)
	refreshes(t, db, refreshing(pr)).want(t, "refresh", pulls.Registration{}, pulls.ErrPublished)
	wantRegistrations(t, db, 0)
}

func TestRegistrationInvalid(t *testing.T) {
	open, refresh := request(), refreshing(pulls.PullRequest{})
	open.IdempotencyKey, refresh.IdempotencyKey = "", ""
	opens(t, nil, open).want(t, "open without a key", pulls.Registration{}, pulls.ErrInvalid)
	refreshes(t, nil, refresh).want(t, "refresh without a key", pulls.Registration{}, pulls.ErrInvalid)
}

func TestRegistrationRefusesRestoredMarker(t *testing.T) {
	db, _ := newDatabase(t)
	restored := strings.Replace(marker, "initial", "restored", 1)
	if got, err := pulls.StartOpenRegistration(t.Context(), db, request(), restored); err == nil {
		t.Errorf("got %+v, want an error", got)
	}
	wantKeys(t, db, 0)
}

func TestSends(t *testing.T) {
	eachAttempt(t, func(t *testing.T, db *sql.DB, a attempt) {
		t.Helper()
		reg := a.mustStart(t)
		for name, sender := range map[string]pulls.Actor{
			"another login":   {AccountID: a.author.AccountID, Subject: issuer + "other"},
			"another account": {AccountID: "01JF0000000000000000000009", Subject: a.author.Subject},
		} {
			if _, err := pulls.StartSend(t.Context(), db, reg, sender); !errors.Is(err, pulls.ErrOtherLogin) {
				t.Errorf("%s: got %v, want ErrOtherLogin", name, err)
			}
			replaced := reg
			replaced.Version.Author = sender
			if _, err := pulls.StartSend(t.Context(), db, replaced, sender); !errors.Is(err, pulls.ErrOtherLogin) {
				t.Errorf("%s as the author in the argument: got %v, want ErrOtherLogin", name, err)
			}
		}
		wantSends(t, db, "before any send", reg, "pending 0")

		mustRefuse(t, db, mustSend(t, db, a, reg), false)
		wantSends(t, db, "after a conflict", reg, "pending 0")

		// The outcome of the first send is unknown while the second is refused.
		first, second := mustSend(t, db, a, reg), mustSend(t, db, a, reg)
		wantSends(t, db, "two sends", reg, "pending 2")
		mustRefuse(t, db, second, true)
		if err := refusing(t, db, second, true)(); err == nil {
			t.Error("a second result of one send was recorded")
		}
		wantSends(t, db, "first send unresolved", reg, "pending 1")
		a.want(t, "first send unresolved", reg, nil)

		mustRefuse(t, db, first, true)
		wantSends(t, db, "every send refused", reg, "refused 0")
		if _, err := pulls.StartSend(t.Context(), db, reg, a.author); !errors.Is(err, pulls.ErrNotPending) {
			t.Errorf("send after the end: got %v, want ErrNotPending", err)
		}
		reg.State = "refused"
		a.want(t, "ended", reg, nil)
	})
}

// A copy made before the first result is the same send, so it can't subtract
// another one.
func TestCopiedSend(t *testing.T) {
	eachAttempt(t, func(t *testing.T, db *sql.DB, a attempt) {
		t.Helper()
		reg := a.mustStart(t)
		other, original := mustSend(t, db, a, reg), mustSend(t, db, a, reg)
		copied := *original
		mustRefuse(t, db, original, true)
		if err := refusing(t, db, &copied, true)(); err == nil {
			t.Error("a copy recorded the result again")
		}
		wantSends(t, db, "other send unresolved", reg, "pending 1")
		mustRefuse(t, db, other, true)
		wantSends(t, db, "every send refused", reg, "refused 0")
	})
}

// Only a refusal that is recorded while no other send is counted ends the
// attempt, so a send that is about to start has two outcomes.
func TestSendRacesRefusal(t *testing.T) {
	eachAttempt(t, func(t *testing.T, db *sql.DB, a attempt) {
		t.Helper()
		reg := a.mustStart(t)
		refused := mustSend(t, db, a, reg)
		var next *pulls.Send
		send := func() (err error) {
			next, err = pulls.StartSend(t.Context(), db, reg, a.author)
			return err
		}
		if sendErr, err := inOrder(t, db, reg, send, refusing(t, db, refused, true)); sendErr != nil || err != nil {
			t.Fatalf("send first: StartSend got %v and RecordRefusal %v", sendErr, err)
		}
		wantSends(t, db, "send first", reg, "pending 1")

		refused = next
		if err, sendErr := inOrder(t, db, reg, refusing(t, db, refused, true), send); err != nil || !errors.Is(sendErr, pulls.ErrNotPending) {
			t.Fatalf("refusal first: RecordRefusal got %v and StartSend %v, want ErrNotPending", err, sendErr)
		}
		wantSends(t, db, "refusal first", reg, "refused 0")
	})
}

// Two pods send one registration. The second registers it, and the first is
// refused.
func TestRefusalRacesPublication(t *testing.T) {
	for name, refusalFirst := range map[string]bool{"refusal first": true, "publication first": false} {
		t.Run(name, func(t *testing.T) {
			eachAttempt(t, func(t *testing.T, db *sql.DB, a attempt) {
				t.Helper()
				reg := a.mustStart(t)
				refused := mustSend(t, db, a, reg)
				mustSend(t, db, a, reg)
				first := refusing(t, db, refused, true)
				second := func() error {
					_, err := a.publish(answer(reg))
					return err
				}
				if !refusalFirst {
					first, second = second, first
				}
				if firstErr, secondErr := inOrder(t, db, reg, first, second); firstErr != nil || secondErr != nil {
					t.Fatalf("got %v and %v", firstErr, secondErr)
				}
				wantSends(t, db, "both", reg, "published 1")
				a.want(t, "published", pulls.Registration{}, pulls.ErrPublished)
				if _, err := pulls.StartSend(t.Context(), db, reg, a.author); !errors.Is(err, pulls.ErrNotPending) {
					t.Errorf("send after publication: got %v, want ErrNotPending", err)
				}
				if got := mustGet(t, db, reg.PullRequestID); got.Version.ID != reg.Version.ID {
					t.Errorf("current version %s, want %s", got.Version.ID, reg.Version.ID)
				}
			})
		})
	}
}

func TestConcurrentRegistrationStart(t *testing.T) {
	eachAttempt(t, func(t *testing.T, db *sql.DB, a attempt) {
		t.Helper()
		type result struct {
			reg pulls.Registration
			err error
		}
		const n = 8
		start, results := make(chan struct{}), make(chan result, n)
		for range n {
			go func() {
				<-start
				reg, err := a.start()
				results <- result{reg, err}
			}()
		}
		close(start)
		first := <-results
		if first.err != nil {
			t.Errorf("start: %v", first.err)
		}
		for range n - 1 {
			if r := <-results; r != first {
				t.Errorf("got %+v, want %+v", r, first)
			}
		}
		wantRegistrations(t, db, 1)
	})
}

// One request with one key either opens a pull request without registration or
// starts one, whichever commits first.
func TestRegistrationRacesOpen(t *testing.T) {
	db, _ := newDatabase(t)
	const n = 8
	opened := 0
	for i := range n {
		r := request()
		r.IdempotencyKey = fmt.Sprintf("key-%d", i)
		start, done := make(chan struct{}), make(chan error, 1)
		go func() {
			<-start
			_, err := pulls.Open(t.Context(), db, r)
			done <- err
		}()
		close(start)
		_, err := opens(t, db, r).start()
		openErr := <-done
		switch {
		case openErr == nil && errors.Is(err, pulls.ErrPublished):
			opened++
		case err == nil && errors.Is(openErr, pulls.ErrUnpublished):
		default:
			t.Fatalf("Open got %v and the registration %v, want one success", openErr, err)
		}
	}
	wantRows(t, db, opened)
	wantRegistrations(t, db, n-opened)
	wantKeys(t, db, n)
}

func TestRegistrationLostReplies(t *testing.T) {
	db, cfg := newDatabase(t)
	a := opens(t, db, request())

	faulty, lost := losingCommits(t, cfg)
	if got, err := opens(t, faulty, request()).start(); err == nil || !lost.Load() {
		t.Fatalf("got %+v, %v, want a lost reply", got, err)
	}
	reg := a.mustStart(t)
	wantRegistrations(t, db, 1)

	// The caller doesn't make this send, but it stays counted.
	faulty, lost = losingCommits(t, cfg)
	if _, err := pulls.StartSend(t.Context(), faulty, reg, a.author); err == nil || !lost.Load() {
		t.Fatalf("StartSend: got %v, want a lost reply", err)
	}
	wantSends(t, db, "lost reply to a start", reg, "pending 1")

	// A second try to record the refusal would subtract the other send.
	s := mustSend(t, db, a, reg)
	faulty, lost = losingCommits(t, cfg)
	if err := refusing(t, faulty, s, true)(); err == nil || !lost.Load() {
		t.Fatalf("RecordRefusal: got %v, want a lost reply", err)
	}
	if err := refusing(t, db, s, true)(); err == nil {
		t.Error("a result was recorded again after a lost reply")
	}
	wantSends(t, db, "lost reply to a refusal", reg, "pending 1")
}
