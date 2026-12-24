package pulls_test

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/pkg/client"
)

// reads has ReadList and ReadPull for one pull request of acme/app, and returns
// what each of them would show.
func reads(t *testing.T, db *sql.DB, id string) map[string]func(*client.Client, string) (shown bool, err error) {
	t.Helper()
	return map[string]func(*client.Client, string) (bool, error){
		"list": func(c *client.Client, cursor string) (bool, error) {
			prs, next, err := pulls.ReadList(t.Context(), db, c, pulls.PageRequest{Org: "acme", Repo: "app", Cursor: cursor})
			return len(prs) != 0 || next != "", err
		},
		"pull": func(c *client.Client, cursor string) (bool, error) {
			v, err := pulls.ReadPull(t.Context(), db, c, pulls.PageRequest{Org: "acme", Repo: "app", ID: id, Cursor: cursor})
			return v.PullRequest.ID != "" || len(v.Comments) != 0 || v.Next != "", err
		},
	}
}

// wantNothingShown checks the status that err carries, or that it has none if status
// is 503, and that nothing is shown.
func wantNothingShown(t *testing.T, shown bool, err error, status int) {
	t.Helper()
	if err == nil || shown {
		t.Fatalf("got error %v, records %v, want only an error", err, shown)
	}
	got := http.StatusServiceUnavailable
	if e, ok := errors.AsType[interface {
		error
		HTTPStatus() int
	}](err); ok {
		got = e.HTTPStatus()
	}
	if got != status {
		t.Errorf("%v has status %d, want %d", err, got, status)
	}
	for _, s := range []string{alice, bob, issuer, "mgt_", "sentinel", secret} {
		if strings.Contains(err.Error(), s) {
			t.Errorf("%q in %q", s, err)
		}
	}
}

func TestReadList(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	want := make([]string, 0, 31)
	for i := range 31 {
		_, id, _ := a.open(pullsPath, fmt.Sprintf("key-%d", i))
		want = append(want, id)
	}
	a.open("/-/forge/v1/repos/acme/other/pulls", "key-1")
	slices.Sort(want)
	slices.Reverse(want)

	_, c := newStorage(t)
	c = c.WithToken("mgt_bob")
	got := make([]string, 0, 31)
	cursor := ""
	for _, n := range []int{30, 1} {
		prs, next, err := pulls.ReadList(t.Context(), db, c, pulls.PageRequest{Org: "acme", Repo: "app", Cursor: cursor})
		if err != nil || len(prs) != n || (next != "") != (n == 30) {
			t.Fatalf("got %d pull requests, next %q, %v, want %d", len(prs), next, err, n)
		}
		for _, pr := range prs {
			got = append(got, pr.ID)
		}
		cursor = next
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestReadPull(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	_, id, diff := a.open(pullsPath, "open-1")
	_, otherID, otherDiff := a.open(pullsPath, "open-2")
	_, version := commentsOf(diff)
	_, otherVersion := commentsOf(otherDiff)
	a.want(a.comment("mgt_alice", "other", otherID, otherVersion, "elsewhere"), http.StatusCreated)
	for i := range 31 {
		a.want(a.comment("mgt_alice", fmt.Sprintf("key-%d", i), id, version, "Why?"), http.StatusCreated)
	}

	f, c := newStorage(t)
	c = c.WithToken("mgt_bob")
	seen, cursor := map[string]bool{}, ""
	for _, n := range []int{30, 1} {
		v, err := pulls.ReadPull(t.Context(), db, c, pulls.PageRequest{Org: "acme", Repo: "app", ID: id, Cursor: cursor})
		if err != nil || v.PullRequest.ID != id || v.PullRequest.Version.ID != version || v.Outdated || len(v.Comments) != n || (v.Next != "") != (n == 30) {
			t.Fatalf("got %+v, %v, want %d comments on version %s", v, err, n, version)
		}
		for _, comment := range v.Comments {
			if seen[comment.ID] || comment.Body != "Why?" {
				t.Errorf("unexpected comment %+v", comment)
			}
			seen[comment.ID] = true
		}
		cursor = v.Next
	}

	if want := map[string]int{"caller": 2, "repo": 4, "refs": 2}; !maps.Equal(f.calls, want) {
		t.Errorf("storage calls %v for two pages, want %v", f.calls, want)
	}

	f.branches["refs/heads/topic"] = strings.Repeat("4", 40)
	if v, err := pulls.ReadPull(t.Context(), db, c, pulls.PageRequest{Org: "acme", Repo: "app", ID: id}); err != nil || !v.Outdated {
		t.Errorf("after a push: outdated %v, %v, want true", v.Outdated, err)
	}

	// The pull request belongs to the repository ID.
	for _, tt := range []struct{ repo, id string }{{"other", id}, {"app", version}, {"app", "x"}} {
		v, err := pulls.ReadPull(t.Context(), db, c, pulls.PageRequest{Org: "acme", Repo: tt.repo, ID: tt.id})
		wantNothingShown(t, v.PullRequest.ID != "", err, http.StatusNotFound)
	}
}

// The next page after a refresh must not show comments of the new version as if
// they followed those of the old one.
func TestReadPullRefreshedBetweenPages(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	_, id, diff := a.open(pullsPath, "open-1")
	_, version := commentsOf(diff)
	for i := range 31 {
		a.want(a.comment("mgt_alice", fmt.Sprintf("key-%d", i), id, version, "Old"), http.StatusCreated)
	}

	f, c := newStorage(t)
	c = c.WithToken("mgt_bob")
	first, err := pulls.ReadPull(t.Context(), db, c, pulls.PageRequest{Org: "acme", Repo: "app", ID: id})
	if err != nil || first.Next == "" {
		t.Fatalf("first page: got next %q, %v, want a second page", first.Next, err)
	}

	a.want(a.refresh("mgt_alice", "refresh-1", id, version), http.StatusCreated)
	current := mustGet(t, db, id).Version.ID
	a.want(a.comment("mgt_alice", "new", id, current, "New"), http.StatusCreated)

	read := reads(t, db, id)["pull"]
	shown, err := read(c, first.Next)
	wantNothingShown(t, shown, err, http.StatusConflict)

	v, err := pulls.ReadPull(t.Context(), db, c, pulls.PageRequest{Org: "acme", Repo: "app", ID: id})
	if err != nil || v.PullRequest.Version.ID != current || len(v.Comments) != 1 || v.Comments[0].Body != "New" || v.Next != "" {
		t.Errorf("without a cursor: got %+v, %v, want one comment on version %s", v, err, current)
	}

	// A caller who loses access doesn't learn that there is a new version.
	f.afterRefs = func() { f.answers["repo"] = refuse(http.StatusForbidden, "") }
	shown, err = read(c, first.Next)
	wantNothingShown(t, shown, err, http.StatusForbidden)
}

// A comment added to the previous version after a refresh must not appear under
// the title of the current version.
func TestReadPullChangedDuringRead(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	_, id, diff := a.open(pullsPath, "open-1")
	_, version := commentsOf(diff)
	f, c := newStorage(t)
	c = c.WithToken("mgt_bob")

	// send is for the callbacks, which run in a server goroutine and so must not
	// call t.Fatalf.
	send := func(r *http.Request, status int) {
		w := httptest.NewRecorder()
		a.handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Errorf("%s %s: status %d, want %d: %s", r.Method, r.URL.Path, w.Code, status, w.Body)
		}
	}

	f.afterRefs = func() {
		send(a.refresh("mgt_alice", "refresh-1", id, version), http.StatusCreated)
		send(a.comment("mgt_alice", "late", id, version, "Late"), http.StatusCreated)
	}
	shown, err := reads(t, db, id)["pull"](c, "")
	wantNothingShown(t, shown, err, http.StatusConflict)

	// A close keeps the version, so the read succeeds and shows the new state.
	current := mustGet(t, db, id).Version.ID
	f.afterRefs = func() {
		send(a.close("mgt_alice", "close-1", id, current), http.StatusOK)
	}
	v, err := pulls.ReadPull(t.Context(), db, c, pulls.PageRequest{Org: "acme", Repo: "app", ID: id})
	if err != nil || v.PullRequest.Version.ID != current || v.PullRequest.State != "closed" || len(v.Comments) != 0 {
		t.Errorf("after a close: got %+v, %v, want version %s, closed and without comments", v, err, current)
	}
}

func TestReadRefused(t *testing.T) {
	db, cfg := newDatabase(t)
	setup := newAPI(t, db)
	_, id, _ := setup.open(pullsPath, "key-1")

	for name, read := range reads(t, db, id) {
		for step, status := range map[string]int{"caller": http.StatusForbidden, "repo": http.StatusForbidden} {
			t.Run(name+"/"+step+" denied", func(t *testing.T) {
				f, c := newStorage(t)
				f.answers[step] = refuse(status, "")
				shown, err := read(c.WithToken("mgt_bob"), "")
				wantNothingShown(t, shown, err, status)
			})
		}
		t.Run(name+"/anonymous", func(t *testing.T) {
			_, c := newStorage(t)
			shown, err := read(c, "")
			wantNothingShown(t, shown, err, http.StatusUnauthorized)
		})
		t.Run(name+"/bad cursor", func(t *testing.T) {
			f, c := newStorage(t)
			shown, err := read(c.WithToken("mgt_bob"), "x")
			wantNothingShown(t, shown, err, http.StatusUnprocessableEntity)
			if len(f.calls) != 0 {
				t.Errorf("storage calls %v, want none", f.calls)
			}
		})
	}

	// The caller loses access during the last query, after the first check of the
	// repository. ReadPull reads the pull request again after the comments.
	last := map[string]int{"list": 1, "pull": 2}
	for change, tt := range lostAccess {
		for name, want := range last {
			t.Run(name+"/"+change, func(t *testing.T) {
				f, c := newStorage(t)
				traced := cfg.Copy()
				queries := 0
				traced.Tracer = queryHook(func(sql string) {
					if !strings.Contains(sql, "FROM margit_collaboration.pull_requests p") {
						return
					}
					queries++
					if queries == want {
						f.mu.Lock()
						defer f.mu.Unlock()
						tt.change(&api{fakeStorage: f})
					}
				})
				shown, err := reads(t, connect(t, traced), id)[name](c.WithToken("mgt_bob"), "")
				wantNothingShown(t, shown, err, tt.status)
				if queries != want {
					t.Errorf("%d queries for pull requests, want %d", queries, want)
				}
			})
		}
	}
}

// Nothing listens on the port, and the error must not name the server.
func TestReadWithoutDatabase(t *testing.T) {
	db, err := sql.Open("pgx", "postgres://sentinel:sentinel@127.0.0.1:1/sentinel?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	_, c := newStorage(t)
	for name, read := range reads(t, db, repo) {
		t.Run(name, func(t *testing.T) {
			shown, err := read(c.WithToken("mgt_bob"), "")
			wantNothingShown(t, shown, err, http.StatusServiceUnavailable)
			if strings.Contains(err.Error(), "127.0.0.1") {
				t.Errorf("the error names the server: %v", err)
			}
		})
	}
}
