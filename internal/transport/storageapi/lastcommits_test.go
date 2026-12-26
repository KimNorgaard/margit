package storageapi_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// last reads the last commits of path at ref and returns the commit ID of
// each entry.
func (e *env) last(t *testing.T, ref, path string) (map[string]string, *storageapiv1.LastCommits) {
	t.Helper()
	if path != "" {
		path = "/" + path
	}
	var last storageapiv1.LastCommits
	e.do("GET", "/-/api/v1/repos/acme/app/last-commits"+path+"?ref="+ref, "appreader", "").decode(t, http.StatusOK, &last)
	commits := map[string]bool{}
	for _, c := range last.Commits {
		if commits[c.Oid] {
			t.Errorf("commit %s is listed twice", c.Oid)
		}
		commits[c.Oid] = true
	}
	got := map[string]string{}
	for _, entry := range last.Entries {
		if !commits[entry.CommitOid] {
			t.Errorf("the commit of %q isn't listed", entry.Name)
		}
		got[string(entry.NameRaw)] = entry.CommitOid
	}
	return got, &last
}

// TestLastCommits compares each entry with git log, over a merge, a rename, a
// mode change, a submodule and names that look like patterns and options.
func TestLastCommits(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	src := e.source(e.repo("acme", "app", false))
	one, two := src.blob("1"), src.blob("2")
	file := func(oid, name string) string { return "100644 blob " + oid + "\t" + name }
	dir := func(name string, entries ...string) string {
		return "040000 tree " + src.tree(entries...) + "\t" + name
	}
	odd := "a\xffb c\n%"

	c1 := src.commit(src.tree(file(one, "a"), file(one, "dd"), file(one, "old"), file(one, odd), dir("d", file(one, "*"), file(one, "f"), dir("sub", file(one, "x")))))
	c2 := src.commit(src.tree(file(two, "a"), file(one, "dd"), file(one, "new"), file(one, odd), dir("d", file(one, "*"), file(one, "f"), dir("sub", file(one, "x")))), c1)
	side := src.commit(src.tree(file(one, "a"), file(one, "dd"), file(one, "old"), file(one, odd), dir("d", file(one, "*"), file(one, "f"), dir("sub", file(two, "x")))), c1)
	merge := src.commit(src.tree(file(two, "a"), file(one, "dd"), file(one, "new"), file(one, odd), dir("d", file(one, "*"), file(one, "f"), dir("sub", file(two, "x")))), c2, side)
	head := src.commit(src.tree(file(two, "a"), "100755 blob "+one+"\tdd", file(one, "new"), file(one, odd), "160000 commit "+sub+"\tmod", dir("-d", file(one, "f")),
		dir("d", file(one, "*"), file(two, "f"), dir("sub", file(two, "x")))), merge)
	src.push("refs/heads/main", head)
	src.push("refs/heads/side", side)

	for _, tt := range []struct{ ref, commit, path string }{
		{"", head, ""},
		{"refs/heads/main", head, "d"},
		{"", head, "d/sub"},
		{"", head, "-d"},
		{"refs/heads/side", side, ""},
		{"refs/heads/side", side, "d"},
		{c1, c1, ""},
		{merge, merge, "d"},
	} {
		got, last := e.last(t, tt.ref, tt.path)
		tree := src.git(nil, "rev-parse", tt.commit+":"+tt.path)
		if last.Oid != tree || last.Truncated {
			t.Errorf("%q at %q: tree %s, truncated %v, want %s in full", tt.path, tt.ref, last.Oid, last.Truncated, tree)
		}
		names := strings.Split(strings.TrimSuffix(src.git(nil, "ls-tree", "-z", "--name-only", tree), "\x00"), "\x00")
		if len(got) != len(names) {
			t.Errorf("%q at %q: got %d entries, want %q", tt.path, tt.ref, len(got), names)
		}
		for _, name := range names {
			full := strings.TrimPrefix(tt.path+"/"+name, "/")
			if want := src.git(nil, "--literal-pathspecs", "log", "-1", "--format=%H", tt.commit, "--", full); got[name] != want {
				t.Errorf("%q at %q: commit %s, want %s", full, tt.ref, got[name], want)
			}
		}
	}

	// After a force push that drops the last commit, main shows the older ones. The
	// merge took d from side, so side is its last commit.
	src.push("refs/heads/main", merge)
	if got, _ := e.last(t, "", ""); got["d"] != side || got["dd"] != c1 || got["mod"] != "" {
		t.Errorf("after the force push: got %q", got)
	}

	// Two entries of one commit list it once, with its message.
	got, last := e.last(t, c1, "d")
	if len(got) != 3 || len(last.Commits) != 1 || last.Commits[0].Message != "c\n" {
		t.Errorf("got %v, want 3 entries of one commit", last)
	}
}

func TestLastCommitsRefused(t *testing.T) {
	b := newBrowseEnv(t)
	for path, want := range map[string]int{
		"/last-commits/README.md":              http.StatusNotFound,
		"/last-commits/sub":                    http.StatusNotFound,
		"/last-commits/nothing":                http.StatusNotFound,
		"/last-commits/docs/":                  http.StatusNotFound,
		"/last-commits/do%00cs":                http.StatusNotFound,
		"/last-commits/d%2A":                   http.StatusNotFound,
		"/last-commits?ref=refs/heads/nothing": http.StatusNotFound,
		"/last-commits?ref=main":               http.StatusUnprocessableEntity,
		"/last-commits?ref=HEAD~1":             http.StatusUnprocessableEntity,
		"/last-commits?ref=--all":              http.StatusUnprocessableEntity,
	} {
		if r := b.do("GET", "/-/api/v1/repos/acme/app"+path, "appreader", ""); r.status != want {
			t.Errorf("%s: status %d, want %d", path, r.status, want)
		}
	}
	defer storageapi.SetGitTimeout(time.Nanosecond)()
	if r := b.do("GET", "/-/api/v1/repos/acme/app/last-commits", "appreader", ""); r.status != http.StatusServiceUnavailable {
		t.Errorf("past the time limit: status %d, want 503", r.status)
	}
}

// Commit messages past the bound leave out their entries, not the response.
func TestLastCommitsBytes(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	src := e.source(e.repo("acme", "app", false))
	blob := src.blob("x")
	files := make([]string, 0, 3)
	head := ""
	for _, name := range []string{"a", "b", "c"} {
		files = append(files, "100644 blob "+blob+"\t"+name)
		if head == "" {
			head = src.commitMessage(src.tree(files...), 3<<20)
		} else {
			head = src.commitMessage(src.tree(files...), 3<<20, head)
		}
	}
	src.push("refs/heads/main", head)
	got, last := e.last(t, "", "")
	if len(got) != 2 || got["c"] != head || got["b"] == "" || !last.Truncated {
		t.Errorf("got %q, truncated %v, want c and b only", got, last.Truncated)
	}
}

// git last-modified aborts on some of these histories, because their commit
// dates aren't strictly increasing. Each entry must still match git log.
func TestLastCommitsSkewedDates(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	src := e.source(e.repo("acme", "app", false))
	one, two := src.blob("1"), src.blob("2")
	tree := func(a, p string) string {
		return src.tree("040000 tree " + src.tree("100644 blob "+a+"\ta", "100644 blob "+p+"\tp", "100644 blob "+one+"\tz") + "\td")
	}
	commit := func(date, tree string, parents ...string) string {
		t.Setenv("GIT_COMMITTER_DATE", date)
		return src.commit(tree, parents...)
	}
	root := commit("1000000500 +0000", tree(one, one))
	early := commit("1000000100 +0000", tree(two, one), root)
	late := commit("1000000900 +0000", tree(one, two), root)
	merge := commit("1000001000 +0000", tree(two, one), late, early)
	src.push("refs/heads/main", merge)
	got, last := e.last(t, "", "d")
	if len(got) != 3 || got["a"] != early || got["p"] != root || got["z"] != root || last.Truncated {
		t.Errorf("got %q, truncated %v, want a of %s, p and z of %s", got, last.Truncated, early, root)
	}

	// Without time to look for the missing entries, the response says so. Some
	// git versions print a and z before they abort, and others print nothing.
	defer storageapi.SetMissingTime(-1)()
	got, last = e.last(t, "", "d")
	if len(got) == 3 || got["p"] != "" || !last.Truncated {
		t.Errorf("without time: got %q, truncated %v, want p missing and truncated", got, last.Truncated)
	}
}
