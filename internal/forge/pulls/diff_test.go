package pulls_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// A patch holds the files' bytes, which need not be UTF-8.
const filePatch = "diff --git a/x b/x\n+caf\xe9\n"

// patchAnswer answers with a patch, and checks that storage was asked for want
// between the recorded merge base and source.
func patchAnswer(t *testing.T, patch string, want url.Values) http.HandlerFunc {
	t.Helper()
	want.Set("base", strings.Repeat("3", 40))
	want.Set("head", strings.Repeat("1", 40))
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != want.Encode() || r.Header.Get("Accept") != "text/plain" {
			t.Errorf("asked for %s as %q, want %s", r.URL.RawQuery, r.Header.Get("Accept"), want.Encode())
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(patch))
	}
}

func TestHandlerFilePatch(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	_, id, diff := a.open(pullsPath, "key-1")
	_, otherID, _ := a.open(pullsPath, "key-2")
	compared := a.calls["compare"]
	a.branches["refs/heads/topic"] = strings.Repeat("4", 40)

	for name, tt := range map[string]struct {
		query string
		want  url.Values
	}{
		"changed":   {"path=src/a.go", url.Values{"path": {"src/a.go"}}},
		"renamed":   {"path=new&old_path=dir%2Fold", url.Values{"path": {"new"}, "old_path": {"dir/old"}}},
		"raw bytes": {"path=caf%E9%0A+%26%252e&old_path=%2A%3F", url.Values{"path": {"caf\xe9\n &%2e"}, "old_path": {"*?"}}},
	} {
		t.Run(name, func(t *testing.T) {
			a.answers["file"] = patchAnswer(t, filePatch, tt.want)
			for _, accept := range []string{"", "application/json", "text/plain"} {
				r := a.request("mgt_bob", diff+"/file?"+tt.query, "")
				r.Header.Set("Accept", accept)
				w := httptest.NewRecorder()
				a.handler.ServeHTTP(w, r)
				if ct := w.Header().Get("Content-Type"); w.Code != http.StatusOK || ct != "text/plain; charset=utf-8" || w.Body.String() != filePatch {
					t.Errorf("Accept %q: got status %d, %q and %q, want the patch", accept, w.Code, ct, w.Body)
				}
			}
		})
	}

	for name, tt := range map[string]struct {
		answer http.HandlerFunc
		status int
	}{
		"no such change": {refuse(http.StatusNotFound, ""), http.StatusUnprocessableEntity},
		"refused":        {refuse(http.StatusUnprocessableEntity, ""), http.StatusUnprocessableEntity},
		"too large":      {patchAnswer(t, strings.Repeat("x", client.PreviewLimit+1), url.Values{"path": {"a"}}), http.StatusUnprocessableEntity},
		"lost access":    {refuse(http.StatusForbidden, ""), http.StatusForbidden},
		"busy":           {refuse(http.StatusTooManyRequests, ""), http.StatusTooManyRequests},
		"fails":          {refuse(http.StatusInternalServerError, ""), http.StatusServiceUnavailable},
		"JSON":           {func(w http.ResponseWriter, _ *http.Request) { reply(w, http.StatusOK, map[string]any{}) }, http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			a.answers["file"] = tt.answer
			a.want(a.request("mgt_bob", diff+"/file?path=a", ""), tt.status)
		})
	}

	before := a.calls["file"]
	for _, path := range []string{
		strings.Replace(diff, "/app/", "/other/", 1),
		strings.Replace(diff, id, otherID, 1),
		pullsPath + "/" + id + "/versions/" + id + "/diff",
		pullsPath + "/" + id + "/versions/x/diff",
	} {
		a.want(a.request("mgt_bob", path+"/file?path=a", ""), http.StatusNotFound)
	}
	if a.calls["file"] != before {
		t.Error("storage was asked for a version that doesn't belong to the path")
	}
	if a.calls["compare"] != compared {
		t.Error("the route fell back to the whole diff")
	}
}

func TestHandlerRefusesFileQuery(t *testing.T) {
	a := newAPI(t, nil)
	for query, status := range map[string]int{
		"path=%zz":                     http.StatusBadRequest,
		"path=a;old_path=b":            http.StatusBadRequest,
		"":                             http.StatusUnprocessableEntity,
		"path=":                        http.StatusUnprocessableEntity,
		"path=a&path=a":                http.StatusUnprocessableEntity,
		"path=/a":                      http.StatusUnprocessableEntity,
		"path=a/":                      http.StatusUnprocessableEntity,
		"path=a//b":                    http.StatusUnprocessableEntity,
		"path=a/./b":                   http.StatusUnprocessableEntity,
		"path=a/%2e%2e/b":              http.StatusUnprocessableEntity,
		"path=a%00b":                   http.StatusUnprocessableEntity,
		"path=a&old_path=":             http.StatusUnprocessableEntity,
		"path=a&old_path=a":            http.StatusUnprocessableEntity,
		"path=a&old_path=../b":         http.StatusUnprocessableEntity,
		"path=a&old_path=b%00":         http.StatusUnprocessableEntity,
		"path=a&old_path=b&old_path=b": http.StatusUnprocessableEntity,
	} {
		t.Run(query, func(t *testing.T) {
			a.want(a.request("mgt_alice", noDiff+"/file?"+query, ""), status)
		})
	}
	long := strings.Repeat("a", 4097)
	for name, query := range map[string]string{
		"long path":     "path=" + long,
		"long old_path": "path=a&old_path=" + long,
	} {
		t.Run(name, func(t *testing.T) {
			a.want(a.request("mgt_alice", noDiff+"/file?"+query, ""), http.StatusUnprocessableEntity)
		})
	}
	if len(a.calls) != 0 {
		t.Errorf("storage was called: %v", a.calls)
	}
}

func TestReadChanges(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	_, id, diff := a.open(pullsPath, "key-1")
	_, version := commentsOf(diff)
	a.want(a.refresh("mgt_alice", "refresh-1", id, version), http.StatusCreated)

	f, c := newStorage(t)
	source, target := strings.Repeat("1", 40), strings.Repeat("2", 40)
	comparison := func(mergeBase string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if q := r.URL.Query(); q.Get("base") != target || q.Get("head") != source {
				t.Errorf("compared %s, want the recorded commits", r.URL.RawQuery)
			}
			reply(w, http.StatusOK, map[string]any{
				"base_oid": target, "head_oid": source, "merge_base": mergeBase,
				"ahead_by": 1, "behind_by": 1, "commits": []any{}, "truncated": true,
				"files": []any{map[string]any{"path": "caf\uFFFD", "path_raw": "Y2Fm6Q==", "status": "added"}},
			})
		}
	}
	read := func() (*storageapiv1.Comparison, error) {
		return pulls.ReadChanges(t.Context(), db, c.WithToken("mgt_bob"), pulls.DiffRequest{Org: "acme", Repo: "app", ID: id, Version: version})
	}

	// The version isn't the current one anymore.
	f.answers["compare"] = comparison(strings.Repeat("3", 40))
	cmp, err := read()
	if err != nil || !cmp.Truncated || len(cmp.Files) != 1 || string(cmp.Files[0].PathRaw) != "caf\xe9" {
		t.Errorf("got %+v, %v, want one file with its raw path, truncated", cmp, err)
	}

	f.answers["compare"] = comparison(strings.Repeat("4", 40))
	cmp, err = read()
	wantNothingShown(t, cmp != nil, err, http.StatusServiceUnavailable)
}

func TestReadFilePatch(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	_, id, diff := a.open(pullsPath, "key-1")
	_, version := commentsOf(diff)

	f, c := newStorage(t)
	c = c.WithToken("mgt_bob")
	r := pulls.DiffRequest{Org: "acme", Repo: "app", ID: id, Version: version, Path: "caf\xe9", OldPath: "a b"}
	f.answers["file"] = patchAnswer(t, filePatch, url.Values{"path": {r.Path}, "old_path": {r.OldPath}})
	if got, err := pulls.ReadFilePatch(t.Context(), db, c, r); err != nil || !bytes.Equal(got, []byte(filePatch)) {
		t.Errorf("got %q, %v, want the patch", got, err)
	}

	r.Path, r.OldPath = strings.Repeat("a", 4096), strings.Repeat("b", 4096)
	f.answers["file"] = patchAnswer(t, filePatch, url.Values{"path": {r.Path}, "old_path": {r.OldPath}})
	if got, err := pulls.ReadFilePatch(t.Context(), db, c, r); err != nil || !bytes.Equal(got, []byte(filePatch)) {
		t.Errorf("paths of 4096 bytes: got %q, %v, want the patch", got, err)
	}

	// Malformed paths are refused before any call.
	clear(f.calls)
	long := strings.Repeat("a", 4097)
	for _, paths := range [][2]string{{"", ""}, {"", "a"}, {"../a", ""}, {"a", "a"}, {"a", "/b"}, {long, ""}, {"a", long}} {
		r.Path, r.OldPath = paths[0], paths[1]
		got, err := pulls.ReadFilePatch(t.Context(), db, c, r)
		wantNothingShown(t, got != nil, err, http.StatusUnprocessableEntity)
	}
	if len(f.calls) != 0 {
		t.Errorf("storage calls %v, want none", f.calls)
	}
}

func TestReadDiffRefused(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	_, id, diff := a.open(pullsPath, "key-1")
	_, version := commentsOf(diff)
	valid := pulls.DiffRequest{Org: "acme", Repo: "app", ID: id, Version: version, Path: "a"}

	for step, read := range map[string]func(*client.Client, pulls.DiffRequest) (bool, error){
		"compare": func(c *client.Client, r pulls.DiffRequest) (bool, error) {
			cmp, err := pulls.ReadChanges(t.Context(), db, c, r)
			return cmp != nil, err
		},
		"file": func(c *client.Client, r pulls.DiffRequest) (bool, error) {
			patch, err := pulls.ReadFilePatch(t.Context(), db, c, r)
			return patch != nil, err
		},
	} {
		success := patchAnswer(t, filePatch, url.Values{"path": {"a"}})
		if step == "compare" {
			success = func(w http.ResponseWriter, _ *http.Request) {
				reply(w, http.StatusOK, map[string]any{
					"base_oid": strings.Repeat("2", 40), "head_oid": strings.Repeat("1", 40), "merge_base": strings.Repeat("3", 40),
					"ahead_by": 0, "behind_by": 0, "commits": []any{}, "files": []any{}, "truncated": false,
				})
			}
		}

		t.Run(step+"/anonymous", func(t *testing.T) {
			_, c := newStorage(t)
			shown, err := read(c, valid)
			wantNothingShown(t, shown, err, http.StatusUnauthorized)
		})
		t.Run(step+"/not found", func(t *testing.T) {
			f, c := newStorage(t)
			for _, change := range []func(*pulls.DiffRequest){
				func(r *pulls.DiffRequest) { r.Repo = "other" },
				func(r *pulls.DiffRequest) { r.ID = version },
				func(r *pulls.DiffRequest) { r.Version = id },
				func(r *pulls.DiffRequest) { r.Version = "x" },
			} {
				r := valid
				change(&r)
				shown, err := read(c.WithToken("mgt_bob"), r)
				wantNothingShown(t, shown, err, http.StatusNotFound)
			}
			if f.calls[step] != 0 {
				t.Error("a version that doesn't belong to the request was compared")
			}
		})
		for from, to := range map[int]int{
			http.StatusNotFound:            http.StatusUnprocessableEntity,
			http.StatusUnprocessableEntity: http.StatusUnprocessableEntity,
			http.StatusTooManyRequests:     http.StatusTooManyRequests,
			http.StatusInternalServerError: http.StatusServiceUnavailable,
		} {
			t.Run(step+"/"+http.StatusText(from), func(t *testing.T) {
				f, c := newStorage(t)
				f.answers[step] = refuse(from, "")
				shown, err := read(c.WithToken("mgt_bob"), valid)
				wantNothingShown(t, shown, err, to)
			})
		}

		// The caller loses access during the comparison, whether it succeeds or not.
		for name, tt := range lostAccess {
			for i, answer := range slices.All([]http.HandlerFunc{success, refuse(http.StatusNotFound, "")}) {
				t.Run(step+"/"+name+[]string{" after success", " after refusal"}[i], func(t *testing.T) {
					f, c := newStorage(t)
					f.answers[step] = func(w http.ResponseWriter, r *http.Request) {
						answer(w, r)
						tt.change(&api{fakeStorage: f})
					}
					shown, err := read(c.WithToken("mgt_bob"), valid)
					wantNothingShown(t, shown, err, tt.status)
				})
			}
		}
	}
}

// TestReadReview reads a version and single commits in it. A diff that can't be
// read is no error, but access that is lost meanwhile always is.
func TestReadReview(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	_, id, diff := a.open(pullsPath, "key-1")
	_, version := commentsOf(diff)
	source, target, mergeBase := strings.Repeat("1", 40), strings.Repeat("2", 40), strings.Repeat("3", 40)
	middle, root := strings.Repeat("4", 40), strings.Repeat("5", 40)
	valid := pulls.DiffRequest{Org: "acme", Repo: "app", ID: id, Version: version}

	// answer serves the comparison, and as patch the two commits it is between.
	answer := func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Header.Get("Accept") == "text/plain" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte(q.Get("base") + " " + q.Get("head")))
			return
		}
		if q.Get("base") != target || q.Get("head") != source {
			t.Errorf("compared %s, want the recorded commits", r.URL.RawQuery)
		}
		if q.Get("signatures") != "true" {
			t.Error("a review was compared without signatures")
		}
		reply(w, http.StatusOK, map[string]any{
			"base_oid": target, "head_oid": source, "merge_base": mergeBase, "ahead_by": 3, "behind_by": 1, "files": []any{}, "truncated": false,
			"commits": []any{
				map[string]any{"oid": source, "parents": []string{middle, target}},
				map[string]any{"oid": middle, "parents": []string{root}},
				map[string]any{"oid": root, "parents": []string{}},
			},
		})
	}
	for commit, want := range map[string]string{
		"": mergeBase + " " + source, source: middle + " " + source, middle: root + " " + middle, root: "",
	} {
		f, c := newStorage(t)
		f.answers["compare"] = answer
		r := valid
		r.Commit = commit
		got, err := pulls.ReadReview(t.Context(), db, c.WithToken("mgt_bob"), r)
		if err != nil || got.Err != nil || len(got.Changes.Commits) != 3 || string(got.Patch) != want {
			t.Errorf("commit %q: got %+v, %v, want the patch %q", commit, got, err, want)
		}
	}

	for name, tt := range map[string]struct {
		change func(*pulls.DiffRequest)
		status int
	}{
		"unlisted commit":  {func(r *pulls.DiffRequest) { r.Commit = mergeBase }, http.StatusConflict},
		"other repository": {func(r *pulls.DiffRequest) { r.Repo = "other" }, http.StatusNotFound},
		"other version":    {func(r *pulls.DiffRequest) { r.Version = id }, http.StatusNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			f, c := newStorage(t)
			f.answers["compare"] = answer
			r := valid
			tt.change(&r)
			got, err := pulls.ReadReview(t.Context(), db, c.WithToken("mgt_bob"), r)
			wantNothingShown(t, got.Changes != nil || got.Patch != nil, err, tt.status)
		})
	}

	// The comparison or only the patch fails.
	for _, onlyPatch := range []bool{false, true} {
		failing := func(status int) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				if onlyPatch && r.Header.Get("Accept") != "text/plain" {
					answer(w, r)
					return
				}
				refuse(status, "")(w, r)
			}
		}
		for from, to := range map[int]int{
			http.StatusUnprocessableEntity: http.StatusUnprocessableEntity,
			http.StatusTooManyRequests:     http.StatusTooManyRequests,
			http.StatusInternalServerError: http.StatusServiceUnavailable,
		} {
			f, c := newStorage(t)
			f.answers["compare"] = failing(from)
			got, err := pulls.ReadReview(t.Context(), db, c.WithToken("mgt_bob"), valid)
			if err != nil || (got.Changes != nil) != onlyPatch {
				t.Errorf("only the patch fails %v with %d: got %+v, %v", onlyPatch, from, got, err)
			}
			wantNothingShown(t, got.Patch != nil, got.Err, to)
		}
		for name, tt := range lostAccess {
			for _, then := range []http.HandlerFunc{answer, failing(http.StatusInternalServerError)} {
				t.Run(name, func(t *testing.T) {
					f, c := newStorage(t)
					f.answers["compare"] = func(w http.ResponseWriter, r *http.Request) {
						then(w, r)
						tt.change(&api{fakeStorage: f})
					}
					got, err := pulls.ReadReview(t.Context(), db, c.WithToken("mgt_bob"), valid)
					wantNothingShown(t, got.Changes != nil || got.Patch != nil, err, tt.status)
				})
			}
		}
	}
}
