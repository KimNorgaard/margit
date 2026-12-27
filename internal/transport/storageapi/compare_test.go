package storageapi_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// comparison is acme/app where head is two commits past the merge base mb,
// and base one, with a file added, a binary file changed, a file deleted, a
// line added and a file renamed between mb and head.
type comparison struct {
	*env
	src            *source
	mb, b1, h1, h2 string
}

func newComparison(t *testing.T) *comparison {
	t.Helper()
	e := newEnv(t, builtin.New())
	e.org("acme")
	src := e.source(e.repo("acme", "app", false))
	c := &comparison{env: e, src: src}
	var lines strings.Builder
	for i := range 50 {
		fmt.Fprintf(&lines, "line %d\n", i)
	}
	old, mod := src.blob(lines.String()), src.blob("x\n")
	c.mb = src.commit(src.tree(
		"100644 blob "+old+"\told",
		"100644 blob "+src.blob("a\x00b")+"\tbin",
		"100644 blob "+mod+"\tmod",
		"100644 blob "+src.blob("gone\n")+"\tdel",
	))
	c.b1 = src.commit(src.tree("100644 blob "+mod+"\tmod", "100644 blob "+src.blob("b\n")+"\tbase-only"), c.mb)
	c.h1 = src.commit(src.tree("100644 blob "+mod+"\tmod"), c.mb)
	c.h2 = src.commit(src.tree(
		"100644 blob "+old+"\tnew",
		"100644 blob "+src.blob("c\x00d")+"\tbin",
		"100644 blob "+src.blob("x\ny\n")+"\tmod",
		"100644 blob "+src.blob("n\n")+"\tadded",
	), c.h1)
	src.push("refs/heads/main", c.b1)
	src.push("refs/heads/topic", c.h2)
	return c
}

func TestCompare(t *testing.T) {
	c := newComparison(t)
	var cmp storageapiv1.Comparison
	c.do("GET", "/-/api/v1/repos/acme/app/compare?base=refs/heads/main&head=refs/heads/topic", "appreader", "").decode(t, http.StatusOK, &cmp)
	if cmp.MergeBase != c.mb || cmp.AheadBy != 2 || cmp.BehindBy != 1 || cmp.Truncated {
		t.Errorf("got merge base %s, ahead %d, behind %d, truncated %v", cmp.MergeBase, cmp.AheadBy, cmp.BehindBy, cmp.Truncated)
	}
	commits := make([]string, 0, len(cmp.Commits))
	for _, cm := range cmp.Commits {
		commits = append(commits, cm.Oid)
	}
	if !slices.Equal(commits, []string{c.h2, c.h1}) {
		t.Errorf("commits %v, want [%s %s]", commits, c.h2, c.h1)
	}
	files := make([]string, 0, len(cmp.Files))
	for _, f := range cmp.Files {
		files = append(files, fmt.Sprintf("%s %s<%s %d %d", f.Status, f.Path, f.OldPath, f.Additions, f.Deletions))
	}
	want := []string{"added added< 1 0", "modified bin< -1 -1", "deleted del< 0 1", "modified mod< 1 0", "renamed new<old 0 0"}
	if !slices.Equal(files, want) {
		t.Errorf("files\n%q\nwant\n%q", files, want)
	}

	// An absent base is the default branch.
	c.do("GET", "/-/api/v1/repos/acme/app/compare?head="+c.h2, "appreader", "").decode(t, http.StatusOK, &cmp)
	if cmp.MergeBase != c.mb || cmp.BehindBy != 1 {
		t.Errorf("absent base: merge base %s, behind %d", cmp.MergeBase, cmp.BehindBy)
	}
}

func TestCompareTips(t *testing.T) {
	c := newComparison(t)
	c.src.git(nil, "tag", "-a", "-m", "v1", "v1", c.h2)
	tag := c.src.git(nil, "rev-parse", "v1")
	c.src.push("refs/tags/v1", tag)
	for query, want := range map[string][2]string{
		"base=refs/heads/main&head=refs/heads/topic": {c.b1, c.h2},
		"head=refs/heads/topic":                      {c.b1, c.h2},
		"base=" + c.b1 + "&head=" + c.h2:             {c.b1, c.h2},
		"base=refs/heads/main&head=refs/tags/v1":     {c.b1, c.h2},
		"base=refs/heads/main&head=" + tag:           {c.b1, c.h2},

		// A literal stays that commit, although main and topic are past it.
		"base=" + c.mb + "&head=" + c.h1: {c.mb, c.h1},
	} {
		var cmp storageapiv1.Comparison
		c.do("GET", "/-/api/v1/repos/acme/app/compare?"+query, "appreader", "").decode(t, http.StatusOK, &cmp)
		if got := [2]string{cmp.BaseOid, cmp.HeadOid}; got != want || cmp.MergeBase != c.mb {
			t.Errorf("%s: tips %v, merge base %s, want %v and %s", query, got, cmp.MergeBase, want, c.mb)
		}
	}
}

func TestComparePatch(t *testing.T) {
	c := newComparison(t)
	req := "/-/api/v1/repos/acme/app/compare?base=refs/heads/main&head=refs/heads/topic"
	r := c.get(t, req, "text/html, text/plain;q=0.9")
	if r.status != http.StatusOK || r.header.Get("Content-Type") != "text/plain; charset=utf-8" ||
		!strings.Contains(string(r.body), "rename from old\nrename to new\n") || !strings.Contains(string(r.body), "\n+y\n") {
		t.Errorf("status %d, headers %v, body\n%s", r.status, r.header, r.body)
	}
	if want := c.src.git(nil, "diff", "--find-renames", c.mb, c.h2); strings.TrimSpace(string(r.body)) != want {
		t.Errorf("patch differs from git diff")
	}
	c.wantPatchCommits(t, r, c.mb, c.h2)

	// The ID of a tag is not that of the commit the patch ends at.
	c.src.git(nil, "tag", "-a", "-m", "v1", "v1", c.h2)
	tag := c.src.git(nil, "rev-parse", "v1")
	c.src.push("refs/tags/v1", tag)
	c.wantPatchCommits(t, c.get(t, "/-/api/v1/repos/acme/app/compare?base="+c.mb+"&head="+tag, "text/plain"), c.mb, c.h2)

	// A second Accept header counts as much as the first.
	two, err := http.NewRequestWithContext(t.Context(), "GET", c.srv.URL+req, nil)
	if err != nil {
		t.Fatal(err)
	}
	two.Header.Set("Authorization", "Bearer appreader")
	two.Header["Accept"] = []string{"application/json", "text/plain"}
	if r := c.send(two); r.header.Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Errorf("two Accept headers: Content-Type %q, want the patch", r.header.Get("Content-Type"))
	}
	for _, accept := range []string{"application/json, text/plain;q=0", "text/plainx", ""} {
		if r := c.get(t, req, accept); r.header.Get("Content-Type") != "application/json" {
			t.Errorf("Accept %q: Content-Type %q, want JSON", accept, r.header.Get("Content-Type"))
		} else {
			c.wantPatchCommits(t, r)
		}
	}

	big := c.src.blob(strings.Repeat("0123456789abcdef\n", 11<<20/17))
	c.src.push("refs/heads/big", c.src.commit(c.src.tree("100644 blob "+big+"\tbig", "100644 blob "+c.src.blob("b\n")+"\tbase-only", "100644 blob "+c.src.blob("x\n")+"\tmod"), c.b1))
	if r := c.get(t, "/-/api/v1/repos/acme/app/compare?head=refs/heads/big", "text/plain"); r.status != http.StatusUnprocessableEntity {
		t.Errorf("patch over 10 MiB: status %d, want 422", r.status)
	} else {
		c.wantPatchCommits(t, r)
	}
	// JSON has no such bound.
	var cmp storageapiv1.Comparison
	c.do("GET", "/-/api/v1/repos/acme/app/compare?head=refs/heads/big", "appreader", "").decode(t, http.StatusOK, &cmp)
	if len(cmp.Files) != 1 || cmp.Files[0].Additions != 11<<20/17 {
		t.Errorf("files %v", cmp.Files)
	}
}

// wantPatchCommits checks that r names want, the merge base and the head of a patch,
// or neither if want is empty.
func (c *comparison) wantPatchCommits(t *testing.T, r response, want ...string) {
	t.Helper()
	for i, name := range []string{"Margit-Merge-Base", "Margit-Head-Oid"} {
		var one []string
		if len(want) > 0 {
			one = want[i : i+1]
		}
		if got := r.header.Values(name); !slices.Equal(got, one) {
			t.Errorf("status %d: %s %q, want %q", r.status, name, got, one)
		}
	}
}

// get sends a GET as appreader with an Accept header.
func (c *comparison) get(t *testing.T, path, accept string) response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), "GET", c.srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer appreader")
	req.Header.Set("Accept", accept)
	return c.send(req)
}

func TestCompareTruncated(t *testing.T) {
	c := newComparison(t)
	blob := c.src.blob("x")
	entries := make([]string, 301)
	for i := range entries {
		entries[i] = fmt.Sprintf("100644 blob %s\tf%03d", blob, i)
	}
	// 300 files fit: 299 added and base-only, which sorts first, deleted,
	// with mod unchanged.
	fit := c.src.tree(append(entries[:299:299], "100644 blob "+c.src.blob("x\n")+"\tmod")...)
	head := c.b1
	for range 250 {
		head = c.src.commit(fit, head)
	}
	c.src.push("refs/heads/fit", head)
	var cmp storageapiv1.Comparison
	c.do("GET", "/-/api/v1/repos/acme/app/compare?head=refs/heads/fit", "appreader", "").decode(t, http.StatusOK, &cmp)
	if len(cmp.Commits) != 250 || len(cmp.Files) != 300 || cmp.Truncated {
		t.Errorf("%d commits, %d files, truncated %v, want 250, 300 and false", len(cmp.Commits), len(cmp.Files), cmp.Truncated)
	}

	c.src.push("refs/heads/commits", c.src.commit(fit, head))
	c.do("GET", "/-/api/v1/repos/acme/app/compare?head=refs/heads/commits", "appreader", "").decode(t, http.StatusOK, &cmp)
	if len(cmp.Commits) != 250 || cmp.AheadBy != 251 || !cmp.Truncated || cmp.Commits[0].Oid == head {
		t.Errorf("%d commits, ahead %d, truncated %v, want 250 of 251 newest first", len(cmp.Commits), cmp.AheadBy, cmp.Truncated)
	}

	c.src.push("refs/heads/files", c.src.commit(c.src.tree(entries...), c.b1))
	c.do("GET", "/-/api/v1/repos/acme/app/compare?head=refs/heads/files", "appreader", "").decode(t, http.StatusOK, &cmp)
	if len(cmp.Files) != 300 || !cmp.Truncated || cmp.Files[299].Path != "f298" {
		t.Errorf("%d files, truncated %v, want 300 of 302", len(cmp.Files), cmp.Truncated)
	}
}

func TestCompareRefused(t *testing.T) {
	c := newComparison(t)
	orphan := c.src.commit(c.src.tree("100644 blob " + c.src.blob("o") + "\to"))
	c.src.push("refs/heads/orphan", orphan)
	for query, want := range map[string]int{
		"base=refs/heads/main&head=refs/heads/orphan": http.StatusNotFound,
		"head=refs/heads/nothing":                     http.StatusNotFound,
		"base=refs/heads/nothing&head=" + c.h2:        http.StatusNotFound,
		"head=HEAD":                                   http.StatusUnprocessableEntity,
		"base=main~1&head=" + c.h2:                    http.StatusUnprocessableEntity,
		"head=-x":                                     http.StatusUnprocessableEntity,
		"base=-x&head=" + c.h2:                        http.StatusUnprocessableEntity,
		"head=--output%3Dx":                           http.StatusUnprocessableEntity,
	} {
		if r := c.do("GET", "/-/api/v1/repos/acme/app/compare?"+query, "appreader", ""); r.status != want {
			t.Errorf("%s: status %d, want %d: %s", query, r.status, want, r.body)
		}
	}
}

// A sandbox that can't start git is a server error. Status 1 from git itself
// means that a commit or a merge base doesn't exist.
func TestCompareSandboxFails(t *testing.T) {
	for _, arg := range []string{"rev-parse", "merge-base"} {
		g := newGitEnv(t, func(c *storageapi.Config) { c.Git = gitexectest.FailLaunch(t, arg) })
		base := g.src.commit(g.src.tree("100644 blob " + g.src.blob("a") + "\ta"))
		g.src.push("refs/heads/main", base)
		if r := g.do("GET", "/-/api/v1/repos/acme/app/compare?base="+base+"&head="+base, "appreader", ""); r.status != http.StatusInternalServerError {
			t.Errorf("%s: status %d, want 500: %s", arg, r.status, r.body)
		}
	}
}
