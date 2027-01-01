package webui_test

import (
	"encoding/json/v2"
	"fmt"
	"html"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/transport/webui"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

const mainRef = "refs/heads/main"

// storage is a small Storage API that answers anonymous reads as Spec 13 does.
type storage struct {
	repos []storageapiv1.Repository

	// signedIn answers as for a caller who may read every repository.
	signedIn bool

	// trees maps "<org>/<repo> <ref> <path>" to a directory.
	trees map[string]storageapiv1.Tree

	// last maps the same keys to the last commits of a directory.
	last map[string]storageapiv1.LastCommits

	// blobs maps the same keys to a file's bytes.
	blobs map[string]string

	// chunked sends files and patches without a declared length.
	chunked bool

	// cutOff ends each file or patch response before its declared length.
	cutOff bool

	// heads maps "<org>/<repo> <ref>" to a commit's ID, logs maps
	// "<org>/<repo> <ID> <path>" to the history from there, and commits maps
	// an ID to its commit.
	heads   map[string]string
	logs    map[string][]storageapiv1.Commit
	commits map[string]storageapiv1.Commit

	// patches maps "<base ID> <head ID>" to the patch between them, and comparisons
	// "<base> <head>" to a comparison.
	patches     map[string]string
	comparisons map[string]storageapiv1.Comparison

	// refs maps "<org>/<repo>" to the full names of its refs, in byte order.
	refs map[string][]string

	// tagResults maps a full tag name to its signature's result, and a tag that
	// isn't there is unsigned. tagsStatus, when set, answers every request for tags.
	tagResults map[string]storageapiv1.SignatureResult
	tagsStatus int

	// taggers maps the full name of an annotated tag to who made it.
	taggers map[string]storageapiv1.Signature

	// tips maps the full name of a branch to its commit. branchesStatus, when set,
	// answers every request for branches.
	tips           map[string]storageapiv1.Commit
	branchesStatus int

	// paths maps "<org>/<repo> <ref>" to the files at the ref. cutPaths says that some
	// are missing.
	paths    map[string][]string
	cutPaths bool

	// listsAll adds the list of all repositories, which waits for slow and says
	// incomplete.
	listsAll, incomplete bool
	slow                 time.Duration

	// policies maps "<org>/<repo>" to its ref policy, and a repository that isn't there
	// never had one. policyStatus, when set, answers every request for a policy.
	policies     map[string]storageapiv1.RefPolicy
	policyStatus int

	// link, when set, is the Link header of every history and list of refs.
	link string

	// status, when set, answers every request, blobStatus every request for a
	// file and patchStatus every request for a patch.
	status, blobStatus, patchStatus int

	// blobCommit, when set, is the commit that every file response names.
	blobCommit string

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
	if s.listsAll {
		mux.HandleFunc("GET /-/api/v1/repos", s.listAll)
	}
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
		if !strings.HasPrefix(ref, "refs/") && len(ref) != 40 {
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
	last := func(w http.ResponseWriter, r *http.Request) {
		repo := s.public(w, r)
		if repo == nil {
			return
		}
		l, ok := s.last[repo.Org+"/"+repo.Name+" "+r.URL.Query().Get("ref")+" "+r.PathValue("path")]
		if !ok {
			s.error(w, http.StatusServiceUnavailable)
			return
		}
		s.write(w, l)
	}
	mux.HandleFunc("GET /-/api/v1/repos/{org}/{repo}/last-commits", last)
	mux.HandleFunc("GET /-/api/v1/repos/{org}/{repo}/last-commits/{path...}", last)
	mux.HandleFunc("GET /-/api/v1/repos/{org}/{repo}/blob/{path...}", s.blob)
	mux.HandleFunc("GET /-/api/v1/repos/{org}/{repo}/commits", s.history)
	mux.HandleFunc("GET /-/api/v1/repos/{org}/{repo}/commits/{oid}", func(w http.ResponseWriter, r *http.Request) {
		if s.public(w, r) == nil {
			return
		}
		c, ok := s.commits[r.PathValue("oid")]
		if !ok {
			s.error(w, http.StatusNotFound)
			return
		}
		s.write(w, c)
	})
	mux.HandleFunc("GET /-/api/v1/repos/{org}/{repo}/compare", s.compare)
	mux.HandleFunc("GET /-/api/v1/repos/{org}/{repo}/refs", s.listRefs)
	mux.HandleFunc("GET /-/api/v1/repos/{org}/{repo}/ref-policy", s.refPolicy)
	mux.HandleFunc("GET /-/api/v1/repos/{org}/{repo}/tags", func(w http.ResponseWriter, r *http.Request) {
		if s.tagsStatus != 0 {
			s.error(w, s.tagsStatus)
			return
		}
		s.listRefs(w, r)
	})
	mux.HandleFunc("GET /-/api/v1/repos/{org}/{repo}/paths", func(w http.ResponseWriter, r *http.Request) {
		repo := s.public(w, r)
		if repo == nil {
			return
		}
		paths, ok := s.paths[repo.Org+"/"+repo.Name+" "+r.URL.Query().Get("ref")]
		if !ok {
			s.error(w, http.StatusNotFound)
			return
		}
		list := storageapiv1.PathList{PathsRaw: make([][]byte, len(paths)), Truncated: s.cutPaths}
		for i, p := range paths {
			list.PathsRaw[i] = []byte(p)
		}
		s.write(w, list)
	})
	mux.HandleFunc("GET /-/api/v1/repos/{org}/{repo}/branches", func(w http.ResponseWriter, r *http.Request) {
		if s.branchesStatus != 0 {
			s.error(w, s.branchesStatus)
			return
		}
		s.listRefs(w, r)
	})
	mux.ServeHTTP(w, r)
}

// refPolicy refuses an anonymous caller if the policy has SSH signer pins.
func (s *storage) refPolicy(w http.ResponseWriter, r *http.Request) {
	repo := s.public(w, r)
	if repo == nil {
		return
	}
	p, ok := s.policies[repo.Org+"/"+repo.Name]
	if !ok {
		p = storageapiv1.RefPolicy{Revision: new(string), Rules: []storageapiv1.RefPolicyRule{}}
	}
	switch {
	case s.policyStatus != 0:
		s.error(w, s.policyStatus)
	case p.SshSignersVersion != nil && !s.signedIn:
		s.error(w, http.StatusUnauthorized)
	default:
		s.write(w, p)
	}
}

func (s *storage) listRefs(w http.ResponseWriter, r *http.Request) {
	repo := s.public(w, r)
	if repo == nil {
		return
	}
	q := r.URL.Query()
	prefix, cursor := q.Get("prefix"), q.Get("cursor")
	limit, err := strconv.Atoi(q.Get("limit"))
	if err != nil || limit < 1 || limit > 100 {
		s.error(w, http.StatusUnprocessableEntity)
		return
	}
	list := storageapiv1.RefList{Refs: []storageapiv1.Ref{}}
	for _, name := range s.refs[repo.Org+"/"+repo.Name] {
		if !strings.HasPrefix(name, prefix) || name <= cursor {
			continue
		}
		if len(list.Refs) == limit {
			next := url.Values{"limit": {strconv.Itoa(limit)}, "prefix": {prefix}, "cursor": {string(list.Refs[limit-1].NameRaw)}}
			w.Header().Set("Link", "<"+r.URL.EscapedPath()+"?"+next.Encode()+`>; rel="next"`)
			break
		}
		list.Refs = append(list.Refs, storageapiv1.Ref{Name: strings.ToValidUTF8(name, "\uFFFD"), NameRaw: []byte(name), Oid: oid(8)})
	}
	if s.link != "" {
		w.Header().Set("Link", s.link)
	}
	if strings.HasSuffix(r.URL.Path, "/tags") {
		tags := storageapiv1.TagList{Tags: []storageapiv1.Tag{}}
		for _, ref := range list.Refs {
			result, ok := s.tagResults[string(ref.NameRaw)]
			if !ok {
				result.State = storageapiv1.SignatureResultStateNone
			}
			tag := storageapiv1.Tag{Name: ref.Name, NameRaw: ref.NameRaw, Oid: ref.Oid, Signature: result}
			if tagger, ok := s.taggers[string(ref.NameRaw)]; ok {
				tag.Tagger = &tagger
			}
			tags.Tags = append(tags.Tags, tag)
		}
		s.write(w, tags)
		return
	}
	if strings.HasSuffix(r.URL.Path, "/branches") {
		branches := storageapiv1.BranchList{Branches: list.Refs, Commits: []storageapiv1.Commit{}}
		for i, ref := range list.Refs {
			if c, ok := s.tips[string(ref.NameRaw)]; ok {
				list.Refs[i].Oid = c.Oid
				branches.Commits = append(branches.Commits, c)
			}
		}
		s.write(w, branches)
		return
	}
	s.write(w, list)
}

func (s *storage) compare(w http.ResponseWriter, r *http.Request) {
	if s.public(w, r) == nil {
		return
	}
	q := r.URL.Query()
	if comparison, ok := s.comparisons[q.Get("base")+" "+q.Get("head")]; ok && r.Header.Get("Accept") != "text/plain" {
		s.write(w, comparison)
		return
	}
	patch, ok := s.patches[q.Get("base")+" "+q.Get("head")]
	switch {
	case s.patchStatus != 0:
		s.error(w, s.patchStatus)
	case !ok:
		s.error(w, http.StatusNotFound)
	case r.Header.Get("Accept") != "text/plain":
		s.write(w, storageapiv1.Comparison{})
	default:
		w.Header().Set("Margit-Merge-Base", q.Get("base"))
		w.Header().Set("Margit-Head-Oid", q.Get("head"))
		s.text(w, patch)
	}
}

func (s *storage) history(w http.ResponseWriter, r *http.Request) {
	repo := s.public(w, r)
	if repo == nil {
		return
	}
	name, q, skip := repo.Org+"/"+repo.Name+" ", r.URL.Query(), 0
	start := q.Get("ref")
	if head, ok := s.heads[name+start]; ok {
		start = head
	}
	if cursor := q.Get("cursor"); cursor != "" {
		oid, n, _ := strings.Cut(cursor, ".")
		var err error
		if skip, err = strconv.Atoi(n); err != nil || skip < 1 {
			s.error(w, http.StatusUnprocessableEntity)
			return
		}
		start = oid
	}
	if strings.HasPrefix(start, "refs/") {
		s.error(w, http.StatusNotFound)
		return
	}
	limit, err := strconv.Atoi(q.Get("limit"))
	if err != nil || len(start) != 40 {
		s.error(w, http.StatusUnprocessableEntity)
		return
	}
	if start == oid(99) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		s.write(w, storageapiv1.Error{Message: "the commit is larger than 8 MiB"})
		return
	}
	list := s.logs[name+start+" "+q.Get("path")]
	list = list[min(skip, len(list)):]
	if len(list) > limit {
		list = list[:limit]
		next := url.Values{"limit": {strconv.Itoa(limit)}, "cursor": {start + "." + strconv.Itoa(skip+limit)}}
		if q.Has("path") {
			next.Set("path", q.Get("path"))
		}
		w.Header().Set("Link", "<"+r.URL.EscapedPath()+"?"+next.Encode()+`>; rel="next"`)
	}
	if s.link != "" {
		w.Header().Set("Link", s.link)
	}
	s.write(w, storageapiv1.CommitList{Commits: list})
}

func (s *storage) blob(w http.ResponseWriter, r *http.Request) {
	repo := s.public(w, r)
	if repo == nil {
		return
	}
	b, ok := s.blobs[repo.Org+"/"+repo.Name+" "+r.URL.Query().Get("ref")+" "+r.PathValue("path")]
	switch {
	case s.blobStatus != 0:
		s.error(w, s.blobStatus)
		return
	case !ok:
		s.error(w, http.StatusNotFound)
		return
	}
	if s.blobCommit != "" {
		w.Header().Set("Margit-Commit-Oid", s.blobCommit)
	}
	s.text(w, b)
}

// text sends a file or a patch.
func (s *storage) text(w http.ResponseWriter, b string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	n := len(b)
	if s.cutOff {
		n++
	}
	if s.chunked {
		_ = http.NewResponseController(w).Flush()
	} else {
		w.Header().Set("Content-Length", strconv.Itoa(n))
	}
	_, _ = io.WriteString(w, b)
}

func (s *storage) list(w http.ResponseWriter, r *http.Request) {
	l := storageapiv1.RepositoryList{Repositories: []storageapiv1.Repository{}}
	for _, repo := range s.repos {
		if repo.Org == r.PathValue("org") && (s.signedIn || repo.Visibility == storageapiv1.Public) {
			l.Repositories = append(l.Repositories, repo)
		}
	}
	s.write(w, l)
}

func (s *storage) listAll(w http.ResponseWriter, r *http.Request) {
	select {
	case <-time.After(s.slow):
	case <-r.Context().Done():
		return
	}
	l := storageapiv1.HostRepositoryList{Repositories: []storageapiv1.Repository{}, Incomplete: s.incomplete}
	for _, repo := range s.repos {
		if s.signedIn || repo.Visibility == storageapiv1.Public {
			l.Repositories = append(l.Repositories, repo)
		}
	}
	s.write(w, l)
}

// public returns the repository in the path. A private or missing one is 401
// for an anonymous caller, and a missing one is 403 for a signed-in one.
func (s *storage) public(w http.ResponseWriter, r *http.Request) *storageapiv1.Repository {
	for _, repo := range s.repos {
		if repo.Org == r.PathValue("org") && repo.Name == r.PathValue("repo") && (s.signedIn || repo.Visibility == storageapiv1.Public) {
			return &repo
		}
	}
	if s.signedIn {
		s.error(w, http.StatusForbidden)
		return nil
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

func oid(n int) string { return fmt.Sprintf("%040x", n) }

func commit(n int, message string, parents ...string) storageapiv1.Commit {
	return storageapiv1.Commit{
		Oid:       oid(n),
		Parents:   parents,
		Message:   message,
		Author:    storageapiv1.Signature{Name: "Ann Author", Email: "ann@example.com", Time: 1700000000, TzOffset: "+0200"},
		Committer: storageapiv1.Signature{Name: "Carl Committer", Email: "carl@example.com", Time: 1700000060, TzOffset: "-0330"},
	}
}

func newStorage() *storage {
	first := commit(1, "first commit\n\nWith a body.\n")
	return &storage{
		heads:   map[string]string{"acme/app " + mainRef: oid(1)},
		logs:    map[string][]storageapiv1.Commit{"acme/app " + oid(1) + " ": {first}},
		commits: map[string]storageapiv1.Commit{oid(1): first, oid(5): commit(5, "second", oid(1))},
		patches: map[string]string{oid(1) + " " + oid(5): "diff --git a/run b/run\nold mode 100644\nnew mode 100755\n"},
		refs:    map[string][]string{"acme/app": {"refs/heads/feature/x", mainRef, "refs/tags/v1"}},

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
		blobs: map[string]string{
			"acme/app " + mainRef + " README.md": "# app\n",
		},
	}
}

// start returns the browser in front of s.
func start(t *testing.T, s *storage) http.Handler {
	t.Helper()
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return webui.New(client.New(srv.URL, nil, srv.Client()), nil, nil, "", slog.New(slog.DiscardHandler))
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

	// Every page has this script and the form for the theme once, so the tests can
	// refuse any other script and look for the forms of a page. TestThemePage checks the
	// form.
	body := strings.Replace(w.Body.String(), `<script src="/-/assets/menus.js" defer></script>`, "", 1)
	if before, rest, ok := strings.Cut(body, `<details class="menu theme">`); ok {
		_, after, _ := strings.Cut(rest, "</details>")
		body = before + after
	}
	return w, body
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
		{"/", []string{`<form class="home" action="/" method="get">`, `<label for="org">`}},
		{"/acme", []string{`<a href="/acme/app">app</a>`, `<a href="/acme/empty">empty</a>`}},
		{"/nobody", []string{"No public repositories."}},
		{"/acme/app", []string{
			"<title>acme/app · margit</title>",
			`<bdi>main</bdi>`,
			`href="/acme/app/tree/src?ref=refs%2Fheads%2Fmain"`,
			`<a href="/acme/app/blob/README.md?ref=refs%2Fheads%2Fmain"><bdi>README.md</bdi></a></td><td>1.5 KiB</td>`,
			`<bdi>run</bdi></a> <span class="tag">Executable</span></td><td>12 B</td>`,
			`<bdi>link</bdi></a> <span class="tag">Symbolic link</span></td><td>6 B</td>`,
			`</svg><bdi>vendored</bdi> <span class="tag">Submodule</span></td><td></td>`,
		}},
		{"/acme/app/tree/?ref=refs/tags/v1", []string{
			`<title>Tag</title>`, `</svg> <bdi>v1</bdi>`, `href="/acme/app/tree/old?ref=refs%2Ftags%2Fv1"`,
			`<a href="/acme/app/branches/?ref=refs%2Ftags%2Fv1"><svg`, `<a href="/acme/app/tags/?ref=refs%2Ftags%2Fv1"><svg`,
		}},
		{"/acme/app/branches/", []string{
			"<title>Branches · acme/app · margit</title>", `<title>Branch</title>`, `</svg> <bdi>main</bdi>`,
			`<a href="/acme/app/tree/?ref=refs%2Fheads%2Ffeature%2Fx"><bdi>feature/x</bdi></a></li>`,
			`<a href="/acme/app/tree/?ref=refs%2Fheads%2Fmain" aria-current="true"><bdi>main</bdi></a> <span class="tag">Default</span> <span class="tag">Selected</span></li>`,
			`<a href="/acme/app/tags/?ref=refs%2Fheads%2Fmain"><svg`,
		}},
		{"/acme/app/branches/src?ref=refs/tags/v1", []string{
			`</svg> <bdi>v1</bdi></span> · <a href="/acme/app/tree/src?ref=refs%2Ftags%2Fv1">Back to it</a>`,
			`<a href="/acme/app/tree/src?ref=refs%2Fheads%2Fmain"><bdi>main</bdi></a> <span class="tag">Default</span> <span><a href="/acme/app/tree/?ref=refs%2Fheads%2Fmain" aria-label="Root of main">Root</a></span></li>`,
			"Each name opens <bdi>src</bdi>",
		}},
		{"/acme/app/tags/?ref=" + oid(1), []string{
			"<title>Tags · acme/app · margit</title>", `</svg> Commit <bdi>` + oid(1) + `</bdi>`,
			`<a href="/acme/app/tree/?ref=refs%2Ftags%2Fv1"><bdi>v1</bdi></a></li>`,
		}},
		{"/acme/empty/branches/", []string{"No branches found."}},
		{"/acme/empty/tags/", []string{"No tags found."}},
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
		{"/acme/app/tree/src", []string{`<a href="/acme/app/commits/src?ref=refs%2Fheads%2Fmain"><svg`}},
		{"/acme/app/blob/README.md", []string{`<a href="/acme/app/commits/README.md?ref=refs%2Fheads%2Fmain&amp;view=blob"><svg`}},
		{"/acme/app/commits/", []string{
			"<title>History · acme/app · margit</title>",
			`<bdi>main</bdi>`,
			`History of <a href="/acme/app/tree/?ref=refs%2Fheads%2Fmain"><bdi>app</bdi></a></h1>`,
			`<a href="/acme/app/commit/` + oid(1) + `"><bdi>first commit</bdi></a>`,
			`<bdi>Ann Author</bdi> · <span title="2023-11-15 00:13 &#43;0200">`, " ago</span>",
			`<a href="/acme/app/commit/` + oid(1) + `"><code>0000000</code></a>`,
			`data-copy="` + oid(1) + `" aria-label="Copy commit ID" title="Copy commit ID" hidden>`,
			`<a href="/acme/app/tree/?ref=` + oid(1) + `" aria-label="Browse files at this commit"`,
			`role="status" id="copy-status"></p>`,
		}},
		{"/acme/app/commits/README.md?view=blob", []string{`href="/acme/app/blob/README.md?ref=refs%2Fheads%2Fmain"`}},
		{"/acme/app/commits/src?ref=refs/heads/main", []string{
			`href="/acme/app/tree/src?ref=refs%2Fheads%2Fmain"`,
			"<title>History · src · acme/app · margit</title>", "No commits found.",
		}},
		{"/acme/empty/commits/", []string{"The default branch has no commits yet."}},
		{"/acme/app/commit/" + oid(1), []string{
			"<title>0000000 · acme/app · margit</title>",
			"<code>" + oid(1) + "</code>",
			`<dt>Author</dt><dd><bdi>Ann Author</bdi> · <span title="2023-11-15 00:13 &#43;0200">`, " ago</span></dd>",
			`<dt>Committer</dt><dd><bdi>Carl Committer</bdi> · <span title="2023-11-14 18:44 -0330">`,
			`data-copy="` + oid(1) + `" aria-label="Copy commit ID"`, "<dt>Parents</dt>",
			"<dd>None</dd>",
			"<h1><bdi>first commit</bdi></h1>", "<code>With a body.</code>",
			`<a href="/acme/app/tree/?ref=` + oid(1) + `">Browse files</a>`,
			`<a href="/acme/app/commits/?ref=` + oid(1) + `"><svg`,
			"no parent to compare with",
		}},
		{"/acme/app/commit/" + oid(5), []string{
			"<title>0000000 · acme/app · margit</title>", "<h1><bdi>second</bdi></h1>",
			`<a href="/acme/app/tree/?ref=` + oid(5) + `">Browse files</a>`,
			`<a href="/acme/app/commit/` + oid(1) + `"><code>0000000</code></a>`,
			"1 changed file<", `<a href="/acme/app/blob/run?ref=` + oid(5) + `">View file</a>`,
			`<p class="muted">old mode 100644</p>`, `<p class="muted">new mode 100755</p>`,
		}},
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
		"/acme/secret/blob/README.md", "/acme/app/blob/", "/acme/app/blob/nope", "/acme/app/blob/vendored", "/acme/app/blob/README.md/",
		"/acme/app/blob/%2e%2e/x", "/acme/app/blob/README.md?ref=refs/heads/nope", "/acme/app/blob/README.md?ref=a;b",
		"/acme/secret/commits/", "/acme/app/commits/src/", "/acme/app/commits/%2e%2e/x", "/acme/app/commits/?ref=refs/heads/nope",
		"/acme/app/commits/?ref=main", "/acme/app/commits/?ref=a;b", "/acme/app/commits/?cursor=x",
		"/acme/app/commits/?cursor=https:%2F%2Fevil.example%2F", "/acme/empty/commits/?ref=refs/heads/main",
		"/acme/secret/commit/" + oid(1), "/acme/app/commit/" + oid(9), "/acme/app/commit/main", "/acme/app/commit/0000000",
		"/acme/app/commit/" + strings.Repeat("A", 40), "/acme/app/commit/" + oid(1) + "/x",
		"/acme/app/commit/main/diff", "/%2Fevil.example/app/commit/" + oid(5) + "/diff", "/acme/%2Fevil/commit/" + oid(5) + "/diff",
		"/acme/secret/branches/", "/acme/secret/tags/src", "/acme/app/branches/src/", "/acme/app/tags/%2e%2e/x", "/acme/app/tags/%2e",
		"/acme/app/branches/?ref=main", "/acme/app/tags/?ref=a;b",
		"/favicon.ico", "/-/login", "/-/assets/nope.css",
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

	// Each link in the listing leads to its own directory.
	n := 0
	_, body, _ = strings.Cut(body, "<table")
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

func TestFile(t *testing.T) {
	const tail = "</code></pre>"
	for name, tt := range map[string]struct {
		content string
		want    []string
	}{
		"final newline":      {"a\n\nb\n", []string{`<pre aria-hidden="true">1` + "\n2\n3\n</pre>", "<code>a\n\nb\n" + tail, "5 B"}},
		"no final newline":   {"a\nb", []string{`<pre aria-hidden="true">1` + "\n2\n</pre>", "<code>a\nb" + tail}},
		"direction controls": {"a\u202eb\u2066c\u061cd", []string{"bidirectional control characters", "<code>a�b�c�d" + tail}},
		"leading newline":    {"\na", []string{`<pre aria-hidden="true">1` + "\n2\n</pre>", "<code>\na" + tail}},
		"line breaks": {"a\r\nb\rc\vd\fe\u0085f\u2028g\u2029h", []string{
			`<pre aria-hidden="true">1` + "\n2\n</pre>", "<code>a\nb\u240Dc\u240Bd\u240Ce\uFFFDf\uFFFDg\uFFFDh" + tail,
		}},
		"markup": {`</code></pre><script>alert("1")</script>{{.Org}} &amp;`, []string{
			"<code>&lt;/code&gt;&lt;/pre&gt;&lt;script&gt;alert(&#34;1&#34;)&lt;/script&gt;{{.Org}} &amp;amp;" + tail,
		}},
		"UTF-8": {"blåbær 🫐\uFFFD", []string{"<code>blåbær 🫐\uFFFD" + tail}},
		"empty": {"", []string{"This file is empty.", "0 B"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStorage()
			s.blobs["acme/app "+mainRef+" src/f.txt"] = tt.content
			w, body := get(t, start(t, s), "/acme/app/blob/src/f.txt")
			if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "text/html; charset=utf-8" {
				t.Errorf("status %d, Content-Type %q", w.Code, w.Header().Get("Content-Type"))
			}
			contains(t, body, tt.want...)
			contains(
				t, body, "<title>src/f.txt · acme/app · margit</title>", "<bdi>main</bdi>",
				`<a href="/acme/app/tree/?ref=refs%2Fheads%2Fmain"><bdi>app</bdi></a>`,
				`<a href="/acme/app/tree/src?ref=refs%2Fheads%2Fmain"><bdi>src</bdi></a>`,
				`<bdi>f.txt</bdi></h1>`,
			)
			if strings.Contains(body, "<script") {
				t.Errorf("script in:\n%s", body)
			}
		})
	}
}

// TestFileLimits covers both sides of the preview limit and the files that
// have no preview, with and without a declared length.
func TestFileLimits(t *testing.T) {
	text := "SENTINEL" + strings.Repeat("a", client.PreviewLimit-len("SENTINEL"))
	for name, tt := range map[string]struct {
		content, size, chunkedSize, notice string
	}{
		"at limit":     {text, "1.0 MiB", "1.0 MiB", ""},
		"over limit":   {text + "a", "1.0 MiB", "More than 1.0 MiB", "too large to show"},
		"far over":     {text + text + text, "3.0 MiB", "More than 1.0 MiB", "too large to show"},
		"binary":       {"SENTINEL\x00", "9 B", "9 B", "binary file"},
		"late binary":  {text[:9000] + "\x00", "8.8 KiB", "8.8 KiB", "binary file"},
		"not UTF-8":    {"SENTINEL\xff", "9 B", "9 B", "valid UTF-8"},
		"late invalid": {text[:9000] + "\xe2\x82", "8.8 KiB", "8.8 KiB", "valid UTF-8"},
	} {
		for _, chunked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, chunked %v", name, chunked), func(t *testing.T) {
				s := newStorage()
				s.chunked = chunked
				s.blobs["acme/app "+mainRef+" f"] = tt.content
				w, body := get(t, start(t, s), "/acme/app/blob/f")
				size := tt.size
				if chunked {
					size = tt.chunkedSize
				}
				if w.Code != http.StatusOK || !regexp.MustCompile(`<p class="notice muted">`+regexp.QuoteMeta(size)+"( ·|</p>)").MatchString(body) {
					t.Errorf("status %d, want size %q", w.Code, size)
				}
				if !strings.Contains(body, tt.notice) {
					t.Errorf("no notice %q", tt.notice)
				}
				if shown := strings.Contains(body, "SENTINEL"); shown != (tt.notice == "") {
					t.Errorf("content shown: %v", shown)
				}
				if tt.notice != "" && strings.Contains(body, "<pre") {
					t.Error("a file without a preview has a text block")
				}
			})
		}
	}
}

// TestFileExpansion bounds the page of the files that grow the most.
func TestFileExpansion(t *testing.T) {
	for name, char := range map[string]string{"newlines": "\n", "quotes": `"`, "carriage returns": "\r"} {
		s := newStorage()
		s.blobs["acme/app "+mainRef+" f"] = strings.Repeat(char, client.PreviewLimit)
		w, body := get(t, start(t, s), "/acme/app/blob/f")
		if w.Code != http.StatusOK || len(body) > 8*client.PreviewLimit {
			t.Errorf("%s: status %d, %d bytes of HTML", name, w.Code, len(body))
		}
		if n := strings.Count(body, "<"); n > 200 {
			t.Errorf("%s: %d tags", name, n)
		}
	}
}

func TestFileLinks(t *testing.T) {
	const ref = "refs/heads/x&y+z %2F#é"
	s := newStorage()
	names := []string{`"><script>alert(1)`, "a b?c#d%2Fe&f+g'", "javascript:alert(1)", "bad\xff", "bad\xfe", "*"}
	parent := "p\xff %41"
	entries := make([]storageapiv1.TreeEntry, 0, len(names))
	for i, n := range names {
		e := file(n, "100644", 1)
		e.Name = strings.ToValidUTF8(n, "\uFFFD")
		entries = append(entries, e)
		s.blobs["acme/app "+ref+" "+parent+"/"+n] = fmt.Sprintf("content %d", i)
	}
	s.trees["acme/app "+ref+" "] = storageapiv1.Tree{Entries: []storageapiv1.TreeEntry{dir(parent)}}
	s.trees["acme/app "+ref+" "+parent] = storageapiv1.Tree{Entries: entries}
	h := start(t, s)

	follow := func(body, route string) []string {
		_, body, _ = strings.Cut(strings.Replace(body, menuOf(body), "", 1), "<main>") // Skip the tabs and the menu.
		hrefs := make([]string, 0, len(names))
		for _, m := range regexp.MustCompile(`<a href="(/acme/app/`+route+`/[^"]*)"`).FindAllStringSubmatch(body, -1) {
			hrefs = append(hrefs, html.UnescapeString(m[1]))
		}
		return hrefs
	}
	_, root := get(t, h, "/acme/app?ref=refs%2Fheads%2Fx%26y%2Bz+%252F%23%C3%A9")
	dirs := follow(root, "tree")
	if len(dirs) != 1 {
		t.Fatalf("directory links %q in:\n%s", dirs, root)
	}
	_, list := get(t, h, dirs[0])
	files := follow(list, "blob")
	if len(files) != len(names) {
		t.Fatalf("file links %q, want %d", files, len(names))
	}
	for i, href := range files {
		w, body := get(t, h, href)
		if w.Code != http.StatusOK || strings.Contains(body, "<script") {
			t.Errorf("%s: status %d\n%s", href, w.Code, body)
		}
		contains(t, body, fmt.Sprintf("<code>content %d</code>", i))

		// The breadcrumbs lead back to the root and the same directory.
		up := follow(body, "tree")
		if len(up) != 2 {
			t.Fatalf("%s: breadcrumb links %q", href, up)
		}
		if _, got := get(t, h, up[0]); got != root {
			t.Errorf("%s: %s isn't the root", href, up[0])
		}
		if _, got := get(t, h, up[1]); got != list {
			t.Errorf("%s: %s isn't the parent", href, up[1])
		}
	}
}

var olderLink = regexp.MustCompile(`<a href="([^"]*)" rel="next">Older</a>`)

// TestHistoryPages walks a history of a literal path while its branch moves.
func TestHistoryPages(t *testing.T) {
	const ref, path = "refs/heads/x&y+z %2F#é", "a b/*?&#%41\xff"
	s := newStorage()
	log := make([]storageapiv1.Commit, 65)
	for i := range log {
		log[i] = commit(1000+i, fmt.Sprintf("subject %02d", i))
	}
	s.heads["acme/app "+ref] = oid(1000)
	s.logs["acme/app "+oid(1000)+" "+path] = log
	s.logs["acme/app "+oid(2000)+" "+path] = []storageapiv1.Commit{commit(2000, "pushed later")}
	h := start(t, s)

	first := "/acme/app/commits/a%20b/%2A%3F%26%23%2541%FF?" + url.Values{"ref": {ref}}.Encode()
	var got []string
	pages := 0
	for target := first; target != ""; pages++ {
		w, body := get(t, h, target)
		if w.Code != http.StatusOK || pages > 3 {
			t.Fatalf("page %d, %s: status %d\n%s", pages, target, w.Code, body)
		}
		for _, m := range regexp.MustCompile(`<bdi>(subject \d\d|pushed later)</bdi>`).FindAllStringSubmatch(body, -1) {
			got = append(got, m[1])
		}
		if newest := strings.Contains(body, ">Newest</a>"); newest != (pages > 0) {
			t.Errorf("page %d: link to the newest page: %v", pages, newest)
		}
		if strings.Contains(body, "<bdi>x&amp;y&#43;z %2F#é</bdi>") != (pages == 0) {
			t.Errorf("unexpected ref label on page %d", pages)
		}
		target = ""
		if m := olderLink.FindStringSubmatch(body); m != nil {
			target = html.UnescapeString(m[1])
		}
		s.heads["acme/app "+ref] = oid(2000)
	}
	if pages != 3 || len(got) != len(log) {
		t.Fatalf("%d pages with %d commits, want 3 with %d", pages, len(got), len(log))
	}
	for i, subject := range got {
		if want := fmt.Sprintf("subject %02d", i); subject != want {
			t.Errorf("commit %d is %q, want %q", i, subject, want)
		}
	}
}

// TestHistoryBadLinks checks that a next link to anywhere but the same history
// is neither followed nor shown.
func TestHistoryBadLinks(t *testing.T) {
	for _, target := range []string{
		"https://evil.example/-/api/v1/repos/acme/app/commits?cursor=evil&limit=30",
		"//evil.example/-/api/v1/repos/acme/app/commits?cursor=evil&limit=30",
		"/-/api/v1/repos/acme/evil/commits?cursor=x&limit=30",
		"/-/api/v1/repos/acme/app/commits?cursor=x&limit=30&path=evil",
	} {
		s := newStorage()
		s.link = "<" + target + `>; rel="next"`
		w, body := get(t, start(t, s), "/acme/app/commits/")
		if w.Code != http.StatusBadGateway || strings.Contains(body, "evil") {
			t.Errorf("%s: status %d\n%s", target, w.Code, body)
		}
		if len(s.requests) != 2 {
			t.Errorf("%s: %d storage requests, want 2", target, len(s.requests))
		}
	}
}

var anchor = regexp.MustCompile(`<a href="([^"]*)"[^>]*>(.*?)</a>`)

// hrefs returns the targets of the page's links whose content contains label.
func hrefs(body, label string) []string {
	var result []string
	for _, m := range anchor.FindAllStringSubmatch(body, -1) {
		if strings.Contains(m[2], label) {
			result = append(result, html.UnescapeString(m[1]))
		}
	}
	return result
}

// href returns the target of the page's only link whose content contains label.
func href(t *testing.T, body, label string) string {
	t.Helper()
	found := hrefs(body, label)
	if len(found) != 1 {
		t.Fatalf("links %q with %q, want one, in:\n%s", found, label, body)
	}
	return found[0]
}

// refsPage returns the target of the page's only link to the branches or tags page.
func refsPage(t *testing.T, body, route string) string {
	t.Helper()
	found := regexp.MustCompile(`<a href="(/acme/app/`+route+`/[^"]*)"`).FindAllStringSubmatch(body, -1)
	if len(found) != 1 {
		t.Fatalf("links %q to the %s, want one, in:\n%s", found, route, body)
	}
	return html.UnescapeString(found[0][1])
}

// TestSwitchRef follows the links from each kind of page to another ref and
// checks that the path and the kind of page stay.
func TestSwitchRef(t *testing.T) {
	const branch, tag, dirPath, filePath = "refs/heads/feature/x", "refs/tags/v1", "src/a b", "src/f&?#\xff"
	s := newStorage()
	for ref, n := range map[string]int{mainRef: 1, branch: 2, tag: 3} {
		s.trees["acme/app "+ref+" "] = storageapiv1.Tree{Entries: []storageapiv1.TreeEntry{dir(fmt.Sprintf("root-%d", n))}}
		s.trees["acme/app "+ref+" "+dirPath] = storageapiv1.Tree{Entries: []storageapiv1.TreeEntry{dir(fmt.Sprintf("dir-%d", n))}}
		s.blobs["acme/app "+ref+" "+filePath] = fmt.Sprintf("file-%d", n)
		s.heads["acme/app "+ref] = oid(n)
		for _, p := range []string{"", dirPath, filePath} {
			s.logs["acme/app "+oid(n)+" "+p] = []storageapiv1.Commit{commit(n, fmt.Sprintf("log-%d of %q", n, p))}
		}
	}
	h := start(t, s)
	const escapedDir, escapedFile = "src/a%20b", "src/f&%3F%23%FF"
	for target, want := range map[string]string{
		"/acme/app":                                       "<bdi>root-%d</bdi>",
		"/acme/app/tree/" + escapedDir:                    "<bdi>dir-%d</bdi>",
		"/acme/app/blob/" + escapedFile:                   "<code>file-%d</code>",
		"/acme/app/commits/":                              "log-%d of &#34;&#34;",
		"/acme/app/commits/" + escapedDir:                 "log-%d of &#34;src/a b&#34;",
		"/acme/app/commits/" + escapedFile + "?view=blob": `log-%d of &#34;src/f&amp;?#\xff&#34;`,
	} {
		t.Run(target, func(t *testing.T) {
			_, from := get(t, h, target)
			contains(t, from, fmt.Sprintf(want, 1))
			for _, to := range []struct {
				page, name string
				n          int
			}{{"branches", "<bdi>feature/x</bdi>", 2}, {"tags", "<bdi>v1</bdi>", 3}} {
				_, list := get(t, h, refsPage(t, from, to.page))
				switched := href(t, list, to.name)
				w, body := get(t, h, switched)
				if w.Code != http.StatusOK {
					t.Fatalf("%s: status %d", switched, w.Code)
				}
				contains(t, body, fmt.Sprintf(want, to.n), to.name)

				// The page keeps its link to the file through a switch.
				if strings.Contains(target, "view=blob") {
					contains(t, body, `<a href="/acme/app/blob/src/f&amp;%3F%23%FF?ref=`)
				}

				// Every ref leads to its root, whether or not it has the path.
				roots := hrefs(list, "Root")
				if target == "/acme/app" {
					roots = hrefs(list, to.name)
				}
				_, root := get(t, h, roots[0])
				contains(t, root, fmt.Sprintf("<bdi>root-%d</bdi>", to.n))
			}
		})
	}
}

// TestHostileRefs covers names that look alike, and checks that each link
// addresses its own ref by its raw bytes.
func TestHostileRefs(t *testing.T) {
	names := []string{
		`"><script>alert(1)<`, "%2F&x=y#z+", "a\u202eb", "a\uFFFDb", "bad\xfe", "bad\xff", "refs/tags/v1", "\u200b",
	}
	s := newStorage()
	all := make([]string, 0, len(names)*2)
	for _, prefix := range []string{"refs/heads/", "refs/tags/"} {
		for i, n := range names {
			all = append(all, prefix+n)
			s.trees["acme/app "+prefix+n+" "] = storageapiv1.Tree{Entries: []storageapiv1.TreeEntry{dir(fmt.Sprintf("%s-%d", prefix, i))}}
		}
	}
	s.refs["acme/app"] = all
	h := start(t, s)
	for route, prefix := range map[string]string{"branches": "refs/heads/", "tags": "refs/tags/"} {
		_, body := get(t, h, "/acme/app/"+route+"/")
		if strings.Contains(body, "<script") || strings.Contains(body, "\u202e") {
			t.Errorf("%s: hostile name in:\n%s", route, body)
		}
		contains(
			t, body, "bidirectional control characters",
			`<bdi>a�b</bdi> <code>&#34;a\u202eb&#34;</code></a>`, "<bdi>a�b</bdi></a>",
			`<bdi>bad�</bdi> <code>&#34;bad\xfe&#34;</code></a>`, `<bdi>bad�</bdi> <code>&#34;bad\xff&#34;</code></a>`,
			`<code>&#34;\u200b&#34;</code></a>`,
		)
		links := hrefs(body, "<bdi>")
		if len(links) != len(names) {
			t.Fatalf("%s: links %q, want %d", route, links, len(names))
		}
		for i, link := range links {
			w, page := get(t, h, link)
			if w.Code != http.StatusOK || strings.Contains(page, "<script") || strings.Contains(page, "\u202e") {
				t.Errorf("%s: status %d\n%s", link, w.Code, page)
			}
			contains(t, page, fmt.Sprintf("<bdi>%s-%d</bdi>", prefix, i))
			if strings.Contains(names[i], "\u202e") {
				contains(t, page, "bidirectional control characters")
			}

			// Only the ref the visitor came from is selected.
			_, list := get(t, h, refsPage(t, page, route))
			_, list, _ = strings.Cut(list, "<main>") // Skip the tabs.
			if n := strings.Count(list, `aria-current="true"`); n != 1 {
				t.Errorf("%s: %d selected refs, want 1", link, n)
			}
		}
	}

	// A branch can't pass for the tag that its short name spells.
	_, body := get(t, h, "/acme/app?ref=refs/heads/refs/tags/v1")
	contains(t, body, "</svg> Branch <bdi>refs/tags/v1</bdi>")
	_, body = get(t, h, "/acme/app/branches/?ref=refs/pull/1")
	contains(t, body, "</svg> Ref <bdi>refs/pull/1</bdi>")
}

func TestRefDisplay(t *testing.T) {
	s := newStorage()
	s.refs["acme/app"] = []string{"refs/heads/main\u3164", "refs/heads/main\ufe0f"}
	s.trees["acme/app "+mainRef+" a\u202eb"] = storageapiv1.Tree{Entries: []storageapiv1.TreeEntry{dir("x\u202ey")}}
	h := start(t, s)
	_, list := get(t, h, "/acme/app/branches/?ref=refs/tags/bad%FF")
	contains(t, list, `main\u3164`, `main\ufe0f`, `bad\xff`)
	_, tree := get(t, h, "/acme/app/tree/a%E2%80%AEb")
	contains(t, tree, "a�b", "x�y", "bidirectional control characters")
	if strings.Contains(tree, "\u202e") {
		t.Error("directory page contains a direction control")
	}
}

func TestRefPages(t *testing.T) {
	s := newStorage()
	all := make([]string, 0, 206)
	for i := range 205 {
		all = append(all, fmt.Sprintf("refs/heads/b%03d&\xff", i))
	}
	all = append(all, "refs/tags/v1")
	s.refs["acme/app"] = all
	h := start(t, s)
	seen, pages := 0, 0
	for target := "/acme/app/branches/src?ref=refs/tags/v1&view=commits"; target != ""; pages++ {
		w, body := get(t, h, target)
		if w.Code != http.StatusOK || pages > 3 {
			t.Fatalf("page %d, %s: status %d", pages, target, w.Code)
		}
		links := hrefs(body, "<bdi>")
		if len(links) > 100 {
			t.Errorf("page %d has %d refs", pages, len(links))
		}
		for _, link := range links {
			want := "/acme/app/commits/src?" + url.Values{"ref": {all[seen]}}.Encode()
			if link != want {
				t.Errorf("link %d is %s, want %s", seen, link, want)
			}
			seen++
		}
		contains(t, body, `<title>Tag</title>`, "</svg> <bdi>v1</bdi>")
		first := hrefs(body, "First")
		if (len(first) == 1) != (pages > 0) {
			t.Errorf("page %d: links to the first page %q", pages, first)
		}
		target = ""
		if next := hrefs(body, "Next"); len(next) == 1 {
			target = next[0]
		}
	}
	if pages != 3 || seen != 205 {
		t.Errorf("%d pages with %d branches, want 3 with 205", pages, seen)
	}
}

func TestRefBadLinks(t *testing.T) {
	for _, target := range []string{
		"https://evil.example/-/api/v1/repos/acme/app/refs?cursor=evil&limit=100&prefix=refs%2Fheads%2F",
		"/-/api/v1/repos/acme/evil/refs?cursor=x&limit=100&prefix=refs%2Fheads%2F",
		"/-/api/v1/repos/acme/app/refs?cursor=evil&limit=100&prefix=refs%2Ftags%2F",
	} {
		s := newStorage()
		s.link = "<" + target + `>; rel="next"`

		// Both lists have the link, that of branches with their commits and that of refs.
		w, body := get(t, start(t, s), "/acme/app/branches/")
		if w.Code != http.StatusBadGateway || strings.Contains(body, "evil") || len(s.requests) != 3 {
			t.Errorf("%s: status %d after %d storage requests\n%s", target, w.Code, len(s.requests), body)
		}
	}
}

// TestRefCosts bounds the page of the longest path and ref names.
func TestRefCosts(t *testing.T) {
	s := newStorage()
	all := make([]string, 100)
	for i := range all {
		all[i] = fmt.Sprintf("refs/heads/%03d%s", i, strings.Repeat(`"`, 980))
	}
	s.refs["acme/app"] = all
	w, body := get(t, start(t, s), "/acme/app/branches/"+strings.Repeat("&", 7900))
	if w.Code != http.StatusOK || len(body) > 8*client.PreviewLimit {
		t.Errorf("status %d, %d bytes of HTML", w.Code, len(body))
	}
}

func TestHostileCommits(t *testing.T) {
	const evil = `"><script>alert(1)</script>{{.Org}}`
	s := newStorage()
	c := commit(1, evil+"\u202e\r\n\r\nbody "+evil+"\u2066\n", oid(2), oid(3))
	c.Author.Name, c.Committer.Name = "A\u202e"+evil, "C\u2067"+evil
	blank := commit(4, "\u200b \n")
	s.logs["acme/app "+oid(1)+" "] = []storageapiv1.Commit{c, blank}
	s.commits[oid(1)] = c
	h := start(t, s)
	const escaped = "&#34;&gt;&lt;script&gt;alert(1)&lt;/script&gt;{{.Org}}"
	for target, want := range map[string][]string{
		"/acme/app/commits/": {"<bdi>" + escaped + "\uFFFD</bdi>", "<bdi>A\uFFFD" + escaped + "</bdi>", "<bdi>(no subject)</bdi>"},
		"/acme/app/commit/" + oid(1): {
			"<h1><bdi>" + escaped + "\uFFFD</bdi></h1>", "<code>body " + escaped + "\uFFFD</code>",
			"<bdi>A\uFFFD" + escaped + "</bdi>", "<bdi>C\uFFFD" + escaped + "</bdi>",
			`<a href="/acme/app/commit/` + oid(2) + `">`, `<a href="/acme/app/commit/` + oid(3) + `">`,
		},
	} {
		w, body := get(t, h, target)
		if w.Code != http.StatusOK || strings.Contains(body, "<script") || strings.ContainsAny(body, "\u202e\u2066\u2067") {
			t.Errorf("%s: status %d\n%s", target, w.Code, body)
		}
		contains(t, body, want...)
		contains(t, body, "bidirectional control characters")
	}
}

func TestCommitDates(t *testing.T) {
	for want, sig := range map[string]storageapiv1.Signature{
		"1970-01-01 00:00 +0000":                  {Time: 0, TzOffset: "+0000"},
		"1969-12-31 23:59 +0000":                  {Time: -1, TzOffset: "nonsense"},
		"9999-12-31 23:59 +0000":                  {Time: 253402300799, TzOffset: "+9999"},
		"253402300800 seconds since 1970":         {Time: 253402300800, TzOffset: "+0000"},
		"9223372036854775807 seconds since 1970":  {Time: math.MaxInt64, TzOffset: "+0000"},
		"-9223372036854775808 seconds since 1970": {Time: math.MinInt64, TzOffset: "+0000"},
		"2023-11-15 03:58 +0545":                  {Time: 1700000000, TzOffset: "+0545"},
	} {
		s := newStorage()
		c := commit(1, "m")
		c.Author = sig
		s.commits[oid(1)] = c
		_, body := get(t, start(t, s), "/acme/app/commit/"+oid(1))
		contains(t, html.UnescapeString(body), ` · <span title="`+want+`">`)
	}
}

// A commit can claim a date in the future, which has no age.
func TestHistoryFutureDate(t *testing.T) {
	s := newStorage()
	c := commit(1, "m")
	c.Author = storageapiv1.Signature{Time: 253402300799, TzOffset: "+0000"}
	s.logs["acme/app "+oid(1)+" "] = []storageapiv1.Commit{c}
	_, body := get(t, start(t, s), "/acme/app/commits/")
	contains(t, html.UnescapeString(body), `<span title="9999-12-31 23:59 +0000">9999-12-31 23:59 +0000</span>`)
}

// A commit page names the committer only if the author didn't make the commit, and says
// Parent for a single one.
func TestCommitDetails(t *testing.T) {
	s := newStorage()
	c := commit(1, "m", oid(2))
	c.Committer = c.Author
	s.commits[oid(1)] = c
	_, body := get(t, start(t, s), "/acme/app/commit/"+oid(1))
	contains(t, body, "<dt>Parent</dt><dd><a", "<dt>Author</dt>")
	if strings.Contains(body, "Committer") {
		t.Errorf("the author twice:\n%s", body)
	}
}

// TestCommitCosts bounds the pages of commits with very long fields.
func TestCommitCosts(t *testing.T) {
	s := newStorage()
	long := strings.Repeat(`"`, 100<<10)
	log := make([]storageapiv1.Commit, 30)
	for i := range log {
		log[i] = commit(i, long)
		log[i].Author.Name = long
	}
	s.logs["acme/app "+oid(1)+" "] = log
	parents := make([]string, 5000)
	for i := range parents {
		parents[i] = oid(i)
	}
	big := commit(1, strings.Repeat(`"`, client.PreviewLimit-1)+"é end", parents...)
	big.Author.Name, big.Committer.Name = long, long
	s.commits[oid(1)] = big
	h := start(t, s)

	w, body := get(t, h, "/acme/app/commits/")
	if w.Code != http.StatusOK || len(body) > 80<<10 {
		t.Errorf("history: status %d, %d bytes of HTML", w.Code, len(body))
	}
	w, body = get(t, h, "/acme/app/commit/"+oid(1))
	if w.Code != http.StatusOK || len(body) > 6*client.PreviewLimit || strings.Count(body, "<") > 600 {
		t.Errorf("commit: status %d, %d bytes of HTML, %d tags", w.Code, len(body), strings.Count(body, "<"))
	}
	for _, want := range []string{"and 4900 more", "too large to show in full", "&#34;</code></pre>"} {
		if !strings.Contains(body, want) {
			t.Errorf("commit: no %q", want)
		}
	}
}

// getDiff returns the page of a commit whose patch is patch.
func getDiff(t *testing.T, s *storage, patch string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	s.patches[oid(1)+" "+oid(5)] = patch
	return get(t, start(t, s), "/acme/app/commit/"+oid(5))
}

// shownPatch returns the text of a diff page's patch.
func shownPatch(t *testing.T, body string) string {
	t.Helper()
	_, rest, _ := strings.Cut(body, `aria-label="Unified diff"><code>`)
	code, _, ok := strings.Cut(rest, "</code></pre>")
	if !ok {
		t.Fatalf("no patch in %d bytes of HTML", len(body))
	}
	return html.UnescapeString(regexp.MustCompile(`<[^>]*>`).ReplaceAllString(code, ""))
}

func TestDiffParents(t *testing.T) {
	s := newStorage()
	s.commits[oid(6)] = commit(6, "merge", oid(5), oid(1), oid(2))
	s.patches[oid(5)+" "+oid(6)] = "diff --git a/merged b/merged\n"
	s.commits[oid(7)] = commit(7, "bad parent", "refs/heads/main")
	h := start(t, s)

	w, body := get(t, h, "/acme/app/commit/"+oid(6))
	if w.Code != http.StatusOK {
		t.Errorf("merge: status %d", w.Code)
	}
	contains(
		t, body, "<strong>Merge commit.</strong>", "<bdi>merged</bdi>", "with its first parent only",
	)

	for target, want := range map[string]int{
		"/acme/app/commit/" + oid(1): http.StatusOK,
		"/acme/app/commit/" + oid(7): http.StatusBadGateway,
	} {
		s.requests = nil
		w, body := get(t, h, target)
		if w.Code != want || showsPatch(body) {
			t.Errorf("%s: status %d, want %d without a patch:\n%s", target, w.Code, want, body)
		}
		if want == http.StatusOK {
			contains(t, body, "no parent to compare with", `<a href="/acme/app/tree/?ref=`+oid(1)+`">Browse its files</a>`)
		}
		if len(s.requests) != 1 {
			t.Errorf("%s: %d storage requests, want only the commit's", target, len(s.requests))
		}
	}
}

// TestDiffLimits covers both sides of the limit and the patches that aren't
// shown, with and without a declared length.
func TestDiffLimits(t *testing.T) {
	text := "SENTINEL" + strings.Repeat("a", client.PreviewLimit-len("SENTINEL"))
	for name, tt := range map[string]struct{ patch, notice string }{
		"at limit":   {text, ""},
		"over limit": {text + "a", "larger than 1.0 MiB"},
		"far over":   {text + text + text, "larger than 1.0 MiB"},
		"NUL":        {"SENTINEL\x00", "binary data"},
		"not UTF-8":  {"SENTINEL\xff", "valid UTF-8"},
		"empty":      {"", "changes no files"},
	} {
		for _, chunked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, chunked %v", name, chunked), func(t *testing.T) {
				s := newStorage()
				s.chunked = chunked
				w, body := getDiff(t, s, tt.patch)
				if w.Code != http.StatusOK || !strings.Contains(body, tt.notice) {
					t.Errorf("status %d, want notice %q", w.Code, tt.notice)
				}
				shown := tt.notice == ""
				if strings.Contains(body, "SENTINEL") != shown || strings.Contains(body, "<pre") != shown {
					t.Errorf("want patch shown: %v", shown)
				}
			})
		}
	}
}

// TestDiffExpansion bounds the page of the patches that grow the most.
func TestDiffExpansion(t *testing.T) {
	for name, tt := range map[string]struct {
		unit      string
		uncolored bool
	}{
		"added newlines":    {"+\n", false},
		"alternating lines": {"-\n+\n", true},
		"quotes":            {`"`, false},
		"carriage returns":  {"\r", false},
	} {
		t.Run(name, func(t *testing.T) {
			const header = "@@ -1,1048576 +1,1048576 @@\n"
			patch := header + strings.Repeat(tt.unit, (client.PreviewLimit-len(header))/len(tt.unit))
			w, body := getDiff(t, newStorage(), patch)
			if w.Code != http.StatusOK || len(body) > 8*client.PreviewLimit {
				t.Errorf("status %d, %d bytes of HTML", w.Code, len(body))
			}
			_, content, _ := strings.Cut(body, "<main>")
			if n := strings.Count(content, "<"); n == 0 || n > 100 {
				t.Errorf("%d tags", n)
			}
			if strings.Contains(body, "too many separate changes") != tt.uncolored {
				t.Errorf("want uncolored: %v", tt.uncolored)
			}
			if got := shownPatch(t, body); got != strings.ReplaceAll(patch, "\r", "\u240D") {
				t.Errorf("the page shows %d bytes that differ from the patch", len(got))
			}
		})
	}
}

func TestDiffErrors(t *testing.T) {
	const unread = "The diff can&#39;t be read right now."
	for status, want := range map[int]string{
		http.StatusNotFound:            unread,
		http.StatusUnauthorized:        unread,
		http.StatusUnprocessableEntity: "larger than 1.0 MiB",
		http.StatusTooManyRequests:     unread,
		http.StatusInternalServerError: unread,
		http.StatusFound:               unread,
	} {
		s := newStorage()
		s.patchStatus = status
		w, body := getDiff(t, s, "SENTINEL")
		if w.Code != http.StatusOK || strings.Contains(body, "storage detail") || strings.Contains(body, "SENTINEL") {
			t.Errorf("storage %d: status %d:\n%s", status, w.Code, body)
		}
		contains(t, body, want, "<h1><bdi>second</bdi></h1>")
	}

	s := newStorage()
	s.cutOff = true
	w, body := getDiff(t, s, "SENTINEL")
	if w.Code != http.StatusOK || strings.Contains(body, "SENTINEL") || !strings.Contains(body, unread) {
		t.Errorf("cut off patch: status %d:\n%s", w.Code, body)
	}
}

func TestCommitsTooLarge(t *testing.T) {
	s := newStorage()
	huge := commit(1, strings.Repeat("a", 17<<20))
	s.logs["acme/app "+oid(1)+" "] = []storageapiv1.Commit{huge}
	s.commits[oid(1)] = huge
	h := start(t, s)
	refused := newStorage()
	refused.status = http.StatusUnprocessableEntity
	for name, tt := range map[string]struct {
		h      http.Handler
		target string
	}{
		"history":                    {h, "/acme/app/commits/"},
		"history refused by storage": {h, "/acme/app/commits/?ref=" + oid(99)},
		"commit":                     {h, "/acme/app/commit/" + oid(1)},
		"refused by storage":         {start(t, refused), "/acme/app/commit/" + oid(1)},
	} {
		w, body := get(t, tt.h, tt.target)
		if w.Code != http.StatusUnprocessableEntity || !strings.Contains(body, "Too large to show") {
			t.Errorf("%s: status %d, %d bytes", name, w.Code, len(body))
		}
	}
}

func TestBrowseAtCommit(t *testing.T) {
	s := newStorage()
	s.trees["acme/app "+oid(1)+" "] = storageapiv1.Tree{Entries: []storageapiv1.TreeEntry{file("then.txt", "100644", 1)}}
	h := start(t, s)
	_, body := get(t, h, "/acme/app/commit/"+oid(1))
	m := regexp.MustCompile(`<a href="([^"]*)">Browse files</a>`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no link to the files in:\n%s", body)
	}
	_, body = get(t, h, html.UnescapeString(m[1]))
	contains(t, body, `href="/acme/app/blob/then.txt?ref=`+oid(1)+`"`)
}

func TestFileErrors(t *testing.T) {
	for status, want := range map[int]int{
		http.StatusNotFound:            http.StatusNotFound,
		http.StatusUnauthorized:        http.StatusNotFound,
		http.StatusUnprocessableEntity: http.StatusNotFound,
		http.StatusTooManyRequests:     http.StatusServiceUnavailable,
		http.StatusServiceUnavailable:  http.StatusServiceUnavailable,
		http.StatusInternalServerError: http.StatusBadGateway,
		http.StatusFound:               http.StatusBadGateway,
	} {
		s := newStorage()
		s.blobStatus = status
		w, body := get(t, start(t, s), "/acme/app/blob/README.md")
		if w.Code != want || strings.Contains(body, "storage detail") {
			t.Errorf("storage %d: status %d, want %d:\n%s", status, w.Code, want, body)
		}
	}

	s := newStorage()
	s.cutOff = true
	w, body := get(t, start(t, s), "/acme/app/blob/README.md")
	if w.Code != http.StatusBadGateway || strings.Contains(body, "# app") {
		t.Errorf("cut off file: status %d:\n%s", w.Code, body)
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
		if got := strings.Count(body, "<tr><td>"); got != want.rows {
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
	h := webui.New(client.New(srv.URL, nil, srv.Client()), nil, nil, "", slog.New(slog.DiscardHandler))
	srv.Close()
	w, body := get(t, h, "/acme")
	if w.Code != http.StatusBadGateway || strings.Contains(body, srv.URL) {
		t.Errorf("status %d:\n%s", w.Code, body)
	}
}

func TestNoCredentialsForwarded(t *testing.T) {
	s := newStorage()
	h := start(t, s)
	for _, target := range []string{"/acme", "/acme/app/tree/src", "/acme/app/blob/README.md", "/acme/app/commits/", "/acme/app/branches/src", "/acme/app/tags/", "/acme/app/commit/" + oid(1), "/acme/app/commit/" + oid(5)} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
		r.Header.Set("Authorization", "Bearer browser-token")
		r.Header.Set("Cookie", "session=browser-cookie")
		r.Header.Set("X-Forwarded-User", "browser-user")
		do(t, h, r)
	}
	if len(s.requests) != 23 {
		t.Fatalf("%d storage requests, want 23", len(s.requests))
	}
	for _, r := range s.requests {
		if s := fmt.Sprint(r.Header, r.URL); strings.Contains(s, "browser-") {
			t.Errorf("forwarded: %s", s)
		}
	}
}

func TestReadOnly(t *testing.T) {
	h := start(t, newStorage())
	for _, target := range []string{"/", "/acme", "/acme/app", "/acme/app/tree/src", "/acme/app/blob/README.md", "/acme/app/commits/", "/acme/app/branches/", "/acme/app/tags/", "/acme/app/commit/" + oid(1), "/acme/app/commit/" + oid(5) + "/diff"} {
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
		"menus.js":                  "text/javascript; charset=utf-8",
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
	for i := range entries {
		entries[i] = file(fmt.Sprintf("file%03d", i), "100644", 1)
	}
	_, body = get(t, h, "/acme/app/tree/"+path)
	contains(t, body, "too large", "file000")
	if strings.Contains(body, "file799") {
		t.Fatal("file links exceeded budget")
	}
	entries[len(entries)-1] = dir("src")
	_, body = get(t, h, "/acme/app/tree/"+path)
	contains(t, body, "too large", "<bdi>src</bdi>", "file000")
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
