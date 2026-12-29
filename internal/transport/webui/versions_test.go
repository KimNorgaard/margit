package webui_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/transport/webui"
	"github.com/KimNorgaard/margit/pkg/client"
)

const versionPath = versionsPath + "/" + versionID

// versionStore is behind the version pages. It has the version versionID and the
// current one, testVersionID.
type versionStore struct {
	pullStore

	page    webui.VersionPage
	version webui.VersionDetails
}

// newVersionEnv is newFormEnv with version pages, a storage origin for links to
// approve, and a page of comments on versionID.
func newVersionEnv(t *testing.T) (*formEnv, *versionStore) {
	t.Helper()
	e := newFormEnv(t)
	pr := e.pulls.details.PullRequest
	version := func(id string, hour, source int) webui.PullVersion {
		return webui.PullVersion{
			ID: id, CreatedAt: time.Date(2026, 12, 23, hour, 0, 0, 0, time.UTC), SourceRef: pr.SourceRef, TargetRef: pr.TargetRef,
			SourceOID: oid(source), TargetOID: oid(1), MergeBaseOID: oid(2),
		}
	}
	old := version(versionID, 12, 4)
	s := &versionStore{
		page: webui.VersionPage{Versions: []webui.PullVersion{version(testVersionID, 13, 5), old}, CurrentID: testVersionID},
		version: webui.VersionDetails{PullRequest: pr, Version: old, Comments: []webui.PullComment{
			{ID: firstComment, ParentID: secondComment, Body: "Early."},
			{ID: secondComment, ParentID: olderComment, Body: "Late."},
		}},
	}
	e.auth.ListVersions = func(ctx context.Context, c *client.Client, org, repo, id, cursor string) (webui.VersionPage, error) {
		if err := s.check(ctx, c, org, repo, cursor); err != nil {
			return webui.VersionPage{}, err
		}
		if id != pullID {
			return webui.VersionPage{}, refused(http.StatusNotFound)
		}
		return s.page, nil
	}
	e.auth.ReadVersion = func(ctx context.Context, c *client.Client, org, repo, id, version, cursor string) (*webui.VersionDetails, string, error) {
		if err := s.check(ctx, c, org, repo, cursor); err != nil {
			return nil, "", err
		}
		if id != pullID || version != s.version.Version.ID {
			return nil, "", refused(http.StatusNotFound)
		}
		return &s.version, s.next, nil
	}
	e.auth.StorageOrigin = "https://git.example.com"
	e.pulls.details.Registered = true
	e.pod = e.pullPod(e.pulls)
	return e, s
}

func TestVersions(t *testing.T) {
	e, s := newVersionEnv(t)
	_, body := e.b.get(t, e.pod, secretPull)
	if got := href(t, body, "Versions"); got != versionsPath {
		t.Errorf("the pull request links to %q, want %q", got, versionsPath)
	}

	const (
		current  = `<li><a href="` + secretPull + `">2026-12-23 13:00 &#43;0000</a> <span class="tag">Current</span> <span class="muted">`
		earlier  = `<li><a href="` + versionPath + `">2026-12-23 12:00 &#43;0000</a> <span class="muted">`
		selected = `<li><a href="` + versionPath + `" aria-current="true">2026-12-23 12:00 &#43;0000</a> <span class="tag">Selected</span> <span class="muted">`
	)
	w, body := e.b.get(t, e.pod, versionsPath)
	if w.Code != http.StatusOK || strings.Contains(body, "Selected") || strings.Contains(body, `aria-label="Pages of`) {
		t.Errorf("status %d, want 200 with nothing selected and one page:\n%s", w.Code, body)
	}
	contains(t, body, current, earlier, "<bdi>topic</bdi> at <code>"+oid(4)[:7]+"</code>", "<code>"+versionID+"</code>",
		`<a href="/acme/secret/pulls" aria-current="page">Pull requests</a>`)

	// The mark survives paging, also when the version is on another page.
	s.page.Next = "a.b+/"
	_, body = e.b.get(t, e.pod, versionsPath+"?version="+versionID)
	contains(t, body, current, selected, "You came from version <code>"+versionID+"</code>.")
	next, err := url.Parse(href(t, body, "Older"))
	if want := (url.Values{"version": {versionID}, "cursor": {s.page.Next}}); err != nil || next.Path != versionsPath || next.Query().Encode() != want.Encode() {
		t.Fatalf("next page %v, %v, want %v", next, err, want)
	}
	s.page.Versions, s.page.Next = nil, ""
	_, body = e.b.get(t, e.pod, next.String())
	if got := href(t, body, "Newest"); s.cursor != "a.b+/" || got != versionsPath+"?version="+versionID {
		t.Errorf("cursor %q, first page %q", s.cursor, got)
	}
	contains(t, body, "No versions found.", "You came from version <code>"+versionID+"</code>.")

	s.err = refused(http.StatusConflict)
	w, body = e.b.get(t, e.pod, next.String())
	if got := href(t, body, "Show the current version"); w.Code != http.StatusConflict || got != secretPull {
		t.Errorf("after a refresh: status %d, link to %q", w.Code, got)
	}
}

// The page of a version shows that version alone, and never a form or a link to
// approve, although the visitor may write.
func TestVersionPage(t *testing.T) {
	e, s := newVersionEnv(t)
	var err error
	review, last := newReview(), webui.DiffRequest{}
	read := readReview(review, &err)
	e.auth.ReadReview = func(ctx context.Context, c *client.Client, r webui.DiffRequest) (webui.Review, error) {
		last = r
		return read(ctx, c, r)
	}
	e.auth.ReadChanges = func(context.Context, *client.Client, webui.DiffRequest) (*webui.Comparison, error) {
		return review.Changes, nil
	}
	e.pod = e.pullPod(e.pulls)
	if _, body := e.b.get(t, e.pod, secretPull); commentForm(t, body) == nil || !strings.Contains(body, ">Approve</a>") {
		t.Fatalf("the pull request has no form or link to approve:\n%s", body)
	}

	for _, tt := range []struct {
		current   bool
		tag, link string
	}{{false, "Earlier version", "Open the current version"}, {true, "Current version", "Open the pull request"}} {
		s.version.Current = tt.current
		w, body := e.b.get(t, e.pod, versionPath)
		want := webui.DiffRequest{Org: "acme", Repo: "secret", ID: pullID, Version: versionID}
		if w.Code != http.StatusOK || last != want {
			t.Errorf("%s: status %d, read %+v, want %+v", tt.tag, w.Code, last, want)
		}
		contains(t, body, `<span class="tag">Open</span> <span class="tag">`+tt.tag+`</span>`, "<code>"+versionID+"</code>, recorded 2026-12-23 12:00",
			`href="/acme/secret/commit/`+oid(4)+`"`, "<h2>Comments on this version</h2>", `<table class="unified"`,
			`<a href="/acme/secret/blob/f?ref=`+oid(4)+`">View file</a>`,
			`In reply to <a href="#comment-`+secondComment+`"><code>`+secondComment+`</code></a></p><div class="message" dir="auto">Early.`,
			`In reply to <code>`+olderComment+`</code> on another page</p><div class="message" dir="auto">Late.`)
		if got := href(t, body, tt.link); got != secretPull {
			t.Errorf("%s: link to the pull request %q", tt.tag, got)
		}
		if got := href(t, body, "Versions"); got != versionsPath+"?version="+versionID {
			t.Errorf("%s: link to the versions %q", tt.tag, got)
		}

		// Only the sign-out form is left.
		if strings.Count(body, "<form") != 1 || strings.Contains(body, "idempotency_key") || strings.Contains(body, ">Approve</a>") ||
			strings.Contains(body, ">Reviewers</a>") || strings.Contains(body, "Why?") {
			t.Errorf("%s: a form, a link to approve or a comment on the current version:\n%s", tt.tag, body)
		}
	}

	// Even when viewing a single commit, a line comment refers to the version's diff.
	s.version.Comments = append(s.version.Comments, webui.PullComment{
		ID: olderComment, Body: "Before the rename.",
		Position: webui.CommentPosition{Path: "<b>\xff.go", Side: "old", Line: 42},
	})
	s.next = "next"
	_, body := e.b.get(t, e.pod, versionPath+"?commit="+oid(4)+"&cursor=c&diff=split&path=junk")
	contains(t, body, "Version diff · old side · line 42 · <bdi>&lt;b&gt;\uFFFD.go</bdi> <code>&#34;&lt;b&gt;\\xff.go&#34;</code>")
	if strings.Count(body, "Version diff ·") != 1 {
		t.Errorf("want a position only on the line comment:\n%s", body)
	}

	// Each link keeps the version and the other choices.
	for label, want := range map[string]url.Values{
		"All commits":    {"cursor": {"c"}, "diff": {"split"}},
		"third":          {"commit": {oid(5)}, "cursor": {"c"}, "diff": {"split"}},
		"First comments": {"commit": {oid(4)}, "diff": {"split"}},
		"Newer":          {"commit": {oid(4)}, "cursor": {"next"}, "diff": {"split"}},
	} {
		u, err := url.Parse(href(t, body, label))
		if err != nil || u.Path != versionPath || u.Query().Encode() != want.Encode() {
			t.Errorf("%s links to %v, %v, want %s", label, u, err, want.Encode())
		}
	}

	// The list of changed files links back to the version.
	_, body = e.b.get(t, e.pod, changesPath)
	if got := href(t, body, "This version"); got != versionPath {
		t.Errorf("the changes link to %q, want %q", got, versionPath)
	}

	err = refused(http.StatusConflict)
	w, body := e.b.get(t, e.pod, versionPath+"?commit="+oid(3))
	if w.Code != http.StatusNotFound {
		t.Errorf("unlisted commit: status %d, want 404", w.Code)
	}
	contains(t, body, "This version of the pull request doesn&#39;t list this commit.")
}

func TestVersionPagesRefused(t *testing.T) {
	e, s := newVersionEnv(t)
	for _, path := range []string{versionsPath, versionPath} {
		if w, body := (browser{}).get(t, e.pod, path); w.Code != http.StatusUnauthorized || s.calls != 0 || strings.Contains(body, "topic") {
			t.Errorf("%s, anonymous: status %d, %d reads, want 401 and none", path, w.Code, s.calls)
		}
		for _, query := range []string{"cursor=a&cursor=b", "cursor=%zz"} {
			if w, _ := e.b.get(t, e.pod, path+"?"+query); w.Code != http.StatusNotFound || s.calls != 0 {
				t.Errorf("%s?%s: status %d, %d reads, want 404 and none", path, query, w.Code, s.calls)
			}
		}
	}
	for _, path := range []string{
		versionsPath + "?version=x", versionsPath + "?version=", versionsPath + "?version=" + versionID + "&version=" + versionID,
		versionPath + "?commit=main", versionPath + "?commit=" + oid(4) + "&commit=" + oid(4),
	} {
		if w, _ := e.b.get(t, e.pod, path); w.Code != http.StatusNotFound || s.calls != 0 {
			t.Errorf("%s: status %d, %d reads, want 404 and none", path, w.Code, s.calls)
		}
	}
	for _, path := range []string{versionsPath + "/" + pullID, "/acme/secret/pulls/" + versionID + "/versions"} {
		if w, _ := e.b.get(t, e.pod, path); w.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", path, w.Code)
		}
	}
	for status, want := range map[int]int{401: 401, 403: 404, 404: 404, 422: 404, 429: 503, 503: 503} {
		s.err = refused(status)
		for _, path := range []string{versionsPath, versionPath} {
			if w, body := e.b.get(t, e.pod, path); w.Code != want || strings.Contains(body, "topic") {
				t.Errorf("%s refused with %d: status %d, want %d without the record", path, status, w.Code, want)
			}
		}
	}

	// Without the functions there is neither a page nor a link.
	e.auth.ListVersions, e.auth.ReadVersion = nil, nil
	pod := e.pullPod(e.pulls)
	for _, path := range []string{versionsPath, versionPath} {
		if w, _ := e.b.get(t, pod, path); w.Code != http.StatusNotFound {
			t.Errorf("%s without the functions: status %d, want 404", path, w.Code)
		}
	}
	if _, body := e.b.get(t, pod, secretPull); strings.Contains(body, ">Versions</a>") {
		t.Errorf("a link to a page that doesn't exist:\n%s", body)
	}
}

// FuzzVersionsQuery checks that a query of either version page is refused with 404
// before any read if it is malformed, or if a value that the page takes is invalid
// or repeated, and that any other leads to one read with the values it holds.
func FuzzVersionsQuery(f *testing.F) {
	for _, seed := range []string{
		"", "version=" + versionID, "version=" + versionID + "&%76ersion=" + versionID, "version=", "version=x", "version", "version=" + versionID + "%0A",
		"commit=" + oid(4), "commit=" + oid(4) + "&%63ommit=" + oid(4), "commit=", "commit=main", "commit=" + oid(4) + "%0A",
		"cursor=a.b%2B/", "cursor=a&%63ursor=a", "cursor=", "cursor&cursor", "cursor=%zz", "cursor=a;version=x", "version=" + versionID + "&cursor=a",
		"commit=" + oid(4) + "&cursor=a", "diff=split&diff=invalid", "wrap=1&wrap=2", "Version=x", "other=a&other=b", "other=%zz",
	} {
		f.Add(seed)
	}

	// Storage only exchanges the session, because the reads are fakes.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"token":"mgt_01J00000000000000000000000"}`)
	}))
	f.Cleanup(srv.Close)
	var cursors, commits []string
	pod := webui.New(client.New(srv.URL, nil, srv.Client()), &webui.Auth{
		Origin:   forgeOrigin,
		Sessions: client.NewSessions(srv.URL, forgeSecret, srv.Client()),
		ListPulls: func(context.Context, *client.Client, string, string, string) ([]webui.PullRequest, string, error) {
			return nil, "", errors.New("not used")
		},
		ReadPull: func(context.Context, *client.Client, string, string, string, string) (*webui.PullDetails, string, error) {
			return nil, "", errors.New("not used")
		},
		ListVersions: func(_ context.Context, _ *client.Client, _, _, _, cursor string) (webui.VersionPage, error) {
			cursors = append(cursors, cursor)
			return webui.VersionPage{}, nil
		},
		ReadVersion: func(_ context.Context, _ *client.Client, _, _, _, _, cursor string) (*webui.VersionDetails, string, error) {
			cursors = append(cursors, cursor)
			return &webui.VersionDetails{Version: webui.PullVersion{ID: versionID}}, "", nil
		},
		ReadReview: func(_ context.Context, _ *client.Client, r webui.DiffRequest) (webui.Review, error) {
			commits = append(commits, r.Commit)
			return webui.Review{Err: refused(http.StatusUnprocessableEntity)}, nil
		},
	}, nil, "", slog.New(slog.DiscardHandler))
	session := browser{sessionCookie: fmt.Sprintf("01J%023d.%s", 0, strings.Repeat("A", 43))}

	isID := func(s string) bool {
		return len(s) == 26 && s[0] <= '7' && strings.Trim(s, "0123456789ABCDEFGHJKMNPQRSTVWXYZ") == ""
	}
	isOID := func(s string) bool { return len(s) == 40 && strings.Trim(s, "0123456789abcdef") == "" }
	f.Fuzz(func(t *testing.T, query string) {
		if len(query) > 7<<10 {
			t.Skip("the URL is too long for a page")
		}
		q, err := url.ParseQuery(query)
		for _, page := range []struct {
			path, param string
			valid       func(string) bool
		}{{versionsPath, "version", isID}, {versionPath, "commit", isOID}} {
			cursors, commits = nil, nil
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, page.path, nil)
			r.URL.RawQuery, r.RequestURI = query, page.path+"?"+query
			w, body := session.do(t, pod, r)

			values := q[page.param]
			if err != nil || len(q["cursor"]) > 1 || len(values) > 1 || len(values) == 1 && !page.valid(values[0]) {
				if w.Code != http.StatusNotFound || len(cursors)+len(commits) != 0 {
					t.Fatalf("%s?%q: status %d, cursors %q, commits %q, want 404 and no read", page.path, query, w.Code, cursors, commits)
				}
				continue
			}
			if w.Code != http.StatusOK || !slices.Equal(cursors, []string{q.Get("cursor")}) {
				t.Fatalf("%s?%q: status %d, cursors %q", page.path, query, w.Code, cursors)
			}
			if page.param == "commit" && !slices.Equal(commits, []string{q.Get("commit")}) {
				t.Fatalf("%s?%q: commits %q", page.path, query, commits)
			}
			if page.param == "version" && strings.Contains(body, "You came from version <code>"+q.Get("version")+"</code>") != (len(values) == 1) {
				t.Fatalf("%s?%q: wrong selected version:\n%s", page.path, query, body)
			}
		}
	})
}

func TestHostileVersions(t *testing.T) {
	e, s := newVersionEnv(t)
	const script = "<script>alert(1)</script>"
	s.page.Versions[0].SourceRef = "refs/heads/" + script + "\u202e"
	s.version.Title, s.version.SourceRef = script, "refs/heads/"+script+"\u202e"
	s.version.Comments[0].Body = script + "\u202e"
	for _, path := range []string{versionsPath, versionPath} {
		_, body := e.b.get(t, e.pod, path)
		if strings.Contains(body, script) || strings.Contains(body, "\u202e") {
			t.Errorf("%s: unescaped text:\n%s", path, body)
		}
		contains(t, body, "&lt;script&gt;")
	}
}
