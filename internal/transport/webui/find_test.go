package webui_test

import (
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var foundLink = regexp.MustCompile(`<li><a href="([^"]*)"><bdi>`)

// found returns the links to the files on a results page.
func found(body string) []string {
	all := foundLink.FindAllStringSubmatch(body, -1)
	links := make([]string, 0, len(all))
	for _, m := range all {
		links = append(links, m[1])
	}
	return links
}

func TestFind(t *testing.T) {
	s := newStorage()
	s.paths = map[string][]string{
		"acme/app " + mainRef:   {"docs/main/x", "docs/ui.md", "lib/Main.go", "lib/domain.go", "main", "b\xff <b>\u202e?#%.txt"},
		"acme/app refs/tags/v1": {"main"},
		"acme/app " + oid(1):    {"main"},
	}
	h := start(t, s)
	blob := func(path, ref string) string { return "/acme/app/blob/" + path + "?ref=" + ref }
	const head = "refs%2Fheads%2Fmain"
	for query, want := range map[string][]string{
		"q=MAIN":                  {blob("main", head), blob("lib/Main.go", head), blob("lib/domain.go", head), blob("docs/main/x", head)},
		"q=docs/u&ref=" + head:    {blob("docs/ui.md", head)},
		"q=main&ref=refs/tags/v1": {blob("main", "refs%2Ftags%2Fv1")},
		"q=main&ref=" + oid(1):    {blob("main", oid(1))},
		"q=%3Cb%3E":               {blob("b%FF%20%3Cb%3E%E2%80%AE%3F%23%25.txt", head)},
		"q=nope":                  nil, "q=": nil, "": nil,
	} {
		w, body := get(t, h, "/acme/app/find?"+query)
		if got := found(body); w.Code != http.StatusOK || !slices.Equal(got, want) {
			t.Errorf("%q: status %d, links %q, want %q", query, w.Code, got, want)
		}
		if none := strings.Contains(body, "No path contains this text."); none != (query == "q=nope") {
			t.Errorf("%q: says that nothing matches: %v", query, none)
		}
		if strings.Contains(body, "<b>") || strings.Contains(body, "\u202e") {
			t.Errorf("%q: the page has raw text of a path", query)
		}
	}
	for _, target := range []string{"/acme/app/find?q=x&ref=refs/heads/nope", "/acme/nope/find?q=x", "/acme/secret/find?q=x"} {
		if w, _ := get(t, h, target); w.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", target, w.Code)
		}
	}
}

func TestFindBounds(t *testing.T) {
	s := newStorage()
	many, long := make([]string, 101), make([]string, 100)
	for i := range many {
		many[i] = fmt.Sprintf("f%03d", i)
	}
	for i := range long {
		long[i] = strings.Repeat("\xff", 4000) + many[i]
	}
	s.paths = map[string][]string{"acme/app " + mainRef: many, "acme/app refs/tags/v1": long}
	s.cutPaths = true
	h := start(t, s)
	_, body := get(t, h, "/acme/app/find?q=f")
	if n := len(found(body)); n != 100 {
		t.Errorf("%d files, want 100", n)
	}
	contains(t, body, "101 files, and 100 are listed.", "too many files to search them all")
	_, body = get(t, h, "/acme/app/find?q=f&ref=refs/tags/v1")
	if n := len(found(body)); n == 0 || n == 100 || len(body) > 1<<20 {
		t.Errorf("%d long paths in %d bytes", n, len(body))
	}

	// A path that is too long to show counts, and hides no other.
	s.paths["acme/app "+mainRef] = []string{"abc" + strings.Repeat("\xff", 90000), "zabc"}
	_, body = get(t, h, "/acme/app/find?q=abc")
	if n := len(found(body)); n != 1 {
		t.Errorf("%d files beside a long one, want 1", n)
	}
	contains(t, body, "2 files, and 1 are listed.")
	s.paths["acme/app "+mainRef] = s.paths["acme/app "+mainRef][:1]
	_, body = get(t, h, "/acme/app/find?q=abc")
	contains(t, body, "1 file, and 0 are listed.")
}

// Directory and file pages have the search, and it keeps their ref.
func TestFindField(t *testing.T) {
	s := newStorage()
	s.blobs["acme/app "+mainRef+" f"] = "x"
	h := start(t, s)
	for target, ref := range map[string]string{
		"/acme/app": mainRef, "/acme/app/blob/f": mainRef, "/acme/app/tree/?ref=refs/tags/v1": "refs/tags/v1",
		"/acme/empty": "", "/acme/app/branches/": "",
	} {
		_, body := get(t, h, target)
		field := strings.Contains(body, `<form action="/acme/app/find" method="get">
  <input type="hidden" name="ref" value="`+ref+`">`)
		if field != (ref != "") {
			t.Errorf("%s has the search at %q: %v", target, ref, field)
		}
	}
}
