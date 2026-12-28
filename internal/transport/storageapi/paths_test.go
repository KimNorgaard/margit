package storageapi_test

import (
	"bytes"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/authz/builtin"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const pathsPath = "/-/api/v1/repos/acme/app/paths"

func TestListPaths(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	src := e.source(e.repo("acme", "app", false))
	blob := src.blob("x")
	old := src.commit(src.tree("100644 blob " + blob + "\told"))
	sub := src.tree("100644 blob "+blob+"\tz", "120000 blob "+blob+"\tlink", "100644 blob "+blob+"\tb\xff\n\"")
	head := src.commit(src.tree("040000 tree "+sub+"\tdir", "100755 blob "+blob+"\trun", "160000 commit "+old+"\tmodule"), old)
	src.push("refs/heads/main", head)
	src.push("refs/tags/v1", old)

	all := []string{"dir/b\xff\n\"", "dir/link", "dir/z", "run"}
	for query, want := range map[string][]string{
		"": all, "?ref=refs/heads/main": all, "?ref=" + head: all, "?ref=refs/tags/v1": {"old"}, "?ref=" + old: {"old"},
	} {
		var list storageapiv1.PathList
		e.do("GET", pathsPath+query, "appreader", "").decode(t, http.StatusOK, &list)
		got := make([]string, len(list.PathsRaw))
		for i, p := range list.PathsRaw {
			got[i] = string(p)
		}
		if !slices.Equal(got, want) || list.Truncated {
			t.Errorf("%q: got %q, truncated %v, want %q", query, got, list.Truncated, want)
		}
	}
	for query, want := range map[string]int{"?ref=refs/heads/nope": http.StatusNotFound, "?ref=main": http.StatusUnprocessableEntity} {
		if r := e.do("GET", pathsPath+query, "appreader", ""); r.status != want {
			t.Errorf("%q: status %d, want %d", query, r.status, want)
		}
	}
	if r := e.do("GET", pathsPath, "", ""); r.status != http.StatusUnauthorized {
		t.Errorf("anonymous: status %d", r.status)
	}
}

// A list ends at the bound on paths or on their bytes, whichever comes first.
func TestListPathsBounds(t *testing.T) {
	for _, tc := range []struct{ files, pad, want int }{
		{100000, 0, 100000},
		{100001, 0, 100000},
		{3000, 4000, (8 << 20) / 4006},
	} {
		e := newEnv(t, builtin.New())
		e.org("acme")
		src := e.source(e.repo("acme", "app", false))
		blob := src.blob("x")
		lines := make([]string, tc.files)
		for i := range lines {
			lines[i] = fmt.Sprintf("100644 blob %s\t%06d%s", blob, i, strings.Repeat("n", tc.pad))
		}
		src.push("refs/heads/main", src.commit(src.tree(lines...)))
		var list storageapiv1.PathList
		e.do("GET", pathsPath, "appreader", "").decode(t, http.StatusOK, &list)
		if len(list.PathsRaw) != tc.want || list.Truncated != (tc.want < tc.files) {
			t.Fatalf("%d files: %d paths, truncated %v, want %d", tc.files, len(list.PathsRaw), list.Truncated, tc.want)
		}
		if last := list.PathsRaw[tc.want-1]; len(last) != 6+tc.pad || !bytes.HasPrefix(last, fmt.Appendf(nil, "%06d", tc.want-1)) {
			t.Errorf("%d files: the last path is cut or out of order: %d bytes", tc.files, len(last))
		}
	}
}
