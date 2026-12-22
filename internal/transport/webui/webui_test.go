package webui_test

import (
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/KimNorgaard/margit/internal/transport/webui"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

const mainRef = "refs/heads/main"

// storage is a small Storage API that answers anonymous reads as Spec 13 does.
type storage struct {
	repos []storageapiv1.Repository

	// trees maps "<org>/<repo> <ref> <path>" to a directory.
	trees map[string]storageapiv1.Tree

	// status, when set, answers every request.
	status int

	mu       sync.Mutex
	requests []*http.Request
}

func (s *storage) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.requests = append(s.requests, r)
	s.mu.Unlock()
	if s.status != 0 {
		s.error(w, s.status)
		return
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /-/api/v1/orgs/{org}/repos", s.list)
	mux.HandleFunc("GET /-/api/v1/repos/{org}/{repo}", func(w http.ResponseWriter, r *http.Request) {
		if repo := s.public(w, r); repo != nil {
			s.write(w, repo)
		}
	})
	tree := func(w http.ResponseWriter, r *http.Request) {
		repo := s.public(w, r)
		if repo == nil {
			return
		}
		ref := r.URL.Query().Get("ref")
		if !strings.HasPrefix(ref, "refs/") {
			s.error(w, http.StatusUnprocessableEntity)
			return
		}
		t, ok := s.trees[repo.Org+"/"+repo.Name+" "+ref+" "+r.PathValue("path")]
		if !ok {
			s.error(w, http.StatusNotFound)
			return
		}
		s.write(w, t)
	}
	mux.HandleFunc("GET /-/api/v1/repos/{org}/{repo}/tree", tree)
	mux.HandleFunc("GET /-/api/v1/repos/{org}/{repo}/tree/{path...}", tree)
	mux.ServeHTTP(w, r)
}

func (s *storage) list(w http.ResponseWriter, r *http.Request) {
	l := storageapiv1.RepositoryList{Repositories: []storageapiv1.Repository{}}
	for _, repo := range s.repos {
		if repo.Org == r.PathValue("org") && repo.Visibility == storageapiv1.Public {
			l.Repositories = append(l.Repositories, repo)
		}
	}
	s.write(w, l)
}

// public returns the repository in the path. A private or missing one is 401
// for an anonymous caller.
func (s *storage) public(w http.ResponseWriter, r *http.Request) *storageapiv1.Repository {
	for _, repo := range s.repos {
		if repo.Org == r.PathValue("org") && repo.Name == r.PathValue("repo") && repo.Visibility == storageapiv1.Public {
			return &repo
		}
	}
	s.error(w, http.StatusUnauthorized)
	return nil
}

func (s *storage) write(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, v)
}

func (s *storage) error(w http.ResponseWriter, status int) {
	w.WriteHeader(status)
	s.write(w, storageapiv1.Error{Message: "storage detail", RequestId: "01R"})
}

func repo(name string, v storageapiv1.RepositoryVisibility) storageapiv1.Repository {
	return storageapiv1.Repository{Id: "01J", Org: "acme", Name: name, Visibility: v, DefaultBranch: mainRef}
}

func file(name, mode string, size int64) storageapiv1.TreeEntry {
	return storageapiv1.TreeEntry{Name: name, NameRaw: []byte(name), Type: storageapiv1.TreeEntryTypeBlob, Mode: mode, Size: size}
}

func dir(name string) storageapiv1.TreeEntry {
	return storageapiv1.TreeEntry{
		Name: strings.ToValidUTF8(name, "\uFFFD"), NameRaw: []byte(name), Type: storageapiv1.TreeEntryTypeTree, Mode: "040000",
	}
}

func newStorage() *storage {
	return &storage{
		repos: []storageapiv1.Repository{repo("app", storageapiv1.Public), repo("empty", storageapiv1.Public), repo("secret", storageapiv1.Private)},
		trees: map[string]storageapiv1.Tree{
			"acme/app " + mainRef + " ": {Entries: []storageapiv1.TreeEntry{
				file("README.md", "100644", 1536),
				file("run", "100755", 12),
				file("link", "120000", 6),
				dir("src"),
				{Name: "vendored", NameRaw: []byte("vendored"), Type: storageapiv1.TreeEntryTypeCommit, Mode: "160000"},
			}},
			"acme/app " + mainRef + " src":      {Entries: []storageapiv1.TreeEntry{dir("deep")}},
			"acme/app " + mainRef + " src/deep": {Entries: []storageapiv1.TreeEntry{}},
			"acme/app refs/tags/v1" + " ":       {Entries: []storageapiv1.TreeEntry{dir("old")}},
		},
	}
}

// start returns the browser in front of s.
func start(t *testing.T, s *storage) http.Handler {
	t.Helper()
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return webui.New(client.New(srv.URL, nil, srv.Client()), slog.New(slog.DiscardHandler))
}

// do sends one request, and checks the headers that every response has.
func do(t *testing.T, h http.Handler, r *http.Request) (*httptest.ResponseRecorder, string) {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	for k, want := range map[string]string{
		"Content-Security-Policy": "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'",
		"Cache-Control":           "no-store",
		"X-Content-Type-Options":  "nosniff",
		"Referrer-Policy":         "no-referrer",
	} {
		if got := w.Header().Get(k); got != want {
			t.Errorf("%s %s: %s is %q, want %q", r.Method, r.URL, k, got, want)
		}
	}
	return w, w.Body.String()
}

func get(t *testing.T, h http.Handler, target string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	return do(t, h, httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil))
}

func contains(t *testing.T, body string, want ...string) {
	t.Helper()
	for _, s := range want {
		if !strings.Contains(body, s) {
			t.Errorf("no %q in:\n%s", s, body)
		}
	}
}

func TestPages(t *testing.T) {
	h := start(t, newStorage())
	tests := []struct {
		target string
		want   []string
	}{
		{"/", []string{`<form action="/" method="get">`, `<label for="org">`}},
		{"/acme", []string{`<a href="/acme/app">app</a>`, `<a href="/acme/empty">empty</a>`}},
		{"/nobody", []string{"No public repositories."}},
		{"/acme/app", []string{
			"<title>acme/app · margit</title>",
			`<bdi>main</bdi>`,
			`href="/acme/app/tree/src?ref=refs%2Fheads%2Fmain"`,
			`<bdi>README.md</bdi></td><td>File</td><td>1.5 KiB</td>`,
			`<bdi>run</bdi></td><td>Executable</td><td>12 B</td>`,
			`<bdi>link</bdi></td><td>Symbolic link</td><td>6 B</td>`,
			`<bdi>vendored</bdi></td><td>Submodule</td><td></td>`,
		}},
		{"/acme/app/tree/?ref=refs/tags/v1", []string{`<bdi>refs/tags/v1</bdi>`, `href="/acme/app/tree/old?ref=refs%2Ftags%2Fv1"`}},
		{"/acme/app/tree/src?ref=refs/heads/main", []string{
			"<title>src · acme/app · margit</title>",
			`<a href="/acme/app/tree/?ref=refs%2Fheads%2Fmain"><bdi>app</bdi></a>`,
			`href="/acme/app/tree/src/deep?ref=refs%2Fheads%2Fmain"`,
		}},
		{"/acme/app/tree/src/deep", []string{
			`<a href="/acme/app/tree/src?ref=refs%2Fheads%2Fmain"><bdi>src</bdi></a>`,
			"This directory is empty.",
		}},
		{"/acme/empty", []string{"The default branch has no commits yet."}},
	}
	for _, tt := range tests {
		t.Run(tt.target, func(t *testing.T) {
			w, body := get(t, h, tt.target)
			if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "text/html; charset=utf-8" {
				t.Errorf("status %d, Content-Type %q", w.Code, w.Header().Get("Content-Type"))
			}
			contains(t, body, tt.want...)
			for _, bad := range []string{"secret", "<script", "style=", "ZgotmplZ"} {
				if strings.Contains(body, bad) {
					t.Errorf("%q in:\n%s", bad, body)
				}
			}
		})
	}
}

func TestDirectoriesFirst(t *testing.T) {
	_, body := get(t, start(t, newStorage()), "/acme/app")
	if strings.Index(body, "<bdi>src</bdi>") > strings.Index(body, "<bdi>README.md</bdi>") {
		t.Error("src is listed after README.md")
	}
}

func TestOrgForm(t *testing.T) {
	s := newStorage()
	h := start(t, s)
	w, _ := get(t, h, "/?org=+acme+")
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/acme" {
		t.Errorf("status %d, Location %q", w.Code, w.Header().Get("Location"))
	}
	for _, org := range []string{"api", "%2Fevil.example", "%2F%2Fevil.example", "Acme", "..", "-", "%22%3E%3Cscript%3E"} {
		w, body := get(t, h, "/?org="+org)
		if w.Code != http.StatusBadRequest || w.Header().Get("Location") != "" {
			t.Errorf("%s: status %d, Location %q", org, w.Code, w.Header().Get("Location"))
		}
		contains(t, body, `role="alert"`)
		if strings.Contains(body, "<script") {
			t.Errorf("%s: unescaped in:\n%s", org, body)
		}
	}
	if len(s.requests) != 0 {
		t.Errorf("%d storage requests", len(s.requests))
	}
}

func TestNotFound(t *testing.T) {
	s := newStorage()
	h := start(t, s)
	_, missing := get(t, h, "/acme/missing")
	for _, target := range []string{
		"/acme/missing", "/acme/secret", "/acme/secret/tree/src", "/acme/app/tree/nope", "/acme/app/tree/README.md",
		"/acme/app/tree/src/", "/acme/app/tree/%2e%2e/x", "/acme/%2e%2e", "/acme/a%2Fb",
		"/acme/app?ref=refs/heads/nope", "/acme/app?ref=main", "/acme/app?ref=a;b",
		"/favicon.ico", "/acme/app/blob/README.md", "/-/login", "/-/assets/nope.css",
	} {
		w, body := get(t, h, target)
		if w.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", target, w.Code)
		}
		if body != missing {
			t.Errorf("%s: the page differs from the one of a missing repository:\n%s", target, body)
		}
	}
	for _, r := range s.requests {
		if strings.Contains(r.URL.Path, "favicon") {
			t.Errorf("storage got %s", r.URL.Path)
		}
	}
}

func TestHostileNames(t *testing.T) {
	s := newStorage()
	root := "acme/app " + mainRef + " "
	names := []string{`"><script>alert(1)`, "a b?c#d%2Fe&f+g", "javascript:alert(1)", "bad\xff"}
	entries := make([]storageapiv1.TreeEntry, 0, len(names)+1)
	entries = append(entries, file("<img src=x onerror=alert(1)>", "100644", 1))
	for _, n := range names {
		entries = append(entries, dir(n))
		s.trees[root+n] = storageapiv1.Tree{Entries: []storageapiv1.TreeEntry{dir("inside")}}
	}
	s.trees[root] = storageapiv1.Tree{Entries: entries}
	h := start(t, s)

	_, body := get(t, h, "/acme/app")
	for _, bad := range []string{"<script", "<img src=x", `href="javascript`} {
		if strings.Contains(body, bad) {
			t.Errorf("%q in:\n%s", bad, body)
		}
	}
	contains(t, body, "&lt;img src=x onerror=alert(1)&gt;", "<bdi>bad\uFFFD</bdi>")

	// Each link on the page leads to its own directory.
	n := 0
	for part := range strings.SplitSeq(body, `<a href="/acme/app/tree/`) {
		if n++; n == 1 {
			continue
		}
		href, _, _ := strings.Cut(part, `"`)
		href = strings.NewReplacer("&amp;", "&", "&#43;", "+", "&#39;", "'").Replace(href)
		w, sub := get(t, h, "/acme/app/tree/"+href)
		if w.Code != http.StatusOK || strings.Contains(sub, "<script") {
			t.Errorf("%s: status %d\n%s", href, w.Code, sub)
		}
		contains(t, sub, "<bdi>inside</bdi>")
	}
	if n != len(names)+1 {
		t.Errorf("%d directory links, want %d", n-1, len(names))
	}
}

func TestTruncated(t *testing.T) {
	s := newStorage()
	entries := make([]storageapiv1.TreeEntry, 1001)
	for i := range entries {
		entries[i] = file(fmt.Sprintf("f%04d", i), "100644", 1)
	}
	s.repos = append(s.repos, repo("full", storageapiv1.Public), repo("big", storageapiv1.Public), repo("cut", storageapiv1.Public))
	s.trees["acme/full "+mainRef+" "] = storageapiv1.Tree{Entries: entries[:1000]}
	s.trees["acme/big "+mainRef+" "] = storageapiv1.Tree{Entries: entries}
	s.trees["acme/cut "+mainRef+" "] = storageapiv1.Tree{Entries: entries[:2], Truncated: true}
	h := start(t, s)
	for name, want := range map[string]struct {
		rows   int
		notice string
	}{"full": {1000, ""}, "big": {1000, "Only the first 1000 entries"}, "cut": {2, "Only the first 2 entries"}} {
		_, body := get(t, h, "/acme/"+name)
		if got := strings.Count(body, "<td>File</td>"); got != want.rows {
			t.Errorf("%s: %d rows, want %d", name, got, want.rows)
		}
		if strings.Contains(body, "too large") != (want.notice != "") || !strings.Contains(body, want.notice) {
			t.Errorf("%s: want notice %q", name, want.notice)
		}
	}
}

func TestStorageErrors(t *testing.T) {
	for status, want := range map[int]int{
		http.StatusTooManyRequests:     http.StatusServiceUnavailable,
		http.StatusServiceUnavailable:  http.StatusServiceUnavailable,
		http.StatusInternalServerError: http.StatusBadGateway,
		http.StatusFound:               http.StatusBadGateway,
	} {
		s := newStorage()
		s.status = status
		h := start(t, s)
		for _, target := range []string{"/acme", "/acme/app"} {
			w, body := get(t, h, target)
			if w.Code != want || (want == http.StatusServiceUnavailable) != (w.Header().Get("Retry-After") == "10") {
				t.Errorf("storage %d, %s: status %d, Retry-After %q", status, target, w.Code, w.Header().Get("Retry-After"))
			}
			if strings.Contains(body, "storage detail") || strings.Contains(body, "01R") {
				t.Errorf("storage's message in:\n%s", body)
			}
		}
	}
}

func TestStorageDown(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	h := webui.New(client.New(srv.URL, nil, srv.Client()), slog.New(slog.DiscardHandler))
	srv.Close()
	w, body := get(t, h, "/acme")
	if w.Code != http.StatusBadGateway || strings.Contains(body, srv.URL) {
		t.Errorf("status %d:\n%s", w.Code, body)
	}
}

func TestNoCredentialsForwarded(t *testing.T) {
	s := newStorage()
	h := start(t, s)
	for _, target := range []string{"/acme", "/acme/app/tree/src"} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
		r.Header.Set("Authorization", "Bearer browser-token")
		r.Header.Set("Cookie", "session=browser-cookie")
		r.Header.Set("X-Forwarded-User", "browser-user")
		do(t, h, r)
	}
	if len(s.requests) != 3 {
		t.Fatalf("%d storage requests, want 3", len(s.requests))
	}
	for _, r := range s.requests {
		if s := fmt.Sprint(r.Header, r.URL); strings.Contains(s, "browser-") {
			t.Errorf("forwarded: %s", s)
		}
	}
}

func TestReadOnly(t *testing.T) {
	h := start(t, newStorage())
	for _, target := range []string{"/", "/acme", "/acme/app", "/acme/app/tree/src"} {
		w, _ := do(t, h, httptest.NewRequestWithContext(t.Context(), http.MethodPost, target, nil))
		if w.Code != http.StatusMethodNotAllowed {
			t.Errorf("POST %s: status %d", target, w.Code)
		}
	}
}

func TestAssets(t *testing.T) {
	h := start(t, newStorage())
	for name, want := range map[string]string{
		"style.css":                 "text/css; charset=utf-8",
		"margit-wordmark-navy.svg":  "image/svg+xml",
		"margit-wordmark-light.svg": "image/svg+xml",
	} {
		w, body := get(t, h, "/-/assets/"+name)
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != want || body == "" {
			t.Errorf("%s: status %d, Content-Type %q, %d bytes", name, w.Code, w.Header().Get("Content-Type"), len(body))
		}
	}
}

func TestHomeIgnoresBody(t *testing.T) {
	body := strings.NewReader("--form--\r\n")
	n := body.Len()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/?org=acme", body)
	r.Header.Set("Content-Type", "multipart/form-data; boundary=form")
	w, _ := do(t, start(t, newStorage()), r)
	if body.Len() != n || w.Header().Get("Location") != "/acme" {
		t.Fatal("expected a redirect from the query without reading the body")
	}
}

func TestDirectoryBudget(t *testing.T) {
	s := newStorage()
	path := strings.Repeat("a/", 20) + strings.Repeat("b", 2000)
	entries := make([]storageapiv1.TreeEntry, 800)
	for i := range entries {
		entries[i] = dir(fmt.Sprintf("dir%03d", i))
	}
	s.trees["acme/app "+mainRef+" "+path] = storageapiv1.Tree{Entries: entries}
	h := start(t, s)
	_, body := get(t, h, "/acme/app/tree/"+path)
	contains(t, body, "too large")
	contains(t, body, "…")
	contains(t, body, "dir000")
	if strings.Contains(body, "dir799") {
		t.Fatal("directory links exceeded budget")
	}
	w, _ := get(t, h, "/"+strings.Repeat("x", 8192))
	if w.Code != http.StatusRequestURITooLong {
		t.Fatalf("long URL: %d", w.Code)
	}
}

type slowReader struct {
	*httptest.ResponseRecorder
	started chan struct{}
	release chan struct{}
}

func (s slowReader) WriteHeader(code int) {
	s.ResponseRecorder.WriteHeader(code)
	s.started <- struct{}{}
	<-s.release
}

func TestSlowReaders(t *testing.T) {
	h := start(t, newStorage())
	started, release := make(chan struct{}, 16), make(chan struct{})
	var group sync.WaitGroup
	for range 16 {
		group.Go(func() {
			w := slowReader{httptest.NewRecorder(), started, release}
			h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/acme", nil))
		})
	}
	for range 16 {
		<-started
	}
	busy, _ := get(t, h, "/acme")
	close(release)
	group.Wait()
	free, _ := get(t, h, "/acme")
	if busy.Code != http.StatusServiceUnavailable || busy.Header().Get("Retry-After") == "" || free.Code != http.StatusOK {
		t.Errorf("while busy: %d, after release: %d", busy.Code, free.Code)
	}
}
