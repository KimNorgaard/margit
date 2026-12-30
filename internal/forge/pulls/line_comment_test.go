package pulls_test

import (
	"database/sql"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
)

func TestLineCommentInput(t *testing.T) {
	a := newAPI(t, nil)
	const pos = `"position":{"path_raw":"YQ==","side":"new","line":2}`
	with := func(field string) *http.Request {
		return a.request("mgt_alice", commentPath, strings.Replace(commentJSON, "{", "{"+field+",", 1))
	}
	for _, field := range []string{
		`"position":null`, `"position":[]`, pos + "," + pos,
		strings.Replace(pos, "{", `{"path":"a",`, 1),
		strings.Replace(pos, "{", `{"side":"new",`, 1),
		strings.Replace(pos, `"YQ=="`, "1", 1),
		strings.Replace(pos, `"new"`, "false", 1),
		strings.Replace(pos, "2", `"2"`, 1),
		strings.Replace(pos, "2", "2.0", 1),
		strings.Replace(pos, "2", "2e0", 1),
	} {
		a.want(with(field), http.StatusBadRequest)
	}
	for _, field := range []string{
		`"position":{}`, pos + `,"parent_id":"` + repo + `"`,
		strings.Replace(pos, `"side":"new",`, "", 1),
		strings.Replace(pos, `"new"`, `"left"`, 1),
		strings.Replace(pos, `"path_raw":"YQ==",`, "", 1),
		strings.Replace(pos, `,"line":2`, "", 1),
		strings.Replace(pos, "2", "null", 1),
		strings.Replace(pos, "2", "0", 1),
		strings.Replace(pos, "2", "-1", 1),
		strings.Replace(pos, "2", "2147483648", 1),
	} {
		a.want(with(field), http.StatusUnprocessableEntity)
	}
	long := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", 4097)))
	for _, raw := range []string{"", "YQ", "YR==", `YQ==\n`, "_w==", "AA==", "Li4=", long} {
		a.want(with(strings.Replace(pos, "YQ==", raw, 1)), http.StatusUnprocessableEntity)
	}
	if len(a.calls) != 0 {
		t.Errorf("storage was called: %v", a.calls)
	}
}

const (
	beforeRename = "caf\xe9"
	linePatch    = "diff --git \"a/caf\\351\" b/now\n" +
		"similarity index 65%\nrename from \"caf\\351\"\nrename to now\n" +
		"--- \"a/caf\\351\"\n+++ b/now\n@@ -1,3 +1,3 @@\n a\n-old\n+new\n b\n"
)

func lineAPI(t *testing.T, db *sql.DB, pr pulls.PullRequest) *api {
	t.Helper()
	a := newAPI(t, db)
	v := pr.Version
	a.answers["compare"] = func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("base") != v.TargetOID || q.Get("head") != v.SourceOID {
			t.Errorf("compared %v, want the recorded commits", q)
		}
		reply(w, http.StatusOK, map[string]any{
			"base_oid": v.TargetOID, "head_oid": v.SourceOID, "merge_base": v.MergeBaseOID,
			"ahead_by": 1, "behind_by": 1, "commits": []any{map[string]string{"oid": v.SourceOID}}, "truncated": false,
			"files": []any{map[string]any{
				"path": "now", "path_raw": []byte("now"), "old_path": "caf\ufffd", "old_path_raw": []byte(beforeRename),
				"status": "renamed", "additions": 1, "deletions": 1,
			}},
		})
	}
	a.answers["file"] = patchAnswer(t, linePatch, url.Values{"path": {"now"}, "old_path": {beforeRename}})
	return a
}

func (a *api) lineComment(pr pulls.PullRequest, key, side string, line int) *http.Request {
	path := "now"
	if side == "old" {
		path = beforeRename
	}
	body := fmt.Sprintf(`{"version_id":%q,"body":"Why?","position":{"path_raw":%q,"side":%q,"line":%d}}`,
		pr.Version.ID, base64.StdEncoding.EncodeToString([]byte(path)), side, line)
	r := a.request("mgt_alice", pullsPath+"/"+pr.ID+"/comments", body)
	r.Header.Set("Idempotency-Key", key)
	return r
}

func TestHandlerLineComment(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpen(t, db, request())
	a := lineAPI(t, db, pr)

	// Expanding the file twice shows the same line numbers. Then a force push
	// puts unrelated text at line 2. A comment stays with the version shown.
	file := func(version, want string) {
		t.Helper()
		w := httptest.NewRecorder()
		path := pullsPath + "/" + pr.ID + "/versions/" + version
		a.handler.ServeHTTP(w, a.request("mgt_alice", path+"/diff/file?path=now&old_path=caf%E9", ""))
		if w.Code != http.StatusOK || w.Body.String() != want {
			t.Fatalf("file: got %d %q", w.Code, w.Body.String())
		}
	}
	for range 2 {
		file(pr.Version.ID, linePatch)
	}
	next := mustRefresh(t, db, refreshing(pr))
	a.branches[next.Version.SourceRef] = next.Version.SourceOID
	a.branches[next.Version.TargetRef] = next.Version.TargetOID
	original := a.answers["file"]
	changed := strings.Replace(linePatch, "+new", "+unrelated", 1)
	a.answers["file"] = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("head") == next.Version.SourceOID {
			sendPatch(w, changed, next.Version.MergeBaseOID, next.Version.SourceOID)
			return
		}
		original(w, r)
	}
	file(next.Version.ID, changed)
	for side, raw := range map[string]string{"old": "Y2Fm6Q==", "new": "bm93"} {
		got := a.want(a.lineComment(pr, side, side, 2), http.StatusCreated)
		want := map[string]any{"path_raw": raw, "side": side, "line": float64(2)}
		if !reflect.DeepEqual(got["position"], want) || got["body"] != "Why?" {
			t.Errorf("comment: got %v, want position %v", got, want)
		}
	}
	wantComments(t, db, comment(next).Version)
	a.want(a.lineComment(pr, "outside", "new", 4), http.StatusUnprocessableEntity)
	a.want(a.lineComment(pr, "new", "new", 4), http.StatusConflict)

	// Losing the first answer and then the commits doesn't lose the comment.
	a.answers["compare"] = refuse(http.StatusNotFound, "")
	before := a.calls["compare"]
	old := a.want(a.lineComment(pr, "old", "old", 2), http.StatusCreated)
	newer := a.want(a.lineComment(pr, "new", "new", 2), http.StatusCreated)
	path := pullsPath + "/" + pr.ID + "/versions/" + pr.Version.ID + "/comments"
	list := a.want(a.request("mgt_ci", path, ""), http.StatusOK)
	if !reflect.DeepEqual(list["comments"], []any{old, newer}) && !reflect.DeepEqual(list["comments"], []any{newer, old}) {
		t.Errorf("got %v, want the two replays", list)
	}
	unknown := pr
	unknown.Version.ID = repo
	a.want(a.lineComment(unknown, "old", "old", 2), http.StatusConflict)
	a.want(a.lineComment(unknown, "unused", "old", 2), http.StatusNotFound)
	if a.calls["compare"] != before {
		t.Error("asked for a diff before resolving the key and version")
	}
}

func TestLineCommentAccess(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpen(t, db, request())
	a := lineAPI(t, db, pr)
	denied := a.lineComment(pr, "line", "new", 2)
	stale := a.lineComment(pr, "line", "new", 2)
	a.useKey(db, newKey)
	a.writers["mgt_alice"] = false
	a.want(denied, http.StatusForbidden)
	a.writers["mgt_alice"] = true
	a.want(stale, http.StatusConflict)
	foreign := a.lineComment(pr, "line", "old", 2)
	foreign.URL.Path = strings.Replace(foreign.URL.Path, "/app/", "/other/", 1)
	a.setIntent(foreign, "mgt_alice")
	a.want(foreign, http.StatusNotFound)
	if a.calls["compare"] != 0 {
		t.Error("asked for a diff without access, fresh intent or a version in this repository")
	}
	unconfirmed := lineAPI(t, db, pr)
	unconfirmed.answers["file"] = sendUnconfirmed(nil)
	unconfirmed.want(unconfirmed.lineComment(pr, "line", "new", 2), http.StatusServiceUnavailable)
	wantComments(t, db, comment(pr).Version)

	// Both a valid position and a refusal reveal something about this version.
	for _, line := range []int{2, 4} {
		for _, change := range []struct {
			apply  func(*api)
			status int
		}{
			{func(a *api) { a.writers["mgt_alice"] = false }, http.StatusForbidden},
			{func(a *api) { a.repos["app"] = otherRepo }, http.StatusServiceUnavailable},
		} {
			pod := lineAPI(t, db, pr)
			file := pod.answers["file"]
			pod.answers["file"] = func(w http.ResponseWriter, r *http.Request) {
				change.apply(pod)
				file(w, r)
			}
			pod.want(pod.lineComment(pr, "line", "new", line), change.status)
			wantComments(t, db, comment(pr).Version)
		}
	}

	// Lose read access after the diff, but keep the write check successful.
	// The first 403 hides a refusal, the second hides a committed comment.
	file := a.answers["file"]
	a.answers["file"] = func(w http.ResponseWriter, r *http.Request) {
		a.answers["repo"] = refuse(http.StatusForbidden, "")
		file(w, r)
	}
	for _, line := range []int{4, 2} {
		a.want(a.lineComment(pr, "line", "new", line), http.StatusForbidden)
		delete(a.answers, "repo")
	}
	stored, _, err := pulls.ListComments(t.Context(), db, comment(pr).Version, "", 2)
	if err != nil || len(stored) != 1 || stored[0].Position.Line != 2 {
		t.Fatalf("after the lost answer: got %+v, %v", stored, err)
	}

	// Storage has since lost both commits. A replay still requires a final read check.
	a.answers["compare"] = refuse(http.StatusNotFound, "")
	a.answers["active"] = func(w http.ResponseWriter, _ *http.Request) {
		a.answers["repo"] = refuse(http.StatusForbidden, "")
		reply(w, http.StatusOK, map[string]any{"repository_id": repo, "account_ids": []string{}})
	}
	a.want(a.lineComment(pr, "line", "new", 2), http.StatusForbidden)
	delete(a.answers, "repo")
	delete(a.answers, "active")
	if got := a.want(a.lineComment(pr, "line", "new", 2), http.StatusCreated); got["id"] != stored[0].ID {
		t.Errorf("retry: got %v, want comment %s", got, stored[0].ID)
	}
}

func TestLineCommentRace(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpen(t, db, request())
	// One connection suffices because the comparison holds no transaction.
	db.SetMaxOpenConns(1)
	winner := lineAPI(t, db, pr)
	for _, same := range []bool{true, false} {
		key := fmt.Sprint("line-", same)
		a := lineAPI(t, db, pr)
		var first map[string]any
		a.answers["compare"] = func(w http.ResponseWriter, r *http.Request) {
			side := "new"
			if !same {
				side = "old"
			}
			first = winner.want(winner.lineComment(pr, key, side, 2), http.StatusCreated)
			refuse(http.StatusNotFound, "")(w, r)
		}
		request := a.lineComment(pr, key, "new", 2)
		if !same {
			a.want(request, http.StatusConflict)
		} else if got := a.want(request, http.StatusCreated); !reflect.DeepEqual(got, first) {
			t.Errorf("concurrent retry: got %v, want %v", got, first)
		}
	}
}
