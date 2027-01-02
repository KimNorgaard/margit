package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/transport/webui"
	"github.com/KimNorgaard/margit/pkg/client"
)

// csrfKey is the key that authArgs writes for -csrf-key-file.
var csrfKey = [32]byte(bytes.Repeat([]byte{3}, 32))

func TestReviewerSecretFlag(t *testing.T) {
	t.Setenv("PGSERVICE", "")

	// Nothing listens at the issuer, so these errors come before discovery.
	signIn := flags(authArgs(t, "https://127.0.0.1:1"))
	dsn := "-database-dsn-file=" + writeFile(t, "postgres://forge@127.0.0.1:1/forge?sslmode=disable")
	secret := func(content string) string { return "-reviewer-secret-file=" + writeFile(t, content) }
	for name, tt := range map[string]struct {
		args  []string
		usage bool
		want  string
	}{
		"empty projection":      {[]string{dsn, secret(keyText(4)), "-projected-repository="}, true, "distinct canonical ULIDs"},
		"duplicate projection":  {[]string{dsn, secret(keyText(4)), "-projected-repository=" + otherAccount, "-projected-repository=" + otherAccount}, true, "distinct canonical ULIDs"},
		"forms without the API": {[]string{dsn, "-browser-pull-requests"}, true, "-browser-pull-requests needs sign-in and -reviewer-secret-file"},
		"without database":      {[]string{secret(keyText(4))}, true, "-reviewer-secret-file needs -database-dsn-file"},
		"missing file":          {[]string{dsn, "-reviewer-secret-file=" + filepath.Join(t.TempDir(), "missing")}, false, "-reviewer-secret-file: no such file"},
		"malformed":             {[]string{dsn, secret("x")}, false, "-reviewer-secret-file: the file must hold"},
		"session secret":        {[]string{dsn, secret(keyText(1))}, false, "must differ"},
		"login key":             {[]string{dsn, secret(keyText(2))}, false, "must differ"},
		"CSRF key":              {[]string{dsn, secret(keyText(3))}, false, "must differ"},
	} {
		t.Run(name, func(t *testing.T) {
			var out strings.Builder
			args := append([]string{"serve", "-storage-url=https://git.example.com"}, signIn...)
			err := run(t.Context(), append(args, tt.args...), io.Discard, &out)
			if err == nil {
				t.Fatal("no error")
			}
			if text := out.String() + err.Error(); errors.Is(err, errUsage) != tt.usage || !strings.Contains(text, tt.want) {
				t.Errorf("got %q, want usage error %v and %q", text, tt.usage, tt.want)
			}
		})
	}
}

func TestStoragePublicURLFlag(t *testing.T) {
	t.Setenv("PGSERVICE", "")

	// Nothing listens at the issuer, so a valid flag fails only at discovery.
	args := authArgs(t, "https://127.0.0.1:1")
	args["storage-url"] = "https://storage.internal"
	args["database-dsn-file"] = writeFile(t, "postgres://forge@127.0.0.1:1/forge?sslmode=disable")
	secret := "-reviewer-secret-file=" + writeFile(t, keyText(4))
	const form, host, hosts = "-storage-public-url must be https://", "-storage-public-url needs a host name", "must have different hosts"
	for _, tt := range []struct {
		value string
		api   bool
		want  string // of the usage error, or "" for none
	}{
		{"https://git.example.com", true, ""},
		{"https://git.example.com:8443/", true, ""},
		{"https://storage.internal", true, ""},
		{"https://git.example.com", false, "-storage-public-url needs -reviewer-secret-file"},
		{"", true, form},
		{"http://git.example.com", true, form},
		{"git.example.com", true, form},
		{"https://user@git.example.com", true, form},
		{"https://git.example.com/margit", true, form},
		{"https://git.example.com?a=b", true, form},
		{"https://git.example.com#", true, form},
		{"https://git.example.com:0", true, form},
		{"https://3221225985", true, host},
		{"https://192.0.2.001", true, host},
		{"https://bücher.example", true, host},
		{"https://forge.example.com", true, hosts},
		{"https://FORGE.example.com.:8443", true, hosts},
	} {
		list := append([]string{"serve", "-storage-public-url=" + tt.value}, flags(args)...)
		if tt.api {
			list = append(list, secret)
		}
		var out strings.Builder
		err := run(t.Context(), list, io.Discard, &out)
		if err == nil || errors.Is(err, errUsage) != (tt.want != "") || !strings.Contains(out.String(), tt.want) {
			t.Errorf("%q, API %v: got %v and %q, want usage error %q", tt.value, tt.api, err, out.String(), tt.want)
		}
	}
}

// Only the links need a -public-url whose host can be compared.
func TestStoragePublicURLNeedsComparableHost(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	args := authArgs(t, "https://127.0.0.1:1")
	args["storage-url"] = "https://storage.internal"
	args["database-dsn-file"] = writeFile(t, "postgres://forge@127.0.0.1:1/forge?sslmode=disable")
	args["reviewer-secret-file"] = writeFile(t, keyText(4))
	for _, v := range []string{"https://bücher.example", "https://3221225985", "https://0300.0.2.1"} {
		args["public-url"] = v
		for _, links := range []bool{false, true} {
			list := append([]string{"serve"}, flags(args)...)
			if links {
				list = append(list, "-storage-public-url=https://git.example.com")
			}

			// Nothing listens at the issuer, so valid flags fail only at discovery.
			var out strings.Builder
			err := run(t.Context(), list, io.Discard, &out)
			if err == nil || errors.Is(err, errUsage) != links ||
				strings.Contains(out.String(), "with -storage-public-url, -public-url needs a host name") != links {
				t.Errorf("%s, links %v: got %v and %q", v, links, err, out.String())
			}
		}
	}
}

func TestStoragePublicURL(t *testing.T) {
	const sameHost = "-storage-public-url and -public-url must have different hosts"
	for _, tt := range []struct {
		storage, forge string
		link           string // the origin of the links, or "" if the hosts are the same
	}{
		{"https://Git.Example.com:443/", "https://forge.example.com", "https://git.example.com"},
		{"https://git.example.com:08443", "https://example.com", "https://git.example.com:8443"},
		{"https://192.0.2.1", "https://192.0.2.10", "https://192.0.2.1"},
		{"https://[2001:DB8:0::1]:443", "https://[2001:db8::2]", "https://[2001:db8::1]"},

		{"https://forge.example.com:8443", "https://forge.example.com", ""},
		{"https://FORGE.example.com.", "https://forge.example.com", ""},
		{"https://192.0.2.1.:8443", "https://192.0.2.1", ""},
		{"https://[0:0:0:0:0:0:0:1]:8443", "https://[::1]", ""},
		{"https://[::ffff:192.0.2.1]", "https://[::ffff:c000:201]:8443", ""},
	} {
		fs := flag.NewFlagSet("", flag.ContinueOnError)
		var c pullConfig
		addPullFlags(fs, &c)
		if err := fs.Parse([]string{"-reviewer-secret-file=x", "-storage-public-url=" + tt.storage}); err != nil {
			t.Fatal(err)
		}
		want := ""
		if tt.link == "" {
			want = sameHost
		}
		msg := c.check(fs, "dsn", tt.forge)
		if msg != want {
			t.Errorf("%s and %s: %q, want %q", tt.storage, tt.forge, msg, want)
		}
		if msg == "" && c.storagePublicURL != tt.link {
			t.Errorf("%s: links to %q, want %q", tt.storage, c.storagePublicURL, tt.link)
		}
	}
}

// approvalLink returns the target of the page's link to storage's approval page, or "".
func approvalLink(body string) string { return pageLink(body, "Approve") }

// pageLink returns the target of the page's first link with the given text, or "".
func pageLink(body, text string) string {
	before, _, ok := strings.Cut(body, `">`+text+`</a>`)
	if !ok {
		return ""
	}
	return html.UnescapeString(before[strings.LastIndex(before, `"`)+1:])
}

// Nothing listens on the DSN's port. The forge starts, the API answers 503 and
// the browser keeps working.
func TestServePullsWithoutDatabase(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	p := newIdP(t)
	storage := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") + " " + r.URL.Path {
		case "Bearer mgt_x /-/api/v1/caller":
			writeJSON(w, map[string]any{"kind": "human", "subject": "sentinel", "account_id": testAccount})
		case "Bearer mgt_x /-/api/v1/repos/acme/app":
			writeJSON(w, map[string]string{"id": otherAccount, "org": "acme", "name": "app", "visibility": "public", "default_branch": "refs/heads/main"})
		case "Bearer mgt_x /-/api/v1/repos/acme/app/active-accounts":
			writeJSON(w, map[string]any{"repository_id": otherAccount, "account_ids": []string{}})
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer storage.Close()
	args := append(flags(authArgs(t, p.URL)), "-storage-url="+storage.URL,
		"-database-dsn-file="+writeFile(t, "postgres://sentinel:sentinel@127.0.0.1:1/sentinel?sslmode=disable"))

	send := func(method, base, path, tok string) (status int, contentType, body string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, base+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		hc := &http.Client{Timeout: 10 * time.Second}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, resp.Header.Get("Content-Type"), string(b)
	}
	get := func(base, path, tok string) (status int, contentType string) {
		t.Helper()
		status, contentType, _ = send(http.MethodGet, base, path, tok)
		return status, contentType
	}
	intent := pulls.WriteIntent(csrfKey, testAccount, otherAccount)
	const (
		pulls = "/-/forge/v1/repos/acme/app/pulls"
		pull  = pulls + "/01JP0000000000000000000000"
	)

	base, stop := startForge(t, args)
	if status, _ := get(base, pull, "mgt_x"); status != http.StatusNotFound {
		t.Errorf("GET without the reviewer secret: status %d, want 404", status)
	}
	if status, _, _ := send(http.MethodPost, base, pulls, "mgt_x"); status != http.StatusMethodNotAllowed {
		t.Errorf("POST without the reviewer secret: status %d, want 405", status)
	}
	stop()

	base, stop = startForge(t, append(args, "-reviewer-secret-file="+writeFile(t, keyText(4))))
	if status, ct := get(base, pull, ""); status != http.StatusUnauthorized || ct != "application/json" {
		t.Errorf("without a token: status %d, %s, want 401 and JSON", status, ct)
	}
	if status, ct := get(base, pull, "mgt_x"); status != http.StatusServiceUnavailable || ct != "application/json" {
		t.Errorf("without the database: status %d, %s, want 503 and JSON", status, ct)
	}
	if status, _, body := send(http.MethodGet, base, "/-/forge/v1/repos/acme/app/write-intent", "mgt_x"); status != http.StatusOK || body != `{"intent":"`+intent+`"}` {
		t.Errorf("write intent: status %d, %s, want the value under the CSRF key", status, body)
	}
	if status, ct := get(base, "/", ""); status != http.StatusOK || !strings.HasPrefix(ct, "text/html") {
		t.Errorf("home page: status %d, %s", status, ct)
	}
	wantCleanLog(t, stop())
}

// getPage opens a page at base with a session.
func getPage(t *testing.T, base, path string, session *http.Cookie) (status int, body string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(&http.Cookie{Name: session.Name, Value: session.Value})
	hc := &http.Client{Timeout: 10 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}

// pullStorage is profileStorage with the private repository acme/app, whose
// branches are at the commits 1 and 2. Between their merge base 3 and commit 1,
// old.go was renamed to new.go.
func pullStorage(t *testing.T, p *fakeIdP) *httptest.Server {
	t.Helper()
	sessions := profileStorage(t, p, map[string]string{"login-1": testAccount})
	oid := func(digit string) string { return strings.Repeat(digit, 40) }
	refs := []any{
		map[string]any{"name": "refs/heads/main", "name_raw": []byte("refs/heads/main"), "oid": oid("2")},
		map[string]any{"name": "refs/heads/topic", "name_raw": []byte("refs/heads/topic"), "oid": oid("1")},
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") + " " + r.URL.Path {
		case "Bearer " + registerToken + " /-/api/v1/repos/acme/app":
			writeJSON(w, map[string]string{"id": otherAccount, "org": "acme", "name": "app", "visibility": "private", "default_branch": "refs/heads/main"})
		case "Bearer " + registerToken + " /-/api/v1/repos":
			writeJSON(w, map[string]any{"incomplete": false, "repositories": []any{
				map[string]string{"id": otherAccount, "org": "acme", "name": "app", "visibility": "private", "default_branch": "refs/heads/main"},
			}})
		case "Bearer " + registerToken + " /-/api/v1/repos/acme/app/refs":
			writeJSON(w, map[string]any{"refs": refs})
		case "Bearer " + registerToken + " /-/api/v1/repos/acme/app/branches":
			writeJSON(w, map[string]any{"branches": refs, "commits": []any{}})
		case "Bearer " + registerToken + " /-/api/v1/repos/acme/app/compare":
			if r.Header.Get("Accept") == "text/plain" {
				if want := (url.Values{"base": {oid("3")}, "head": {oid("1")}}); r.URL.RawQuery != want.Encode() {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				w.Header().Set("Content-Type", "text/plain")
				w.Header().Set("Margit-Merge-Base", oid("3"))
				w.Header().Set("Margit-Head-Oid", oid("1"))
				_, _ = io.WriteString(w, "diff --git a/old.go b/new.go\nrename from old.go\nrename to new.go\n@@ -0,0 +1 @@\n+package search\n")
				return
			}
			writeJSON(w, map[string]any{
				"base_oid": oid("2"), "head_oid": oid("1"), "merge_base": oid("3"), "ahead_by": 1, "behind_by": 1,
				"commits": []any{map[string]any{"oid": oid("1")}}, "truncated": false,
				"files": []any{map[string]any{
					"path": "new.go", "path_raw": []byte("new.go"), "old_path": "old.go", "old_path_raw": []byte("old.go"),
					"status": "renamed", "additions": 1, "deletions": 0,
				}},
			})
		case "Bearer " + registerToken + " /-/api/v1/repos/acme/app/compare/file":
			want := url.Values{"base": {oid("3")}, "head": {oid("1")}, "path": {"new.go"}, "old_path": {"old.go"}}
			if r.URL.RawQuery != want.Encode() {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Margit-Merge-Base", oid("3"))
			w.Header().Set("Margit-Head-Oid", oid("1"))
			_, _ = io.WriteString(w, "@@ -0,0 +1 @@\n+package search\n")
		default:
			sessions.Config.Handler.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestServePullPages(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	db, file := newTestDatabase(t)
	if out, err := runDatabase(t, "bootstrap", "-database-dsn-file="+file); err != nil {
		t.Fatal(out)
	}
	actor := pulls.Actor{AccountID: testAccount, Subject: "oidc-0123456789abcdef0123456789abcdef:sentinel"}
	pr, err := pulls.Open(t.Context(), db, pulls.OpenRequest{
		RepositoryID: otherAccount, Opener: actor, IdempotencyKey: "open", Title: "Add search",
		SourceRef: "refs/heads/topic", TargetRef: "refs/heads/main",
		SourceOID: strings.Repeat("1", 40), TargetOID: strings.Repeat("2", 40), MergeBaseOID: strings.Repeat("3", 40),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pulls.AddComment(t.Context(), db, pulls.CommentRequest{
		Version: pulls.VersionRef{RepositoryID: otherAccount, PullRequestID: pr.ID, VersionID: pr.Version.ID},
		Author:  actor, IdempotencyKey: "comment", Body: "Why is this a list?",
		Position: pulls.Position{Path: "new.go", Side: "new", Line: 1},
	}); err != nil {
		t.Fatal(err)
	}

	p := newIdP(t)
	repos := pullStorage(t, p)
	var revoked atomic.Bool
	storage := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if revoked.Load() && strings.HasPrefix(r.URL.Path, "/-/api/v1/repos/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		repos.Config.Handler.ServeHTTP(w, r)
	}))
	defer storage.Close()
	args := append(flags(authArgs(t, p.URL)), "-storage-url="+storage.URL, "-database-dsn-file="+file,
		"-reviewer-secret-file="+writeFile(t, keyText(4)), "-storage-public-url=https://git.example.com")
	base, stop := startForge(t, args)
	session := wantSignIn(t, p, base, "login-1", "kn@netic.dk")
	changes := "/acme/app/pulls/" + pr.ID + "/versions/" + pr.Version.ID + "/changes"
	filePatch := changes + "?old_path=old.go&path=new.go"
	const position = "Version diff · new side · line 1 · <bdi>new.go</bdi>"
	for path, want := range map[string][]string{
		"/acme/app/pulls":          {"Add search", "Open", "topic", "main"},
		"/acme/app/pulls/" + pr.ID: {"Add search", "Open", "1111111", "2222222", "3333333", "Why is this a list?", position, "All commits", "new.go", " search</td>"},
	} {
		status, body := getPage(t, base, path, session)
		if status != http.StatusOK || strings.Contains(body, "Outdated") {
			t.Errorf("%s: status %d, want 200 and a current version:\n%s", path, status, body)
		}
		for _, s := range want {
			if !strings.Contains(body, s) {
				t.Errorf("%s: no %q in:\n%s", path, s, body)
			}
		}
		for _, s := range []string{testAccount, "sentinel", registerToken} {
			if strings.Contains(body, s) {
				t.Errorf("%s shows %q", path, s)
			}
		}
		if link := approvalLink(body); link != "" {
			t.Errorf("%s links an unregistered version to %s", path, link)
		}
	}
	if status, _ := getPage(t, base, "/acme/app/pulls/"+testAccount, session); status != http.StatusNotFound {
		t.Errorf("unknown pull request: status %d, want 404", status)
	}

	// A refresh between two pages of comments gives a notice, and its link shows
	// the new version.
	version := pulls.VersionRef{RepositoryID: otherAccount, PullRequestID: pr.ID, VersionID: pr.Version.ID}
	for i := range 30 {
		if _, err := pulls.AddComment(t.Context(), db, pulls.CommentRequest{
			Version: version, Author: actor, IdempotencyKey: fmt.Sprintf("comment-%d", i), Body: "Why?",
		}); err != nil {
			t.Fatal(err)
		}
	}
	path := "/acme/app/pulls/" + pr.ID
	_, body := getPage(t, base, path, session)
	_, rest, found := strings.Cut(body, `<a href="`+path+`?cursor=`)
	cursor, _, _ := strings.Cut(rest, `"`)
	if !found {
		t.Fatalf("no link to a second page in:\n%s", body)
	}
	if status, body := getPage(t, base, path+"?cursor="+cursor, session); status != http.StatusOK {
		t.Errorf("second page: status %d, want 200:\n%s", status, body)
	}
	if _, err := pulls.Refresh(t.Context(), db, pulls.RefreshRequest{
		Version: version, Author: actor, IdempotencyKey: "refresh",
		SourceOID: strings.Repeat("4", 40), TargetOID: strings.Repeat("2", 40), MergeBaseOID: strings.Repeat("3", 40),
	}); err != nil {
		t.Fatal(err)
	}
	if status, body := getPage(t, base, path+"?cursor="+cursor, session); status != http.StatusConflict || !strings.Contains(body, `<a href="`+path+`">`) {
		t.Errorf("second page after a refresh: status %d, want 409 and a link to the pull request:\n%s", status, body)
	}
	if status, body := getPage(t, base, path, session); status != http.StatusOK || !strings.Contains(body, "No comments found.") {
		t.Errorf("new version: status %d, want 200 and no comments:\n%s", status, body)
	}

	// The changes pages still show the first version. The new one has another
	// source commit, which storage has no answer for.
	for path, want := range map[string][]string{
		changes:   {pr.Version.ID, "1111111", "2222222", "3333333", "old.go", "new.go", "Renamed"},
		filePatch: {pr.Version.ID, "old.go", "new.go", "package search"},
	} {
		status, body := getPage(t, base, path, session)
		if status != http.StatusOK {
			t.Errorf("%s: status %d, want 200:\n%s", path, status, body)
		}
		for _, s := range want {
			if !strings.Contains(body, s) {
				t.Errorf("%s: no %q in:\n%s", path, s, body)
			}
		}
		for _, s := range []string{testAccount, "sentinel", registerToken} {
			if strings.Contains(body, s) {
				t.Errorf("%s shows %q", path, s)
			}
		}
	}

	// So does the page of the first version, with its comments and without a form.
	versions := path + "/versions"
	first := versions + "/" + pr.Version.ID
	for path, want := range map[string][]string{
		versions: {`<a href="` + first + `">`, `<span class="tag">Current</span>`, "1111111", "4444444"},
		first:    {"Earlier version", pr.Version.ID, "1111111", "Why is this a list?", position, " search</td>"},
	} {
		status, body := getPage(t, base, path, session)
		if status != http.StatusOK || strings.Contains(body, "<textarea") {
			t.Errorf("%s: status %d, want 200 and no form:\n%s", path, status, body)
		}
		for _, s := range want {
			if !strings.Contains(body, s) {
				t.Errorf("%s: no %q in:\n%s", path, s, body)
			}
		}
		for _, s := range []string{testAccount, "sentinel", registerToken} {
			if strings.Contains(body, s) {
				t.Errorf("%s shows %q", path, s)
			}
		}
	}

	// None of these pages opens without a session, or after the visitor lost access
	// to the repository.
	wantRefused := func(who string, cookie *http.Cookie, want int) {
		t.Helper()
		for _, path := range []string{changes, filePatch, versions, first} {
			status, body := getPage(t, base, path, cookie)
			// The sign-in link leads back to the address that the visitor sent.
			body = strings.ReplaceAll(body, "/-/login?"+url.Values{"to": {path}}.Encode()+`"`, `"`)
			if status != want || strings.Contains(body, "new.go") || strings.Contains(body, "package search") || strings.Contains(body, "1111111") {
				t.Errorf("%s, %s: status %d, want %d and no changes:\n%s", who, path, status, want, body)
			}
		}
	}
	wantRefused("anonymous", &http.Cookie{Name: "other", Value: "x"}, http.StatusUnauthorized)
	revoked.Store(true)
	wantRefused("without access", session, http.StatusNotFound)
	wantCleanLog(t, stop())
}

// The whole page of an outdated pull request, with a source that has diverged. The
// recorded version and its comments don't depend on what the branches do meanwhile, or on
// a slow comparison, but always on the last access check.
func TestPullPageWhileStorageAnswers(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	db, file := newTestDatabase(t)
	if out, err := runDatabase(t, "bootstrap", "-database-dsn-file="+file); err != nil {
		t.Fatal(out)
	}
	actor := pulls.Actor{AccountID: testAccount, Subject: "oidc-0123456789abcdef0123456789abcdef:sentinel"}
	pr, err := pulls.Open(t.Context(), db, pulls.OpenRequest{
		RepositoryID: otherAccount, Opener: actor, IdempotencyKey: "open", Title: "Add search",
		SourceRef: "refs/heads/topic", TargetRef: "refs/heads/main",
		SourceOID: strings.Repeat("1", 40), TargetOID: strings.Repeat("2", 40), MergeBaseOID: strings.Repeat("3", 40),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pulls.AddComment(t.Context(), db, pulls.CommentRequest{
		Version: pulls.VersionRef{RepositoryID: otherAccount, PullRequestID: pr.ID, VersionID: pr.Version.ID},
		Author:  actor, IdempotencyKey: "comment", Body: "Why is this a list?",
	}); err != nil {
		t.Fatal(err)
	}
	setState := func(state string) {
		if _, err := db.ExecContext(t.Context(), `UPDATE margit_collaboration.pull_requests SET state = $1`, state); err != nil {
			t.Errorf("set the state %s: %v", state, err)
		}
	}

	const (
		diff     = " search</td>"
		rebase   = "Rebase the source branch onto the target branch and push it."
		failed   = "The branches can&#39;t be compared right now"
		noDiff   = "The diff can&#39;t be read right now."
		recorded = "Why is this a list?"
	)
	path := openPath + "/" + pr.ID
	stall := func(r *http.Request) { <-r.Context().Done() }
	for name, tt := range map[string]struct {
		state string        // open if empty
		left  time.Duration // of the page's time, or all of it if 0

		refs, diff func(r *http.Request, revoke func()) // run before the answer
		compares   int32                                // of the branches

		status     int
		want, miss []string
		form       bool
	}{
		"merge canceled": {
			state: "merging", refs: func(*http.Request, func()) { setState("open") }, compares: 1,
			status: http.StatusOK, want: []string{recorded, diff, rebase}, miss: []string{failed}, form: true,
		},

		// The recorded diff can need 20 seconds, and the access checks around it 10.
		"no time to compare": {
			left: 29 * time.Second, compares: 0,
			status: http.StatusOK, want: []string{recorded, diff, failed}, miss: []string{noDiff},
		},
		"diff stalls": {
			left: 6 * time.Second, diff: func(r *http.Request, _ func()) { stall(r) },
			status: http.StatusOK, want: []string{recorded, noDiff, failed}, miss: []string{diff},
		},
		"access ends while the diff stalls": {
			left: 6 * time.Second, diff: func(r *http.Request, revoke func()) { revoke(); stall(r) },
			status: http.StatusNotFound, miss: []string{recorded, diff, "Add search", "1111111"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			setState(cmp.Or(tt.state, "open"))
			p := newIdP(t)
			storage := &sessionRegisterStorage{t: t, next: commentStorage(t, p).Config.Handler, tip: strings.Repeat("4", 40)}
			var revoked atomic.Bool
			var compares atomic.Int32
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var hook func(*http.Request, func())
				switch route, _ := strings.CutPrefix(r.URL.Path, "/-/api/v1/repos/acme/app"); {
				case route == "/refs":
					hook = tt.refs
				case route == "/compare" && strings.HasPrefix(r.URL.Query().Get("head"), "refs/"):
					compares.Add(1)
				case route == "/compare":
					hook = tt.diff
				case route == "" && revoked.Load():
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if hook != nil {
					hook(r, func() { revoked.Store(true) })
				}
				storage.ServeHTTP(w, r)
			}))
			defer srv.Close()

			c := config(authArgs(t, p.URL))
			secrets, err := c.readSecrets()
			if err != nil {
				t.Fatal(err)
			}
			auth, err := newAuth(t.Context(), c, secrets, srv.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			showPulls(auth, db, "", nil)
			allowForms(auth, db, keyText(4), "forge:"+keyText(5), nil)
			ui := webui.New(client.New(srv.URL, nil, nil), auth, nil, "", slog.New(slog.DiscardHandler))

			// serve has no flag for a page's time, so the request brings a shorter one.
			forge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == path && tt.left != 0 {
					ctx, cancel := context.WithTimeout(r.Context(), tt.left)
					defer cancel()
					r = r.WithContext(ctx)
				}
				ui.ServeHTTP(w, r)
			}))
			defer forge.Close()

			session := wantSignIn(t, p, forge.URL, "login-1", "kn@netic.dk")
			status, body := getPage(t, forge.URL, path, session)
			if status != tt.status || compares.Load() != tt.compares || (formIn(body, path+"/versions") != nil) != tt.form {
				t.Errorf("status %d with %d comparisons of the branches, want %d with %d and a refresh form %v:\n%s",
					status, compares.Load(), tt.status, tt.compares, tt.form, body)
			}
			for _, s := range tt.want {
				if !strings.Contains(body, s) {
					t.Errorf("no %q in:\n%s", s, body)
				}
			}
			for _, s := range tt.miss {
				if strings.Contains(body, s) {
					t.Errorf("%q in:\n%s", s, body)
				}
			}
		})
	}
}

// The private branches stay readable with collaboration off or its database down.
// Nothing listens on the DSN's port.
func TestServePullPagesWithoutDatabase(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	p := newIdP(t)
	args := append(flags(authArgs(t, p.URL)), "-storage-url="+pullStorage(t, p).URL)
	dsn := "-database-dsn-file=" + writeFile(t, "postgres://sentinel:sentinel@127.0.0.1:1/sentinel?sslmode=disable")
	for _, tt := range []struct {
		extra []string
		pulls int
	}{
		{nil, http.StatusNotFound},
		{[]string{"-projected-repository=" + otherAccount}, http.StatusNotFound},
		{[]string{dsn}, http.StatusNotFound},
		{[]string{dsn, "-reviewer-secret-file=" + writeFile(t, keyText(4))}, http.StatusServiceUnavailable},
	} {
		base, stop := startForge(t, append(slices.Clone(args), tt.extra...))
		session := wantSignIn(t, p, base, "login-1", "kn@netic.dk")
		for _, path := range []string{"/acme/app/pulls", "/acme/app/pulls/" + testAccount} {
			if status, body := getPage(t, base, path, session); status != tt.pulls || strings.Contains(body, "sentinel") {
				t.Errorf("%s: status %d, want %d:\n%s", path, status, tt.pulls, body)
			}
		}

		const branches = "/acme/app/branches/"
		if status, body := getPage(t, base, branches, session); status != http.StatusOK || !strings.Contains(body, "<bdi>topic</bdi>") {
			t.Errorf("signed in: status %d, want 200 and the private branch:\n%s", status, body)
		}
		if status, body := getPage(t, base, branches, &http.Cookie{Name: "other", Value: "x"}); status != http.StatusNotFound || strings.Contains(body, "topic") {
			t.Errorf("anonymous: status %d, want 404 without the private branch:\n%s", status, body)
		}
		wantCleanLog(t, stop())
	}
}

// suspendedAccount is the one that commentStorage doesn't report as active.
const suspendedAccount = "01JS0000000000000000000000"

// commentStorage is pullStorage for a session created with write access.
func commentStorage(t *testing.T, p *fakeIdP) *httptest.Server {
	t.Helper()
	repos := pullStorage(t, p)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") + " " + r.URL.Path {
		case "Bearer " + keyText(1) + " /-/sessions":
			var in struct {
				Write bool `json:"write"`
			}
			if err := json.UnmarshalRead(r.Body, &in); err != nil || !in.Write {
				t.Errorf("session created with write %v, %v", in.Write, err)
			}
		case "Bearer " + keyText(1) + " /-/sessions/write-access":
			writeJSON(w, map[string]string{"repository_id": otherAccount})
			return
		case "Bearer " + registerToken + " /-/api/v1/repos/acme/unreadable":
			w.WriteHeader(http.StatusForbidden)
			return
		case "Bearer " + keyText(1) + " /-/sessions/active-accounts":
			var in struct {
				AccountIDs []string `json:"account_ids"`
			}
			if err := json.UnmarshalRead(r.Body, &in); err != nil || r.Header.Get("Margit-Reviewer-Client") != keyText(4) {
				t.Errorf("active accounts request with a wrong secret or body: %v", err)
			}
			active := slices.DeleteFunc(in.AccountIDs, func(id string) bool { return id == suspendedAccount })
			writeJSON(w, map[string]any{"repository_id": otherAccount, "account_ids": active})
			return
		}
		repos.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestServeComment comments, replies and closes with the forms of the page.
func TestServeComment(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	db, file := newTestDatabase(t)
	if out, err := runDatabase(t, "bootstrap", "-database-dsn-file="+file); err != nil {
		t.Fatal(out)
	}
	pr, err := pulls.Open(t.Context(), db, pulls.OpenRequest{
		RepositoryID: otherAccount, Opener: pulls.Actor{AccountID: testAccount, Subject: "oidc-0123456789abcdef0123456789abcdef:sentinel"}, IdempotencyKey: "open", Title: "Add search",
		SourceRef: "refs/heads/topic", TargetRef: "refs/heads/main",
		SourceOID: strings.Repeat("1", 40), TargetOID: strings.Repeat("2", 40), MergeBaseOID: strings.Repeat("3", 40),
	})
	if err != nil {
		t.Fatal(err)
	}

	p := newIdP(t)
	args := append(flags(authArgs(t, p.URL)), "-storage-url="+commentStorage(t, p).URL, "-database-dsn-file="+file,
		"-reviewer-secret-file="+writeFile(t, keyText(4)), "-browser-pull-requests")
	base, stop := startForge(t, args)
	session := wantSignIn(t, p, base, "login-1", "kn@netic.dk")
	path := "/acme/app/pulls/" + pr.ID
	hidden := regexp.MustCompile(`<input type="hidden" name="([^"]+)" value="([^"]+)">`)

	// fill adds the hidden fields of the page's first form of a class to form.
	fill := func(class string, form url.Values) url.Values {
		t.Helper()
		_, body := getPage(t, base, path, session)
		_, body, ok := strings.Cut(body, `<form class="`+class+`"`)
		if !ok {
			t.Fatalf("no %s form", class)
		}
		body, _, _ = strings.Cut(body, "</form>")
		for _, m := range hidden.FindAllStringSubmatch(body, -1) {
			form.Set(m[1], m[2])
		}
		return form
	}
	form := fill("comment", url.Values{"body": {"Why?\r\nReally."}})

	send := func(route string, form url.Values) (status int, location, body string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+path+route, strings.NewReader(form.Encode()))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.AddCookie(&http.Cookie{Name: session.Name, Value: session.Value})
		hc := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, resp.Header.Get("Location"), string(b)
	}
	post := func(route string, form url.Values) {
		t.Helper()
		if status, location, body := send(route, form); status != http.StatusSeeOther || location != path {
			t.Fatalf("status %d, Location %q:\n%s", status, location, body)
		}
	}

	// The intent value of the API is no form token.
	stolen := maps.Clone(form)
	stolen.Set("csrf", pulls.WriteIntent(csrfKey, testAccount, otherAccount))
	if status, _, body := send("/comments", stolen); status != http.StatusForbidden {
		t.Errorf("intent value as form token: status %d, want 403:\n%s", status, body)
	}

	// A retry of the same form posts nothing new.
	post("/comments", form)
	post("/comments", form)
	comments, _, err := pulls.ListComments(t.Context(), db, pulls.VersionRef{RepositoryID: otherAccount, PullRequestID: pr.ID, VersionID: pr.Version.ID}, "", 10)
	if err != nil || len(comments) != 1 || comments[0].Body != "Why?\nReally." || comments[0].Author.AccountID != testAccount {
		t.Errorf("got %+v, %v, want one comment", comments, err)
	}
	if _, body := getPage(t, base, path, session); !strings.Contains(body, "Why?\nReally.") {
		t.Errorf("no comment in:\n%s", body)
	}

	// The page now has a form to reply to the comment.
	form = fill("reply", url.Values{"body": {"Really not."}})
	post("/comments", form)
	post("/comments", form)

	// A clock adjustment can sort the reply before its parent.
	all, _, err := pulls.ListComments(t.Context(), db, pulls.VersionRef{RepositoryID: otherAccount, PullRequestID: pr.ID, VersionID: pr.Version.ID}, "", 10)
	reply := slices.IndexFunc(all, func(c pulls.Comment) bool { return c.ParentID == comments[0].ID })
	if err != nil || len(all) != 2 || reply < 0 || all[reply].Body != "Really not." {
		t.Errorf("got %+v, %v, want the comment and one reply", all, err)
	}
	if _, body := getPage(t, base, path, session); !strings.Contains(body, `In reply to <a href="#comment-`+comments[0].ID+`">`) {
		t.Errorf("no reply in:\n%s", body)
	}

	// The session opened the pull request, so the page has the form for its
	// description.
	form = fill("describe", url.Values{"description": {"Finds\r\nfiles."}})
	post("/description", form)
	post("/description", form)
	if got, err := pulls.Get(t.Context(), db, otherAccount, pr.ID); err != nil || got.Description != "Finds\nfiles." || got.DescriptionRevision != 2 {
		t.Errorf("got %+v, %v, want one edit", got, err)
	}
	if _, err := db.ExecContext(t.Context(), `UPDATE margit_collaboration.pull_requests SET opener_account_id = $1`, otherAccount); err != nil {
		t.Fatal(err)
	}
	if _, body := getPage(t, base, path, session); strings.Contains(body, "describe") || !strings.Contains(body, "Finds\nfiles.") {
		t.Errorf("want the description without a form for another opener:\n%s", body)
	}

	// An API comment under the key of a close form makes that form useless. The
	// page must not claim that the pull request changed, because it is still open.
	used := fill("close", url.Values{})
	if _, err := pulls.AddComment(t.Context(), db, pulls.CommentRequest{
		Version: pulls.VersionRef{RepositoryID: otherAccount, PullRequestID: pr.ID, VersionID: pr.Version.ID},
		Author:  pulls.Actor{AccountID: testAccount, Subject: "oidc-0123456789abcdef0123456789abcdef:sentinel"}, IdempotencyKey: used.Get("idempotency_key"), Body: "From the API",
	}); err != nil {
		t.Fatal(err)
	}
	if status, _, body := send("/close", used); status != http.StatusConflict || !strings.Contains(body, "already used for another request") {
		t.Errorf("used key: status %d, want 409:\n%s", status, body)
	}
	if got, err := pulls.Get(t.Context(), db, otherAccount, pr.ID); err != nil || got.State != "open" {
		t.Errorf("got %+v, %v, want the pull request open", got, err)
	}

	// The first of two close forms wins, and its retry gets the same answer.
	first, second := fill("close", url.Values{}), fill("close", url.Values{})
	setState := func(state string) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), `UPDATE margit_collaboration.pull_requests SET state = $1`, state); err != nil {
			t.Fatal(err)
		}
	}

	// A pending merge refuses the first form, and its key works after a cancellation.
	setState("merging")
	if status, _, body := send("/close", first); status != http.StatusConflict || !strings.Contains(body, "Merge pending") ||
		!strings.Contains(body, first.Get("idempotency_key")) {
		t.Errorf("pending merge: status %d, want 409 and the same form:\n%s", status, body)
	}
	for state, label := range map[string]string{"merging": "Merging", "merged": "Merged"} {
		setState(state)
		for _, page := range []string{path, "/acme/app/pulls"} {
			if _, body := getPage(t, base, page, session); !strings.Contains(body, `<span class="tag">`+label+`</span>`) ||
				strings.Contains(body, `<form class="close"`) {
				t.Errorf("%s: want the state %s and no close form:\n%s", page, label, body)
			}
		}
	}
	setState("open")
	post("/close", first)
	post("/close", first)
	if status, _, body := send("/close", second); status != http.StatusConflict || !strings.Contains(body, "closed, merged or refreshed") {
		t.Errorf("second form: status %d, want 409:\n%s", status, body)
	}
	if got, err := pulls.Get(t.Context(), db, otherAccount, pr.ID); err != nil || got.State != "closed" || got.Version != pr.Version {
		t.Errorf("got %+v, %v, want the pull request closed at its version", got, err)
	}
	if _, body := getPage(t, base, path, session); strings.Contains(body, `<form class="close"`) || !strings.Contains(body, `<form class="comment"`) {
		t.Errorf("want only a comment form on a closed pull request:\n%s", body)
	}
	log := stop()
	if strings.Contains(log, "Really") {
		t.Errorf("the comment is in the log:\n%s", log)
	}
	wantCleanLog(t, log)
}

func TestServeProjection(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	db, file := newTestDatabase(t)
	for _, cmd := range []string{"bootstrap", "bootstrap-projection"} {
		if out, err := runDatabase(t, cmd, "-database-dsn-file="+file); err != nil {
			t.Fatal(out)
		}
	}
	p := newIdP(t)
	args := append(flags(authArgs(t, p.URL)), "-storage-url="+pullStorage(t, p).URL, "-database-dsn-file="+file,
		"-reviewer-secret-file="+writeFile(t, keyText(4)), "-projected-repository="+testAccount, "-projected-repository="+otherAccount)
	base, stop := startForge(t, args)
	defer func() { wantCleanLog(t, stop()) }()
	session := wantSignIn(t, p, base, "login-1", "kn@netic.dk")
	check := func(want int) {
		t.Helper()
		if status, _ := getPage(t, base, "/acme/app/pulls", session); status != want {
			t.Fatalf("pulls: %d, want %d", status, want)
		}
		if status, body := getPage(t, base, "/acme/app/branches/", session); status != http.StatusOK || !strings.Contains(body, "<bdi>topic</bdi>") {
			t.Fatalf("branches: %d", status)
		}
	}
	// A restore can predate enrollment even though every pod expects the ID.
	check(http.StatusServiceUnavailable)
	if _, err := db.ExecContext(t.Context(), `SELECT margit_projection.operate('enroll',$1,NULL,NULL,'01JF0000000000000000000002',false)`, otherAccount); err != nil {
		t.Fatal(err)
	}
	check(http.StatusServiceUnavailable)
	if _, err := db.ExecContext(t.Context(), `UPDATE margit_projection.control SET target_seq=1,target_id='v1:'||repeat('a',96),cursor_seq=1,cursor_id='v1:'||repeat('a',96);
 SELECT margit_projection.operate('open',repository_id,state,generation,NULL,true) FROM margit_projection.control`); err != nil {
		t.Fatal(err)
	}
	check(http.StatusOK)
	if _, err := db.ExecContext(t.Context(), `SELECT margit_projection.block_if_current(repository_id,generation,'01JF0000000000000000000003') FROM margit_projection.control`); err != nil {
		t.Fatal(err)
	}
	check(http.StatusServiceUnavailable)
}
