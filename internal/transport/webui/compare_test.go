package webui_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	diffOfRun = "diff --git a/run b/run\nindex 1..2 100644\n--- a/run\n+++ b/run\n@@ -1 +1 @@\n-a\n+b\n"
	comparing = "/acme/app/compare?base=main&head=v1"
)

// comparableStorage has two commits on the tag v1 that main doesn't have.
func comparableStorage() *storage {
	s := newStorage()
	s.comparisons = map[string]storageapiv1.Comparison{mainRef + " refs/tags/v1": {
		BaseOid: oid(1), HeadOid: oid(5), MergeBase: oid(2), AheadBy: 2, BehindBy: 1,
		Commits: []storageapiv1.Commit{commit(5, "<b>five"), commit(4, "four")}, Files: []storageapiv1.FileChange{},
	}}
	s.patches[oid(2)+" "+oid(5)] = diffOfRun
	return s
}

func TestCompare(t *testing.T) {
	h := start(t, comparableStorage())
	_, body := get(t, h, comparing)
	contains(t, body, "<title>Compare · acme/app",
		`<bdi>v1</bdi> at <a href="/acme/app/commit/`+oid(5)+`">`, `is 2 commits ahead of and 1 commit behind <bdi>main</bdi> at <a href="/acme/app/commit/`+oid(1)+`">`,
		`Merge base <a href="/acme/app/commit/`+oid(2)+`">`, "<bdi>&lt;b&gt;five</bdi>", "<bdi>four</bdi>",
		`<a href="/acme/app/compare?base=v1&amp;head=main">Swap</a>`, `name="base" value="main"`, `name="head" value="v1"`,
		`<option value="feature/x"></option>`, `<option value="v1"></option>`,
		`<details class="file"`, `<a href="/acme/app/blob/run?ref=`+oid(5)+`">View file</a>`,

		// The links to other views of the diff keep both sides.
		`<a href="/acme/app/compare?base=main&amp;diff=split&amp;head=v1">Split</a>`)

	// Full names mean the same.
	_, full := get(t, h, "/acme/app/compare?base=refs/heads/main&head=refs/tags/v1")
	contains(t, full, `name="base" value="main"`, `name="head" value="v1"`, "is 2 commits ahead of")

	// Without a second side there is only the form, with the default branch.
	_, form := get(t, h, "/acme/app/compare")
	contains(t, form, `name="base" value="main"`, `name="head" value=""`, "Enter branches, tags or full commit IDs")
	if strings.Contains(form, "Swap") || strings.Contains(form, `role="alert"`) {
		t.Errorf("the empty form has a result:\n%s", form)
	}

	_, tags := get(t, h, "/acme/app/tags/?ref=refs/tags/v1")
	contains(t, tags, `<a href="/acme/app/compare?base=refs%2Fheads%2Fmain&amp;head=refs%2Ftags%2Fv1">Compare</a>`)
	_, branches := get(t, h, "/acme/app/branches/")
	contains(t, branches, `<a href="/acme/app/compare">Compare</a>`)
}

// A branch goes before a tag with the same name, whose full name the form then keeps.
func TestCompareSameName(t *testing.T) {
	s := comparableStorage()
	s.refs["acme/app"] = []string{mainRef, "refs/heads/v1", "refs/tags/v1", "refs/tags/v10"}
	branch := s.comparisons[mainRef+" refs/tags/v1"]
	branch.AheadBy, branch.Commits, branch.HeadOid, branch.MergeBase = 0, []storageapiv1.Commit{}, oid(1), oid(1)
	s.comparisons[mainRef+" refs/heads/v1"] = branch
	h := start(t, s)
	_, body := get(t, h, comparing)
	contains(t, body, "There is nothing to show, because <bdi>main</bdi> has every commit of <bdi>v1</bdi>.",
		`<option value="v1"></option>`, `<option value="refs/tags/v1"></option>`)
	_, body = get(t, h, "/acme/app/compare?base=main&head=refs/tags/v1")
	contains(t, body, `name="head" value="refs/tags/v1"`, "is 2 commits ahead of")
}

func TestCompareProblems(t *testing.T) {
	const missing = "There is no branch or tag named "
	for name, tt := range map[string]struct {
		change func(*storage)
		target string
		status int
		want   string
	}{
		"missing head":      {nil, "/acme/app/compare?base=main&head=<i>v", 200, missing + "&lt;i&gt;v."},
		"missing base":      {nil, "/acme/app/compare?base=nope&head=v1", 200, missing + "nope."},
		"start of a name":   {nil, "/acme/app/compare?base=main&head=feature", 200, missing + "feature."},
		"missing full name": {nil, "/acme/app/compare?base=main&head=refs/tags/v", 200, missing + "refs/tags/v."},
		"not UTF-8":         {nil, "/acme/app/compare?base=main&head=a%ff", 200, missing + "a\uFFFD."},
		"no common history": {nil, "/acme/app/compare?base=main&head=feature/x", 200, "no common history"},
		"missing commit":    {nil, "/acme/app/compare?base=main&head=" + oid(77), 200, "There is no commit with the ID " + oid(77) + "."},
		"too large":         {func(s *storage) { s.comparisons, s.patchStatus = nil, 422 }, comparing, 200, "too large to show"},
		"busy":              {func(s *storage) { s.comparisons, s.patchStatus = nil, 503 }, comparing, 503, "Storage busy"},
		"large commits": {func(s *storage) {
			c := s.comparisons[mainRef+" refs/tags/v1"]
			c.Commits, c.Truncated = []storageapiv1.Commit{}, true
			s.comparisons[mainRef+" refs/tags/v1"] = c
		}, comparing, 200, "The commits are too large to list.</p>\n<div class=\"bar tools\">"},
		"empty repository": {nil, "/acme/empty/compare?base=main&head=v1", 200, missing + "main."},
		"private":          {nil, "/acme/secret/compare?base=main&head=v1", 404, "Not found"},
		"large diff":       {func(s *storage) { s.patchStatus = 422 }, comparing, 200, "This diff is larger than"},
		"no diff":          {func(s *storage) { s.patchStatus = 503 }, comparing, 200, "The diff can&#39;t be read right now."},
		"cut": {func(s *storage) {
			c := s.comparisons[mainRef+" refs/tags/v1"]
			c.AheadBy, c.Truncated = 300, true
			s.comparisons[mainRef+" refs/tags/v1"] = c
		}, comparing, 200, "298 older commits aren't listed."},
	} {
		t.Run(name, func(t *testing.T) {
			s := comparableStorage()
			if tt.change != nil {
				tt.change(s)
			}
			w, body := get(t, start(t, s), tt.target)
			if w.Code != tt.status {
				t.Errorf("status %d, want %d", w.Code, tt.status)
			}
			contains(t, body, tt.want)
			if form := strings.Contains(body, `<form class="compare"`); form != (tt.status == http.StatusOK) {
				t.Errorf("form shown: %v", form)
			}
		})
	}
}

// The suggested names mean the refs that they come from.
func TestCompareSuggestions(t *testing.T) {
	s := newStorage()
	id := oid(9)
	s.refs["acme/app"] = []string{"refs/heads/" + id, "refs/heads/a\xff", mainRef, "refs/heads/refs/heads/x", "refs/tags/v1"}
	_, body := get(t, start(t, s), "/acme/app/compare")
	contains(t, body, `<datalist id="names"><option value="main"></option><option value="refs/heads/`+id+`"></option>`+
		`<option value="refs/heads/refs/heads/x"></option><option value="v1"></option></datalist>`)

	// Past the first page of branches there can be one with the name of the tag.
	s.refs["acme/app"] = nil
	for i := range 101 {
		s.refs["acme/app"] = append(s.refs["acme/app"], fmt.Sprintf("refs/heads/b%03d", i))
	}
	s.refs["acme/app"] = append(s.refs["acme/app"], "refs/tags/v1")
	_, body = get(t, start(t, s), "/acme/app/compare")
	contains(t, body, `<option value="b000"></option>`, `<option value="refs/tags/v1"></option>`)
}

func TestCompareCommits(t *testing.T) {
	s := comparableStorage()
	c := s.comparisons[mainRef+" refs/tags/v1"]
	c.Commits = []storageapiv1.Commit{signed(commit(5, "five"), "invalid", ""), commit(4, "four")}
	s.comparisons[oid(1)+" "+oid(5)] = c
	_, body := get(t, start(t, s), "/acme/app/compare?base="+oid(1)+"&head="+oid(5))
	contains(t, body, "is 2 commits ahead of")
	if got := labels(t, body); got != "Unverified" {
		t.Errorf("labels %q", got)
	}
}
