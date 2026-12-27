package pulls_test

import (
	"database/sql"
	"errors"
	"math"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
)

// addCurrent copies the version of pr to a new current version with the given ID,
// which a pod with a slow clock could have made.
func addCurrent(t *testing.T, db *sql.DB, pr pulls.PullRequest, id string) {
	t.Helper()
	exec(t, db, `
WITH added AS (
	INSERT INTO margit_collaboration.pull_request_versions
		(repository_id, pull_request_id, id, author_account_id, author_subject, source_ref, target_ref, source_oid, target_oid, merge_base_oid, created_at)
	SELECT repository_id, pull_request_id, $4, author_account_id, author_subject, source_ref, target_ref, source_oid, target_oid, merge_base_oid, created_at
	FROM margit_collaboration.pull_request_versions WHERE repository_id = $1 AND pull_request_id = $2 AND id = $3
	RETURNING repository_id, pull_request_id, id
)
UPDATE margit_collaboration.pull_requests p SET current_version_id = added.id
FROM added WHERE p.repository_id = added.repository_id AND p.id = added.pull_request_id`, pr.RepositoryID, pr.ID, pr.Version.ID, id)
}

func TestListVersions(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpen(t, db, request())
	elsewhere := request()
	elsewhere.IdempotencyKey = "key-2"
	other := mustOpen(t, db, elsewhere)

	want := make([]pulls.Version, 0, 4)
	want = append(want, pr.Version)
	last := pr
	for _, key := range []string{"refresh-1", "refresh-2"} {
		r := refreshing(last)
		r.IdempotencyKey = key
		last = mustRefresh(t, db, r)
		want = append(want, last.Version)
	}

	// A pod with a slow clock made the current version, so its ID is the lowest.
	const slow = "00000000000000000000000000"
	addCurrent(t, db, last, slow)
	exec(t, db, `UPDATE margit_collaboration.pull_requests SET state = 'closed' WHERE id = $1`, pr.ID)
	current := last.Version
	current.ID = slow
	want = append(want, current)

	// IDs of one millisecond are in random order, so the test sorts them.
	slices.SortFunc(want, func(a, b pulls.Version) int { return strings.Compare(b.ID, a.ID) })
	for i := range want {
		want[i].Author = pulls.Actor{}
	}
	for name, tt := range map[string]struct {
		before string
		limit  int
		want   []pulls.Version
		more   bool
	}{
		"first page":    {"", 2, want[:2], true},
		"last page":     {want[1].ID, 2, want[2:], false},
		"past the last": {slow, 2, nil, false},
		"exact limit":   {"", 4, want, false},
		"largest limit": {"", math.MaxInt, want, false},
	} {
		got, id, more, err := pulls.ListVersions(t.Context(), db, repo, pr.ID, tt.before, tt.limit)
		if err != nil || id != slow || more != tt.more || !slices.Equal(got, tt.want) {
			t.Errorf("%s: got %+v, current %q, %v, %v, want %+v, current %q, %v", name, got, id, more, err, tt.want, slow, tt.more)
		}
	}

	if got, id, _, err := pulls.ListVersions(t.Context(), db, repo, other.ID, "", 10); err != nil || len(got) != 1 || got[0].ID != other.Version.ID || id != other.Version.ID {
		t.Errorf("other pull request: got %+v, current %q, %v, want only %s", got, id, err, other.Version.ID)
	}
	for name, ids := range map[string][2]string{"other repository": {otherRepo, pr.ID}, "unknown pull request": {repo, alice}} {
		if got, id, more, err := pulls.ListVersions(t.Context(), db, ids[0], ids[1], "", 10); !errors.Is(err, pulls.ErrNotFound) || got != nil || id != "" || more {
			t.Errorf("%s: got %+v, %q, %v, %v, want ErrNotFound", name, got, id, more, err)
		}
	}
}

// A version below the cursor is published right after the query that finds the page
// empty. The answer must not name it as current and leave it out of the page.
func TestListVersionsEmptyPageDuringPublication(t *testing.T) {
	db, cfg := newDatabase(t)
	pr := mustOpen(t, db, request())
	const slow = "00000000000000000000000000"
	published := false
	traced := cfg.Copy()
	traced.Tracer = afterQuery(func(sql string) {
		if !published && strings.Contains(sql, "margit_collaboration.pull_request_versions") {
			published = true
			addCurrent(t, db, pr, slow)
		}
	})
	reader := connect(t, traced)

	got, current, more, err := pulls.ListVersions(t.Context(), reader, repo, pr.ID, pr.Version.ID, 10)
	if !published {
		t.Fatal("no query read the versions")
	}
	if err != nil || len(got) != 0 || current != pr.Version.ID || more {
		t.Errorf("during publication: got %+v, current %q, %v, %v, want no versions, current %q", got, current, more, err, pr.Version.ID)
	}
	got, current, more, err = pulls.ListVersions(t.Context(), reader, repo, pr.ID, pr.Version.ID, 10)
	if err != nil || len(got) != 1 || got[0].ID != slow || current != slow || more {
		t.Errorf("after publication: got %+v, current %q, %v, %v, want only %s", got, current, more, err, slow)
	}
}

func TestHandlerVersions(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	opened, id, diff := a.open(pullsPath, "open-1")
	_, first := commentsOf(diff)
	a.move()
	refreshed := a.want(a.refresh("mgt_alice", "refresh-1", id, first), http.StatusCreated)
	_, second := idsOf(t, refreshed)
	compared := a.calls["compare"]

	// Each version is as the POST that made it returned it. IDs of one millisecond
	// are in random order.
	items := map[string]any{first: opened["version"], second: refreshed["version"]}
	ids := []string{first, second}
	slices.Sort(ids)
	slices.Reverse(ids)
	list := pullsPath + "/" + id + "/versions"
	next := list + "?cursor=" + ids[0] + "&limit=1"
	for _, tt := range []struct {
		path, link string
		want       []any
	}{
		{list, "", []any{items[ids[0]], items[ids[1]]}},
		{list + "?limit=1", "<" + next + `>; rel="next"`, []any{items[ids[0]]}},
		{next, "", []any{items[ids[1]]}},
		{list + "?cursor=" + ids[1], "", []any{}},
	} {
		// Read access is enough.
		got := a.want(a.request("mgt_ci", tt.path, ""), http.StatusOK)
		if want := map[string]any{"current_version_id": second, "versions": tt.want}; !reflect.DeepEqual(got, want) || a.link != tt.link {
			t.Errorf("%s: got %v with Link %q, want %v with %q", tt.path, got, a.link, want, tt.link)
		}
	}
	if a.calls["compare"] != compared {
		t.Error("a list of versions compared branches")
	}

	for _, path := range []string{
		strings.Replace(list, "/app/", "/other/", 1), strings.Replace(list, id, alice, 1), strings.Replace(list, id, "not-a-ulid", 1),
	} {
		a.want(a.request("mgt_bob", path, ""), http.StatusNotFound)
	}
}
