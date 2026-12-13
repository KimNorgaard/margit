package storageapi_test

import (
	"bytes"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/wal"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/margit/storageapi/v1"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// pushRefs adds refs at made-up commits to the manifest, as a push would.
func pushRefs(t *testing.T, e *env, repoID string, refs ...string) {
	t.Helper()
	snap, err := manifest.Read(t.Context(), e.s, repoID)
	if err != nil {
		t.Fatal(err)
	}
	updates := make([]*margitv1.RefUpdate, 0, len(refs))
	for i, ref := range refs {
		updates = append(updates, &margitv1.RefUpdate{Ref: []byte(ref), NewOid: strings.Repeat(string(rune('a'+i)), 40)})
	}
	if _, err := e.w.Push(t.Context(), wal.Actor{}, repoID, snap, updates, nil); err != nil {
		t.Fatal(err)
	}
}

func TestListRefs(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	id := e.repo("acme", "app", false)
	// \xff isn't UTF-8, and it sorts last.
	pushRefs(t, e, id, "refs/heads/a", "refs/heads/b", "refs/heads/c\xff", "refs/tags/v1")

	var names []string
	var raw [][]byte
	var sizes []int
	path := "/-/api/v1/repos/acme/app/refs?prefix=refs/heads/&limit=2"
	for path != "" {
		if len(sizes) == 3 {
			t.Fatal("too many pages")
		}
		r := e.do("GET", path, "appreader", "")
		var list storageapiv1.RefList
		r.decode(t, http.StatusOK, &list)
		sizes = append(sizes, len(list.GetRefs()))
		for _, ref := range list.GetRefs() {
			names = append(names, ref.GetName())
			raw = append(raw, ref.GetNameRaw())
		}
		path = nextLink(t, r)
	}
	if got := strings.Join(names, " "); got != "refs/heads/a refs/heads/b refs/heads/c�" {
		t.Errorf("names = %q", got)
	}
	if !slices.Equal(sizes, []int{2, 1}) {
		t.Errorf("page sizes %v, want [2 1]", sizes)
	}
	if !bytes.Equal(raw[2], []byte("refs/heads/c\xff")) {
		t.Errorf("name_raw = %q, want the exact bytes", raw[2])
	}
}

// nextLink returns the path of r's next page, or "" on the last page.
func nextLink(t *testing.T, r response) string {
	t.Helper()
	l := r.header.Get("Link")
	if l == "" {
		return ""
	}
	p, ok := strings.CutPrefix(l, "<")
	p, rest, ok2 := strings.Cut(p, ">")
	if !ok || !ok2 || rest != `; rel="next"` {
		t.Fatalf("Link = %q", l)
	}
	return p
}

func TestGetRef(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	id := e.repo("acme", "app", false)
	pushRefs(t, e, id, "refs/heads/feature/x", "refs/heads/m\xff")

	var ref storageapiv1.Ref
	e.do("GET", "/-/api/v1/repos/acme/app/refs/heads/feature/x", "appreader", "").decode(t, http.StatusOK, &ref)
	if ref.GetName() != "refs/heads/feature/x" || ref.GetOid() != strings.Repeat("a", 40) {
		t.Errorf("got %v", &ref)
	}
	// A client addresses a name that isn't UTF-8 by its percent-encoded bytes.
	e.do("GET", "/-/api/v1/repos/acme/app/refs/heads/m%FF", "appreader", "").decode(t, http.StatusOK, &ref)
	if !bytes.Equal(ref.GetNameRaw(), []byte("refs/heads/m\xff")) {
		t.Errorf("got %v", &ref)
	}
	for path, want := range map[string]int{
		"/-/api/v1/repos/acme/app/refs/heads/feature": http.StatusNotFound,
		"/-/api/v1/repos/acme/app/refs/heads/main":    http.StatusNotFound,
		"/-/api/v1/repos/acme/app/refs/heads/../x":    http.StatusNotFound,
		"/-/api/v1/repos/acme/ghost/refs/heads/x":     http.StatusNotFound,
	} {
		if r := e.do("GET", path, "reader", ""); r.status != want {
			t.Errorf("%s: status %d, want %d", path, r.status, want)
		}
	}
	if r := e.do("GET", "/-/api/v1/repos/acme/app/refs/heads/feature/x", "", ""); r.status != http.StatusUnauthorized {
		t.Errorf("anonymous on a private repository: status %d, want 401", r.status)
	}
}

func TestListRefsLimit(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	e.repo("acme", "app", true)
	for query, want := range map[string]int{
		"limit=0":     http.StatusUnprocessableEntity,
		"limit=0%ZZ":  http.StatusBadRequest,
		"limit=0;x=1": http.StatusBadRequest,
	} {
		if r := e.do("GET", "/-/api/v1/repos/acme/app/refs?"+query, "", ""); r.status != want {
			t.Errorf("%s: status %d, want %d", query, r.status, want)
		}
	}
	var list storageapiv1.RefList
	e.do("GET", "/-/api/v1/repos/acme/app/refs", "", "").decode(t, http.StatusOK, &list)
	if len(list.GetRefs()) != 0 {
		t.Errorf("an empty repository has refs %v", list.GetRefs())
	}
}
