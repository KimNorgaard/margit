package storageapi_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/authz/builtin"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/margit/storageapi/v1"
)

// history is acme/app with main at a merge, where c2 changes the file a and
// s1, on the merged side, changes b.
type history struct {
	*env
	src                *source
	c1, c2, c3, s1, m  string
	files1, files2, fb string
}

func newHistory(t *testing.T) *history {
	t.Helper()
	e := newEnv(t, builtin.New())
	e.org("acme")
	src := e.source(e.repo("acme", "app", false))
	h := &history{env: e, src: src}
	a1, a2, b := src.blob("a1"), src.blob("a2"), src.blob("b")
	h.files1 = src.tree("100644 blob " + a1 + "\ta")
	h.files2 = src.tree("100644 blob " + a2 + "\ta")
	h.fb = src.tree("100644 blob "+a2+"\ta", "100644 blob "+b+"\tb")
	h.c1 = src.commit(h.files1)
	h.c2 = src.commit(h.files2, h.c1)
	h.c3 = src.commit(h.files2, h.c2)
	h.s1 = src.commit(h.fb, h.c2)
	h.m = src.commit(h.fb, h.c3, h.s1)
	src.push("refs/heads/main", h.m)
	return h
}

// walk follows the pages of path and returns the commit IDs and the number of
// pages. moved runs after the first page.
func (h *history) walk(t *testing.T, path string, moved func()) (oids []string, pages int) {
	t.Helper()
	for path != "" {
		if pages == 10 {
			t.Fatal("too many pages")
		}
		r := h.do("GET", path, "appreader", "")
		var list storageapiv1.CommitList
		r.decode(t, http.StatusOK, &list)
		for _, c := range list.GetCommits() {
			oids = append(oids, c.GetOid())
		}
		path = nextLink(t, r)
		if pages++; pages == 1 && moved != nil {
			moved()
		}
	}
	return oids, pages
}

func TestListCommits(t *testing.T) {
	h := newHistory(t)
	want := strings.Fields(h.src.git(nil, "rev-list", h.m))
	// main moves after the first page, and the walk doesn't.
	got, pages := h.walk(t, "/-/api/v1/repos/acme/app/commits?limit=2", func() {
		h.src.push("refs/heads/main", h.src.commit(h.fb, h.m))
	})
	if !slices.Equal(got, want) || pages != 3 {
		t.Errorf("got %v in %d pages, want %v in 3", got, pages, want)
	}

	got, _ = h.walk(t, "/-/api/v1/repos/acme/app/commits?limit=1&path=b&ref="+h.m, nil)
	if !slices.Equal(got, []string{h.s1}) {
		t.Errorf("path b: got %v, want [%s]", got, h.s1)
	}
	got, pages = h.walk(t, "/-/api/v1/repos/acme/app/commits?limit=1&path=a&ref=refs/heads/main", nil)
	if !slices.Equal(got, []string{h.c2, h.c1}) || pages != 2 {
		t.Errorf("path a: got %v in %d pages, want [%s %s] in 2", got, pages, h.c2, h.c1)
	}
	got, _ = h.walk(t, "/-/api/v1/repos/acme/app/commits?path=nothing", nil)
	if len(got) != 0 {
		t.Errorf("path nothing: got %v", got)
	}
}

func TestListCommitsRefused(t *testing.T) {
	h := newHistory(t)
	for query, want := range map[string]int{
		"limit=101":                                http.StatusUnprocessableEntity,
		"ref=HEAD~1":                               http.StatusUnprocessableEntity,
		"ref=refs/heads/nothing":                   http.StatusNotFound,
		"cursor=" + h.c1:                           http.StatusUnprocessableEntity,
		"cursor=" + h.c1 + ".0":                    http.StatusUnprocessableEntity,
		"cursor=" + h.c1 + ".-1":                   http.StatusUnprocessableEntity,
		"cursor=" + h.c1 + ".x":                    http.StatusUnprocessableEntity,
		"cursor=" + h.c1[:39] + "g.1":              http.StatusUnprocessableEntity,
		"cursor=:%2Fc.1":                           http.StatusUnprocessableEntity,
		"cursor=refs/heads/main.1":                 http.StatusUnprocessableEntity,
		"cursor=" + h.c1 + ".2147483548":           http.StatusUnprocessableEntity,
		"ref=HEAD~1&cursor=" + h.c1 + ".1":         http.StatusUnprocessableEntity,
		"cursor=" + strings.Repeat("0", 40) + ".1": http.StatusNotFound,
		"path=%2Fa":                                http.StatusUnprocessableEntity,
		"path=a%2F":                                http.StatusUnprocessableEntity,
		"path=a%2F%2Fb":                            http.StatusUnprocessableEntity,
		"path=.":                                   http.StatusUnprocessableEntity,
		"path=a%2F..%2Fb":                          http.StatusUnprocessableEntity,
		"path=a%00":                                http.StatusUnprocessableEntity,
	} {
		if r := h.do("GET", "/-/api/v1/repos/acme/app/commits?"+query, "appreader", ""); r.status != want {
			t.Errorf("%s: status %d, want %d: %s", query, r.status, want, r.body)
		}
	}
	// A path with pattern characters names only itself.
	got, _ := h.walk(t, "/-/api/v1/repos/acme/app/commits?path=%2A", nil)
	if len(got) != 0 {
		t.Errorf("path *: got %v", got)
	}
	// A cursor past the end is an empty page.
	got, _ = h.walk(t, "/-/api/v1/repos/acme/app/commits?cursor="+h.m+".2147483547", nil)
	if len(got) != 0 {
		t.Errorf("cursor past the end: got %v", got)
	}
}

func TestGetCommit(t *testing.T) {
	h := newHistory(t)
	// Git accepts names that aren't UTF-8 and times after the year 9999.
	odd := h.src.git(strings.NewReader(fmt.Sprintf(
		"tree %s\nparent %s\nparent %s\nauthor n\xff <a@example.com> 300000000000 +0530\ncommitter c <c@example.com> 1700000000 -0700\n\nsubject\n\nbody \xff\n",
		h.fb, h.m, h.c1)), "hash-object", "-w", "-t", "commit", "--stdin")
	h.src.push("refs/heads/odd", odd)

	var c storageapiv1.Commit
	h.do("GET", "/-/api/v1/repos/acme/app/commits/"+odd, "appreader", "").decode(t, http.StatusOK, &c)
	a, cm := c.GetAuthor(), c.GetCommitter()
	if c.GetOid() != odd || !slices.Equal(c.GetParents(), []string{h.m, h.c1}) || c.GetMessage() != "subject\n\nbody �\n" ||
		a.GetName() != "n�" || a.GetEmail() != "a@example.com" || a.GetTime() != 300000000000 || a.GetTzOffset() != "+0530" ||
		cm.GetName() != "c" || cm.GetTime() != 1700000000 || cm.GetTzOffset() != "-0700" {
		t.Errorf("got %v", &c)
	}

	h.src.git(nil, "tag", "-a", "-m", "v1", "v1", h.c1)
	tag := h.src.git(nil, "rev-parse", "v1")
	h.src.push("refs/tags/v1", tag)
	for oid, want := range map[string]int{
		h.c1:                    http.StatusOK,
		tag:                     http.StatusNotFound,
		h.fb:                    http.StatusNotFound,
		strings.Repeat("0", 40): http.StatusNotFound,
		h.c1[:12]:               http.StatusUnprocessableEntity,
		strings.ToUpper(h.c1):   http.StatusUnprocessableEntity,
	} {
		if r := h.do("GET", "/-/api/v1/repos/acme/app/commits/"+oid, "appreader", ""); r.status != want {
			t.Errorf("%s: status %d, want %d: %s", oid, r.status, want, r.body)
		}
	}
}
