package webui

import (
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// FuzzCookieValue sends two Cookie headers. A cookie that net/http sees never
// counts as missing, and a good cookie sent after the two headers is used only
// if they don't hold one of its name, not even a malformed one.
func FuzzCookieValue(f *testing.F) {
	const good = sessionCookie + "=good"
	bad := sessionCookie + `="x` // The quote has no match, so net/http drops the cookie.
	for _, seed := range [][2]string{
		{"", ""},
		{good, ""},
		{good + "; " + good, ""},
		{good, good},
		{bad, ""},
		{bad + "; " + good, ""},
		{good, bad},
		{sessionCookie, ""},
		{sessionCookie + ` ="x`, "a=b"},
		{sessionCookie + "x=y; other=" + good, `other="x`},
		{"\u00a0" + good, "\t" + good},
		{strings.Repeat("a=b; ", 3000), ""},
	} {
		f.Add(seed[0], seed[1])
	}
	f.Fuzz(func(t *testing.T, first, second string) {
		r := &http.Request{Header: http.Header{"Cookie": {first, second}}}
		value, err := cookieValue(r, sessionCookie)
		seen := r.CookiesNamed(sessionCookie)
		none := errors.Is(err, http.ErrNoCookie)
		switch {
		case err == nil && (len(seen) != 1 || seen[0].Value != value):
			t.Fatalf("%q, %q: value %q, but net/http sees %v", first, second, value, seen)
		case err != nil && value != "":
			t.Fatalf("%q, %q: value %q with error %v", first, second, value, err)
		case none && len(seen) != 0:
			t.Fatalf("%q, %q: no cookie, but net/http sees %v", first, second, seen)
		case err != nil && !none && !errors.Is(err, errCookie):
			t.Fatalf("%q, %q: error %v", first, second, err)
		}

		r.Header.Add("Cookie", good)
		value, err = cookieValue(r, sessionCookie)

		// net/http returns no cookies at all when there are too many.
		if none && len(r.CookiesNamed(sessionCookie)) == 1 {
			if err != nil || value != "good" {
				t.Fatalf("%q, %q, then a good cookie: %q, %v", first, second, value, err)
			}
		} else if !errors.Is(err, errCookie) {
			t.Fatalf("%q, %q, then a good cookie: %q, %v, want errCookie", first, second, value, err)
		}
	})
}

// FuzzReadReviewerQuery checks that a query is refused if it is malformed or
// repeats q or cursor, and that any other gives the values it holds, with a
// search for an empty q but not for an absent one.
func FuzzReadReviewerQuery(f *testing.F) {
	for _, seed := range []string{
		"", "q", "q=", "q=ann_", "q=ann&cursor=ann2", "cursor=", "cursor=a", "q=a&q=a", "q&q", "q=a&%71=b", "cursor=a&cursor=a",
		"q=a&cursor=&cursor=a", "q=%zz", "q=a;cursor=b", "q=a%00b", "q=caf%C3%A9", "q=%ff", "q=a+b", "Q=a", "x=a&x=b", "q=a&x=%zz",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, query string) {
		got, err := readReviewerQuery(query)
		if got.Org != "" || got.Repo != "" || got.PullRequestID != "" || got.WriteAccess != nil || got.ActiveAccounts != nil {
			t.Fatalf("%q: more than the query in %+v", query, got)
		}
		q, parseErr := url.ParseQuery(query)
		if parseErr != nil || len(q["q"]) > 1 || len(q["cursor"]) > 1 {
			if !errors.Is(err, errNotFound) || got.Search || got.Prefix != "" || got.Cursor != "" {
				t.Fatalf("%q: got %+v, %v, want only %v", query, got, err, errNotFound)
			}
			return
		}
		if err != nil || got.Search != (len(q["q"]) == 1) || got.Prefix != q.Get("q") || got.Cursor != q.Get("cursor") {
			t.Fatalf("%q: got %+v, %v", query, got, err)
		}
	})
}

// FuzzParseDiff checks that a patch is either refused or shown whole. Each line
// is a row of a file, a remark or part of the header that names the file.
func FuzzParseDiff(f *testing.F) {
	const head = "diff --git a/f b/f\nindex 1..2 100644\n--- a/f\n+++ b/f\n"
	for _, seed := range []string{
		"", "x", head, head + "@@ -1 +1 @@\n-a\n+b\n", head + "@@ -1 +1 @@\n-a\n\\ No newline at end of file\n+b",
		head + "@@ -1,2 +1 @@\n--- a\n-b\n+c\n" + head, "diff --git \"a/\\303\\245\" \"b/\\303\\245\"\nold mode 100644\n",
		"diff --git a/a b/b\nrename from a\nrename to b\n", head + "@@ -9 +9 @@\n+a\n-b\n", head + "@@ -1 +1 @@\n\n@@ - + @@", "diff --git \"\n",
		"diff --git \n+++ b/0\n@@ -0 +0 @@\n\\",
		"diff --git a/d/e/f b/d/e/f\ndiff --git a/d/g b/d/g\ndiff --git a/d/e/f b/d/e/f\ndiff --git a/d/ b/d/\ndiff --git a//d b//d\n",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, patch string) {
		var unified, split view
		split.DiffOptions.Split = true
		d, large := unified.parseDiff(patch)
		s, _ := split.parseDiff(patch)
		if (d == nil) != (s == nil) || d != nil && large {
			t.Fatalf("%q: unified %v, split %v, large %v", patch, d, s, large)
		}
		if d == nil {
			return
		}
		inTree := make([]int, len(d.Files))
		var walk func(fileTree)
		walk = func(dir fileTree) {
			for _, f := range dir.Files {
				inTree[f.ID-1]++
			}
			for _, sub := range dir.Dirs {
				walk(sub)
			}
		}
		walk(d.Tree)

		var rows, sides strings.Builder
		for i, f := range d.Files {
			if inTree[i] != 1 {
				t.Fatalf("%q: file %d is in the tree %d times", patch, i, inTree[i])
			}
			if f.path == "" || f.Name.Name == "" && f.Name.Quoted == "" {
				t.Fatalf("%q: file %d has no name", patch, i)
			}
			var added, deleted int
			for _, r := range f.Rows {
				rows.WriteString(r.Text + "\n")
				switch r.Kind {
				case kindAdd:
					added++
				case kindDel:
					deleted++
				}
			}
			if added != f.Additions || deleted != f.Deletions {
				t.Fatalf("%q: file %d has other counts", patch, i)
			}
			for _, p := range pairs(s.Files[i].Rows) {
				sides.WriteString(p.Hunk + p.Left.Text + p.Right.Text)
			}
		}

		// Each row is in the patch in the same order, and a split diff has at least
		// the text of each changed line.
		rest := patch + "\n"
		for line := range strings.Lines(rows.String()) {
			_, after, ok := strings.Cut(rest, line)
			if !ok {
				t.Fatalf("%q: row %q isn't in the patch", patch, line)
			}
			rest = after
		}
		if sides.Len() < rows.Len()-strings.Count(rows.String(), "\n") {
			t.Fatalf("%q: the split diff has %d bytes, and the unified one %d", patch, sides.Len(), rows.Len())
		}
	})
}

// FuzzSignInTarget checks that a sign-in can lead only to a path of this host, and never
// to a route that does more than show a page.
func FuzzSignInTarget(f *testing.F) {
	for _, seed := range []string{
		"/acme/app", "/acme/app/blob/a%20b?ref=refs%2Fheads%2Fmain", "/-/profile", "/-/login", "/%2d/login", "/%2D%2Flogin", "/a/../-/login", "/a/%2e%2e/-/login",
		"//evil.example", "/\\evil.example", "/\t/evil.example", "https://evil.example", "/a//b", "/a/b/pulls/1/%6derge/x", "/a%2Fb/c/pulls/1/merge/x", "/a/b/pulls/1%2F2/merge/x", "/a/..#", "/-#0", "/-%2Flogin", "/a/b/pulls/1%2Fmerge/x", "/\xff", "?", "",
	} {
		f.Add(seed)
	}
	// The patterns conflict in one router.
	own, merges := http.NewServeMux(), http.NewServeMux()
	nothing := func(http.ResponseWriter, *http.Request) {}
	own.HandleFunc("GET /-/profile", nothing)
	own.HandleFunc("GET /-/{rest...}", nothing)
	merges.HandleFunc("GET /{org}/{repo}/pulls/{id}/merge/{continuation}", nothing)
	base := &url.URL{Scheme: "https", Host: "forge.example.com", Path: "/-/callback"}
	f.Fuzz(func(t *testing.T, to string) {
		got := signInTarget(to)
		if got == "" {
			return
		}
		if got != to {
			t.Fatalf("%q became %q", to, got)
		}
		u, err := base.Parse(got)
		if err != nil || u.Scheme != base.Scheme || u.Host != base.Host || u.User != nil {
			t.Fatalf("%q leads to %v, %v", to, u, err)
		}
		r := &http.Request{Method: http.MethodGet, Host: u.Host, URL: u}
		if _, pattern := own.Handler(r); pattern != "" && pattern != "GET /-/profile" {
			t.Fatalf("%q reaches %q", to, pattern)
		}
		if _, pattern := merges.Handler(r); pattern != "" {
			t.Fatalf("%q reaches %q", to, pattern)
		}
		if strings.HasPrefix(u.Path, "/-/") && u.Path != "/-/profile" {
			t.Fatalf("%q decodes to %q", to, u.Path)
		}
		if _, err := json.Marshal(loginState{To: got}); err != nil {
			t.Fatalf("%q doesn't fit into the cookie: %v", to, err)
		}
	})
}
