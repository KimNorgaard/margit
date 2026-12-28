package storageapi

import (
	"bytes"
	"math"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/usecases/register"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// FuzzLog cuts git log output at any byte, as maxPage does. What is left must
// be whole commits from the start of the output.
func FuzzLog(f *testing.F) {
	one := []byte("a\x00\x00n\x00e\x001 +0000\x00c\x00e\x002 -0100\x00m\n\x00")
	f.Add(one)
	f.Add(bytes.Repeat(one, 2))
	f.Add(append(bytes.Clone(one), one[:12]...))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, b []byte) {
		got := wholeCommits(b)
		if !bytes.HasPrefix(b, got) {
			t.Fatalf("%q isn't a prefix of %q", got, b)
		}
		n, all := bytes.Count(got, []byte{0}), bytes.Count(b, []byte{0})
		if n != all-all%logFields || (n > 0 && got[len(got)-1] != 0) {
			t.Fatalf("kept %d fields of %d in %q", n, all, b)
		}
		if list, err := parseLog(got); err == nil && len(list.Commits) != n/logFields {
			t.Fatalf("%d commits from %d fields", len(list.Commits), n)
		}
		_, _ = parseLog(b)
	})
}

// FuzzPaths cuts ls-tree -r output at any byte, as the bound on it does. What is left
// must be whole paths from the start of the list.
func FuzzPaths(f *testing.F) {
	rec := "100644 blob 1111111111111111111111111111111111111111\ta/b\x00"
	f.Add([]byte(rec), 10)
	f.Add([]byte(rec+rec), len(rec))
	f.Add([]byte("160000 commit 1111111111111111111111111111111111111111\tsub\x00"+rec), 80)
	f.Add([]byte("\t\x00"), 0)
	f.Fuzz(func(t *testing.T, b []byte, at int) {
		whole, err := parsePaths(b, false)
		if err != nil {
			return
		}
		cut, err := parsePaths(b[:min(max(at, 0), len(b))], true)
		if err != nil || !cut.Truncated || len(cut.PathsRaw) > len(whole.PathsRaw) || !slices.EqualFunc(cut.PathsRaw, whole.PathsRaw[:len(cut.PathsRaw)], bytes.Equal) {
			t.Fatalf("cut at %d gives %q and %v, whole gives %q", at, cut.PathsRaw, err, whole.PathsRaw)
		}
	})
}

// FuzzEntries splits ls-tree output at any byte, as a pipe does. The split
// must not change the records kept, and no record may panic the parser.
func FuzzEntries(f *testing.F) {
	rec := "100644 blob 1111111111111111111111111111111111111111       1\tname\x00"
	f.Add([]byte(rec), 10)
	f.Add([]byte(rec+rec), len(rec))
	f.Add([]byte(rec+"040000 tree"), 70)
	f.Add([]byte("\t\x00"), 0)
	f.Fuzz(func(t *testing.T, b []byte, at int) {
		at = min(max(at, 0), len(b))
		var whole, split entries
		_, _ = whole.Write(b)
		_, _ = split.Write(b[:at])
		_, _ = split.Write(b[at:])
		if !bytes.Equal(whole.buf, split.buf) || whole.n != split.n || whole.truncated != split.truncated {
			t.Fatalf("split at %d keeps %d records, whole keeps %d", at, split.n, whole.n)
		}
		for r := range bytes.SplitSeq(whole.buf, []byte{0}) {
			_, _ = parseEntry(r)
		}
	})
}

// FuzzLogCursor checks that a cursor a client sends holds nothing but an
// object ID and a bounded count, because both become git arguments.
func FuzzLogCursor(f *testing.F) {
	const oid = "1111111111111111111111111111111111111111"
	for _, s := range []string{"", oid + ".1", oid + ".0", oid + ".-1", oid + ".99999999999", oid, "--all.1", oid + ".1.1"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		start, skip, ok := parseLogCursor(s)
		if !ok || s == "" {
			return
		}
		if !isOID(start) || skip < 1 || skip > math.MaxInt32-maxLimit {
			t.Fatalf("%q gives %q and %d", s, start, skip)
		}
	})
}

// FuzzFileQuery checks that the query of a file patch is accepted exactly when
// each value is given once and has its form, because all four become git
// arguments.
func FuzzFileQuery(f *testing.F) {
	const (
		oid  = "1111111111111111111111111111111111111111"
		oids = "base=" + oid + "&head=" + oid
	)
	for _, s := range []string{
		"",
		oids,
		oids + "&path=a/b",
		oids + "&path=new&old_path=old",
		oids + "&path=a%ff%0A%20b&old_path=--output%3Dx",

		oids + "&base=" + oid + "&path=a",
		oids + "&head=" + oid + "&path=a",
		oids + "&path=a&path=a",
		oids + "&path=a&old_path=b&old_path=b",

		"base=" + oid[1:] + "&head=" + oid + "&path=a",
		"base=" + oid + "&head=" + oid + "1&path=a",
		"base=" + oid + "&head=" + strings.Repeat("A", 40) + "&path=a",
		"base=--all&head=" + oid + "&path=a",

		oids + "&path=",
		oids + "&path=/a",
		oids + "&path=a/",
		oids + "&path=a//b",
		oids + "&path=a/../b",
		oids + "&path=..",
		oids + "&path=a%00",
		oids + "&path=a&old_path=",
		oids + "&path=a&old_path=a",

		oids + "&path=" + strings.Repeat("a", maxFilePath),
		oids + "&path=" + strings.Repeat("a", maxFilePath+1),
		oids + "&path=a&old_path=" + strings.Repeat("b", maxFilePath),
		oids + "&path=a&old_path=" + strings.Repeat("b", maxFilePath+1),
		oids + "&path=" + strings.Repeat("%C3%A9", maxFilePath/2+1),
	} {
		f.Add(s)
	}
	valid := func(p string) bool {
		return p != "" && len(p) <= 4096 && !strings.Contains(p, "\x00") &&
			path.Clean(p) == p && p[0] != '/' && p != "." && p != ".." && !strings.HasPrefix(p, "../")
	}
	f.Fuzz(func(t *testing.T, s string) {
		v, _ := url.ParseQuery(s)
		base, head, p, old := v["base"], v["head"], v["path"], v["old_path"]
		want := len(base) == 1 && len(head) == 1 && len(p) == 1 && len(old) <= 1 &&
			isOID(base[0]) && isOID(head[0]) && valid(p[0]) &&
			(len(old) == 0 || (valid(old[0]) && old[0] != p[0]))
		q, err := parseFileQuery(v)
		if (err == nil) != want {
			t.Fatalf("%q: error %v, want accepted %v", s, err, want)
		}
		if err != nil {
			return
		}
		if q.base != base[0] || q.head != head[0] || q.path != p[0] || q.oldPath != strings.Join(old, "") {
			t.Fatalf("%q gives %+v", s, q)
		}
	})
}

// FuzzRegistrationID checks that the IDs of a registration are accepted exactly
// when each value is given once and has its form, and that each one ends up in its
// own field.
func FuzzRegistrationID(f *testing.F) {
	const (
		repo    = "01ARYZ6S41TSV4RRFFQ69G5FAV"
		pull    = "01ARYZ6S41TSV4RRFFQ69G5FP1"
		version = "01ARYZ6S41TSV4RRFFQ69G5FV1"
		query   = "repository_id=" + repo + "&marker=initial-" + repo
	)
	for _, s := range [][3]string{
		{query, pull, version},
		{query + "&other=1", pull, version},
		{"repository_id=" + repo + "&marker=%ff%00%0A", pull, version},

		{"", pull, version},
		{"repository_id=" + repo, pull, version},
		{"marker=initial-" + repo, pull, version},
		{"repository_id=" + repo + "&marker=", pull, version},
		{"repository_id=&marker=m", pull, version},
		{query + "&repository_id=" + repo, pull, version},
		{query + "&marker=", pull, version},

		{"repository_id=" + repo[1:] + "&marker=m", pull, version},
		{"repository_id=8" + repo[1:] + "&marker=m", pull, version},
		{"repository_id=" + strings.ToLower(repo) + "&marker=m", pull, version},
		{query, "", version},
		{query, pull + "/..", version},
		{query, pull, version + "0"},
		{query, pull, strings.Repeat("U", 26)},
	} {
		f.Add(s[0], s[1], s[2])
	}
	valid := regexp.MustCompile(`\A[0-7][0-9A-HJKMNP-TV-Z]{25}\z`).MatchString
	f.Fuzz(func(t *testing.T, query, pull, version string) {
		r := &http.Request{URL: &url.URL{RawQuery: query}}
		r.SetPathValue("pull_request_id", pull)
		r.SetPathValue("version_id", version)
		v, _ := url.ParseQuery(query)
		repo, marker := v["repository_id"], v["marker"]
		want := len(repo) == 1 && len(marker) == 1 && marker[0] != "" && valid(repo[0]) && valid(pull) && valid(version)
		id, msg := registrationID(r)
		if (msg == "") != want {
			t.Fatalf("%q, %q, %q: message %q, want accepted %v", query, pull, version, msg, want)
		}
		if !want {
			if id != (register.ID{}) {
				t.Fatalf("%q, %q, %q: refused with %+v", query, pull, version, id)
			}
			return
		}
		if id != (register.ID{RepositoryID: repo[0], Marker: marker[0], PullRequestID: pull, VersionID: version}) {
			t.Fatalf("%q, %q, %q gives %+v", query, pull, version, id)
		}
	})
}

// FuzzListsRename checks the search for one rename against the parser that
// keeps every record.
func FuzzListsRename(f *testing.F) {
	f.Add([]byte("M\x00a\x00R100\x00b\x00c\x00"), "b", "c")
	f.Add([]byte("R100\x00b\x00c\x00A\x00d\x00"), "b", "d")
	f.Add([]byte("A\x00b\x00M\x00c\x00"), "b", "M")
	f.Add([]byte("A\x00c\x00"), "", "c")
	f.Add([]byte("R100\x00b\x00c"), "b", "c")
	f.Add([]byte("X\x00a\x00"), "a", "a")
	f.Add([]byte("\x00a\x00"), "a", "a")
	f.Add([]byte{}, "", "")
	f.Fuzz(func(t *testing.T, b []byte, oldPath, newPath string) {
		got, err := listsRename(b, oldPath, newPath)
		out := capped{buf: b}
		files, err2 := parseNameStatus(out.tokens())
		if err != nil || err2 != nil {
			return
		}
		want := slices.ContainsFunc(files, func(c storageapiv1.FileChange) bool {
			return c.Status == "renamed" && string(c.OldPathRaw) == oldPath && string(c.PathRaw) == newPath
		})
		if got != want {
			t.Fatalf("%q to %q in %q: got %v, want %v", oldPath, newPath, b, got, want)
		}
	})
}

// FuzzDiff feeds git diff output, cut at the cap or not, to the parsers of
// the statuses and the line counts, and joins what they return.
func FuzzDiff(f *testing.F) {
	f.Add([]byte("M\x00a\x00R100\x00b\x00c\x00"), []byte("1\t2\ta\x00-\t-\t\x00b\x00c\x00"), false)
	f.Add([]byte("A\x00a\x00D\x00b\x00"), []byte("1\t0\ta\x00"), true)
	f.Add([]byte("A\x00a\x00"), []byte("1\t0\tb\x00"), false)
	f.Add([]byte("A\x00a\x00"), []byte{}, false)
	f.Add([]byte("R1\x00a\x00"), []byte("1\t0\t\x00a\x00"), true)
	f.Add([]byte("X\x00a\x00"), []byte("x\t0\ta\x00"), false)
	f.Add([]byte("\x00a\x00"), []byte("1\x00"), false)
	f.Fuzz(func(t *testing.T, status, stat []byte, cut bool) {
		s, n := capped{buf: status, over: cut}, capped{buf: stat, over: cut}
		files, err := parseNameStatus(s.tokens())
		counts, err2 := parseNumstat(n.tokens())
		if err != nil || err2 != nil {
			return
		}
		got, truncated, err := join(files, counts, cut)
		if err != nil {
			return
		}
		if len(got) > maxCompareFiles || (!truncated && len(got) != len(counts)) {
			t.Fatalf("%d files from %d counts, truncated %v", len(got), len(counts), truncated)
		}
		for i, c := range got {
			if !bytes.Equal(c.PathRaw, counts[i].path) {
				t.Fatalf("file %d is %q with the count of %q", i, c.PathRaw, counts[i].path)
			}
		}
	})
}

// FuzzLastModified parses last-modified output. Each entry must be directly
// under the prefix, and each commit is returned once.
func FuzzLastModified(f *testing.F) {
	id := strings.Repeat("1", 40)
	f.Add([]byte(id+"\ta\x00"), "")
	f.Add([]byte(id+"\td\x00"+id+"\td/a\x00"+id+"\td/b/c\x00"), "d/")
	f.Add([]byte(id+"\ta"), "")
	f.Add([]byte("\t\x00\x00"), "")
	f.Fuzz(func(t *testing.T, b []byte, prefix string) {
		entries, oids, _, err := parseLastModified(b, prefix)
		if err != nil {
			return
		}
		want := map[string]bool{}
		for _, e := range entries {
			if len(e.NameRaw) == 0 || bytes.IndexByte(e.NameRaw, '/') >= 0 || !bytes.Contains(b, []byte(e.CommitOid+"\t"+prefix+string(e.NameRaw))) {
				t.Fatalf("entry %q of %q", e.NameRaw, b)
			}
			want[e.CommitOid] = true
		}
		if len(oids) != len(want) {
			t.Fatalf("%d commits, want %d", len(oids), len(want))
		}
	})
}
