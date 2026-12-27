package webui_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// menuOf returns the menu of refs in body, or "" if there is none.
func menuOf(body string) string {
	_, menu, _ := strings.Cut(body, `<details class="menu">`)
	menu, _, _ = strings.Cut(menu, "</details>")
	return menu
}

func TestRefMenu(t *testing.T) {
	s := newStorage()
	s.trees["acme/app "+oid(1)+" src"] = storageapiv1.Tree{Entries: []storageapiv1.TreeEntry{dir("old")}}
	h := start(t, s)
	for target, want := range map[string]struct {
		route, query, kind, ref, selected string
	}{
		"/acme/app":                             {"tree/", "", "", mainRef, "main"},
		"/acme/app/tree/?ref=refs/tags/v1":      {"tree/", "", "", "refs/tags/v1", "v1"},
		"/acme/app/tree/src":                    {"tree/src", "", "", mainRef, "main"},
		"/acme/app/tree/src?ref=" + oid(1):      {"tree/src", "", "", oid(1), ""},
		"/acme/app/blob/README.md":              {"blob/README.md", "", "file", mainRef, "main"},
		"/acme/app/commits/":                    {"commits/", "", "commits", mainRef, "main"},
		"/acme/app/commits/README.md?view=blob": {"commits/README.md", "&view=blob", "file-commits", mainRef, "main"},
	} {
		t.Run(target, func(t *testing.T) {
			if strings.HasPrefix(want.route, "commits/README") {
				s.logs["acme/app "+oid(1)+" README.md"] = []storageapiv1.Commit{commit(1, "c")}
			}
			w, body := get(t, h, target)
			if n := strings.Count(w.Body.String(), "<script"); n != 1 {
				t.Errorf("%d scripts, want 1", n)
			}
			menu := menuOf(body)
			names := []string{"main", "feature/x", "v1"}
			links := hrefs(menu, "<bdi>")
			if len(links) != len(names) {
				t.Fatalf("links %q, want one for each of %q", links, names)
			}
			for i, full := range []string{mainRef, "refs/heads/feature/x", "refs/tags/v1"} {
				if link := "/acme/app/" + want.route + "?" + (url.Values{"ref": {full}}).Encode() + want.query; links[i] != link {
					t.Errorf("link to %s is %s, want %s", full, links[i], link)
				}
			}
			contains(t, menu, `<bdi>main</bdi></a> <span class="tag">Default</span>`, `name="ref" value="`+want.ref+`"`)
			if want.kind != "" {
				contains(t, menu, `name="view" value="`+want.kind+`"`)
			}
			if n := strings.Count(menu, "aria-current"); n != min(len(want.selected), 1) {
				t.Errorf("%d selected refs", n)
			}
			if want.selected != "" {
				contains(t, menu, `aria-current="true"><bdi>`+want.selected+`</bdi>`)
			}
		})
	}
}

// The default branch and the ref of the page are in the menu even when the
// list ends before them, and the menu says that it is incomplete.
func TestRefMenuLarge(t *testing.T) {
	s := newStorage()
	all := make([]string, 0, 160)
	for i := range 150 {
		all = append(all, fmt.Sprintf("refs/heads/a%03d", i))
	}
	s.refs["acme/app"] = append(all, mainRef, "refs/heads/zz", "refs/tags/v1")
	s.trees["acme/app refs/heads/zz "] = storageapiv1.Tree{Entries: []storageapiv1.TreeEntry{dir("x")}}
	h := start(t, s)
	_, body := get(t, h, "/acme/app?ref=refs/heads/zz")
	menu := menuOf(body)
	contains(t, body, "</svg> 100&#43; branches</a>", "</svg> 1 tag</a>")
	contains(t, menu, "This list is incomplete.", `aria-current="true"><bdi>zz</bdi>`)
	if links := hrefs(menu, "<bdi>"); len(links) != 103 || !strings.HasSuffix(links[0], "main") || !strings.HasSuffix(links[1], "zz") {
		t.Errorf("%d links, starting with %q", len(links), links[:2])
	}

	// Long names and paths don't grow the page without a limit.
	for i := range all {
		all[i] += strings.Repeat("&", 900)
	}
	path := strings.Repeat("&", 5000)
	s.refs["acme/app"] = append(all, "refs/tags/v1")
	s.trees["acme/app "+mainRef+" "+path] = storageapiv1.Tree{Entries: []storageapiv1.TreeEntry{dir("x")}}
	_, body = get(t, h, "/acme/app/tree/"+path)
	contains(t, menuOf(body), "<bdi>v1</bdi>")
	if menu := menuOf(body); len(menu) > 3<<20 || !strings.Contains(menu, "This list is incomplete.") {
		t.Errorf("menu of %d bytes", len(menu))
	}
}

// The page shows its content without the menu when the refs can't be read.
func TestRefMenuFailure(t *testing.T) {
	s := newStorage()
	s.link = `<https://evil.example/>; rel="next"`
	w, body := get(t, start(t, s), "/acme/app")
	if w.Code != http.StatusOK || menuOf(body) != "" || strings.Contains(w.Body.String(), "<script") {
		t.Errorf("status %d:\n%s", w.Code, body)
	}
	contains(t, body, `aria-label="Branch" viewBox="0 0 16 16">`, "</svg> <bdi>main</bdi>", "</svg> Branches</a>", "</svg> Tags</a>", "<bdi>README.md</bdi>")
}

func TestRefMenuUnborn(t *testing.T) {
	s := newStorage()
	h := start(t, s)
	if _, body := get(t, h, "/acme/empty"); menuOf(body) != "" {
		t.Errorf("a repository without refs has a menu:\n%s", body)
	}
	// A repository can have branches while its default branch has no commits.
	s.refs["acme/empty"] = []string{"refs/heads/other"}
	_, body := get(t, h, "/acme/empty")
	links := hrefs(menuOf(body), "<bdi>")
	if len(links) != 1 || !strings.Contains(links[0], "other") {
		t.Fatalf("links %q, want only the branch that exists", links)
	}
	s.trees["acme/empty refs/heads/other "] = storageapiv1.Tree{Entries: []storageapiv1.TreeEntry{dir("x")}}
	if _, body = get(t, h, links[0]); len(hrefs(menuOf(body), "<bdi>")) != 1 {
		t.Errorf("the menu on the other branch links to the missing default branch:\n%s", menuOf(body))
	}
}

// The search keeps every ref that a form can send.
func TestRefMenuSearchRef(t *testing.T) {
	const quoted, invalid = `refs/heads/a"b`, "refs/heads/a\xff"
	s := newStorage()
	s.refs["acme/app"] = []string{quoted, invalid, mainRef}
	for _, ref := range []string{quoted, invalid} {
		s.trees["acme/app "+ref+" "] = storageapiv1.Tree{Entries: []storageapiv1.TreeEntry{dir("x")}}
	}
	h := start(t, s)
	_, body := get(t, h, "/acme/app?"+url.Values{"ref": {quoted}}.Encode())
	contains(t, menuOf(body), `name="ref" value="refs/heads/a&#34;b"`)
	_, body = get(t, h, "/acme/app?"+url.Values{"ref": {invalid}}.Encode())
	if menu := menuOf(body); menu == "" || strings.Contains(menu, `name="ref"`) {
		t.Errorf("the search has a ref that no form can send:\n%s", menu)
	}
}

func TestRefSearch(t *testing.T) {
	s := newStorage()
	all := make([]string, 0, 160)
	for i := range 150 {
		all = append(all, fmt.Sprintf("refs/heads/a%03d", i))
	}
	s.refs["acme/app"] = append(all, mainRef, "refs/heads/<b>\xff", "refs/tags/v1")
	h := start(t, s)
	const target = "/acme/app/branches/src?ref=refs%2Ftags%2Fv1&view=commits"
	_, body := get(t, h, target+"&q=a")
	contains(t, body, "Names that start with <bdi>a</bdi>")
	if n := len(hrefs(body, "<bdi>")); n != 100 {
		t.Errorf("%d refs, want 100", n)
	}
	if got := href(t, body, "Show all"); got != target {
		t.Errorf("Show all is %s, want %s", got, target)
	}
	_, body = get(t, h, href(t, body, "Next"))
	contains(t, body, "Names that start with <bdi>a</bdi>")
	if n := len(hrefs(body, "<bdi>")); n != 50 {
		t.Errorf("%d refs on the second page, want 50", n)
	}
	if first := href(t, body, "First"); first != target+"&q=a" {
		t.Errorf("First is %s", first)
	}
	_, body = get(t, h, target+"&q=%3Cb%3E%FF")
	contains(t, body, "Names that start with <bdi>&lt;b&gt;\uFFFD</bdi>", `<code>&#34;&lt;b&gt;\xff&#34;</code>`)
	_, body = get(t, h, target+"&q=nothing")
	contains(t, body, "No branches found.", "Show all")
}

// Only the pages with the menu have its script.
func TestRefMenuNotOnRefPages(t *testing.T) {
	h := start(t, newStorage())
	for _, target := range []string{"/", "/acme", "/acme/app/branches/", "/acme/app/tags/", "/acme/app/commit/" + oid(1), "/acme/nope"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil))
		if strings.Contains(w.Body.String(), "<script") {
			t.Errorf("%s has a script", target)
		}
	}
}
