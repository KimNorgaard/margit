package webui_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/transport/webui"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	versionID   = "01JP0000000000000000000001"
	changesPath = "/acme/secret/pulls/" + pullID + "/versions/" + versionID + "/changes"
	smallPatch  = "diff --git a/f b/f\n--- a/f\n+++ b/f\n@@ -1 +1 @@\n-old\n+new\n"
)

// changeStore is behind the changes pages. It records what they read.
type changeStore struct {
	cmp                 storageapiv1.Comparison
	patch               string
	changesErr, fileErr error

	summaries, patches []webui.DiffRequest
}

func newChangeStore(files ...storageapiv1.FileChange) *changeStore {
	return &changeStore{
		cmp:   storageapiv1.Comparison{BaseOid: oid(1), HeadOid: oid(5), MergeBase: oid(2), AheadBy: 3, Files: files},
		patch: smallPatch,
	}
}

func (s *changeStore) reset() { s.summaries, s.patches = nil, nil }

// wantReads checks the number of reads since the last call.
func (s *changeStore) wantReads(t *testing.T, summaries, patches int) {
	t.Helper()
	if len(s.summaries) != summaries || len(s.patches) != patches {
		t.Errorf("%d summaries and %d patches read, want %d and %d", len(s.summaries), len(s.patches), summaries, patches)
	}
	s.reset()
}

// changesPod returns a pod with s and a signed-in browser. Both reads ask
// storage for the repository with the visitor's client, as the real ones do.
func changesPod(t *testing.T, s *changeStore) (*authEnv, http.Handler, browser) {
	t.Helper()
	e, b := newAuthEnv(t), browser{}
	e.auth.ReadChanges = func(ctx context.Context, c *client.Client, r webui.DiffRequest) (*storageapiv1.Comparison, error) {
		s.summaries = append(s.summaries, r)
		if s.changesErr != nil {
			return nil, s.changesErr
		}
		_, err := c.GetRepo(ctx, r.Org, r.Repo)
		return &s.cmp, err
	}
	e.auth.ReadFilePatch = func(ctx context.Context, c *client.Client, r webui.DiffRequest) ([]byte, error) {
		s.patches = append(s.patches, r)
		if s.fileErr != nil {
			return nil, s.fileErr
		}
		_, err := c.GetRepo(ctx, r.Org, r.Repo)
		return []byte(s.patch), err
	}
	store := newPullStore()
	store.details.VersionID = versionID
	pod := e.pullPod(store)
	e.signIn(t, b)
	return e, pod, b
}

func changed(path string, additions, deletions int64) storageapiv1.FileChange {
	return storageapiv1.FileChange{
		Path: path, PathRaw: []byte(path), Status: storageapiv1.Modified, Additions: additions, Deletions: deletions,
	}
}

func renamed(from, to string) storageapiv1.FileChange {
	f := changed(to, 1, 1)
	f.Status, f.OldPath, f.OldPathRaw = storageapiv1.Renamed, from, []byte(from)
	return f
}

// Each page reads only what it shows: the conversation nothing, the summary no
// patch, and the page of a file one patch and no summary.
func TestChangesReads(t *testing.T) {
	const from, to = "old &?#%\xff.go", "a/\xfe +;=é.go"
	s := newChangeStore(changed("f.go", 10, 2), renamed(from, to), changed("i.png", -1, -1), changed("go.sum", 5, 0))
	_, pod, b := changesPod(t, s)

	_, body := b.get(t, pod, "/acme/secret/pulls/"+pullID)
	s.wantReads(t, 0, 0)
	if got := href(t, body, "Changes"); got != changesPath {
		t.Errorf("the pull request links to %q, want %q", got, changesPath)
	}

	w, body := b.get(t, pod, changesPath)
	if len(s.summaries) != 1 || s.summaries[0] != (webui.DiffRequest{Org: "acme", Repo: "secret", ID: pullID, Version: versionID}) {
		t.Errorf("summary read as %+v", s.summaries)
	}
	s.wantReads(t, 1, 0)
	if w.Code != http.StatusOK || strings.Contains(body, "<pre") || strings.Contains(body, "Incomplete") {
		t.Errorf("summary: status %d:\n%s", w.Code, body)
	}
	contains(
		t, body, "<code>"+versionID+"</code>", "git diff "+oid(2)+" "+oid(5)+"</code>",
		"<dt>Commits</dt><dd>3</dd>", "<dt>Files</dt><dd>4</dd>", "<dt>Lines</dt><dd>+16 −3</dd>",
		"Renamed</td><td>+1 −1</td>", "Modified</td><td>Binary</td>", "Generated or lock file",
		`<a href="/acme/secret/pulls/`+pullID+`">Current discussion</a>`,
	)
	if len(hrefs(body, "i.png")) != 0 {
		t.Errorf("the binary file has a link:\n%s", body)
	}

	for label, want := range map[string]webui.DiffRequest{
		"<bdi>f.go</bdi>":   {Path: "f.go"},
		"<bdi>go.sum</bdi>": {Path: "go.sum"},
		"→":                 {Path: to, OldPath: from},
	} {
		want.Org, want.Repo, want.ID, want.Version = "acme", "secret", pullID, versionID
		w, page := b.get(t, pod, href(t, body, label))
		if w.Code != http.StatusOK || len(s.patches) != 1 || s.patches[0] != want {
			t.Errorf("%s: status %d, read %+v, want %+v", label, w.Code, s.patches, want)
		}
		s.wantReads(t, 0, 1)
		if got := shownRows(page); !slices.Equal(got, []string{"hunk|||@@ -1 +1 @@", "del|1||-old", "add||1|+new"}) {
			t.Errorf("%s: the page shows %q", label, got)
		}
		if got := href(t, page, "All changes"); got != changesPath {
			t.Errorf("%s: links back to %q", label, got)
		}
		contains(t, page, label, versionID, "Current discussion</a>")
	}
}

// The summary shows a patch only for a small text change of one file.
func TestChangesOnePatch(t *testing.T) {
	const limit = 100 << 10
	fill := func(n int) string { return smallPatch + strings.Repeat("x", n-len(smallPatch)) }
	truncated := newChangeStore(changed("f", 1, 1))
	truncated.cmp.Truncated = true
	for name, tt := range map[string]struct {
		store   *changeStore
		patch   string
		err     error
		read    int
		shown   bool
		message string
	}{
		"one file":       {store: newChangeStore(changed("f", 1, 1)), patch: smallPatch, read: 1, shown: true},
		"rename":         {store: newChangeStore(renamed("e", "f")), patch: smallPatch, read: 1, shown: true},
		"500 lines":      {store: newChangeStore(changed("f", 250, 250)), patch: smallPatch, read: 1, shown: true},
		"501 lines":      {store: newChangeStore(changed("f", 250, 251))},
		"huge counts":    {store: newChangeStore(changed("f", 1<<62, 1<<62))},
		"100 KiB":        {store: newChangeStore(changed("f", 1, 1)), patch: fill(limit), read: 1, shown: true},
		"over 100 KiB":   {store: newChangeStore(changed("f", 1, 1)), patch: fill(limit + 1), read: 1, message: "larger than 100.0 KiB"},
		"refused":        {store: newChangeStore(changed("f", 1, 1)), err: refused(422), read: 1, message: "Open the file above"},
		"no files":       {store: newChangeStore(), message: "changes no files"},
		"two files":      {store: newChangeStore(changed("f", 1, 1), changed("g", 1, 1))},
		"truncated":      {store: truncated, message: "Incomplete."},
		"binary":         {store: newChangeStore(changed("f", -1, -1))},
		"lock file":      {store: newChangeStore(changed("web/yarn.lock", 1, 1)), message: "Generated or lock file"},
		"generated file": {store: newChangeStore(changed("api/a.pb.go", 1, 1)), message: "Generated or lock file"},
		"was generated":  {store: newChangeStore(renamed("api.pb.go", "api.go")), message: "Generated or lock file"},
		"4,096 bytes":    {store: newChangeStore(changed(strings.Repeat("p", 4096), 1, 1)), patch: smallPatch, read: 1, shown: true},
		"4,097 bytes":    {store: newChangeStore(changed(strings.Repeat("p", 4097), 1, 1)), message: "Path too long for a link"},
		"old 4,096":      {store: newChangeStore(renamed(strings.Repeat("p", 4096), "f")), patch: smallPatch, read: 1, shown: true},
		"old 4,097":      {store: newChangeStore(renamed(strings.Repeat("p", 4097), "f")), message: "Path too long for a link"},
	} {
		t.Run(name, func(t *testing.T) {
			tt.store.patch, tt.store.fileErr = tt.patch, tt.err
			_, pod, b := changesPod(t, tt.store)
			w, body := b.get(t, pod, changesPath)
			if w.Code != http.StatusOK || showsPatch(body) != tt.shown {
				t.Errorf("status %d, want a patch: %v", w.Code, tt.shown)
			}
			contains(t, body, tt.message)
			tt.store.wantReads(t, 1, tt.read)
		})
	}
}

func TestChangesFileLimits(t *testing.T) {
	s := newChangeStore()
	_, pod, b := changesPod(t, s)
	full := smallPatch + strings.Repeat("x", client.PreviewLimit-len(smallPatch))
	for name, tt := range map[string]struct {
		patch  string
		err    error
		notice string
	}{
		"1 MiB":      {patch: full},
		"over 1 MiB": {patch: full + "x", notice: "larger than 1.0 MiB"},
		"refused":    {err: refused(422), notice: "Use the git command on the page of all changes"},
		"NUL":        {patch: "a\x00", notice: "binary data"},
		"not UTF-8":  {patch: "a\xff", notice: "valid UTF-8"},
		"empty":      {notice: "no change of this file"},
	} {
		t.Run(name, func(t *testing.T) {
			s.patch, s.fileErr = tt.patch, tt.err
			w, body := b.get(t, pod, changesPath+"?path=f")
			if w.Code != http.StatusOK || strings.Contains(body, "<pre") != (tt.notice == "") {
				t.Errorf("status %d, want notice %q", w.Code, tt.notice)
			}
			contains(t, body, tt.notice)
			s.wantReads(t, 0, 1)
		})
	}
}

func TestHostileChanges(t *testing.T) {
	const script = "<script>alert(1)</script>"
	long := strings.Repeat("d/", 5000)
	s := newChangeStore(
		renamed(script+"\u202e", "b\tc"), changed(" ", 1, 0), changed("a  b", 1, 0), changed(long, 1, 0),
	)
	s.patch = smallPatch + script
	_, pod, b := changesPod(t, s)
	_, body := b.get(t, pod, changesPath)
	contains(
		t, body, "&lt;script&gt;alert(1)&lt;/script&gt;\uFFFD", "bidirectional", `<code>&#34;b\tc&#34;</code>`,
		"<code>&#34; &#34;</code>", "<code>&#34;a  b&#34;</code>", "Path too long for a link",
	)
	if len(hrefs(body, "d/d/")) != 0 {
		t.Error("a path over the URL limit has a link")
	}
	_, page := b.get(t, pod, href(t, body, "→"))
	contains(t, page, "&lt;script&gt;")
	for _, got := range []string{body, page} {
		if strings.Contains(got, "<script") || strings.Contains(got, "\u202e") {
			t.Errorf("not escaped:\n%s", got)
		}
	}

	// Names alone can't grow the page without limit.
	files := make([]storageapiv1.FileChange, 300)
	for i := range files {
		files[i] = changed(long, 1, 0)
	}
	s.cmp.Files = files
	_, body = b.get(t, pod, changesPath)
	contains(t, body, "Incomplete.", " listed</dd>")
	if len(body) > 2<<20 {
		t.Errorf("%d bytes of HTML", len(body))
	}
}

// A name over the limit of the page is dropped before it is copied or formatted.
func TestChangesNameMemory(t *testing.T) {
	s := newChangeStore(changed("f", 1, 0), changed(strings.Repeat("a ", 2<<20), 1, 0))
	_, pod, b := changesPod(t, s)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, body := b.get(t, pod, changesPath)
	runtime.ReadMemStats(&after)
	contains(t, body, "Incomplete.", "<bdi>f</bdi>")
	if n := after.TotalAlloc - before.TotalAlloc; n > 2<<20 {
		t.Errorf("%d bytes allocated for a page without the long name", n)
	}
}

// FuzzChangesQuery checks that a query is either refused with 404 before any
// read, or leads to one read, with exactly the paths that it holds.
func FuzzChangesQuery(f *testing.F) {
	for _, seed := range []string{
		"", "path", "path=", "path=a", "path=a&path=b", "path=caf%E9&old_path=a+b", "path=caf\xe9", "path=\xff/\xfe",
		"old_path=a", "path=a&old_path=", "path=a&old_path=a", "path=a&old_path=b&old_path=c", "path=a&old_path=../b",
		"path=../a", "path=.", "path=/a", "path=a%2F", "path=a%2F%2Fb", "path=%00", "path=%zz", "path=a;old_path=b", "other=a",
		"path=" + strings.Repeat("a", 4096), "path=" + strings.Repeat("a", 4097),
	} {
		f.Add(seed)
	}

	// Storage only exchanges the session, because the reads are fakes.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"token":"mgt_01J00000000000000000000000"}`)
	}))
	f.Cleanup(srv.Close)
	var summaries, patches []webui.DiffRequest
	pod := webui.New(client.New(srv.URL, nil, srv.Client()), &webui.Auth{
		Origin:   forgeOrigin,
		Sessions: client.NewSessions(srv.URL, forgeSecret, srv.Client()),
		ListPulls: func(context.Context, *client.Client, string, string, string) ([]webui.PullRequest, string, error) {
			return nil, "", errors.New("not used")
		},
		ReadChanges: func(_ context.Context, _ *client.Client, r webui.DiffRequest) (*storageapiv1.Comparison, error) {
			summaries = append(summaries, r)
			return &storageapiv1.Comparison{BaseOid: oid(1), HeadOid: oid(5), MergeBase: oid(2)}, nil
		},
		ReadFilePatch: func(_ context.Context, _ *client.Client, r webui.DiffRequest) ([]byte, error) {
			patches = append(patches, r)
			return []byte(smallPatch), nil
		},
	}, slog.New(slog.DiscardHandler))
	session := browser{sessionCookie: fmt.Sprintf("01J%023d.%s", 0, strings.Repeat("A", 43))}

	valid := func(p string) bool {
		return path.Clean("/"+p) == "/"+p && p != "" && len(p) <= 4096 && !strings.Contains(p, "\x00")
	}
	f.Fuzz(func(t *testing.T, query string) {
		if len(query) > 7<<10 {
			t.Skip("the URL is too long for a page")
		}
		summaries, patches = nil, nil
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, changesPath, nil)
		r.URL.RawQuery, r.RequestURI = query, changesPath+"?"+query
		w, _ := session.do(t, pod, r)

		want := webui.DiffRequest{Org: "acme", Repo: "secret", ID: pullID, Version: versionID}
		q, err := url.ParseQuery(query)
		paths, olds := q["path"], q["old_path"]
		switch {
		case err == nil && len(paths) == 0 && len(olds) == 0:
			if w.Code != http.StatusOK || !slices.Equal(summaries, []webui.DiffRequest{want}) || len(patches) != 0 {
				t.Fatalf("%q: status %d, summaries %+v, patches %+v", query, w.Code, summaries, patches)
			}
		case err == nil && len(paths) == 1 && valid(paths[0]) &&
			(len(olds) == 0 || len(olds) == 1 && valid(olds[0]) && olds[0] != paths[0]):
			want.Path, want.OldPath = paths[0], q.Get("old_path")
			if w.Code != http.StatusOK || !slices.Equal(patches, []webui.DiffRequest{want}) || len(summaries) != 0 {
				t.Fatalf("%q: status %d, summaries %+v, patches %+v", query, w.Code, summaries, patches)
			}
		default:
			if w.Code != http.StatusNotFound || len(summaries)+len(patches) != 0 {
				t.Fatalf("%q: status %d, summaries %+v, patches %+v, want 404 and no read", query, w.Code, summaries, patches)
			}
		}
	})
}

func TestChangesRefused(t *testing.T) {
	s := newChangeStore(changed("f", 1, 1))
	e, pod, b := changesPod(t, s)
	for _, target := range []string{changesPath, changesPath + "?path=f", strings.Replace(changesPath, "secret", "missing", 1)} {
		w, body := get(t, pod, target)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("anonymous %s: status %d, want 401", target, w.Code)
		}
		contains(t, body, "Sign-in required")
	}
	for _, q := range []string{
		"path=", "path=a&path=b", "old_path=a", "path=a&old_path=", "path=a&old_path=b&old_path=b", "path=%zz",
		"path=../a", "path=.", "path=/a", "path=a/", "path=a//b", "path=a%00", "path=a&old_path=../b", "path=a&old_path=a",
		"path=" + strings.Repeat("a", 4097), "path=a&old_path=" + strings.Repeat("a", 4097),
	} {
		if w, _ := b.get(t, pod, changesPath+"?"+q); w.Code != http.StatusNotFound {
			t.Errorf("?%s: status %d, want 404", q, w.Code)
		}
	}
	if w, _ := b.do(t, pod, httptest.NewRequestWithContext(t.Context(), http.MethodPost, changesPath, nil)); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: status %d, want 405", w.Code)
	}
	s.wantReads(t, 0, 0)

	for name, tt := range map[string]struct {
		err    error
		status int
		want   string
	}{
		"token refused": {refused(401), 401, "Session ended"},
		"denied":        {refused(403), 404, "you don&#39;t have access"},
		"missing":       {refused(404), 404, "you don&#39;t have access"},
		"storage busy":  {refused(429), 503, "Storage busy"},
		"outage":        {errors.New("step failed"), 503, "Pull requests unavailable"},
	} {
		t.Run(name, func(t *testing.T) {
			check := func(target string) {
				t.Helper()
				w, body := b.get(t, pod, target)
				if w.Code != tt.status || strings.Contains(body, "<pre") || strings.Contains(body, versionID) || strings.Contains(body, "step failed") {
					t.Errorf("%s: status %d, want %d and no record:\n%s", target, w.Code, tt.status, body)
				}
				contains(t, body, tt.want)
			}
			s.changesErr, s.fileErr = tt.err, nil
			check(changesPath)
			s.wantReads(t, 1, 0)

			// The summary was read, but access can end before the patch.
			s.changesErr, s.fileErr = nil, tt.err
			check(changesPath)
			check(changesPath + "?path=f")
			s.wantReads(t, 1, 2)
		})
	}

	s.changesErr = refused(http.StatusUnprocessableEntity)
	w, body := b.get(t, pod, changesPath)
	if w.Code != http.StatusUnprocessableEntity || href(t, body, "Show the current version") != "/acme/secret/pulls/"+pullID {
		t.Errorf("not comparable: status %d:\n%s", w.Code, body)
	}
	contains(t, body, "Changes unavailable", "Use git")

	// Without the reads there is neither a page nor a link to it.
	e.auth.ReadChanges, e.auth.ReadFilePatch = nil, nil
	off := e.pullPod(newPullStore())
	if w, _ := b.get(t, off, changesPath); w.Code != http.StatusNotFound {
		t.Errorf("off: status %d, want 404", w.Code)
	}
	if _, body := b.get(t, off, "/acme/secret/pulls/"+pullID); strings.Contains(body, "/changes") {
		t.Errorf("off: the pull request links to its changes:\n%s", body)
	}
}
