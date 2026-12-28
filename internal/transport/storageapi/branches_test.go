package storageapi_test

import (
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/authz/builtin"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const branchesPath = "/-/api/v1/repos/acme/app/branches"

func TestListBranches(t *testing.T) {
	b := newBrowseEnv(t)
	tree := b.src.tree("100644 blob " + b.src.blob("x") + "\tx")
	one, two := b.src.commit(tree, b.main), b.src.commit(tree)
	for name, oid := range map[string]string{"refs/heads/a": one, "refs/heads/b\xff": two, "refs/heads/c": one, "refs/tags/v1": two} {
		b.src.push(name, oid)
	}

	// Only the branches are listed, and each page has each of its commits once.
	want := map[string]string{"refs/heads/a": one, "refs/heads/b\xff": two, "refs/heads/c": one, "refs/heads/main": b.main}
	got := map[string]string{}
	pages := 0
	for path := branchesPath + "?limit=3"; path != ""; pages++ {
		var l storageapiv1.BranchList
		r := b.do("GET", path, "appreader", "")
		r.decode(t, http.StatusOK, &l)
		tips, commits := make([]string, 0, 3), make([]string, 0, 3)
		for _, ref := range l.Branches {
			got[string(ref.NameRaw)] = ref.Oid
			if ref.Name != strings.ToValidUTF8(string(ref.NameRaw), "\uFFFD") {
				t.Errorf("name %q of %q", ref.Name, ref.NameRaw)
			}
			tips = append(tips, ref.Oid)
		}
		for _, c := range l.Commits {
			commits = append(commits, c.Oid)
			if c.Author.Name != "t" || c.Message == "" {
				t.Errorf("commit %+v", c)
			}
		}
		slices.Sort(tips)
		slices.Sort(commits)
		if !slices.Equal(slices.Compact(tips), commits) {
			t.Errorf("page %d: commits %v, tips %v", pages, commits, tips)
		}
		path = nextLink(t, r)
	}
	if !maps.Equal(got, want) || pages != 2 {
		t.Errorf("got %q in %d pages, want %q in 2", got, pages, want)
	}

	for query, n := range map[string]int{"?prefix=refs/heads/m": 1, "?prefix=refs/": 4, "?prefix=refs/tags/": 0, "?prefix=main": 0} {
		var l storageapiv1.BranchList
		r := b.do("GET", branchesPath+query, "appreader", "")
		if r.decode(t, http.StatusOK, &l); len(l.Branches) != n || l.Branches == nil || l.Commits == nil {
			t.Errorf("%s: %d branches, want %d: %s", query, len(l.Branches), n, r.body)
		}
	}
	if r := b.do("GET", branchesPath+"?limit=0", "appreader", ""); r.status != http.StatusUnprocessableEntity {
		t.Errorf("limit 0: status %d", r.status)
	}
	if r := b.do("GET", branchesPath, "", ""); r.status == http.StatusOK {
		t.Error("an anonymous caller reads a private repository")
	}
}

// Commit messages past the bound leave out their commits, and the branches stay.
func TestListBranchesBytes(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	src := e.source(e.repo("acme", "app", false))
	tree := src.tree("100644 blob " + src.blob("x") + "\tx")
	head := ""
	for _, name := range []string{"a", "b", "c"} {
		if head == "" {
			head = src.commitMessage(tree, 3<<20)
		} else {
			head = src.commitMessage(tree, 3<<20, head)
		}
		src.push("refs/heads/"+name, head)
	}
	var l storageapiv1.BranchList
	e.do("GET", branchesPath, "appreader", "").decode(t, http.StatusOK, &l)
	if len(l.Branches) != 3 || len(l.Commits) != 2 || l.Commits[0].Oid != l.Branches[0].Oid || l.Commits[1].Oid != l.Branches[1].Oid {
		t.Errorf("%d branches and %d commits, want 3 and the first 2", len(l.Branches), len(l.Commits))
	}
}
