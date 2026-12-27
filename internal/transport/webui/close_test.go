package webui_test

import (
	"context"
	"errors"
	"fmt"
	"html"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/transport/webui"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	closePath = secretPull + "/close"

	// otherAccount is an account that isn't profileAccount.
	otherAccount = "01JF0000000000000000000009"
)

// closeStore is behind the close form. It makes the checks of the real one in
// the same order, with the visitor's client.
type closeStore struct {
	current    string // the ID of the current version
	repository string // the ID that storage names

	closedBy webui.ClosePost // zero while the pull request is open

	// accepted counts the posts that passed every check, including retries.
	accepted int

	// before is returned after the checks, and after once the pull request is closed.
	before, after error
}

func (s *closeStore) close(ctx context.Context, c *client.Client, p webui.ClosePost) error {
	if err := checkForm(ctx, c, s.repository, p.Confirm, p.WriteAccess); err != nil {
		return err
	}
	if s.before != nil {
		return s.before
	}
	s.accepted++
	if s.closed() && s.closedBy.IdempotencyKey != p.IdempotencyKey || !s.closed() && s.current != p.VersionID {
		return refused(http.StatusConflict)
	}
	s.closedBy = p
	return s.after
}

func (s *closeStore) closed() bool { return s.closedBy.IdempotencyKey != "" }

// closeForm returns the fields of the page's close form, or nil if it has none.
func closeForm(t *testing.T, body string) url.Values {
	t.Helper()
	_, form, ok := strings.Cut(body, `<form class="close" action="`+closePath+`" method="post">`)
	if !ok {
		if strings.Contains(body, ">Close pull request<") || strings.Contains(body, closePath) {
			t.Fatalf("a part of a close form in:\n%s", body)
		}
		return nil
	}
	form, _, _ = strings.Cut(form, "</form>")
	contains(t, form, `<button type="submit">Close pull request</button>`, "can't be opened again")
	fields := url.Values{}
	for _, m := range formField.FindAllStringSubmatch(form, -1) {
		fields.Add(m[1], html.UnescapeString(m[2]))
	}
	if len(fields) != 4 || strings.Count(form, "<input") != 4 {
		t.Fatalf("hidden fields %v, want four", fields)
	}
	return fields
}

func (e *formEnv) openClose(t *testing.T) url.Values {
	t.Helper()
	_, body := e.b.get(t, e.pod, secretPull)
	form := closeForm(t, body)
	if form == nil {
		t.Fatalf("no close form in:\n%s", body)
	}
	return form
}

func closeRequest(t *testing.T, form url.Values) *http.Request {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, closePath, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "null")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	return r
}

// sendClose posts form and makes the checks of send.
func (e *formEnv) sendClose(t *testing.T, form url.Values, status int) string {
	t.Helper()
	w, body := e.b.do(t, e.pod, closeRequest(t, form))
	e.check(t, w, body, status)
	if got := w.Header().Get("Location"); status == http.StatusSeeOther && got != secretPull {
		t.Errorf("Location %q, want %q", got, secretPull)
	}
	return body
}

// wantCloseHandle checks that body has a close form with the handle of form.
func wantCloseHandle(t *testing.T, body string, form url.Values) url.Values {
	t.Helper()
	got := closeForm(t, body)
	for _, name := range []string{"idempotency_key", "version_id", "context"} {
		if got.Get(name) != form.Get(name) {
			t.Errorf("%s %q, want %q", name, got.Get(name), form.Get(name))
		}
	}
	return got
}

// wantNoHandle checks that body has no form but a link to the pull request.
func wantNoHandle(t *testing.T, body string, form url.Values) {
	t.Helper()
	if closeForm(t, body) != nil || href(t, body, "Show the current version") != secretPull ||
		strings.Contains(body, form.Get("idempotency_key")) || strings.Contains(body, form.Get("context")) {
		t.Errorf("want a link to the pull request and no handle:\n%s", body)
	}
}

func TestClose(t *testing.T) {
	e := newFormEnv(t)
	form, second := e.openClose(t), e.openClose(t)
	if form.Get("idempotency_key") == second.Get("idempotency_key") {
		t.Error("two forms have the same key")
	}
	e.sendClose(t, form, http.StatusSeeOther)
	got := e.closes.closedBy
	if got.Org != "acme" || got.Repo != "secret" || got.PullRequestID != pullID ||
		got.VersionID != testVersionID || got.IdempotencyKey != form.Get("idempotency_key") {
		t.Errorf("closed by %+v", got)
	}

	// The same form is a retry, and another one comes too late.
	e.sendClose(t, form, http.StatusSeeOther)
	body := e.sendClose(t, second, http.StatusConflict)
	contains(t, body, "closed, merged or refreshed", "already used for another request", "This form closed nothing")
	wantNoHandle(t, body, second)

	// A pull request that isn't open still takes comments.
	for _, state := range []string{"merging", "merged", "closed"} {
		e.pulls.details.State = state
		_, body = e.b.get(t, e.pod, secretPull)
		if closeForm(t, body) != nil || commentForm(t, body) == nil {
			t.Errorf("%s: want a comment form and no close form:\n%s", state, body)
		}
	}
}

// A refresh after the page was shown makes its form useless.
func TestCloseStale(t *testing.T) {
	e := newFormEnv(t)
	form := e.openClose(t)
	e.closes.current = testVersionID[:25] + "9"
	wantNoHandle(t, e.sendClose(t, form, http.StatusConflict), form)
	if e.closes.closed() {
		t.Error("a form for an earlier version closed the pull request")
	}
}

// A pending merge can be canceled, so the page keeps the form, and the same key then
// closes the pull request. After a merge the refusal is final.
func TestCloseMerging(t *testing.T) {
	merging := fmt.Errorf("%w: %w", webui.ErrMerging, refused(http.StatusConflict))
	for name, end := range map[string]error{"canceled": nil, "merged": refused(http.StatusConflict)} {
		t.Run(name, func(t *testing.T) {
			e := newFormEnv(t)
			form := e.openClose(t)
			e.closes.before = merging
			for range 2 {
				body := e.sendClose(t, form, http.StatusConflict)
				contains(t, body, "Merge pending", "closed nothing")
				if strings.Contains(body, "Show the current version") {
					t.Errorf("the page treats a pending merge as final:\n%s", body)
				}
				form = wantCloseHandle(t, body, form)
			}
			e.closes.before = end
			if end == nil {
				e.sendClose(t, form, http.StatusSeeOther)
				return
			}
			wantNoHandle(t, e.sendClose(t, form, http.StatusConflict), form)
		})
	}
}

// TestCloseRetry loses the reply to a close in every way, and sends the same
// handle again.
func TestCloseRetry(t *testing.T) {
	for name, tt := range map[string]struct {
		err    error
		status int
	}{
		"session refused": {refused(401), 401},
		"access lost":     {refused(403), 403},
		"repository gone": {refused(404), 404},
		"storage busy":    {refused(429), 429},
		"outage":          {errors.New("step failed"), 503},
	} {
		t.Run(name, func(t *testing.T) {
			e := newFormEnv(t)
			form := e.openClose(t)
			e.closes.after = tt.err
			body := e.sendClose(t, form, tt.status)
			contains(t, body, "may be closed")
			if signIn := strings.Contains(body, `<a href="/-/login" target="_blank" rel="noopener">Sign in again</a>`); signIn != (tt.status == 401 || tt.status == 403) {
				t.Errorf("sign-in link %v:\n%s", signIn, body)
			}
			e.closes.after = nil
			e.sendClose(t, wantCloseHandle(t, body, form), http.StatusSeeOther)
		})
	}
}

// TestCloseRetryStaleToken loses the reply to a close, and sends the handle
// again on another pod once the form token is stale. The first attempt there
// changes nothing, and the second one finds the close.
func TestCloseRetryStaleToken(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *formEnv){
		"new sign-in": func(t *testing.T, e *formEnv) { t.Helper(); e.signIn(t, e.b) },
		"new key":     func(_ *testing.T, e *formEnv) { e.auth.CSRFKey = [32]byte{9} },
	} {
		t.Run(name, func(t *testing.T) {
			e := newFormEnv(t)
			form := e.openClose(t)
			e.closes.after = errors.New("reply lost")
			lost := wantCloseHandle(t, e.sendClose(t, form, http.StatusServiceUnavailable), form)
			e.closes.after = nil
			change(t, e)
			e.pod = e.pullPod(newPullStore())

			body := e.sendClose(t, lost, http.StatusForbidden)
			contains(t, body, "Form out of date")
			fresh := wantCloseHandle(t, body, form)
			if fresh.Get("csrf") == lost.Get("csrf") || e.closes.accepted != 1 {
				t.Errorf("stale token repeated or accepted, %d accepted", e.closes.accepted)
			}
			e.sendClose(t, fresh, http.StatusSeeOther)
		})
	}

	t.Run("signed out", func(t *testing.T) {
		e := newFormEnv(t)
		form := e.openClose(t)
		delete(e.b, sessionCookie)
		body := e.sendClose(t, form, http.StatusUnauthorized)
		if strings.Count(body, `href="/-/login"`) != strings.Count(body, `href="/-/login" target="_blank"`) {
			t.Errorf("a sign-in link leaves the page:\n%s", body)
		}
		wantCloseHandle(t, body, form)
	})
}

// TestCloseRetryOtherAccount is TestRegisterRetryOtherAccount for a close.
func TestCloseRetryOtherAccount(t *testing.T) {
	e := newFormEnv(t)
	form := e.openClose(t)
	e.closes.after = errors.New("reply lost")
	lost := wantCloseHandle(t, e.sendClose(t, form, http.StatusServiceUnavailable), form)
	e.closes.after = nil
	key := form.Get("idempotency_key")
	if e.closes.closedBy.IdempotencyKey != key || e.closes.accepted != 1 {
		t.Fatalf("closed %v after %d posts before the retry, want true after 1", e.closes.closed(), e.closes.accepted)
	}

	first := maps.Clone(e.b)
	e.signIn(t, e.b)
	e.store.caller = callerAnswer("human", profileSubject, otherAccount)
	own := maps.Clone(lost)
	own.Set("csrf", e.openClose(t).Get("csrf"))
	for name, retry := range map[string]url.Values{"stale token": lost, "own token": own} {
		body := e.sendClose(t, retry, http.StatusForbidden)
		contains(t, body, "belongs to another account")
		wantNoHandle(t, body, lost)
		if e.closes.closedBy.IdempotencyKey != key || e.closes.accepted != 1 {
			t.Errorf("%s: the close changed or the retry was accepted, %d accepted", name, e.closes.accepted)
		}
	}

	e.b = first
	e.store.caller = callerAnswer("human", profileSubject, profileAccount)
	e.sendClose(t, lost, http.StatusSeeOther)
	if e.closes.closedBy.IdempotencyKey != key || e.closes.accepted != 2 {
		t.Errorf("the close changed or the retry wasn't accepted, %d accepted", e.closes.accepted)
	}
}

func TestCloseRefused(t *testing.T) {
	const none, handle, restart = 0, 1, 2 // what the page offers
	set := func(name, value string) func(*testing.T, *formEnv, url.Values) {
		return func(_ *testing.T, _ *formEnv, f url.Values) { f.Set(name, value) }
	}
	store := func(change func(*sessionStore)) func(*testing.T, *formEnv, url.Values) {
		return func(_ *testing.T, e *formEnv, _ url.Values) { change(e.store) }
	}
	for name, tt := range map[string]struct {
		change func(*testing.T, *formEnv, url.Values)
		status int
		offer  int
	}{
		"comment's handle": {func(t *testing.T, e *formEnv, f url.Values) {
			t.Helper()
			for k, v := range e.open(t) {
				f[k] = v
			}
		}, 403, restart},
		"other account": {store(func(s *sessionStore) {
			s.caller = callerAnswer("human", profileSubject, "01JF0000000000000000000009")
		}), 403, restart},
		"other repository":  {func(_ *testing.T, e *formEnv, _ url.Values) { e.closes.repository = testRepository[:25] + "9" }, 403, restart},
		"other version":     {set("version_id", testVersionID[:25]+"9"), 403, restart},
		"other context":     {set("context", strings.Repeat("A", 64)), 403, restart},
		"wrong token":       {set("csrf", "x"), 403, handle},
		"empty token":       {set("csrf", ""), 403, handle},
		"malformed key":     {set("idempotency_key", "SECRET"), 400, none},
		"unknown field":     {set("SECRET", "SECRET"), 400, none},
		"over 64 KiB":       {set("SECRET", strings.Repeat("x", 64<<10)), 413, none},
		"write denied":      {store(func(s *sessionStore) { s.writeAccess = writeDenied }), 403, handle},
		"write check fails": {store(func(s *sessionStore) { s.writeAccess = callerStatus(503) }), 503, handle},
		"no ReadSelf":       {store(func(s *sessionStore) { s.caller = callerStatus(403) }), 403, handle},
		"forge secret":      {store(func(s *sessionStore) { s.exchangeStatus = 403 }), 503, handle},
		"session ended":     {store(func(s *sessionStore) { s.exchangeStatus = 401 }), 401, handle},
	} {
		t.Run(name, func(t *testing.T) {
			e := newFormEnv(t)
			form := e.openClose(t)
			tt.change(t, e, form)
			body := e.sendClose(t, form, tt.status)
			switch tt.offer {
			case handle:
				wantCloseHandle(t, body, form)
			case restart:
				wantNoHandle(t, body, form)
			default:
				if closeForm(t, body) != nil {
					t.Errorf("the page has a form:\n%s", body)
				}
			}
			if e.closes.closed() {
				t.Error("a refused form closed the pull request")
			}
		})
	}

	t.Run("comment with a close handle", func(t *testing.T) {
		e := newFormEnv(t)
		e.send(t, e.openClose(t), "SECRET", http.StatusForbidden)
		if len(e.comments.posted) != 0 {
			t.Error("a close form posted a comment")
		}
	})
}

// TestFormMalformedPath sends good forms to paths that can't name a pull
// request, which gives no form and asks storage nothing.
func TestFormMalformedPath(t *testing.T) {
	e := newFormEnv(t)
	closing, comment := e.openClose(t), e.open(t)
	calls := len(e.store.calls)
	for _, path := range []string{
		"/api/secret/pulls/" + pullID,
		"/acme/secret/pulls/x",
		"/acme/a%2Fb/pulls/" + pullID,
		"/acme/%2E%2E/pulls/" + pullID,
		"/acme/Secret/pulls/" + pullID,
		"/acme/secret.git/pulls/" + pullID,
		"/acme/" + strings.Repeat("a", 101) + "/pulls/" + pullID,
	} {
		for route, r := range map[string]*http.Request{
			"/close":    closeRequest(t, closing),
			"/comments": e.request(t, comment, "SECRET"),
		} {
			u, err := url.Parse(path + route)
			if err != nil {
				t.Fatal(err)
			}
			r.URL = u
			w, body := e.b.do(t, e.pod, r)
			e.check(t, w, body, http.StatusNotFound)
			if strings.Contains(body, "idempotency_key") || strings.Contains(body, `action="/acme`) {
				t.Errorf("%s%s: the page has a form:\n%s", path, route, body)
			}
		}
	}
	if len(e.store.calls) != calls || e.closes.closed() || len(e.comments.posted) != 0 {
		t.Error("a malformed path reached storage or changed a pull request")
	}
}

func TestCloseOrigin(t *testing.T) {
	e := newFormEnv(t)
	form := e.openClose(t)
	calls := len(e.store.calls)
	for name, headers := range map[string]map[string]string{
		"other site": {"Origin": "https://evil.example.com", "Sec-Fetch-Site": "cross-site"},
		"sibling":    {"Origin": "null", "Sec-Fetch-Site": "same-site"},
		"null alone": {"Origin": "null"},
		"nothing":    {},
	} {
		r := closeRequest(t, form)
		r.Header.Del("Origin")
		r.Header.Del("Sec-Fetch-Site")
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		w, body := e.b.do(t, e.pod, r)
		e.check(t, w, body, http.StatusForbidden)
		if strings.Contains(body, "<form") || strings.Contains(body, `name="csrf"`) {
			t.Errorf("%s: the page has a form or a form token:\n%s", name, body)
		}
	}
	if e.closes.closed() || len(e.store.calls) != calls {
		t.Error("a request from another site reached storage or closed the pull request")
	}
}

// Without the flag there is no form and no route, and a visitor who can't write
// gets no form.
func TestCloseFormHidden(t *testing.T) {
	e := newFormEnv(t)
	form := e.openClose(t)
	e.store.writeAccess = writeDenied
	if _, body := e.b.get(t, e.pod, secretPull); closeForm(t, body) != nil {
		t.Errorf("a form without write access:\n%s", body)
	}
	e.store.writeAccess = nil
	e.auth.AddComment, e.auth.ClosePull = nil, nil
	e.pod = e.pullPod(newPullStore())
	if _, body := e.b.get(t, e.pod, secretPull); closeForm(t, body) != nil {
		t.Errorf("a form with the flag off:\n%s", body)
	}
	if w, _ := e.b.do(t, e.pod, closeRequest(t, form)); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("status %d, want 405", w.Code)
	}
}
