package webui_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/transport/webui"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	reviewersPath  = secretPull + "/reviewers"
	reviewerSecret = "rrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrs"

	// zzSearch is long for the reason of annHandle. The handle zz_private and the
	// malformed values in TestReviewersPageRefused start with it.
	zzSearch = "zz_privat"
)

// reviewerStore is behind the reviewers page. Like the real one, it asks storage
// for the repository with the visitor's client and for write access with the
// session, for a search on the active accounts route.
type reviewerStore struct {
	handles []string
	next    string
	err     error

	queries []webui.ReviewerQuery

	repository string            // the ID that storage names for a form
	keys       map[string]string // the operation and the handle of each used idempotency key
	assigned   map[string]bool   // by handle

	// accepted counts the posts that passed every check, including retries.
	accepted int

	// before is returned after the checks, and after once the change is made.
	before, after error
}

func (s *reviewerStore) read(ctx context.Context, c *client.Client, q webui.ReviewerQuery) ([]string, string, error) {
	s.queries = append(s.queries, q)
	if _, err := c.GetRepo(ctx, q.Org, q.Repo); err != nil {
		return nil, "", err
	}
	check := func() (string, []string, error) {
		return q.ActiveAccounts(ctx, reviewerSecret, []string{profileAccount})
	}
	if !q.Search {
		check = func() (string, []string, error) {
			id, err := q.WriteAccess(ctx)
			return id, []string{profileAccount}, err
		}
	}
	id, active, err := check()
	if errors.Is(err, client.ErrWriteDenied) {
		return nil, "", refused(http.StatusForbidden)
	}
	if e, ok := errors.AsType[*client.Error](err); ok && e.StatusCode == http.StatusUnauthorized {
		return nil, "", refused(http.StatusUnauthorized)
	}
	if err != nil || id != testRepository || !slices.Equal(active, []string{profileAccount}) {
		return nil, "", errors.New("session check failed")
	}
	q.Identify(profileAccount, id)
	return s.handles, s.next, s.err
}

// newReviewersEnv returns a signed-in browser of a person with write access.
func newReviewersEnv(t *testing.T) (*formEnv, *reviewerStore) {
	t.Helper()
	e, s := newFormEnv(t), &reviewerStore{handles: []string{annHandle, "zz_private"}, repository: testRepository, keys: map[string]string{}, assigned: map[string]bool{}}
	e.auth.ReadReviewers = s.read
	e.auth.AssignReviewer, e.auth.RemoveReviewer = s.change("assign", true), s.change("remove", false)
	e.pod = e.pullPod(e.pulls)
	return e, s
}

func TestReviewersPage(t *testing.T) {
	e, s := newReviewersEnv(t)
	_, body := e.b.get(t, e.pod, secretPull)
	if got := href(t, body, "Reviewers"); got != reviewersPath {
		t.Errorf("link %q, want %q", got, reviewersPath)
	}
	if len(s.queries) != 0 || strings.Contains(body, "zz_private") {
		t.Errorf("the pull request page reads its reviewers:\n%s", body)
	}

	w, body := e.b.get(t, e.pod, reviewersPath)
	e.check(t, w, body, http.StatusOK)
	contains(t, body, "<h1>Assigned reviewers</h1>", "<span>"+annHandle+"</span>", "<span>zz_private</span>", `aria-label="Remove `+annHandle+`">Remove</button>`, `<form class="find" action="`+reviewersPath+`" method="get">`)
	if !strings.Contains(body, `<a href="`+secretPull+`">Pull request</a>`) || strings.Contains(body, `aria-label="Pages of`) || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("headers %v:\n%s", w.Header(), body)
	}

	// Besides the form to sign out, each person has one form.
	if strings.Count(body, `method="post"`) != 3 || strings.Count(body, ` action="`+removePath+`" method="post">`) != 2 {
		t.Errorf("want a form to remove each person:\n%s", body)
	}
	if q := s.queries[0]; q.Org != "acme" || q.Repo != "secret" || q.PullRequestID != pullID || q.Search || q.Prefix != "" || q.Cursor != "" {
		t.Errorf("query %+v", q)
	}

	// An empty q is a search too.
	for _, prefix := range []string{"", "zz_"} {
		w, body = e.b.get(t, e.pod, reviewersPath+"?q="+prefix)
		e.check(t, w, body, http.StatusOK)
		if strings.Count(body, `method="post"`) != 3 || strings.Count(body, ` action="`+reviewersPath+`" method="post">`) != 2 {
			t.Errorf("want a form to assign each person:\n%s", body)
		}
		contains(t, body, "<h1>Find reviewers</h1>", "<span>zz_private</span>", `aria-label="Assign `+annHandle+`">Assign</button>`, `name="q" value="`+prefix+`"`)
		if q := s.queries[len(s.queries)-1]; !q.Search || q.Prefix != prefix || href(t, body, "Assigned reviewers") != reviewersPath {
			t.Errorf("query %+v:\n%s", q, body)
		}
	}

	s.handles = nil
	_, body = e.b.get(t, e.pod, reviewersPath)
	contains(t, body, "No assigned reviewers found.")
	_, body = e.b.get(t, e.pod, reviewersPath+"?q=zz_")
	contains(t, body, "No reviewers found.")
}

func TestReviewersPaging(t *testing.T) {
	e, s := newReviewersEnv(t)
	for _, first := range []string{reviewersPath, reviewersPath + "?q=", reviewersPath + "?q=zz_"} {
		s.next = "zz_private"
		_, body := e.b.get(t, e.pod, first)
		next := href(t, body, "Next")
		sep := "?"
		if strings.Contains(first, "?") {
			sep = "&"
		}
		if next != first+sep+"cursor=zz_private" || strings.Contains(body, ">First</a>") {
			t.Errorf("Next of %s is %q:\n%s", first, next, body)
		}
		s.next = ""
		_, body = e.b.get(t, e.pod, next)
		before, after := s.queries[len(s.queries)-2], s.queries[len(s.queries)-1]
		if href(t, body, "First") != first || strings.Contains(body, ">Next</a>") ||
			after.Cursor != "zz_private" || after.Search != before.Search || after.Prefix != before.Prefix {
			t.Errorf("second page of %s, query %+v:\n%s", first, after, body)
		}
	}

	calls := len(s.queries)
	for _, query := range []string{"q=a&q=a", "q=&q=", "cursor=a&cursor=a", "q=a&cursor=&cursor=a", "q=%zz", "q=a;cursor=b"} {
		w, body := e.b.get(t, e.pod, reviewersPath+"?"+query)
		e.check(t, w, body, http.StatusNotFound)
	}
	if len(s.queries) != calls {
		t.Errorf("%d reads for malformed queries", len(s.queries)-calls)
	}
}

// refuseSession sets the answer of both routes that check a session.
func refuseSession(e *formEnv, answer http.HandlerFunc) {
	e.store.writeAccess, e.store.active = answer, answer
}

// checkReviewersPrivate checks that neither the page nor the log holds a handle,
// the search, the cursor or the repository. It leaves the page out of its errors,
// because the page has a form token.
func (e *formEnv) checkReviewersPrivate(t *testing.T, body string) {
	t.Helper()
	log := e.logs.String()
	for _, marker := range []string{annHandle, zzSearch, "acme/secret"} {
		if strings.Contains(body, marker) {
			t.Errorf("%q in the page", marker)
		}
		if strings.Contains(log, marker) {
			t.Errorf("%q in the log", marker)
		}
	}
	if strings.Contains(log, "secret") {
		t.Error("the repository's name in the log")
	}
}

// TestReviewersPageRefused also checks that neither a page nor the log holds a
// handle, the search, the cursor or the repository.
func TestReviewersPageRefused(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*formEnv, *reviewerStore)
		status int
		want   string
	}{
		"anonymous":       {func(e *formEnv, _ *reviewerStore) { delete(e.b, sessionCookie) }, 401, "Sign-in required"},
		"session ended":   {func(e *formEnv, _ *reviewerStore) { e.store.exchangeStatus = 401 }, 401, "Session ended"},
		"ended meanwhile": {func(e *formEnv, _ *reviewerStore) { refuseSession(e, callerStatus(401)) }, 401, "Session ended"},
		"reader":          {func(e *formEnv, _ *reviewerStore) { refuseSession(e, writeDenied) }, 403, "Write access needed"},
		"access lost":     {func(_ *formEnv, s *reviewerStore) { s.err = refused(403) }, 403, "Write access needed"},
		"older storage":   {func(e *formEnv, _ *reviewerStore) { refuseSession(e, callerStatus(404)) }, 503, "Pull requests unavailable"},
		"missing":         {func(_ *formEnv, s *reviewerStore) { s.err = refused(404) }, 404, "Not found"},
		"storage busy":    {func(_ *formEnv, s *reviewerStore) { s.err = refused(429) }, 503, "Storage busy"},
		"outage":          {func(_ *formEnv, s *reviewerStore) { s.err = errors.New("step failed") }, 503, "Pull requests unavailable"},
	} {
		t.Run(name, func(t *testing.T) {
			e, s := newReviewersEnv(t)
			tt.change(e, s)
			for _, query := range []string{"", "?q=" + zzSearch, "?q=" + zzSearch + "&cursor=zz_private"} {
				w, body := e.b.get(t, e.pod, reviewersPath+query)
				e.check(t, w, body, tt.status)
				contains(t, body, tt.want)
				e.checkReviewersPrivate(t, withoutReturn(t, body, reviewersPath+query))
			}
		})
	}

	// Only the first page of a search can have a malformed q. Otherwise the cursor
	// is at fault.
	e, s := newReviewersEnv(t)
	s.err = refused(422)
	for query, status := range map[string]int{"?q=" + zzSearch + "A": 422, "?q=" + zzSearch + "&cursor=" + zzSearch + "A": 404, "?cursor=" + zzSearch + "A": 404} {
		w, body := e.b.get(t, e.pod, reviewersPath+query)
		e.check(t, w, body, status)
		e.checkReviewersPrivate(t, body)
	}
}

// TestReviewersLink checks that only a writer gets the link, and that the page
// needs the flag of the forms.
func TestReviewersLink(t *testing.T) {
	const link = `/reviewers"`
	e, _ := newReviewersEnv(t)
	for name, answer := range map[string]http.HandlerFunc{"reader": writeDenied, "outage": callerStatus(503)} {
		e.store.writeAccess = answer
		w, body := e.b.get(t, e.pod, secretPull)
		if w.Code != http.StatusOK || strings.Contains(body, link) {
			t.Errorf("%s: status %d, want a page without the link:\n%s", name, w.Code, body)
		}
	}

	e.store.writeAccess = nil
	e.auth.ReadReviewers, e.auth.AssignReviewer, e.auth.RemoveReviewer = nil, nil, nil
	off := e.pullPod(e.pulls)
	if _, body := e.b.get(t, off, secretPull); strings.Contains(body, link) {
		t.Errorf("the link is there with the page off:\n%s", body)
	}
	if w, _ := e.b.get(t, off, reviewersPath); w.Code != http.StatusNotFound {
		t.Errorf("page off: status %d, want 404", w.Code)
	}
	for _, path := range []string{reviewersPath, removePath} {
		if w, _ := e.b.do(t, off, listingRequest(t, path, nil)); w.Code != http.StatusMethodNotAllowed {
			t.Errorf("post to %s with the page off: status %d, want 405", path, w.Code)
		}
	}
}
