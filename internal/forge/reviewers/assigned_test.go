package reviewers_test

import (
	"database/sql"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/forge/reviewers"
	"github.com/KimNorgaard/margit/pkg/client"
)

func assignedPath(repoName, pullID string) string {
	return "/-/forge/v1/repos/acme/" + repoName + "/pulls/" + pullID + "/reviewers"
}

func openPull(t *testing.T, db *sql.DB, key string) string {
	t.Helper()
	pr, err := pulls.Open(t.Context(), db, openRequest(alice, key))
	if err != nil {
		t.Fatal(err)
	}
	return pr.ID
}

// assignPerson makes the nth person a reviewer, without a listing.
func assignPerson(t *testing.T, db *sql.DB, n int, pullID, handle string) {
	t.Helper()
	exec(t, db, `INSERT INTO margit_collaboration.profiles (account_id, handle) VALUES ($1, $2) ON CONFLICT DO NOTHING`, person(n), handle)
	exec(t, db, `
INSERT INTO margit_collaboration.reviewer_assignments (repository_id, pull_request_id, account_id, assigner_account_id, assigner_subject)
VALUES ($1, $2, $3, $4, $5)`, repo, pullID, person(n), alice, []byte(issuer+"alice"))
}

func TestHandlerAssigned(t *testing.T) {
	db, _ := newDatabase(t)
	a := newSelfAPI(t, db)
	pr, other := openPull(t, db, "open"), openPull(t, db, "open-2")
	path := assignedPath("app", pr)
	a.wantHandles(path, "", "")

	// The accounts are in another order than the handles.
	for i, handle := range []string{"px", "p_1", "ann", "p0"} {
		assignPerson(t, db, i, pr, handle)
	}
	assignPerson(t, db, 0, other, "px")
	assignPerson(t, db, 4, other, "elsewhere")
	all := []string{"ann", "p0", "p_1", "px"}
	a.wantHandles(path, "", "", all...)
	a.wantHandles(assignedPath("app", other), "", "", "elsewhere", "px")

	a.wantHandles(path, "limit=2", "cursor=p0&limit=2", all[:2]...)
	a.wantHandles(path, "cursor=p0&limit=2", "", all[2:]...)
	a.wantHandles(path, "cursor=px", "")
	a.wantHandles(path, "q=ann&q=x&limit=1", "cursor=ann&limit=1", "ann")

	// Nobody is listed. A suspension leaves no trace either, and storage gets no
	// account IDs that could show one.
	a.suspended[person(1)], a.batches = true, nil
	a.wantHandles(path, "", "", all...)
	if fmt.Sprint(a.batches) != "[0 0]" {
		t.Errorf("active accounts requests of %v IDs, want two without any", a.batches)
	}

	// The cursor still works once its person is removed or has another handle.
	exec(t, db, `DELETE FROM margit_collaboration.reviewer_assignments WHERE account_id = $1`, person(3))
	a.wantHandles(path, "cursor=p0&limit=1", "cursor=p_1&limit=1", "p_1")
	exec(t, db, `UPDATE margit_collaboration.profiles SET handle = 'zoe' WHERE account_id = $1`, person(2))
	exec(t, db, `UPDATE margit_collaboration.pull_requests SET state = 'closed'`)
	a.wantHandles(path, "", "", "p_1", "px", "zoe")
}

func TestHandlerAssignedLimit(t *testing.T) {
	db, _ := newDatabase(t)
	a := newSelfAPI(t, db)
	pr := openPull(t, db, "open")
	handles := make([]string, 0, 101)
	for i := range 101 {
		handles = append(handles, fmt.Sprintf("p%03d", i))
		assignPerson(t, db, i, pr, handles[i])
	}
	path := assignedPath("app", pr)
	a.wantHandles(path, "", "cursor=p029&limit=30", handles[:30]...)
	a.wantHandles(path, "limit=100", "cursor=p099&limit=100", handles[:100]...)
	a.wantHandles(path, "cursor=p099&limit=100", "", handles[100])
}

func TestHandlerAssignedRefused(t *testing.T) {
	db, _ := newDatabase(t)
	a := newSelfAPI(t, db)
	pr := openPull(t, db, "open")
	assignPerson(t, db, 0, pr, "zz_private")
	path := assignedPath("app", pr)
	want := func(tok, path string, status int) {
		t.Helper()
		text, _ := a.send(a.get(tok, path, "cursor=zz_p"), status)
		if strings.Contains(text+a.log.String(), "zz_") {
			t.Errorf("status %d: a handle is in the body %s or the log %s", status, text, a.log.String())
		}
	}

	// The repository is public, so mgt_reader can read it. The answer is the same
	// for a pull request that doesn't exist.
	for _, p := range []string{path, assignedPath("app", missingPull)} {
		want("mgt_unknown", p, http.StatusUnauthorized)
		for _, tok := range []string{"mgt_reader", "mgt_unbound", "mgt_ci"} {
			want(tok, p, http.StatusForbidden)
		}
	}
	for name, change := range map[string]func(*http.Request){
		"none":        func(r *http.Request) { r.Header.Del("Authorization") },
		"cookie only": func(r *http.Request) { r.Header.Del("Authorization"); r.Header.Set("Cookie", "session=mgt_bob") },
	} {
		before := len(a.batches)
		r := a.get("mgt_bob", path, "")
		change(r)
		a.want(r, http.StatusUnauthorized)
		if len(a.batches) != before {
			t.Errorf("%s: storage was called", name)
		}
	}

	for _, p := range []string{
		assignedPath("app", missingPull), assignedPath("app", "1"), assignedPath("app", "%00"),
		assignedPath("app", strings.ToLower(pr)), assignedPath("other", pr), assignedPath("missing", pr), path + "/",
	} {
		want("mgt_bob", p, http.StatusNotFound)
	}

	// Access ends, or the name leads to another repository, after the first or the
	// second check. It decides before an empty page or a missing pull request does.
	empty := assignedPath("app", openPull(t, db, "empty"))
	a.wantHandles(empty, "", "")
	for _, p := range []string{path, empty, assignedPath("app", missingPull)} {
		for _, n := range []int{1, 2} {
			a.batches = nil
			a.onActive = func([]string) { a.writers["mgt_bob"] = len(a.batches) < n }
			want("mgt_bob", p, http.StatusForbidden)
			a.writers["mgt_bob"], a.batches = true, nil
			a.onActive = func([]string) {
				if len(a.batches) == n {
					a.repos["app"] = otherRepo
				}
			}
			want("mgt_bob", p, http.StatusServiceUnavailable)
			a.onActive, a.repos["app"] = nil, repo
		}
	}

	for _, tt := range []struct {
		step   string
		answer http.HandlerFunc
		status int
	}{
		{"caller", searchRefuse(http.StatusNotFound, ""), http.StatusServiceUnavailable},
		{"repo", searchRefuse(http.StatusNotFound, ""), http.StatusNotFound},
		{"active", searchRefuse(http.StatusNotFound, ""), http.StatusServiceUnavailable},
		{"active", searchRefuse(http.StatusTooManyRequests, ""), http.StatusTooManyRequests},
		{"active", searchRefuse(http.StatusForbidden, client.CodeInvalidReviewerClient), http.StatusServiceUnavailable},
	} {
		a.answers = map[string]http.HandlerFunc{tt.step: tt.answer}
		want("mgt_bob", path, tt.status)
	}
	a.answers = nil

	// A caller without access learns nothing about the database.
	_ = db.Close()
	a.log.Reset()
	want("mgt_reader", path, http.StatusForbidden)
	want("mgt_bob", path, http.StatusServiceUnavailable)
	if route := `"route":"GET /-/forge/v1/repos/{org}/{repo}/pulls/{id}/reviewers"`; !strings.Contains(a.log.String(), route) {
		t.Errorf("no %s in the log %s", route, a.log.String())
	}
}

func TestHandlerAssignedInput(t *testing.T) {
	a := newSelfAPI(t, nil)
	path := assignedPath("app", missingPull)
	for query, status := range map[string]int{
		"limit=%zz":         http.StatusBadRequest,
		"limit=1;cursor=a":  http.StatusBadRequest,
		"limit=":            http.StatusUnprocessableEntity,
		"limit=0":           http.StatusUnprocessableEntity,
		"limit=101":         http.StatusUnprocessableEntity,
		"limit=1&limit=1":   http.StatusUnprocessableEntity,
		"cursor=A":          http.StatusUnprocessableEntity,
		"cursor=a%00":       http.StatusUnprocessableEntity,
		"cursor=a&cursor=a": http.StatusUnprocessableEntity,
	} {
		a.want(a.get("mgt_bob", path, query), status)
	}
	if len(a.batches) != 0 || a.log.Len() != 0 {
		t.Errorf("%d requests reached storage, log %s", len(a.batches), a.log.String())
	}
}

// A caller in the forge's process gets the same page and the same refusals.
func TestAssigned(t *testing.T) {
	db, _ := newDatabase(t)
	s := newSearchStorage(t, db)
	r := reviewers.AssignedRequest{Org: "acme", Repo: "app", PullRequestID: openPull(t, db, "open"), Limit: 1}
	assignPerson(t, db, 0, r.PullRequestID, "ann")
	assignPerson(t, db, 1, r.PullRequestID, "zoe")
	for _, want := range []struct{ handle, next string }{{"ann", "ann"}, {"zoe", ""}} {
		handles, next, err := reviewers.Assigned(t.Context(), db, s.client.WithToken("mgt_alice"), searchSecret, r)
		if err != nil || len(handles) != 1 || handles[0] != want.handle || next != want.next {
			t.Errorf("after %q: got %q, %q, %v, want %q and %q", r.Cursor, handles, next, err, want.handle, want.next)
		}
		r.Cursor = next
	}
	handles, next, err := reviewers.Assigned(t.Context(), db, s.client.WithToken("mgt_reader"), searchSecret, r)
	if handles != nil || next != "" || err == nil || err.Error() != "forbidden" {
		t.Errorf("reader: got %q, %q, %v, want only a refusal", handles, next, err)
	}
}
