package pulls_test

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
)

// refreshing returns bob's request to refresh pr at its version, after both
// branches moved.
func refreshing(pr pulls.PullRequest) pulls.RefreshRequest {
	return pulls.RefreshRequest{
		Version:        pulls.VersionRef{RepositoryID: pr.RepositoryID, PullRequestID: pr.ID, VersionID: pr.Version.ID},
		Author:         pulls.Actor{AccountID: bob, Subject: issuer + "bob\x00\\000"},
		IdempotencyKey: "refresh-1",
		SourceOID:      strings.Repeat("4", 40),
		TargetOID:      strings.Repeat("5", 40),
		MergeBaseOID:   strings.Repeat("6", 40),
	}
}

func mustRefresh(t *testing.T, db *sql.DB, r pulls.RefreshRequest) pulls.PullRequest {
	t.Helper()
	pr, err := pulls.Refresh(t.Context(), db, r)
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	return pr
}

// wantVersions checks the number of versions of all pull requests.
func wantVersions(t *testing.T, db *sql.DB, want int) {
	t.Helper()
	var got int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM margit_collaboration.pull_request_versions`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("%d versions, want %d", got, want)
	}
}

// wantRefused checks that both functions refuse r with the same error.
func wantRefused(t *testing.T, db *sql.DB, name string, r pulls.RefreshRequest, want error) {
	t.Helper()
	if got, done, err := pulls.StartRefresh(t.Context(), db, r); !errors.Is(err, want) {
		t.Errorf("StartRefresh, %s: got %+v, %v, %v, want %v", name, got, done, err, want)
	}
	if got, err := pulls.Refresh(t.Context(), db, r); !errors.Is(err, want) {
		t.Errorf("Refresh, %s: got %+v, %v, want %v", name, got, err, want)
	}
}

func TestRefresh(t *testing.T) {
	db, _ := newDatabase(t)
	open := request()
	pr := mustOpen(t, db, open)
	open2 := request()
	open2.IdempotencyKey = "key-2"
	other := mustOpen(t, db, open2)
	remark := mustComment(t, db, comment(pr))
	r := refreshing(pr)

	for name, change := range map[string]func(*pulls.VersionRef){
		"other repository":                func(v *pulls.VersionRef) { v.RepositoryID = otherRepo },
		"unknown pull request":            func(v *pulls.VersionRef) { v.PullRequestID = alice },
		"unknown version":                 func(v *pulls.VersionRef) { v.VersionID = alice },
		"version of another pull request": func(v *pulls.VersionRef) { v.VersionID = other.Version.ID },
	} {
		foreign := r
		change(&foreign.Version)
		wantRefused(t, db, name, foreign, pulls.ErrNotFound)
	}
	if got, done, err := pulls.StartRefresh(t.Context(), db, r); err != nil || done || got != pr {
		t.Errorf("StartRefresh: got %+v, %v, %v, want %+v, not done", got, done, err, pr)
	}
	wantVersions(t, db, 2)

	// The opener, the title and the refs stay. The refused requests left the key
	// free.
	got := mustRefresh(t, db, r)
	want := pr
	want.Version = pulls.Version{
		ID: got.Version.ID, Author: r.Author, SourceRef: pr.Version.SourceRef, TargetRef: pr.Version.TargetRef,
		SourceOID: r.SourceOID, TargetOID: r.TargetOID, MergeBaseOID: r.MergeBaseOID, CreatedAt: got.Version.CreatedAt,
	}
	if got != want || got.Version.ID == pr.Version.ID || got.Version.CreatedAt.IsZero() {
		t.Errorf("Refresh: got %+v, want %+v with a new version", got, want)
	}
	if stored := mustGet(t, db, pr.ID); stored != want {
		t.Errorf("Get: got %+v, want %+v", stored, want)
	}
	if stored := mustGet(t, db, other.ID); stored != other {
		t.Errorf("other pull request: got %+v, want %+v", stored, other)
	}

	// The first version keeps its commits and its comment.
	if old, err := pulls.GetVersion(t.Context(), db, repo, pr.ID, pr.Version.ID); err != nil || old != pr {
		t.Errorf("first version: got %+v, %v, want %+v", old, err, pr)
	}
	if got, _, err := pulls.ListComments(t.Context(), db, r.Version, "", 100); err != nil || !slices.Equal(got, []pulls.Comment{remark}) {
		t.Errorf("comments on the first version: got %+v, %v, want %+v", got, err, remark)
	}
	onNew := r.Version
	onNew.VersionID = got.Version.ID
	if got, _, err := pulls.ListComments(t.Context(), db, onNew, "", 100); err != nil || len(got) != 0 {
		t.Errorf("comments on the new version: got %+v, %v, want none", got, err)
	}

	stale := r
	stale.IdempotencyKey = "refresh-2"
	wantRefused(t, db, "old version", stale, pulls.ErrStale)

	// A new version can record the same commits.
	again := refreshing(got)
	again.IdempotencyKey = "refresh-2"
	third := mustRefresh(t, db, again)
	if third.Version.ID == got.Version.ID || third.Version.SourceOID != got.Version.SourceOID {
		t.Errorf("same commits: got %+v, want a new version of %+v", third.Version, got.Version)
	}
	mustClose(t, db, closing(third))
	late := refreshing(third)
	late.IdempotencyKey = "refresh-3"
	wantRefused(t, db, "closed", late, pulls.ErrClosed)

	// Each retry gets its own first result, after a later refresh and the close.
	otherLogin := r
	otherLogin.Author.Subject = issuer + "bob-cli"
	noOIDs := r
	noOIDs.SourceOID, noOIDs.TargetOID, noOIDs.MergeBaseOID = "", "", ""
	for name, retry := range map[string]pulls.RefreshRequest{"same": r, "other login": otherLogin, "branches gone": noOIDs} {
		if got := mustRefresh(t, db, retry); got != want {
			t.Errorf("retry, %s: got %+v, want %+v", name, got, want)
		}
		if got, done, err := pulls.StartRefresh(t.Context(), db, retry); err != nil || !done || got != want {
			t.Errorf("StartRefresh, %s: got %+v, %v, %v, want %+v, done", name, got, done, err, want)
		}
	}
	if got := mustOpen(t, db, moved(open)); got != pr {
		t.Errorf("retry of Open: got %+v, want %+v", got, pr)
	}
	wantVersions(t, db, 4)
	wantKeys(t, db, 6)
}

// A key used for something else adds no version, and a refresh's key does
// nothing else.
func TestRefreshKeyConflict(t *testing.T) {
	db, _ := newDatabase(t)
	open := request()
	pr := mustOpen(t, db, open)
	open2 := request()
	open2.IdempotencyKey = "key-2"
	other := mustOpen(t, db, open2)
	c := comment(pr)
	mustComment(t, db, c)

	ofOpen, ofComment := refreshing(pr), refreshing(pr)
	ofOpen.Author, ofOpen.IdempotencyKey = open.Opener, open.IdempotencyKey
	ofComment.Author, ofComment.IdempotencyKey = c.Author, c.IdempotencyKey
	wantRefused(t, db, "key of open", ofOpen, pulls.ErrConflict)
	wantRefused(t, db, "key of comment", ofComment, pulls.ErrConflict)
	if got := mustGet(t, db, pr.ID); got != pr {
		t.Errorf("after the conflicts: got %+v, want %+v", got, pr)
	}

	r := refreshing(pr)
	refreshed := mustRefresh(t, db, r)
	unknown := r
	unknown.Version.VersionID = alice
	wantRefused(t, db, "other pull request", refreshing(other), pulls.ErrConflict)
	wantRefused(t, db, "new version", refreshing(refreshed), pulls.ErrConflict)
	wantRefused(t, db, "unknown version", unknown, pulls.ErrConflict)

	// A close has the same fields, so only the operation in the digest differs.
	end := closing(refreshed)
	end.IdempotencyKey = r.IdempotencyKey
	if got, err := pulls.Close(t.Context(), db, end); !errors.Is(err, pulls.ErrConflict) {
		t.Errorf("Close with the key of a refresh: got %+v, %v, want ErrConflict", got, err)
	}
	end = closing(pr)
	end.IdempotencyKey = r.IdempotencyKey
	if got, err := pulls.Close(t.Context(), db, end); !errors.Is(err, pulls.ErrConflict) {
		t.Errorf("Close of the first version with the key of its refresh: got %+v, %v, want ErrConflict", got, err)
	}
	if got := mustGet(t, db, pr.ID); got != refreshed {
		t.Errorf("after the conflicts: got %+v, want %+v", got, refreshed)
	}
	if got := mustGet(t, db, other.ID); got != other {
		t.Errorf("other pull request: got %+v, want %+v", got, other)
	}
	wantVersions(t, db, 3)
}

// Attempts with two keys race, each with its own commits. One key wins with all
// of its attempts, which return one version.
func TestConcurrentRefresh(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpen(t, db, request())
	type result struct {
		key string
		pr  pulls.PullRequest
		err error
	}
	const n = 8
	start, results := make(chan struct{}), make(chan result, n)
	for i := range n {
		r := refreshing(pr)
		r.IdempotencyKey = fmt.Sprintf("refresh-%d", i%2)
		r.SourceOID = strings.Repeat(fmt.Sprint(i+1), 40)
		go func() {
			<-start
			got, err := pulls.Refresh(t.Context(), db, r)
			results <- result{r.IdempotencyKey, got, err}
		}()
	}
	close(start)

	won := map[string]int{}
	seen := map[pulls.PullRequest]bool{}
	for range n {
		res := <-results
		switch {
		case res.err == nil:
			won[res.key]++
			seen[res.pr] = true
		case !errors.Is(res.err, pulls.ErrStale):
			t.Errorf("%s: got %v, want success or ErrStale", res.key, res.err)
		}
	}
	if len(won) != 1 || won["refresh-0"]+won["refresh-1"] != n/2 {
		t.Errorf("successes by key %v, want %d for one key", won, n/2)
	}
	if got := mustGet(t, db, pr.ID); len(seen) != 1 || !seen[got] {
		t.Errorf("results %+v, want only the current %+v", seen, got)
	}
	wantVersions(t, db, 2)
	wantKeys(t, db, 2)
}

// A close and a refresh race at one version, with two keys or with one. The
// loser leaves nothing behind.
func TestConcurrentRefreshAndClose(t *testing.T) {
	db, _ := newDatabase(t)
	const n = 8
	refreshes := 0
	for i := range n {
		open := request()
		open.IdempotencyKey = fmt.Sprintf("open-%d", i)
		pr := mustOpen(t, db, open)
		r, end := refreshing(pr), closing(pr)
		r.IdempotencyKey = fmt.Sprintf("refresh-%d", i)
		end.IdempotencyKey = fmt.Sprintf("close-%d", i)
		if i%2 == 1 {
			end.IdempotencyKey = r.IdempotencyKey
		}

		start, closed := make(chan struct{}), make(chan error, 1)
		go func() {
			<-start
			_, err := pulls.Close(t.Context(), db, end)
			closed <- err
		}()
		close(start)
		refreshed, refreshErr := pulls.Refresh(t.Context(), db, r)
		closeErr := <-closed

		want, loserErr, reason := pr, refreshErr, pulls.ErrClosed
		want.State = "closed"
		if refreshErr == nil {
			refreshes++
			want, loserErr, reason = refreshed, closeErr, pulls.ErrStale
		}
		if i%2 == 1 {
			reason = pulls.ErrConflict
		}
		if (refreshErr == nil) == (closeErr == nil) || !errors.Is(loserErr, reason) {
			t.Fatalf("Refresh got %v and Close %v, want one success and one %v", refreshErr, closeErr, reason)
		}
		if got := mustGet(t, db, pr.ID); got != want {
			t.Errorf("got %+v, want %+v", got, want)
		}
	}
	wantVersions(t, db, n+refreshes)
	wantKeys(t, db, 2*n)
}

func TestRefreshLostReply(t *testing.T) {
	db, cfg := newDatabase(t)
	pr := mustOpen(t, db, request())
	faulty, lost := losingCommits(t, cfg)

	r := refreshing(pr)
	if got, err := pulls.Refresh(t.Context(), faulty, r); err == nil {
		t.Errorf("got %+v without a reply to the commit", got)
	}
	if !lost.Load() {
		t.Fatal("no reply to a commit was dropped")
	}
	want := mustGet(t, db, pr.ID)
	if want.Version.ID == pr.Version.ID {
		t.Error("the version wasn't committed")
	}
	r.SourceOID = strings.Repeat("7", 40)
	if got := mustRefresh(t, db, r); got != want {
		t.Errorf("retry: got %+v, want %+v", got, want)
	}
	wantVersions(t, db, 2)
	wantKeys(t, db, 2)
}

func TestRefreshRefusesBadStorageValues(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpen(t, db, request())
	for name, change := range map[string]func(*pulls.RefreshRequest){
		"no account": func(r *pulls.RefreshRequest) { r.Author.AccountID = "" },
		"service":    func(r *pulls.RefreshRequest) { r.Author.Subject = "serviceaccount:ci" },
		"merge base": func(r *pulls.RefreshRequest) { r.MergeBaseOID = "" },
	} {
		r := refreshing(pr)
		change(&r)
		if got, err := pulls.Refresh(t.Context(), db, r); err == nil {
			t.Errorf("%s: got %+v, want an error", name, got)
		}
	}
	if got := mustGet(t, db, pr.ID); got != pr {
		t.Errorf("got %+v, want %+v", got, pr)
	}
	wantVersions(t, db, 1)
}

// Both functions refuse these before they use the database.
func TestRefreshInvalid(t *testing.T) {
	for name, key := range map[string]string{"empty": "", "long": strings.Repeat("k", 256), "space": "a b"} {
		r := refreshing(pulls.PullRequest{})
		r.IdempotencyKey = key
		wantRefused(t, nil, name+" key", r, pulls.ErrInvalid)
	}
}

func (a *api) refresh(tok, key, pull, version string) *http.Request {
	r := a.request(tok, pullsPath+"/"+pull+"/versions", fmt.Sprintf(`{"version_id":%q}`, version))
	r.Header.Set("Idempotency-Key", key)
	return r
}

const (
	topic = "refs/heads/topic"
	main  = "refs/heads/main"
)

// move points both branches at new commits.
func (a *api) move() {
	a.branches[topic], a.branches[main] = strings.Repeat("4", 40), strings.Repeat("5", 40)
}

func TestHandlerRefresh(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	opened, id, diff := a.open(pullsPath, "open-1")
	_, otherID, otherDiff := a.open(pullsPath, "open-2")
	_, version := commentsOf(diff)
	_, otherVersion := commentsOf(otherDiff)
	a.move()
	branches := maps.Clone(a.branches)

	// The refused requests leave their key free and compare nothing.
	a.writers["mgt_bob"] = true
	clear(a.calls)
	elsewhere := a.refresh("mgt_bob", "key-1", id, version)
	elsewhere.URL.Path = strings.Replace(elsewhere.URL.Path, "/app/", "/other/", 1)
	a.setIntent(elsewhere, "mgt_bob")
	for _, r := range []*http.Request{
		elsewhere,
		a.refresh("mgt_bob", "key-1", otherID, version),
		a.refresh("mgt_bob", "key-1", id, otherVersion),
		a.refresh("mgt_bob", "key-1", id, repo),
		a.refresh("mgt_bob", "key-1", "not-a-ulid", version),
	} {
		a.want(r, http.StatusNotFound)
	}
	if a.calls["compare"] != 0 {
		t.Errorf("%d comparisons for unknown versions, want none", a.calls["compare"])
	}

	// Any writer can refresh, not only the opener.
	clear(a.calls)
	first := a.want(a.refresh("mgt_bob", "key-1", id, version), http.StatusCreated)
	if calls := map[string]int{"caller": 1, "repo": 2, "active": 2, "compare": 1}; !maps.Equal(a.calls, calls) {
		t.Errorf("storage calls %v, want %v", a.calls, calls)
	}
	pr := mustGet(t, db, id)
	want := maps.Clone(opened)
	want["version"] = map[string]any{
		"id": pr.Version.ID, "source_ref": topic, "target_ref": main,
		"source_oid": branches[topic], "target_oid": branches[main], "merge_base_oid": strings.Repeat("3", 40),
		"created_at": pr.Version.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
	if !reflect.DeepEqual(first, want) || pr.Version.ID == version {
		t.Errorf("refresh: got %v, want %v with a new version", first, want)
	}
	if by := (pulls.Actor{AccountID: bob, Subject: issuer + "bob"}); pr.Version.Author != by {
		t.Errorf("recorded the author %+v, want %+v", pr.Version.Author, by)
	}
	if by := (pulls.Actor{AccountID: alice, Subject: issuer + "alice"}); pr.Opener != by {
		t.Errorf("the opener is %+v, want %+v", pr.Opener, by)
	}
	a.want(a.refresh("mgt_bob", "key-2", id, version), http.StatusConflict)
	a.want(a.refresh("mgt_bob", "key-1", otherID, otherVersion), http.StatusConflict)

	// The diff of the first version still compares the first commits.
	compared := ""
	a.answers["compare"] = func(w http.ResponseWriter, r *http.Request) {
		compared = r.URL.Query().Get("base") + " " + r.URL.Query().Get("head")
		refuse(http.StatusNotFound, "")(w, r)
	}
	a.want(a.request("mgt_bob", diff, ""), http.StatusUnprocessableEntity)
	if want := strings.Repeat("2", 40) + " " + strings.Repeat("1", 40); compared != want {
		t.Errorf("the first diff compared %q, want %q", compared, want)
	}
	delete(a.answers, "compare")

	// A retry gets the first result without a comparison, after the branches are
	// gone and the pull request is closed.
	clear(a.branches)
	a.want(a.close("mgt_alice", "close-1", id, pr.Version.ID), http.StatusOK)
	a.want(a.refresh("mgt_bob", "key-3", id, pr.Version.ID), http.StatusConflict)
	clear(a.calls)
	if got := a.want(a.refresh("mgt_bob", "key-1", id, version), http.StatusCreated); !reflect.DeepEqual(got, first) {
		t.Errorf("retry: got %v, want %v", got, first)
	}
	if again, _, _ := a.open(pullsPath, "open-1"); !reflect.DeepEqual(again, opened) {
		t.Errorf("retry of opening: got %v, want %v", again, opened)
	}
	if a.calls["compare"] != 0 {
		t.Errorf("%d comparisons for retries, want none", a.calls["compare"])
	}

	// Neither the key nor an open pull request helps a caller who lost access.
	a.writers["mgt_bob"] = false
	a.want(a.refresh("mgt_bob", "key-1", id, version), http.StatusForbidden)
	a.want(a.refresh("mgt_bob", "key-4", otherID, otherVersion), http.StatusForbidden)
	delete(a.callers, "mgt_bob")
	a.want(a.refresh("mgt_bob", "key-1", id, version), http.StatusUnauthorized)
	wantVersions(t, db, 3)
}

// Nothing is stored unless the comparison and the second access check pass, and
// the pull request is still open at the version.
func TestHandlerRefreshCompareFails(t *testing.T) {
	db, _ := newDatabase(t)
	setup := newAPI(t, db)
	for name, tt := range map[string]struct {
		change func(a *api, id, version string)
		status int
	}{
		"no source branch": {func(a *api, _, _ string) { delete(a.branches, topic) }, http.StatusUnprocessableEntity},
		"no target branch": {func(a *api, _, _ string) { delete(a.branches, main) }, http.StatusUnprocessableEntity},
		"busy":             {func(a *api, _, _ string) { a.answers["compare"] = refuse(http.StatusTooManyRequests, "") }, http.StatusTooManyRequests},
		"no OIDs":          {func(a *api, _, _ string) { a.branches[main] = "x" }, http.StatusServiceUnavailable},
		"other repository": {func(a *api, _, _ string) { a.afterCompare = func() { a.repos["app"] = otherRepo } }, http.StatusServiceUnavailable},
		"lost access":      {func(a *api, _, _ string) { a.afterCompare = func() { a.writers["mgt_alice"] = false } }, http.StatusForbidden},
		"closed meanwhile": {func(a *api, id, version string) {
			a.afterCompare = func() { setup.want(setup.close("mgt_alice", id, id, version), http.StatusOK) }
		}, http.StatusConflict},
		"closed and branch gone meanwhile": {func(a *api, id, version string) {
			a.answers["compare"] = func(w http.ResponseWriter, r *http.Request) {
				setup.want(setup.close("mgt_alice", id, id, version), http.StatusOK)
				refuse(http.StatusNotFound, "")(w, r)
			}
		}, http.StatusConflict},
	} {
		t.Run(name, func(t *testing.T) {
			_, id, diff := setup.open(pullsPath, t.Name())
			_, version := commentsOf(diff)
			a := newAPI(t, db)
			tt.change(a, id, version)
			a.want(a.refresh("mgt_alice", t.Name()+"/refresh", id, version), tt.status)
			if got := mustGet(t, db, id); got.Version.ID != version {
				t.Errorf("the current version is %s, want %s", got.Version.ID, version)
			}
		})
	}
}

// A close commits after the lookup has read the expected version and before it
// reads the current one.
func TestHandlerRefreshClosedDuringLookup(t *testing.T) {
	db, cfg := newDatabase(t)
	setup := newAPI(t, db)
	_, id, diff := setup.open(pullsPath, "open-1")
	_, version := commentsOf(diff)

	traced := cfg.Copy()
	traced.Tracer = queryHook(func(sql string) {
		if strings.Contains(sql, "v.id = p.current_version_id") {
			setup.want(setup.close("mgt_alice", "close-1", id, version), http.StatusOK)
		}
	})
	a := newAPI(t, connect(t, traced))
	a.want(a.refresh("mgt_alice", "refresh-1", id, version), http.StatusConflict)
	if a.calls["compare"] != 0 {
		t.Errorf("%d comparisons for a closed pull request, want none", a.calls["compare"])
	}
	wantVersions(t, db, 1)
}

// Another attempt with the same key commits after the retry looked the key up.
// The retry returns its version, whether or not a branch is gone by then.
func TestHandlerConcurrentRefreshRetry(t *testing.T) {
	db, _ := newDatabase(t)
	for name, gone := range map[string]bool{"branch gone": true, "branch moved": false} {
		t.Run(name, func(t *testing.T) {
			original, retry := newAPI(t, db), newAPI(t, db)
			_, id, diff := original.open(pullsPath, t.Name())
			_, version := commentsOf(diff)
			var first map[string]any
			commit := func() {
				first = original.want(original.refresh("mgt_alice", t.Name()+"/refresh", id, version), http.StatusCreated)
			}
			retry.move()
			retry.afterCompare = commit
			if gone {
				retry.answers["compare"] = func(w http.ResponseWriter, r *http.Request) {
					commit()
					refuse(http.StatusNotFound, "")(w, r)
				}
			}
			if got := retry.want(retry.refresh("mgt_alice", t.Name()+"/refresh", id, version), http.StatusCreated); !reflect.DeepEqual(got, first) {
				t.Errorf("got %v, want %v", got, first)
			}
		})
	}
}

// The caller loses access during the last database query. The response withholds
// the result and what it says about the pull request, and the same request with
// access gets it.
func TestHandlerRefreshLosesAccess(t *testing.T) {
	db, cfg := newDatabase(t)
	setup := newAPI(t, db)
	const lookup, write = "FROM margit_collaboration.idempotency_keys", "SET current_version_id"
	closeIt := func(id, version string) { setup.want(setup.close("mgt_alice", id, id, version), http.StatusOK) }

	for name, tt := range lostAccess {
		for route, refresh := range map[string]struct {
			before func(a *api, key, id, version string)
			query  string // access ends before the nth query that contains it
			nth    int
			status int // of the same request with access
		}{
			"success": {func(*api, string, string, string) {}, write, 1, http.StatusCreated},
			"retry": {func(_ *api, key, id, version string) {
				setup.want(setup.refresh("mgt_alice", key, id, version), http.StatusCreated)
			}, lookup, 1, http.StatusCreated},
			"closed": {func(_ *api, _, id, version string) { closeIt(id, version) }, lookup, 1, http.StatusConflict},
			"stale": {func(_ *api, key, id, version string) {
				setup.want(setup.refresh("mgt_alice", key+"/first", id, version), http.StatusCreated)
			}, lookup, 1, http.StatusConflict},
			"closed during comparison": {func(a *api, _, id, version string) {
				a.afterCompare = func() { closeIt(id, version) }
			}, write, 1, http.StatusConflict},
			"branch gone": {func(a *api, _, _, _ string) { delete(a.branches, topic) }, lookup, 2, http.StatusUnprocessableEntity},
		} {
			t.Run(name+"/"+route, func(t *testing.T) {
				_, id, diff := setup.open(pullsPath, t.Name()+"/open")
				_, version := commentsOf(diff)
				var a *api
				queries := 0
				traced := cfg.Copy()
				traced.Tracer = queryHook(func(sql string) {
					if !strings.Contains(sql, refresh.query) {
						return
					}
					if queries++; queries == refresh.nth {
						a.mu.Lock()
						defer a.mu.Unlock()
						tt.change(a)
					}
				})
				a = newAPI(t, connect(t, traced))
				refresh.before(a, t.Name(), id, version)
				a.want(a.refresh("mgt_alice", t.Name(), id, version), tt.status)
				if queries < refresh.nth {
					t.Fatalf("%d queries with %q, want %d", queries, refresh.query, refresh.nth)
				}

				again := newAPI(t, db)
				if refresh.status == http.StatusUnprocessableEntity {
					delete(again.branches, topic)
				}
				current := mustGet(t, db, id).Version.ID
				got := again.want(again.refresh("mgt_alice", t.Name(), id, version), refresh.status)
				if refresh.status != http.StatusCreated {
					return
				}
				if v, ok := got["version"].(map[string]any); !ok || v["id"] != current || current == version {
					t.Errorf("with access: got %v, want the committed version %s", got, current)
				}
			})
		}
	}
}
