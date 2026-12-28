package pulls_test

import (
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// answer returns what storage answers for reg. For a refresh, the pull request
// was opened by request and has only its first version.
func answer(reg pulls.Registration) storageapiv1.Registration {
	v, first := reg.Version, reg.ExpectedVersionID
	if first == "" {
		first = v.ID
	}
	opener := request().Opener
	return storageapiv1.Registration{
		RepositoryId: reg.RepositoryID, Marker: reg.Marker, PullRequestId: reg.PullRequestID, VersionId: v.ID,
		OpenerAccountId: opener.AccountID, OpenerSubject: opener.Subject, FirstVersionId: first,
		AuthorAccountId: v.Author.AccountID, AuthorSubject: v.Author.Subject,
		SourceRef: strings.ToValidUTF8(v.SourceRef, "\uFFFD"), SourceRefRaw: []byte(v.SourceRef),
		TargetRef: v.TargetRef, TargetRefRaw: []byte(v.TargetRef),
		SourceOid: v.SourceOID, TargetOid: v.TargetOID, MergeBase: v.MergeBaseOID,
	}
}

// automatic returns got as storage answers for a version that a forge registered
// by itself.
func automatic(got storageapiv1.Registration) storageapiv1.Registration {
	got.Automatic, got.AuthorAccountId, got.AuthorSubject = true, "", ""
	return got
}

func mustPublish(t *testing.T, a attempt, got storageapiv1.Registration) pulls.PullRequest {
	t.Helper()
	pr, err := a.publish(got)
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	return pr
}

// mustOpenRegistered publishes request with its registration.
func mustOpenRegistered(t *testing.T, db *sql.DB) pulls.PullRequest {
	t.Helper()
	a := opens(t, db, request())
	return mustPublish(t, a, answer(a.mustStart(t)))
}

// wantHidden checks that no read of the package shows the version of reg.
func wantHidden(t *testing.T, db *sql.DB, reg pulls.Registration) {
	t.Helper()
	if got, err := pulls.GetVersion(t.Context(), db, repo, reg.PullRequestID, reg.Version.ID); !errors.Is(err, pulls.ErrNotFound) {
		t.Errorf("GetVersion: got %+v, %v, want ErrNotFound", got, err)
	}
	versions, current, _, err := pulls.ListVersions(t.Context(), db, repo, reg.PullRequestID, "", 10)
	if opening := reg.ExpectedVersionID == ""; opening != errors.Is(err, pulls.ErrNotFound) || !opening && err != nil {
		t.Errorf("ListVersions: got error %v, first version %v", err, opening)
	}
	if current == reg.Version.ID || slices.ContainsFunc(versions, func(v pulls.Version) bool { return v.ID == reg.Version.ID }) {
		t.Errorf("ListVersions shows %s in %+v, current %s", reg.Version.ID, versions, current)
	}
	prs, _, err := pulls.List(t.Context(), db, repo, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, pr := range prs {
		if pr.Version.ID == reg.Version.ID || reg.ExpectedVersionID == "" {
			t.Errorf("List shows %+v", pr)
		}
	}
	if reg.ExpectedVersionID == "" {
		if got, err := pulls.Get(t.Context(), db, repo, reg.PullRequestID); !errors.Is(err, pulls.ErrNotFound) {
			t.Errorf("Get: got %+v, %v, want ErrNotFound", got, err)
		}
	}
}

// wantPublished checks that pr is stored and shows exactly what reg recorded.
func wantPublished(t *testing.T, db *sql.DB, pr pulls.PullRequest, reg pulls.Registration) {
	t.Helper()
	if pr.RepositoryID != reg.RepositoryID || pr.ID != reg.PullRequestID || pr.Version != reg.Version ||
		pr.Opener != request().Opener || pr.Title != request().Title || pr.State != "open" || !pr.Registered {
		t.Errorf("published %+v, want the values of %+v", pr, reg)
	}
	if got := mustGet(t, db, pr.ID); got != pr {
		t.Errorf("Get: got %+v, want %+v", got, pr)
	}
}

// registeredKey returns the key of reg and the transaction that wrote it last,
// which an UPDATE changes even if it sets the same values.
func registeredKey(t *testing.T, db *sql.DB, reg pulls.Registration) string {
	t.Helper()
	var key string
	if err := db.QueryRowContext(t.Context(), `
SELECT concat_ws(' ', k.xmin, k::text) FROM margit_collaboration.idempotency_keys k
WHERE k.repository_id = $1 AND k.registration_version_id = $2`, reg.RepositoryID, reg.Version.ID).Scan(&key); err != nil {
		t.Fatal(err)
	}
	return key
}

func TestPublish(t *testing.T) {
	eachAttempt(t, func(t *testing.T, db *sql.DB, a attempt) {
		t.Helper()
		reg := a.mustStart(t)
		key := registeredKey(t, db, reg)
		wantHidden(t, db, reg)
		mustSend(t, db, a, reg)
		pr := mustPublish(t, a, answer(reg))
		wantPublished(t, db, pr, reg)
		wantSends(t, db, "published", reg, "published 1")
		a.want(t, "published", pulls.Registration{}, pulls.ErrPublished)
		if got := mustPublish(t, a, answer(reg)); got != pr {
			t.Errorf("retry: got %+v, want %+v", got, pr)
		}
		if got := registeredKey(t, db, reg); got != key {
			t.Errorf("the publication changed the key from %s to %s", key, got)
		}
	})
}

// A retry returns the first version, but the description that is stored now.
func TestPublishReplay(t *testing.T) {
	db, _ := newDatabase(t)
	r := request()
	r.Description = "First"
	a := opens(t, db, r)
	openReg := a.mustStart(t)
	opened := mustPublish(t, a, answer(openReg))
	if opened.Description != "First" || opened.DescriptionRevision != 1 {
		t.Errorf("published with %+v", opened)
	}

	second := refreshing(opened)
	b := refreshes(t, db, second)
	refreshReg := b.mustStart(t)
	refreshed := mustPublish(t, b, answer(refreshReg))

	// The first version stays that of the opening for every later one.
	third := refreshing(refreshed)
	third.IdempotencyKey = "refresh-2"
	c := refreshes(t, db, third)
	last := answer(c.mustStart(t))
	if got, err := c.publish(last); !errors.Is(err, pulls.ErrMismatch) {
		t.Errorf("the previous version as the first: got %+v, %v, want ErrMismatch", got, err)
	}
	last.FirstVersionId = opened.Version.ID
	latest := mustPublish(t, c, last)

	edited := mustEdit(t, db, editing(latest, "Second"))
	mustClose(t, db, closing(edited))
	for name, tt := range map[string]struct {
		a    attempt
		reg  pulls.Registration
		want pulls.PullRequest
	}{
		"open":    {a, openReg, opened},
		"refresh": {b, refreshReg, refreshed},
	} {
		want := tt.want
		want.Description, want.DescriptionRevision, want.DescriptionEditedAt = edited.Description, edited.DescriptionRevision, edited.DescriptionEditedAt
		if got := mustPublish(t, tt.a, answer(tt.reg)); got != want {
			t.Errorf("%s: got %+v, want %+v", name, got, want)
		}
	}
	if got, err := pulls.Replay(t.Context(), db, r); err != nil || got.Version != opened.Version || got.Description != "Second" {
		t.Errorf("Replay: got %+v, %v", got, err)
	}
	if got, done, err := pulls.StartRefresh(t.Context(), db, second); err != nil || !done || got.Version != refreshed.Version || got.Description != "Second" {
		t.Errorf("StartRefresh: got %+v, %v, %v", got, done, err)
	}
	wantVersions(t, db, 3)
}

// The list is in descending order of ID, and created_at agrees with it even if a
// registration is published after a newer one.
func TestPublishDelayed(t *testing.T) {
	db, _ := newDatabase(t)
	a := opens(t, db, request())
	older := a.mustStart(t)

	// IDs from one millisecond are in either order.
	time.Sleep(2 * time.Millisecond)
	r := request()
	r.IdempotencyKey = "key-2"
	b := opens(t, db, r)
	newer := b.mustStart(t)
	second := mustPublish(t, b, answer(newer))
	first := mustPublish(t, a, answer(older))

	for _, tt := range []struct {
		pr  pulls.PullRequest
		reg pulls.Registration
	}{{first, older}, {second, newer}} {
		wantPublished(t, db, tt.pr, tt.reg)
		if !tt.pr.CreatedAt.Equal(tt.reg.Version.CreatedAt) {
			t.Errorf("created at %v, want the start of the registration at %v", tt.pr.CreatedAt, tt.reg.Version.CreatedAt)
		}
	}
	if !first.CreatedAt.Before(second.CreatedAt) {
		t.Errorf("created at %v and %v, want the order of the starts", first.CreatedAt, second.CreatedAt)
	}
	prs, more, err := pulls.List(t.Context(), db, repo, "", 10)
	if want := []pulls.PullRequest{second, first}; err != nil || more || !slices.Equal(prs, want) {
		t.Errorf("List: got %+v, %v, %v, want %+v", prs, more, err, want)
	}

	// A refresh that is published late keeps the time of its start too.
	c := refreshes(t, db, refreshing(first))
	reg := c.mustStart(t)
	time.Sleep(2 * time.Millisecond)
	pr := mustPublish(t, c, answer(reg))
	wantPublished(t, db, pr, reg)
	if !pr.CreatedAt.Equal(first.CreatedAt) {
		t.Errorf("a refresh changed the creation time from %v to %v", first.CreatedAt, pr.CreatedAt)
	}
}

func TestPublishMismatch(t *testing.T) {
	eachAttempt(t, func(t *testing.T, db *sql.DB, a attempt) {
		t.Helper()
		reg := a.mustStart(t)
		typ := reflect.TypeFor[storageapiv1.Registration]()
		for i := range typ.NumField() {
			name := typ.Field(i).Name
			if name == "SourceRef" || name == "TargetRef" {
				continue
			}
			got := answer(reg)
			switch field := reflect.ValueOf(&got).Elem().Field(i); field.Interface().(type) {
			case string:
				field.SetString(field.String() + "x")
			case []byte:
				field.SetBytes(append(field.Bytes(), 'x'))
			case bool:
				field.SetBool(!field.Bool())
			default:
				t.Fatalf("%s has another type", name)
			}
			if pr, err := a.publish(got); pr != (pulls.PullRequest{}) || !errors.Is(err, pulls.ErrMismatch) {
				t.Errorf("%s: got %+v, %v, want ErrMismatch", name, pr, err)
			}
		}
		if pr, err := a.publish(storageapiv1.Registration{}); !errors.Is(err, pulls.ErrMismatch) {
			t.Errorf("no answer: got %+v, %v, want ErrMismatch", pr, err)
		}
		if pr, err := a.publish(automatic(answer(reg))); pr != (pulls.PullRequest{}) || !errors.Is(err, pulls.ErrMismatch) {
			t.Errorf("automatic version: got %+v, %v, want ErrMismatch", pr, err)
		}
		wantSends(t, db, "mismatch", reg, "pending 0")
		wantHidden(t, db, reg)
		wantPublished(t, db, mustPublish(t, a, answer(reg)), reg)
	})
}

// The key and the account decide which registration is published, and not the
// IDs in storage's answer.
func TestPublishKeyBinding(t *testing.T) {
	db, _ := newDatabase(t)
	r := request()
	a := opens(t, db, r)
	reg := a.mustStart(t)
	second := r
	second.IdempotencyKey = "key-2"
	otherReg := opens(t, db, second).mustStart(t)

	for name, tt := range map[string]struct {
		change func(*pulls.OpenRequest)
		want   error
	}{
		"another account":    {func(r *pulls.OpenRequest) { r.Opener.AccountID = bob }, pulls.ErrNotFound},
		"another repository": {func(r *pulls.OpenRequest) { r.RepositoryID = otherRepo }, pulls.ErrNotFound},
		"unused key":         {func(r *pulls.OpenRequest) { r.IdempotencyKey = "key-3" }, pulls.ErrNotFound},
		"another title":      {func(r *pulls.OpenRequest) { r.Title = "Other" }, pulls.ErrConflict},
		"no key":             {func(r *pulls.OpenRequest) { r.IdempotencyKey = "" }, pulls.ErrInvalid},
	} {
		other := r
		tt.change(&other)
		if got, err := opens(t, db, other).publish(answer(reg)); got != (pulls.PullRequest{}) || !errors.Is(err, tt.want) {
			t.Errorf("%s: got %+v, %v, want %v", name, got, err, tt.want)
		}
	}
	if got, err := a.publish(answer(otherReg)); !errors.Is(err, pulls.ErrMismatch) {
		t.Errorf("the registration of another key: got %+v, %v, want ErrMismatch", got, err)
	}
	refresh := pulls.RefreshRequest{
		Version: pulls.VersionRef{RepositoryID: repo, PullRequestID: reg.PullRequestID, VersionID: reg.Version.ID},
		Author:  r.Opener, IdempotencyKey: r.IdempotencyKey,
	}
	if got, err := refreshes(t, db, refresh).publish(answer(reg)); !errors.Is(err, pulls.ErrConflict) {
		t.Errorf("a refresh with the key: got %+v, %v, want ErrConflict", got, err)
	}
	refresh.IdempotencyKey = ""
	if got, err := refreshes(t, db, refresh).publish(answer(reg)); !errors.Is(err, pulls.ErrInvalid) {
		t.Errorf("a refresh without a key: got %+v, %v, want ErrInvalid", got, err)
	}
	wantRows(t, db, 0)
	wantRegistrations(t, db, 2)

	// Another login can finish the request, but doesn't become the opener.
	login := moved(r)
	login.Opener.Subject = issuer + "alice-2"
	wantPublished(t, db, mustPublish(t, opens(t, db, login), answer(reg)), reg)
	wantRegistrations(t, db, 1)
}

func TestPublishRefused(t *testing.T) {
	eachAttempt(t, func(t *testing.T, db *sql.DB, a attempt) {
		t.Helper()
		reg := a.mustStart(t)
		mustRefuse(t, db, mustSend(t, db, a, reg), true)
		if got, err := a.publish(answer(reg)); !errors.Is(err, pulls.ErrNotPending) {
			t.Errorf("got %+v, %v, want ErrNotPending", got, err)
		}
		wantSends(t, db, "refused", reg, "refused 0")
		wantHidden(t, db, reg)
	})
}

// Storage never registers a version of a pull request that it doesn't know, so
// an answer that says so is wrong.
func TestPublishUnregisteredPullRequest(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpen(t, db, request())
	a := refreshes(t, db, refreshing(pr))
	reg := a.mustStart(t)
	if got, err := a.publish(answer(reg)); !errors.Is(err, pulls.ErrMismatch) {
		t.Errorf("got %+v, %v, want ErrMismatch", got, err)
	}
	wantSends(t, db, "unregistered", reg, "pending 0")
	if got := mustGet(t, db, pr.ID); got != pr {
		t.Errorf("got %+v, want the unchanged %+v", got, pr)
	}
}

// Two published openings contradict each other, so neither storage's answer nor the
// marker, the same or not, tells which one is right.
func TestPublishTwoOpenings(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	r := refreshing(pr)
	a := refreshes(t, db, r)
	reg := a.mustStart(t)
	x := newDispatch(t, reg, func(d pulls.Dispatcher) (pulls.PullRequest, error) { return d.Refresh(t.Context(), db, r) })

	addOpening(t, db, pr.Version.ID)
	refused := func(name string) {
		t.Helper()
		if got, err := a.publish(answer(reg)); !errors.Is(err, pulls.ErrInconsistent) {
			t.Errorf("%s: got %+v, %v, want ErrInconsistent", name, got, err)
		}
		x.fails(t, name, pulls.ErrInconsistent)
		x.want(name, 0, 0, 0)
		wantSends(t, db, name, reg, "pending 0")
		if got := mustGet(t, db, pr.ID); got != pr {
			t.Errorf("%s: got %+v, want the unchanged %+v", name, got, pr)
		}
	}
	refused("other marker")
	exec(t, db, `UPDATE margit_collaboration.pull_request_registrations SET marker = $1`, marker)
	refused("same marker")

	exec(t, db, `DELETE FROM margit_collaboration.pull_request_registrations WHERE version_id NOT IN ($1, $2)`, pr.Version.ID, reg.Version.ID)
	wantPublished(t, db, mustPublish(t, a, answer(reg)), reg)
}

// Even if storage has the same wrong refs, a refresh can't retarget.
func TestPublishRefusesOtherRefs(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	a := refreshes(t, db, refreshing(pr))
	id := a.mustStart(t).Version.ID
	for _, column := range []string{"source_ref", "target_ref"} {
		exec(t, db, `UPDATE margit_collaboration.pull_request_registrations
SET source_ref = $2, target_ref = $3 WHERE version_id = $1`, id, []byte(pr.Version.SourceRef), []byte(pr.Version.TargetRef))
		exec(t, db, `UPDATE margit_collaboration.pull_request_registrations SET `+column+` = $2 WHERE version_id = $1`,
			id, []byte("refs/heads/elsewhere"))
		reg, err := a.load()
		if err != nil {
			t.Fatal(err)
		}
		if got, err := a.publish(answer(reg)); err == nil {
			t.Errorf("%s: got %+v, want an error", column, got)
		}
		wantSends(t, db, column, reg, "pending 0")
		if got := mustGet(t, db, pr.ID); got != pr {
			t.Errorf("%s: got %+v, want the unchanged %+v", column, got, pr)
		}
	}
	wantVersions(t, db, 1)
}

// The last statement of the transaction fails, so nothing before it may stay.
func TestPublishRollsBack(t *testing.T) {
	eachAttempt(t, func(t *testing.T, db *sql.DB, a attempt) {
		t.Helper()
		reg := a.mustStart(t)
		exec(t, db, `ALTER TABLE margit_collaboration.pull_request_registrations
ADD CONSTRAINT refuse_publication CHECK (state <> 'published') NOT VALID`)
		if got, err := a.publish(answer(reg)); err == nil {
			t.Errorf("got %+v, want an error", got)
		}
		wantSends(t, db, "failed", reg, "pending 0")
		wantHidden(t, db, reg)
		a.want(t, "failed", reg, nil)

		exec(t, db, `ALTER TABLE margit_collaboration.pull_request_registrations DROP CONSTRAINT refuse_publication`)
		wantPublished(t, db, mustPublish(t, a, answer(reg)), reg)
	})
}

// The publication stops right before its commit, after it wrote the pull request,
// the version and the state, and other connections still see the state from before.
func TestPublishHiddenUntilCommit(t *testing.T) {
	eachAttempt(t, func(t *testing.T, db *sql.DB, a attempt) {
		t.Helper()
		reg := a.mustStart(t)
		exec(t, db, `
CREATE FUNCTION public.wait_for_test() RETURNS trigger LANGUAGE plpgsql
AS 'BEGIN PERFORM pg_advisory_xact_lock(1); RETURN NULL; END'`)
		exec(t, db, `
CREATE TRIGGER wait_for_test AFTER UPDATE ON margit_collaboration.pull_request_registrations
FOR EACH ROW WHEN (NEW.state = 'published') EXECUTE FUNCTION public.wait_for_test()`)
		release := holding(t, db, `SELECT pg_advisory_xact_lock(1)`)
		type result struct {
			pr  pulls.PullRequest
			err error
		}
		done := make(chan result, 1)
		go func() {
			pr, err := a.publish(answer(reg))
			done <- result{pr, err}
		}()
		waitForLocks(t, db, 1)
		wantHidden(t, db, reg)
		wantSends(t, db, "uncommitted", reg, "pending 0")
		if got, err := a.load(); got != reg || err != nil {
			t.Errorf("load: got %+v, %v, want %+v", got, err, reg)
		}
		if reg.ExpectedVersionID != "" {
			if got := mustGet(t, db, reg.PullRequestID); got.Version.ID != reg.ExpectedVersionID {
				t.Errorf("current version %s, want %s", got.Version.ID, reg.ExpectedVersionID)
			}
		}
		release()
		r := <-done
		if r.err != nil {
			t.Fatalf("publish: %v", r.err)
		}
		wantPublished(t, db, r.pr, reg)
	})
}

func TestConcurrentPublish(t *testing.T) {
	eachAttempt(t, func(t *testing.T, db *sql.DB, a attempt) {
		t.Helper()
		reg := a.mustStart(t)
		type result struct {
			pr  pulls.PullRequest
			err error
		}
		const n = 8
		start, results := make(chan struct{}), make(chan result, n)
		for range n {
			go func() {
				<-start
				pr, err := a.publish(answer(reg))
				results <- result{pr, err}
			}()
		}
		close(start)
		first := <-results
		if first.err != nil {
			t.Fatalf("publish: %v", first.err)
		}
		for range n - 1 {
			if r := <-results; r != first {
				t.Errorf("got %+v, want %+v", r, first)
			}
		}
		wantPublished(t, db, first.pr, reg)
		want := 1
		if reg.ExpectedVersionID != "" {
			want = 2
		}
		wantVersions(t, db, want)
	})
}

// Each change and the publication wait for the row of the pull request, once in
// each order.
func TestPublishRacesChange(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(t *testing.T, db *sql.DB, pr pulls.PullRequest) error

		// afterwards is what the change returns after the publication.
		afterwards error
	}{
		"close": {func(t *testing.T, db *sql.DB, pr pulls.PullRequest) error {
			t.Helper()
			_, err := pulls.Close(t.Context(), db, closing(pr))
			return err
		}, pulls.ErrStale},
		"refresh": {func(t *testing.T, db *sql.DB, pr pulls.PullRequest) error {
			t.Helper()
			r := refreshing(pr)
			r.IdempotencyKey = "refresh-2"
			_, err := pulls.Refresh(t.Context(), db, r)
			return err
		}, pulls.ErrStale},
		"registered refresh": {func(t *testing.T, db *sql.DB, pr pulls.PullRequest) error {
			t.Helper()
			r := refreshing(pr)
			r.IdempotencyKey = "refresh-3"
			b := refreshes(t, db, r)
			reg, err := b.load()
			if err != nil {
				return err
			}
			_, err = b.publish(answer(reg))
			return err
		}, pulls.ErrSuperseded},
	} {
		for order, changeFirst := range map[string]bool{"change first": true, "publication first": false} {
			t.Run(name+", "+order, func(t *testing.T) {
				db, _ := newDatabase(t)
				pr := mustOpenRegistered(t, db)
				a := refreshes(t, db, refreshing(pr))
				reg := a.mustStart(t)
				rival := refreshing(pr)
				rival.IdempotencyKey = "refresh-3"
				refreshes(t, db, rival).mustStart(t)

				change := func() error { return tt.change(t, db, pr) }
				publish := func() error {
					_, err := a.publish(answer(reg))
					return err
				}
				first, second := publish, change
				if changeFirst {
					first, second = change, publish
				}
				firstErr, secondErr := inOrderAfter(t, db, holding(t, db,
					`SELECT FROM margit_collaboration.pull_requests WHERE id = $1 FOR UPDATE`, pr.ID), first, second)
				if firstErr != nil {
					t.Fatalf("first: %v", firstErr)
				}
				if !changeFirst {
					if !errors.Is(secondErr, tt.afterwards) {
						t.Errorf("change: got %v, want %v", secondErr, tt.afterwards)
					}
					if got := mustGet(t, db, pr.ID); got.Version.ID != reg.Version.ID || got.State != "open" {
						t.Errorf("got %+v, want the published version", got)
					}
					return
				}
				if !errors.Is(secondErr, pulls.ErrSuperseded) {
					t.Fatalf("publication: got %v, want ErrSuperseded", secondErr)
				}
				wantSuperseded(t, db, a, reg)
			})
		}
	}
}

// wantSuperseded checks that reg ended for good and is never shown.
func wantSuperseded(t *testing.T, db *sql.DB, a attempt, reg pulls.Registration) {
	t.Helper()
	before := mustGet(t, db, reg.PullRequestID)
	for range 2 {
		if got, err := a.publish(answer(reg)); got != (pulls.PullRequest{}) || !errors.Is(err, pulls.ErrSuperseded) {
			t.Errorf("retry: got %+v, %v, want ErrSuperseded", got, err)
		}
	}
	ended := reg
	ended.State = "superseded"
	a.want(t, "superseded", ended, nil)
	if _, err := pulls.StartSend(t.Context(), db, reg, a.author); !errors.Is(err, pulls.ErrNotPending) {
		t.Errorf("StartSend: got %v, want ErrNotPending", err)
	}
	wantHidden(t, db, reg)
	if got := mustGet(t, db, reg.PullRequestID); got != before {
		t.Errorf("a retry changed %+v to %+v", before, got)
	}
}

// A refresh without registration under the same key also waits for the pull
// request, and the publication never locks the key, so neither order deadlocks.
func TestPublishRacesSameKey(t *testing.T) {
	for name, refreshFirst := range map[string]bool{"refresh first": true, "publication first": false} {
		t.Run(name, func(t *testing.T) {
			db, _ := newDatabase(t)
			pr := mustOpenRegistered(t, db)
			r := refreshing(pr)
			a := refreshes(t, db, r)
			reg := a.mustStart(t)
			publish := func() error {
				_, err := a.publish(answer(reg))
				return err
			}
			refresh := func() error {
				got, err := pulls.Refresh(t.Context(), db, r)
				if err == nil && got.Version.ID != reg.Version.ID {
					t.Errorf("Refresh returned version %s, want %s", got.Version.ID, reg.Version.ID)
				}
				return err
			}
			first, second := publish, refresh
			if refreshFirst {
				first, second = refresh, publish
			}
			firstErr, secondErr := inOrderAfter(t, db, holding(t, db,
				`SELECT FROM margit_collaboration.pull_requests WHERE id = $1 FOR UPDATE`, pr.ID), first, second)
			if refreshFirst {
				if !errors.Is(firstErr, pulls.ErrUnpublished) {
					t.Errorf("Refresh: got %v, want ErrUnpublished", firstErr)
				}
				firstErr = nil
			}
			if firstErr != nil || secondErr != nil {
				t.Fatalf("got %v and %v", firstErr, secondErr)
			}
			if got := mustGet(t, db, pr.ID); got.Version.ID != reg.Version.ID {
				t.Errorf("current version %s, want %s", got.Version.ID, reg.Version.ID)
			}
			wantVersions(t, db, 2)
		})
	}
}

func TestPublishLostReply(t *testing.T) {
	db, cfg := newDatabase(t)
	r := request()
	a := opens(t, db, r)
	reg := a.mustStart(t)
	faulty, lost := losingCommits(t, cfg)
	if got, err := opens(t, faulty, r).publish(answer(reg)); err == nil || !lost.Load() {
		t.Fatalf("open: got %+v, %v, want a lost reply", got, err)
	}
	pr := mustPublish(t, a, answer(reg))
	wantPublished(t, db, pr, reg)
	wantRows(t, db, 1)
	first := pr.Version.ID

	refresh := refreshing(pr)
	b := refreshes(t, db, refresh)
	reg = b.mustStart(t)
	faulty, lost = losingCommits(t, cfg)
	if got, err := refreshes(t, faulty, refresh).publish(answer(reg)); err == nil || !lost.Load() {
		t.Fatalf("refresh: got %+v, %v, want a lost reply", got, err)
	}
	pr = mustPublish(t, b, answer(reg))
	wantPublished(t, db, pr, reg)

	// The reply that says superseded is lost, and the retry still gets it.
	refresh = refreshing(pr)
	refresh.IdempotencyKey = "refresh-2"
	c := refreshes(t, db, refresh)
	reg = c.mustStart(t)
	got := answer(reg)
	got.FirstVersionId = first
	mustClose(t, db, closing(pr))
	faulty, lost = losingCommits(t, cfg)
	if pr, err := refreshes(t, faulty, refresh).publish(got); err == nil || errors.Is(err, pulls.ErrSuperseded) || !lost.Load() {
		t.Fatalf("superseded: got %+v, %v, want a lost reply", pr, err)
	}
	wantSends(t, db, "lost reply", reg, "superseded 0")
	if pr, err := c.publish(got); !errors.Is(err, pulls.ErrSuperseded) {
		t.Errorf("superseded: got %+v, %v, want ErrSuperseded", pr, err)
	}
	wantVersions(t, db, 2)
}
