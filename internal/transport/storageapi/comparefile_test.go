package storageapi_test

import (
	"bytes"
	"fmt"
	"net/http"
	neturl "net/url"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
)

const filePatchPath = "/-/api/v1/repos/acme/app/compare/file?"

// fileQuery encodes a file patch request. An empty oldPath is left out.
func fileQuery(base, head, path, oldPath string) string {
	q := neturl.Values{"base": {base}, "head": {head}, "path": {path}}
	if oldPath != "" {
		q.Set("old_path", oldPath)
	}
	return q.Encode()
}

// newFilePatch pushes two commits of acme/app, the second a child of the
// first, with the entries given.
func newFilePatch(t *testing.T, before, after func(s *source) []string) (src *source, base, head string) {
	t.Helper()
	e := newEnv(t, builtin.New())
	e.org("acme")
	src = e.source(e.repo("acme", "app", false))
	base = src.commit(src.tree(before(src)...))
	head = src.commit(src.tree(after(src)...), base)
	src.push("refs/heads/main", head)
	return src, base, head
}

// TestCompareFile asks for each change of a comparison. Joined in path order,
// the file patches must be the full patch, which the existing route returns.
func TestCompareFile(t *testing.T) {
	c := newComparison(t)
	var joined []byte
	for _, f := range [][2]string{{"added"}, {"bin"}, {"del"}, {"mod"}, {"new", "old"}} {
		r := c.get(t, filePatchPath+fileQuery(c.b1, c.h2, f[0], f[1]), "text/plain")
		if r.status != http.StatusOK || r.header.Get("Content-Type") != "text/plain; charset=utf-8" ||
			r.header.Get("X-Content-Type-Options") != "nosniff" || r.header.Get("Content-Security-Policy") != "sandbox" {
			t.Fatalf("%q: status %d, headers %v: %s", f, r.status, r.header, r.body)
		}
		c.wantPatchCommits(t, r, c.mb, c.h2)
		if n := bytes.Count(r.body, []byte("diff --git ")); n != 1 {
			t.Errorf("%q: %d files in the patch, want 1:\n%s", f, n, r.body)
		}
		joined = append(joined, r.body...)
	}
	full := c.get(t, "/-/api/v1/repos/acme/app/compare?base="+c.b1+"&head="+c.h2, "text/plain")
	if full.status != http.StatusOK || !bytes.Equal(joined, full.body) {
		t.Errorf("file patches\n%s\nfull patch, status %d\n%s", joined, full.status, full.body)
	}
	if !bytes.Contains(joined, []byte("Binary files a/bin and b/bin differ")) {
		t.Errorf("no binary notice in\n%s", joined)
	}

	// The merge base as base gives the same patch, and Accept doesn't matter.
	want := c.get(t, filePatchPath+fileQuery(c.b1, c.h2, "mod", ""), "text/plain")
	got := c.get(t, filePatchPath+fileQuery(c.mb, c.h2, "mod", ""), "application/json")
	if got.status != http.StatusOK || !bytes.Equal(got.body, want.body) {
		t.Errorf("from the merge base: status %d, body\n%s\nwant\n%s", got.status, got.body, want.body)
	}
}

// Every name is one literal file, whatever git would read into it as an
// option or a pathspec.
func TestCompareFileNames(t *testing.T) {
	names := []string{"-x", "--output=x", "*", "?", "[a]", ":x", ":(glob)**", ":!mod", "a\xffb c\n%&+#", "tab\t\"q\"\\", "é", "...", "a"}
	entries := func(content string) func(s *source) []string {
		return func(s *source) []string {
			out := make([]string, 0, len(names))
			for i, n := range names {
				out = append(out, fmt.Sprintf("100644 blob %s\t%s", s.blob(fmt.Sprintf("%s %d\n", content, i)), n))
			}
			return out
		}
	}
	src, base, head := newFilePatch(t, entries("old"), entries("new"))
	for i, n := range names {
		r := src.e.do("GET", filePatchPath+fileQuery(base, head, n, ""), "appreader", "")
		if r.status != http.StatusOK || bytes.Count(r.body, []byte("diff --git ")) != 1 ||
			!strings.Contains(string(r.body), fmt.Sprintf("\n-old %d\n+new %d\n", i, i)) {
			t.Errorf("%q: status %d, body\n%s", n, r.status, r.body)
		}
	}
}

// A renamed file with an odd name matches by its raw bytes, and only with both
// names in their places.
func TestCompareFileRename(t *testing.T) {
	const oldName, newName = "-o\xff\n", ":(top)n\xfe"
	text := strings.Repeat("line\n", 50)
	src, base, head := newFilePatch(t,
		func(s *source) []string {
			return []string{"100644 blob " + s.blob(text) + "\t" + oldName, "100644 blob " + s.blob("k\n") + "\tkept"}
		},
		func(s *source) []string {
			return []string{"100644 blob " + s.blob(text+"more\n") + "\t" + newName, "100644 blob " + s.blob("k2\n") + "\tkept"}
		})
	for _, tc := range []struct {
		path, old string
		want      int
		contains  string
	}{
		{newName, oldName, http.StatusOK, "\nrename from "},
		{oldName, newName, http.StatusNotFound, ""},
		{newName, "kept", http.StatusNotFound, ""},
		{newName, "nothing", http.StatusNotFound, ""},
		{"kept", "nothing", http.StatusNotFound, ""},

		// Without old_path, each name is a change of its own.
		{newName, "", http.StatusOK, "\nnew file mode "},
		{oldName, "", http.StatusOK, "\ndeleted file mode "},
	} {
		r := src.e.do("GET", filePatchPath+fileQuery(base, head, tc.path, tc.old), "appreader", "")
		if r.status != tc.want || !strings.Contains(string(r.body), tc.contains) {
			t.Errorf("%q from %q: status %d, want %d with %q:\n%s", tc.path, tc.old, r.status, tc.want, tc.contains, r.body)
		}
	}
}

// The whole change renames old to new and adds copy. Given only old and copy,
// git reports a rename of old to copy, which must not be returned.
func TestCompareFileCompetingRename(t *testing.T) {
	text := strings.Repeat("line\n", 50)
	src, base, head := newFilePatch(t,
		func(s *source) []string { return []string{"100644 blob " + s.blob(text) + "\told"} },
		func(s *source) []string {
			return []string{"100644 blob " + s.blob(text) + "\tnew", "100644 blob " + s.blob(text+"more\n") + "\tcopy"}
		})
	if out := src.git(nil, "diff", "--name-status", "--find-renames", base, head, "--", "copy", "old"); !strings.HasPrefix(out, "R") {
		t.Fatalf("git doesn't pair old and copy, so the test shows nothing: %q", out)
	}
	for _, tc := range []struct {
		path, old string
		want      int
		contains  string
	}{
		{"new", "old", http.StatusOK, "\nrename from old\n"},
		{"copy", "old", http.StatusNotFound, ""},
		{"copy", "", http.StatusOK, "\nnew file mode "},
	} {
		r := src.e.do("GET", filePatchPath+fileQuery(base, head, tc.path, tc.old), "appreader", "")
		if r.status != tc.want || !strings.Contains(string(r.body), tc.contains) {
			t.Errorf("%q from %q: status %d, want %d with %q:\n%s", tc.path, tc.old, r.status, tc.want, tc.contains, r.body)
		}
	}
}

// A rename can't be checked against a list of changes that was cut, so it is
// refused, even when the part that was kept has it. A request without old_path
// doesn't need the list.
func TestCompareFileRenameListTooLarge(t *testing.T) {
	early, late := strings.Repeat("early\n", 50), strings.Repeat("late\n", 50)
	src, base, head := newFilePatch(t,
		func(s *source) []string {
			return []string{"100644 blob " + s.blob(early) + "\told-early", "100644 blob " + s.blob(late) + "\told-late"}
		},
		func(s *source) []string {
			blob := s.blob("x")
			entries := make([]string, 0, 2202)
			entries = append(entries, "100644 blob "+s.blob(early)+"\t+early", "100644 blob "+s.blob(late)+"\tlate")
			for i := range 2200 {
				entries = append(entries, fmt.Sprintf("100644 blob %s\t%04d%s", blob, i, strings.Repeat("n", 4000)))
			}
			return entries
		})
	if out := src.git(nil, "diff", "--name-status", "-z", "--find-renames", base, head); !strings.HasPrefix(out, "R100\x00old-early\x00+early\x00") {
		t.Fatalf("git doesn't list the early rename first, so the test shows nothing: %.100q", out)
	}
	for _, tc := range []struct {
		path, old string
		want      int
	}{
		{"+early", "old-early", http.StatusUnprocessableEntity},
		{"late", "old-late", http.StatusUnprocessableEntity},
		{"late", "", http.StatusOK},
	} {
		r := src.e.do("GET", filePatchPath+fileQuery(base, head, tc.path, tc.old), "appreader", "")
		if r.status != tc.want {
			t.Errorf("%q from %q: status %d, want %d: %s", tc.path, tc.old, r.status, tc.want, r.body)
		}
	}
}

// The limit counts the decoded bytes of a path.
func TestCompareFilePathLength(t *testing.T) {
	c := newComparison(t)
	for _, tc := range []struct {
		path, old string
		want      int
	}{
		{strings.Repeat("a", 4096), "", http.StatusNotFound},
		{strings.Repeat("a", 4097), "", http.StatusUnprocessableEntity},
		{strings.Repeat("a", 132<<10), "", http.StatusUnprocessableEntity},
		{strings.Repeat("é", 2048), "", http.StatusNotFound},
		{strings.Repeat("é", 2049), "", http.StatusUnprocessableEntity},
		{"new", strings.Repeat("a", 4096), http.StatusNotFound},
		{"new", strings.Repeat("a", 4097), http.StatusUnprocessableEntity},
	} {
		r := c.do("GET", filePatchPath+fileQuery(c.b1, c.h2, tc.path, tc.old), "appreader", "")
		if r.status != tc.want {
			t.Errorf("path of %d bytes, old_path of %d: status %d, want %d: %s", len(tc.path), len(tc.old), r.status, tc.want, r.body)
		}
	}
}

// A path that names a directory matches the files under it in git, and must
// not return them, even when it holds one changed file.
func TestCompareFileDirectory(t *testing.T) {
	text := strings.Repeat("line\n", 50)
	down, up := strings.Repeat("down\n", 50), strings.Repeat("up\n", 50)
	src, base, head := newFilePatch(t,
		func(s *source) []string {
			return []string{
				"100644 blob " + s.blob(down) + "\tdown",
				"040000 tree " + s.tree("100644 blob "+s.blob(up)+"\tf") + "\tup",
				"040000 tree " + s.tree("100644 blob "+s.blob("1\n")+"\tf") + "\tone",
				"040000 tree " + s.tree("100644 blob "+s.blob("1\n")+"\tf", "100644 blob "+s.blob("2\n")+"\tg") + "\ttwo",
				"040000 tree " + s.tree("100644 blob "+s.blob(text)+"\tf") + "\tfrom",
				"100644 blob " + s.blob("was a file\n") + "\tswap",
				"100644 blob " + s.blob("emptied\n") + "\tto-empty",
				"040000 tree " + s.git(nil, "mktree") + "\tfrom-empty",
			}
		},
		func(s *source) []string {
			return []string{
				"040000 tree " + s.tree("100644 blob "+s.blob(down)+"\tf") + "\tdown",
				"100644 blob " + s.blob(up) + "\tup",
				"040000 tree " + s.tree("100644 blob "+s.blob("3\n")+"\tf") + "\tone",
				"040000 tree " + s.tree("100644 blob "+s.blob("3\n")+"\tf", "100644 blob "+s.blob("4\n")+"\tg") + "\ttwo",
				"040000 tree " + s.tree("100644 blob "+s.blob(text)+"\tf") + "\tto",
				"040000 tree " + s.tree("100644 blob "+s.blob("inside\n")+"\tf") + "\tswap",
				"040000 tree " + s.git(nil, "mktree") + "\tto-empty",
				"100644 blob " + s.blob("filled\n") + "\tfrom-empty",
			}
		})
	for _, tc := range []struct {
		path, old string
		want      int
	}{
		{"one/f", "", http.StatusOK},
		{"two/f", "", http.StatusOK},
		{"to/f", "from/f", http.StatusOK},
		{"swap/f", "", http.StatusOK},
		{"one", "", http.StatusNotFound},
		{"two", "", http.StatusNotFound},
		{"to", "from", http.StatusNotFound},
		{"to/f", "from", http.StatusNotFound},

		// The deleted file and the new directory have the same name.
		{"swap", "", http.StatusNotFound},

		// git doesn't list an empty directory, so only the file is a change.
		{"to-empty", "", http.StatusOK},
		{"from-empty", "", http.StatusOK},

		// An unchanged file moved into a directory of its own name, or out of it.
		{"down/f", "down", http.StatusNotFound},
		{"up", "up/f", http.StatusNotFound},
	} {
		r := src.e.do("GET", filePatchPath+fileQuery(base, head, tc.path, tc.old), "appreader", "")
		if r.status != tc.want || (tc.want == http.StatusOK && bytes.Count(r.body, []byte("diff --git ")) != 1) {
			t.Errorf("%q from %q: status %d, want %d:\n%s", tc.path, tc.old, r.status, tc.want, r.body)
		}
	}
}

func TestCompareFileTooLarge(t *testing.T) {
	line := strings.Repeat("a", 1023) + "\n"
	src, base, head := newFilePatch(t,
		func(s *source) []string { return []string{"100644 blob " + s.blob("s\n") + "\tsmall"} },
		func(s *source) []string {
			return []string{
				"100644 blob " + s.blob("s2\n") + "\tsmall",
				"100644 blob " + s.blob(strings.Repeat(line, 1000)) + "\tfits",
				"100644 blob " + s.blob(strings.Repeat(line, 1024)) + "\tbig",
			}
		})
	for path, want := range map[string]int{
		"big":   http.StatusUnprocessableEntity,
		"fits":  http.StatusOK,
		"small": http.StatusOK,
	} {
		r := src.e.do("GET", filePatchPath+fileQuery(base, head, path, ""), "appreader", "")
		if r.status != want || len(r.body) > 1<<20 {
			t.Errorf("%s: status %d with %d bytes, want %d", path, r.status, len(r.body), want)
		}
	}
}

func TestCompareFileRefused(t *testing.T) {
	c := newComparison(t)
	orphan := c.src.commit(c.src.tree("100644 blob " + c.src.blob("o") + "\tmod"))
	c.src.push("refs/heads/orphan", orphan)
	c.src.git(nil, "tag", "-a", "-m", "v1", "v1", c.h2)
	tag := c.src.git(nil, "rev-parse", "v1")
	c.src.push("refs/tags/v1", tag)
	oids := "base=" + c.b1 + "&head=" + c.h2
	for query, want := range map[string]int{
		oids + "&path=mod":                                               http.StatusOK,
		"head=" + c.h2 + "&path=mod":                                     http.StatusUnprocessableEntity,
		"base=" + c.b1 + "&path=mod":                                     http.StatusUnprocessableEntity,
		"base=&head=" + c.h2 + "&path=mod":                               http.StatusUnprocessableEntity,
		"base=refs/heads/main&head=" + c.h2 + "&path=mod":                http.StatusUnprocessableEntity,
		"base=" + c.b1 + "&head=" + c.h2[:12] + "&path=mod":              http.StatusUnprocessableEntity,
		"base=" + c.b1 + "&head=--output%3Dx&path=mod":                   http.StatusUnprocessableEntity,
		"base=" + strings.ToUpper(c.b1) + "g&head=" + c.h2 + "&path=mod": http.StatusUnprocessableEntity,

		oids + "&base=" + c.b1 + "&path=mod":         http.StatusUnprocessableEntity,
		oids + "&head=" + c.h2 + "&path=mod":         http.StatusUnprocessableEntity,
		oids + "&path=mod&path=mod":                  http.StatusUnprocessableEntity,
		oids + "&path=new&old_path=old&old_path=old": http.StatusUnprocessableEntity,
		oids:                                           http.StatusUnprocessableEntity,
		oids + "&path=":                                http.StatusUnprocessableEntity,
		oids + "&path=/mod":                            http.StatusUnprocessableEntity,
		oids + "&path=mod/":                            http.StatusUnprocessableEntity,
		oids + "&path=./mod":                           http.StatusUnprocessableEntity,
		oids + "&path=x/../mod":                        http.StatusUnprocessableEntity,
		oids + "&path=x//mod":                          http.StatusUnprocessableEntity,
		oids + "&path=mod%00":                          http.StatusUnprocessableEntity,
		oids + "&path=mod&old_path=":                   http.StatusUnprocessableEntity,
		oids + "&path=mod&old_path=mod":                http.StatusUnprocessableEntity,
		oids + "&path=new&old_path=../old":             http.StatusUnprocessableEntity,
		oids + "&path=new&old_path=old%00":             http.StatusUnprocessableEntity,
		oids + "&path=mod;x":                           http.StatusBadRequest,
		oids + "&path=nothing":                         http.StatusNotFound,
		oids + "&path=base-only":                       http.StatusNotFound,
		"base=" + c.b1 + "&head=" + c.h1 + "&path=mod": http.StatusNotFound,

		"base=" + c.b1 + "&head=" + orphan + "&path=mod":                  http.StatusNotFound,
		"base=" + c.b1 + "&head=" + tag + "&path=mod":                     http.StatusNotFound,
		"base=" + strings.Repeat("1", 40) + "&head=" + c.h2 + "&path=mod": http.StatusNotFound,
	} {
		if r := c.do("GET", filePatchPath+query, "appreader", ""); r.status != want {
			t.Errorf("%s: status %d, want %d: %s", query, r.status, want, r.body)
		}
	}
}

func TestCompareFileAccess(t *testing.T) {
	c := newComparison(t)
	for token, want := range map[string]int{"": http.StatusUnauthorized, "other": http.StatusForbidden, "appreader": http.StatusOK} {
		// A caller without access learns nothing about the query either.
		for _, query := range []string{fileQuery(c.b1, c.h2, "mod", ""), "path=/"} {
			if query == "path=/" && want == http.StatusOK {
				continue
			}
			if r := c.do("GET", filePatchPath+query, token, ""); r.status != want {
				t.Errorf("token %q, %s: status %d, want %d", token, query, r.status, want)
			}
		}
	}
}

func TestCompareFileTimeout(t *testing.T) {
	c := newComparison(t)
	defer storageapi.SetGitTimeout(time.Nanosecond)()
	if r := c.do("GET", filePatchPath+fileQuery(c.b1, c.h2, "mod", ""), "appreader", ""); r.status != http.StatusServiceUnavailable {
		t.Errorf("status %d, want 503: %s", r.status, r.body)
	}
}
