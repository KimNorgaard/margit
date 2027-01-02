package webui_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/transport/webui"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

const pullID = "01JP0000000000000000000000"

// refused is an error as from internal/forge/pulls.
type refused int

func (refused) Error() string     { return "refused" }
func (r refused) HTTPStatus() int { return int(r) }

// pullStore is behind the pull request pages. It asks storage for the
// repository with the visitor's client, as the real one does.
type pullStore struct {
	list    []webui.PullRequest
	details *webui.PullDetails
	next    string
	err     error

	calls  int
	cursor string // of the last call
}

func (s *pullStore) check(ctx context.Context, c *client.Client, org, repo, cursor string) error {
	s.calls++
	s.cursor = cursor
	if s.err != nil {
		return s.err
	}
	_, err := c.GetRepo(ctx, org, repo)
	return err
}

// pullPod returns a pod of e with pull request pages.
func (e *authEnv) pullPod(s *pullStore) http.Handler {
	auth := e.auth
	auth.ListPulls = func(ctx context.Context, c *client.Client, org, repo, cursor string) ([]webui.PullRequest, string, error) {
		if err := s.check(ctx, c, org, repo, cursor); err != nil {
			return nil, "", err
		}
		return s.list, s.next, nil
	}
	auth.ReadPull = func(ctx context.Context, c *client.Client, org, repo, id, cursor string) (*webui.PullDetails, string, error) {
		if err := s.check(ctx, c, org, repo, cursor); err != nil {
			return nil, "", err
		}
		if id != pullID {
			return nil, "", refused(http.StatusNotFound)
		}
		return s.details, s.next, nil
	}
	return e.pod(auth)
}

func newPullStore() *pullStore {
	pr := webui.PullRequest{
		ID: pullID, Title: "Add search", State: "open", CreatedAt: time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC),
		SourceRef: "refs/heads/topic", TargetRef: mainRef,
	}
	return &pullStore{
		list: []webui.PullRequest{pr},
		details: &webui.PullDetails{
			PullRequest: pr, SourceOID: oid(5), TargetOID: oid(1), MergeBaseOID: oid(2),
			Comments: []webui.PullComment{{Body: "Why?\nReally.", CreatedAt: pr.CreatedAt}},
		},
	}
}

func TestPullPages(t *testing.T) {
	e, s := newAuthEnv(t), newPullStore()
	pod, b := e.pullPod(s), browser{}
	e.signIn(t, b)

	// The repository is private.
	_, body := b.get(t, pod, "/acme/secret")
	contains(t, body, `<a href="/acme/secret/pulls">Pull requests</a>`)

	s.list[0].CreatedAt = time.Now().Add(-49 * time.Hour)
	_, body = b.get(t, pod, "/acme/secret/pulls")
	contains(t, body, `">2 days ago</span></span></li>`)
	s.list[0].CreatedAt = s.details.CreatedAt
	w, body := b.get(t, pod, "/acme/secret/pulls")
	if w.Code != http.StatusOK {
		t.Errorf("list: status %d", w.Code)
	}
	contains(t, body, `<span class="tag">Open</span> <a href="/acme/secret/pulls/`+pullID+`"><bdi>Add search</bdi></a>`,
		`<span class="muted"><bdi>topic</bdi> into <bdi>main</bdi> · <span title="2026-12-23 12:00 &#43;0000">`)
	if strings.Contains(body, `aria-label="Pages of`) {
		t.Errorf("one page has links to others:\n%s", body)
	}

	opened, commented := s.details.CreatedAt, s.details.Comments[0].CreatedAt
	s.details.CreatedAt, s.details.Comments[0].CreatedAt = time.Now().Add(-73*time.Hour), time.Now().Add(-49*time.Hour)
	_, body = b.get(t, pod, "/acme/secret/pulls/"+pullID)
	contains(t, body, `">3 days ago</span></span>`, `">2 days ago</span> · <a href="#comment-`)
	s.details.CreatedAt, s.details.Comments[0].CreatedAt = opened, commented
	w, body = b.get(t, pod, "/acme/secret/pulls/"+pullID)
	if w.Code != http.StatusOK {
		t.Errorf("pull request: status %d", w.Code)
	}
	contains(t, body, "<bdi>Add search</bdi>", ">Open<", "<bdi>topic</bdi>", "<bdi>main</bdi>",
		`href="/acme/secret/commit/`+oid(5)+`"`, `href="/acme/secret/commit/`+oid(1)+`"`, `href="/acme/secret/commit/`+oid(2)+`"`,
		"Why?\nReally.</div>")
	if strings.Contains(body, "Outdated") {
		t.Errorf("a current version is shown as outdated:\n%s", body)
	}

	s.details.Outdated, s.details.State, s.details.Comments = true, "closed", nil
	_, body = b.get(t, pod, "/acme/secret/pulls/"+pullID)
	contains(t, body, ">Outdated<", ">Closed<", "No comments found.")
	s.list = nil
	_, body = b.get(t, pod, "/acme/secret/pulls")
	contains(t, body, "No pull requests found.")
}

// The link names exactly the version on the page, and exists only if the pull request
// is open and that version is registered and not outdated.
func TestApprovalLink(t *testing.T) {
	const (
		origin  = "https://git.example.com:8443"
		label   = ">Approve</a>"
		note    = `id="approve-note"`
		blocked = `id="approve-blocked"`
		signIn  = "Sign in again on storage to confirm."
		path    = "/acme/secret/pulls/" + pullID
	)
	e, s := newAuthEnv(t), newPullStore()
	e.auth.StorageOrigin = origin
	pod, b := e.pullPod(s), browser{}
	e.signIn(t, b)
	s.details.RepositoryID, s.details.VersionID = testRepository, "01JV0000000000000000000000"
	s.details.Registered = true

	for _, query := range []string{"", "?cursor=" + s.details.VersionID} {
		w, body := b.get(t, pod, path+query)
		u, err := url.Parse(href(t, body, "Approve"))
		if err != nil || w.Code != http.StatusOK {
			t.Fatalf("status %d, %v", w.Code, err)
		}
		if got := u.Scheme + "://" + u.Host + u.Path; got != origin+"/-/review/approve" {
			t.Errorf("the link goes to %q", got)
		}
		want := url.Values{
			"org": {"acme"}, "repo": {"secret"}, "repository_id": {testRepository},
			"pull_request_id": {pullID}, "version_id": {s.details.VersionID},
		}
		if u.RawQuery != want.Encode() {
			t.Errorf("query %q, want %q", u.RawQuery, want.Encode())
		}
		// The script finds the link next to the note, which stays hidden without it.
		// The sign-in text is visible either way.
		contains(t, body, label+` <span class="muted" `+note+` hidden>(opens in a new window)</span> <span class="muted">`+signIn+`</span>`)

		// If the browser blocks the window, the script shows a plain link to the same page.
		contains(t, body, `<div role="status"><p class="notice" `+blocked+` hidden>`, "haven't sent can be lost")
		if got := href(t, body, "Continue in this tab"); got != u.String() {
			t.Errorf("the link for this tab goes to %q, want %q", got, u)
		}
	}

	eligible := *s.details
	for name, change := range map[string]func(*webui.PullDetails){
		"unregistered": func(p *webui.PullDetails) { p.Registered = false },
		"merging":      func(p *webui.PullDetails) { p.State = "merging" },
		"merged":       func(p *webui.PullDetails) { p.State = "merged" },
		"closed":       func(p *webui.PullDetails) { p.State = "closed" },
		"later state":  func(p *webui.PullDetails) { p.State = "later" },
		"outdated":     func(p *webui.PullDetails) { p.Outdated = true },
	} {
		details := eligible
		change(&details)
		s.details = &details
		if w, body := b.get(t, pod, path); w.Code != http.StatusOK || strings.Contains(body, label) || strings.Contains(body, note) || strings.Contains(body, blocked) || strings.Contains(body, signIn) {
			t.Errorf("%s: status %d, want 200 and no link:\n%s", name, w.Code, body)
		}
	}
	s.details = &eligible

	// Only storage serves the page.
	if w, _ := b.get(t, pod, "/-/review/approve"); w.Code != http.StatusNotFound {
		t.Errorf("the forge answers the path of storage with %d, want 404", w.Code)
	}
	if w, body := (browser{}).get(t, pod, path); w.Code != http.StatusUnauthorized || strings.Contains(body, label) {
		t.Errorf("anonymous: status %d, want 401 and no link:\n%s", w.Code, body)
	}

	e.auth.StorageOrigin = ""
	if w, body := b.get(t, e.pullPod(s), path); w.Code != http.StatusOK || strings.Contains(body, label) {
		t.Errorf("without the origin: status %d, want 200 and no link:\n%s", w.Code, body)
	}
}

// A pending merge can still be canceled, so neither page may call it closed or
// merged. A version is outdated in every state once a branch has moved.
func TestPullStates(t *testing.T) {
	e, s := newAuthEnv(t), newPullStore()
	pod, b := e.pullPod(s), browser{}
	e.signIn(t, b)
	s.details.Outdated = true
	for state, label := range map[string]string{
		"open": "Open", "merging": "Merging", "merged": "Merged", "closed": "Closed", "later": "Unknown state",
	} {
		s.list[0].State, s.details.State = state, state
		tag := `<span class="tag">` + label + `</span>`
		_, list := b.get(t, pod, "/acme/secret/pulls")
		contains(t, list, tag+` <a href="/acme/secret/pulls/`+pullID+`">`)
		_, page := b.get(t, pod, "/acme/secret/pulls/"+pullID)
		contains(t, page, `<p class="summary">`+tag, ">Outdated<", "A branch has moved or is gone")
	}
}

func TestPullPaging(t *testing.T) {
	e, s := newAuthEnv(t), newPullStore()
	pod, b := e.pullPod(s), browser{}
	e.signIn(t, b)
	s.next = "01JN0000000000000000000000"
	for path, labels := range map[string][2]string{
		"/acme/app/pulls":           {"Newest", "Older"},
		"/acme/app/pulls/" + pullID: {"Current discussion", "Newer"},
	} {
		_, body := b.get(t, pod, path)
		next := path + "?cursor=" + s.next
		contains(t, body, `<a href="`+next+`" rel="next">`+labels[1]+`</a>`)
		if strings.Contains(body, labels[0]+"</a>") {
			t.Errorf("%s links to itself:\n%s", path, body)
		}
		_, body = b.get(t, pod, next)
		contains(t, body, `<a href="`+path+`">`+labels[0]+`</a>`)
		if s.cursor != s.next {
			t.Errorf("%s: cursor %q, want %q", path, s.cursor, s.next)
		}
	}
	calls := s.calls
	for _, path := range []string{"/acme/app/pulls", "/acme/app/pulls/" + pullID} {
		for _, query := range []string{"cursor=%zz", "cursor=a&cursor=b", "cursor=a&cursor=a", "cursor=&cursor=a"} {
			if w, _ := b.get(t, pod, path+"?"+query); w.Code != http.StatusNotFound || s.calls != calls {
				t.Errorf("%s?%s: status %d, %d reads, want 404 and none", path, query, w.Code, s.calls-calls)
			}
		}
	}
}

// A refresh during the first load or between two pages of comments gives a
// notice that fits both, because the visitor may not have seen any comments.
func TestPullRefreshed(t *testing.T) {
	e, s := newAuthEnv(t), newPullStore()
	pod, b := e.pullPod(s), browser{}
	e.signIn(t, b)
	path := "/acme/secret/pulls/" + pullID
	s.next = "opaque.+/&=<cursor>"
	_, body := b.get(t, pod, path)
	next := href(t, body, "Newer")

	for _, tt := range []struct{ name, url, cursor string }{
		{"first page", path, ""},
		{"next page", next, s.next},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s.err = refused(http.StatusConflict)
			w, body := b.get(t, pod, tt.url)
			if w.Code != http.StatusConflict || s.cursor != tt.cursor {
				t.Errorf("status %d, cursor %q, want 409 and %q", w.Code, s.cursor, tt.cursor)
			}
			contains(t, body, "<h1>Pull request refreshed</h1>", "was refreshed before this page could be shown")
			if strings.Contains(body, "Add search") || strings.Contains(body, "Really.") || strings.Contains(body, "cursor=") {
				t.Errorf("the notice shows the record or the old cursor:\n%s", body)
			}
			if strings.Contains(body, "previous page") {
				t.Errorf("the notice assumes an earlier page:\n%s", body)
			}
			restart := href(t, body, "Show the current version")
			if restart != path {
				t.Errorf("the notice links to %q, want %q", restart, path)
			}

			s.err = nil
			if w, _ := b.get(t, pod, restart); w.Code != http.StatusOK || s.cursor != "" {
				t.Errorf("current version: status %d, cursor %q, want 200 and none", w.Code, s.cursor)
			}
		})
	}
}

func TestHostilePulls(t *testing.T) {
	e, s := newAuthEnv(t), newPullStore()
	pod, b := e.pullPod(s), browser{}
	e.signIn(t, b)
	const script = "<script>alert(1)</script>"
	pr := webui.PullRequest{ID: pullID, Title: script + "\u202e", SourceRef: "refs/heads/<b>\xff", TargetRef: mainRef}
	s.list = []webui.PullRequest{pr}
	s.details.PullRequest = pr
	s.details.Comments = []webui.PullComment{{Body: script + "\u202e</div>"}}
	for _, path := range []string{"/acme/app/pulls", "/acme/app/pulls/" + pullID} {
		_, body := b.get(t, pod, path)
		contains(t, body, "&lt;script&gt;alert(1)&lt;/script&gt;\uFFFD", "bidirectional", "<bdi>&lt;b&gt;\uFFFD</bdi>", `&lt;b&gt;\xff`)
		if strings.Contains(body, "<script") || strings.Contains(body, "<b>") || strings.Contains(body, "\u202e") {
			t.Errorf("%s isn't escaped:\n%s", path, body)
		}
	}

	for title, want := range map[string]string{
		"\u200b":           "(no visible title)",
		"\ufe0f\ufe0f":     "(no visible title)",
		"\u3164\U000e0100": "(no visible title)",
		"\u2800\u2800":     "(no visible title)",
		"\u2764\ufe0f":     "\u2764\ufe0f",
	} {
		s.list[0].Title, s.details.Title = title, title
		for _, path := range []string{"/acme/app/pulls", "/acme/app/pulls/" + pullID} {
			_, body := b.get(t, pod, path)
			contains(t, body, "<bdi>"+want+"</bdi>")
		}
	}
}

// U+2800 looks blank but counts as printable, so every page that names a branch
// must quote it.
func TestBlankBranchName(t *testing.T) {
	e, s := newAuthEnv(t), newPullStore()
	const ref = "refs/heads/\u2800"
	e.store.private.refs["acme/secret"] = []string{ref}
	e.store.private.trees["acme/secret "+ref+" "] = storageapiv1.Tree{}
	s.list[0].SourceRef, s.details.SourceRef = ref, ref
	pod, b := e.pullPod(s), browser{}
	e.signIn(t, b)
	for _, path := range []string{
		"/acme/secret/pulls", "/acme/secret/pulls/" + pullID,
		"/acme/secret/branches/", "/acme/secret?ref=refs/heads/%E2%A0%80",
	} {
		w, body := b.get(t, pod, path)
		if w.Code != http.StatusOK {
			t.Errorf("%s: status %d, want 200", path, w.Code)
		}
		contains(t, body, "<bdi>\u2800</bdi> <code>&#34;\\u2800&#34;</code>")
	}
}

// An anonymous visitor learns nothing about the repository, not even whether
// it exists.
func TestPullsNeedSignIn(t *testing.T) {
	e, s := newAuthEnv(t), newPullStore()
	pod := e.pullPod(s)
	_, body := get(t, pod, "/acme/app")
	contains(t, body, `<a href="/acme/app/pulls">Pull requests</a>`)

	before := len(e.store.public.requests)
	want := ""
	for _, path := range []string{"/acme/app/pulls", "/acme/secret/pulls", "/acme/missing/pulls", "/acme/secret/pulls/" + pullID, "/acme/secret/pulls/x"} {
		w, body := get(t, pod, path)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", path, w.Code)
		}
		contains(t, body, "Sign-in required", `href="/-/login?to=`)
		body = withoutReturn(t, body, path)
		if want == "" {
			want = body
		}
		if body != want {
			t.Errorf("%s differs from the page of another repository:\n%s", path, body)
		}
	}
	if s.calls != 0 || len(e.store.public.requests) != before {
		t.Errorf("%d reads and %d storage requests for an anonymous visitor", s.calls, len(e.store.public.requests)-before)
	}

	// A bad session never counts as an anonymous visitor.
	b := browser{sessionCookie: "x"}
	w, body := b.get(t, pod, "/acme/app/pulls")
	if w.Code != http.StatusUnauthorized || s.calls != 0 {
		t.Errorf("bad session: status %d, %d reads", w.Code, s.calls)
	}
	contains(t, body, "Session ended")
}

func TestPullErrors(t *testing.T) {
	e, s := newAuthEnv(t), newPullStore()
	pod, b := e.pullPod(s), browser{}
	e.signIn(t, b)
	for name, tt := range map[string]struct {
		err    error
		status int
		want   string
	}{
		"token refused": {refused(401), 401, "Session ended"},
		"denied":        {refused(403), 404, "you don&#39;t have access"},
		"missing":       {refused(404), 404, "you don&#39;t have access"},
		"bad cursor":    {refused(422), 404, "Not found"},
		"storage busy":  {refused(429), 503, "Storage busy"},
		"outage":        {errors.New("step failed"), 503, "Pull requests unavailable"},
	} {
		t.Run(name, func(t *testing.T) {
			s.err = tt.err
			for _, path := range []string{"/acme/secret/pulls", "/acme/secret/pulls/" + pullID} {
				w, body := b.get(t, pod, path)
				if w.Code != tt.status || (w.Header().Get("Retry-After") != "") != (tt.status == 503) {
					t.Errorf("%s: status %d, headers %v, want %d", path, w.Code, w.Header(), tt.status)
				}
				contains(t, body, tt.want)
				if strings.Contains(body, "Add search") || strings.Contains(body, tt.err.Error()) {
					t.Errorf("%s shows the record or the error:\n%s", path, body)
				}
			}
		})
	}

	// Storage refuses a repository that the visitor can't read or that is
	// missing.
	s.err = nil
	if w, _ := b.get(t, pod, "/acme/missing/pulls"); w.Code != http.StatusNotFound {
		t.Errorf("missing repository: status %d, want 404", w.Code)
	}
	if !strings.Contains(e.logs.String(), "step failed") || strings.Contains(e.logs.String(), "acme") {
		t.Errorf("the log lacks the outage or names the repository:\n%s", e.logs.String())
	}
}

func TestPullsReadOnlyAndOff(t *testing.T) {
	e := newAuthEnv(t)
	b := browser{}
	e.signIn(t, b)
	pod := e.pullPod(newPullStore())
	for _, path := range []string{"/acme/app/pulls", "/acme/app/pulls/" + pullID} {
		if w, _ := b.do(t, pod, httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, nil)); w.Code != http.StatusMethodNotAllowed {
			t.Errorf("POST %s: status %d, want 405", path, w.Code)
		}
		if w, _ := b.get(t, e.pods[0], path); w.Code != http.StatusNotFound {
			t.Errorf("%s with the API off: status %d, want 404", path, w.Code)
		}
	}
	if _, body := b.get(t, e.pods[0], "/acme/app"); strings.Contains(body, "/pulls") {
		t.Errorf("the link is there with the API off:\n%s", body)
	}
	if _, body := get(t, start(t, newStorage()), "/acme/app"); strings.Contains(body, "/pulls") {
		t.Errorf("the link is there with sign-in off:\n%s", body)
	}
	if w, _ := get(t, pod, "/-/assets/missing"); w.Code != http.StatusNotFound {
		t.Errorf("unknown asset: status %d, want 404", w.Code)
	}
}
