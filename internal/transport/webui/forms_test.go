package webui_test

import (
	"context"
	"errors"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/transport/webui"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	testRepository = "01JR0000000000000000000000"
	testVersionID  = "01JV0000000000000000000000"
	secretPull     = "/acme/secret/pulls/" + pullID
	commentsPath   = secretPull + "/comments"
)

// writeDenied is storage's answer to a session without write access.
func writeDenied(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusForbidden)
	code := "write_denied"
	newStorage().write(w, map[string]string{"message": "storage detail", "code": code, "request_id": "01R"})
}

// commentStore is behind the comment form. It makes the checks of the real one
// in the same order, with the visitor's client.
type commentStore struct {
	posted map[string]webui.CommentPost // by idempotency key

	repository string // the ID that storage names

	// accepted counts the posts that passed every check, including retries.
	accepted int

	// before is returned after the checks, and after once the comment is stored.
	before, after error
}

// checkForm makes the checks that every form needs.
func checkForm(ctx context.Context, c *client.Client, repository string, confirm func(string, string) error, writeAccess func(context.Context) (string, error)) error {
	caller, err := c.VerifiedCaller(ctx)
	if e, ok := errors.AsType[*client.Error](err); ok {
		return refused(e.StatusCode)
	}
	if err != nil || caller.AccountId == nil {
		return refused(http.StatusForbidden)
	}
	if err := confirm(*caller.AccountId, repository); err != nil {
		return err
	}
	if _, err := writeAccess(ctx); errors.Is(err, client.ErrWriteDenied) {
		return refused(http.StatusForbidden)
	} else if err != nil {
		return errors.New("write check failed")
	}
	return nil
}

func (s *commentStore) add(ctx context.Context, c *client.Client, p webui.CommentPost) error {
	if err := checkForm(ctx, c, s.repository, p.Confirm, p.WriteAccess); err != nil {
		return err
	}
	if s.before != nil {
		return s.before
	}
	if old, ok := s.posted[p.IdempotencyKey]; ok && old.Body != p.Body {
		return refused(http.StatusConflict)
	}
	s.accepted++
	s.posted[p.IdempotencyKey] = p
	return s.after
}

type formEnv struct {
	*authEnv
	comments *commentStore
	closes   *closeStore
	edits    *editStore
	pulls    *pullStore
	pod      http.Handler
	b        browser
}

// newFormEnv returns a signed-in browser of a person with write access.
func newFormEnv(t *testing.T) *formEnv {
	t.Helper()
	e := &formEnv{authEnv: newAuthEnv(t), comments: &commentStore{posted: map[string]webui.CommentPost{}, repository: testRepository}, b: browser{}}
	e.store.caller = callerAnswer("human", profileSubject, profileAccount)
	e.auth.AddComment = e.comments.add
	e.closes = &closeStore{current: testVersionID, repository: testRepository}
	e.auth.ClosePull = e.closes.close
	e.edits = &editStore{repository: testRepository, pulls: map[string]webui.DescriptionPost{}}
	e.auth.EditDescription = e.edits.edit
	e.pods = [2]http.Handler{e.authEnv.pod(e.auth), e.authEnv.pod(e.auth)}
	e.pulls = newPullStore()
	e.pulls.details.VersionID = testVersionID
	e.pod = e.pullPod(e.pulls)
	e.signIn(t, e.b)
	return e
}

var formField = regexp.MustCompile(`<input type="hidden" name="([^"]+)" value="([^"]*)">`)

// commentForm returns the fields of the page's comment form, or nil if it has
// none.
func commentForm(t *testing.T, body string) url.Values {
	t.Helper()
	_, form, ok := strings.Cut(body, `<form class="comment" action="`+commentsPath+`" method="post">`)
	if !ok {
		if strings.Contains(body, "<textarea") || strings.Contains(body, "idempotency_key") {
			t.Fatalf("a part of a comment form in:\n%s", body)
		}
		return nil
	}
	form, _, _ = strings.Cut(form, "</form>")
	if !strings.Contains(form, "></textarea>") {
		t.Errorf("the comment form isn't empty:\n%s", form)
	}
	fields := url.Values{}
	for _, m := range formField.FindAllStringSubmatch(form, -1) {
		fields.Add(m[1], html.UnescapeString(m[2]))
	}
	if len(fields) != 4 {
		t.Fatalf("hidden fields %v, want four", fields)
	}
	return fields
}

func (e *formEnv) open(t *testing.T) url.Values {
	t.Helper()
	_, body := e.b.get(t, e.pod, secretPull)
	form := commentForm(t, body)
	if form == nil {
		t.Fatalf("no comment form in:\n%s", body)
	}
	return form
}

func (e *formEnv) request(t *testing.T, form url.Values, text string) *http.Request {
	t.Helper()
	sent := url.Values{"body": {text}}
	for k, v := range form {
		sent[k] = v
	}
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, commentsPath, strings.NewReader(sent.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "null")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	return r
}

// send posts form with text and checks the status, and that the answer and the
// log hold no text, account or token.
func (e *formEnv) send(t *testing.T, form url.Values, text string, status int) string {
	t.Helper()
	w, body := e.b.do(t, e.pod, e.request(t, form, text))
	e.check(t, w, body, status)
	return body
}

func (e *formEnv) check(t *testing.T, w *httptest.ResponseRecorder, body string, status int) {
	t.Helper()
	if w.Code != status {
		t.Errorf("status %d, want %d:\n%s", w.Code, status, body)
	}
	if (w.Header().Get("Retry-After") != "") != (status == 429 || status == 503) {
		t.Errorf("Retry-After %q with status %d", w.Header().Get("Retry-After"), status)
	}
	for _, s := range append(e.store.tokens(), "SECRET", profileAccount, "idp-subject", "storage detail", testRepository) {
		if strings.Contains(body+e.logs.String()+w.Header().Get("Location"), s) {
			t.Errorf("%q in the page or the log:\n%s\n%s", s, body, e.logs.String())
		}
	}
}

// TestCheckTokens checks that formEnv.check looks for the token that storage
// gets, and accepts a random key that holds the prefix of one.
func TestCheckTokens(t *testing.T) {
	e := newFormEnv(t)
	w, body := e.b.get(t, e.pod, secretPull)
	key := e.open(t).Get("idempotency_key")
	e.check(t, w, body+key[:12]+"mgt_"+key[16:], http.StatusOK)

	requests := e.store.private.requests
	if len(requests) == 0 {
		t.Fatal("no request with a token")
	}
	for _, r := range requests {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || !slices.Contains(e.store.tokens(), tok) {
			t.Errorf("%s: check doesn't look for the token in %q", r.URL, r.Header.Get("Authorization"))
		}
	}
}

// wantHandle checks that body has a form with the retry handle of form.
func wantHandle(t *testing.T, body string, form url.Values) url.Values {
	t.Helper()
	got := commentForm(t, body)
	for _, name := range []string{"idempotency_key", "version_id", "context"} {
		if got.Get(name) != form.Get(name) {
			t.Errorf("%s %q, want %q", name, got.Get(name), form.Get(name))
		}
	}
	return got
}

func TestComment(t *testing.T) {
	e := newFormEnv(t)
	form := e.open(t)
	if again := e.open(t); again.Get("idempotency_key") == form.Get("idempotency_key") {
		t.Error("two forms have the same key")
	}
	w, body := e.b.do(t, e.pod, e.request(t, form, "SECRET\r\nline"))
	e.check(t, w, body, http.StatusSeeOther)
	if got := w.Header().Get("Location"); got != secretPull {
		t.Errorf("Location %q, want %q", got, secretPull)
	}
	got := e.comments.posted[form.Get("idempotency_key")]
	if len(e.comments.posted) != 1 || got.Org != "acme" || got.Repo != "secret" || got.PullRequestID != pullID ||
		got.VersionID != testVersionID || got.Body != "SECRET\nline" {
		t.Errorf("posted %+v", e.comments.posted)
	}

	// The same form with another text is refused, and its page starts over.
	body = e.send(t, form, "SECRET 2", http.StatusConflict)
	if commentForm(t, body) != nil || href(t, body, "Show the current version") != secretPull {
		t.Errorf("a used form is offered again:\n%s", body)
	}
	contains(t, body, "posted nothing", "already used for another request")
}

// TestCommentRetry loses the reply to a comment in every way, and sends the
// same handle again.
func TestCommentRetry(t *testing.T) {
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
			form := e.open(t)
			e.comments.after = tt.err
			body := e.send(t, form, "SECRET", tt.status)
			contains(t, body, "may have been posted")
			if signIn := strings.Contains(body, `<a href="/-/login" target="_blank" rel="noopener">Sign in again</a>`); signIn != (tt.status == 401 || tt.status == 403) {
				t.Errorf("sign-in link %v:\n%s", signIn, body)
			}

			e.comments.after = nil
			e.send(t, wantHandle(t, body, form), "SECRET", http.StatusSeeOther)
			if len(e.comments.posted) != 1 {
				t.Errorf("%d comments, want 1", len(e.comments.posted))
			}
		})
	}
}

// TestCommentRetryStaleToken loses the reply to a stored comment, and sends the
// handle again on another pod once the form token is stale. The first attempt
// there changes nothing, and the second one finds the stored comment.
func TestCommentRetryStaleToken(t *testing.T) {
	signIn := func(t *testing.T, e *formEnv) { t.Helper(); e.signIn(t, e.b) }
	newKey := func(_ *testing.T, e *formEnv) { e.auth.CSRFKey = [32]byte{9} }
	for name, changes := range map[string][]func(*testing.T, *formEnv){
		"new sign-in":             {signIn},
		"new key":                 {newKey},
		"new sign-in and new key": {signIn, newKey},
	} {
		t.Run(name, func(t *testing.T) {
			e := newFormEnv(t)
			form := e.open(t)
			e.comments.after = errors.New("reply lost")
			lost := wantHandle(t, e.send(t, form, "SECRET", http.StatusServiceUnavailable), form)
			first, ok := e.comments.posted[form.Get("idempotency_key")]
			if !ok || len(e.comments.posted) != 1 {
				t.Fatalf("%d comments before the retry, want 1", len(e.comments.posted))
			}

			e.comments.after = nil
			for _, change := range changes {
				change(t, e)
			}
			e.pod = e.pullPod(newPullStore())
			calls := e.comments.accepted

			fresh := wantHandle(t, e.send(t, lost, "SECRET", http.StatusForbidden), form)
			if fresh.Get("csrf") == lost.Get("csrf") {
				t.Error("the page repeats the stale token")
			}
			if e.comments.accepted != calls {
				t.Error("a stale token got past the checks")
			}

			w, body := e.b.do(t, e.pod, e.request(t, fresh, "SECRET"))
			e.check(t, w, body, http.StatusSeeOther)
			if got := w.Header().Get("Location"); got != secretPull {
				t.Errorf("Location %q, want %q", got, secretPull)
			}
			got := e.comments.posted[form.Get("idempotency_key")]
			if len(e.comments.posted) != 1 || e.comments.accepted != calls+1 || got.VersionID != first.VersionID || got.Body != first.Body {
				t.Errorf("%d comments after %d accepted retries, want 1 after 1", len(e.comments.posted), e.comments.accepted-calls)
			}
		})
	}
}

// TestCommentRetryOtherForm loses the reply to a stored comment, and sends the
// handle again where it doesn't belong. The page must not deny the first comment.
func TestCommentRetryOtherForm(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *formEnv){
		"another account": func(t *testing.T, e *formEnv) {
			t.Helper()
			e.signIn(t, e.b)
			e.store.caller = callerAnswer("human", profileSubject, "01JF0000000000000000000009")
		},
		"another repository": func(_ *testing.T, e *formEnv) { e.comments.repository = testRepository[:25] + "9" },
	} {
		t.Run(name, func(t *testing.T) {
			e := newFormEnv(t)
			form := e.open(t)
			e.comments.after = errors.New("reply lost")
			lost := wantHandle(t, e.send(t, form, "SECRET", http.StatusServiceUnavailable), form)
			e.comments.after = nil
			calls := e.comments.accepted
			change(t, e)

			body := e.send(t, lost, "SECRET", http.StatusForbidden)
			contains(t, body, "this attempt posted nothing", "An earlier attempt may have posted your comment",
				"only the API still lists it under the earlier version")
			for _, name := range []string{"idempotency_key", "version_id", "context"} {
				if strings.Contains(body, lost.Get(name)) {
					t.Errorf("the page repeats %s:\n%s", name, body)
				}
			}
			if commentForm(t, body) != nil || href(t, body, "Show the current version") != secretPull {
				t.Errorf("want a link to the pull request and no handle:\n%s", body)
			}
			if len(e.comments.posted) != 1 || e.comments.accepted != calls {
				t.Errorf("%d comments after %d accepted retries, want 1 after 0", len(e.comments.posted), e.comments.accepted-calls)
			}
		})
	}
}

// A new sign-in or a new CSRF key makes the token stale. That changes nothing
// and gives a new token with the same handle, but only to the same account.
func TestCommentStaleToken(t *testing.T) {
	signOut := func(t *testing.T, e *formEnv) { t.Helper(); delete(e.b, sessionCookie) }
	for name, change := range map[string]func(*testing.T, *formEnv){
		"new sign-in": func(t *testing.T, e *formEnv) { t.Helper(); e.signIn(t, e.b) },
		"new key": func(_ *testing.T, e *formEnv) {
			e.auth.CSRFKey = [32]byte{9}
			s := newPullStore()
			e.pod = e.pullPod(s)
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newFormEnv(t)
			form := e.open(t)
			change(t, e)
			body := e.send(t, form, "SECRET", http.StatusForbidden)
			if len(e.comments.posted) != 0 {
				t.Fatal("a stale token posted a comment")
			}
			contains(t, body, "Form out of date")
			fresh := wantHandle(t, body, form)
			if fresh.Get("csrf") == form.Get("csrf") {
				t.Error("the page repeats the stale token")
			}
			e.send(t, fresh, "SECRET", http.StatusSeeOther)
		})
	}

	t.Run("signed out", func(t *testing.T) {
		e := newFormEnv(t)
		form := e.open(t)
		signOut(t, e)
		body := e.send(t, form, "SECRET", http.StatusUnauthorized)
		if strings.Count(body, `href="/-/login"`) != strings.Count(body, `href="/-/login" target="_blank"`) {
			t.Errorf("a sign-in link leaves the page:\n%s", body)
		}
		e.signIn(t, e.b)
		body = e.send(t, wantHandle(t, body, form), "SECRET", http.StatusForbidden)
		e.send(t, wantHandle(t, body, form), "SECRET", http.StatusSeeOther)
	})

	t.Run("another account", func(t *testing.T) {
		e := newFormEnv(t)
		form := e.open(t)
		signOut(t, e)
		e.signIn(t, e.b)
		e.store.caller = callerAnswer("human", profileSubject, "01JF0000000000000000000009")
		if body := e.send(t, form, "SECRET", http.StatusForbidden); commentForm(t, body) != nil {
			t.Errorf("another account gets the handle:\n%s", body)
		}
		if len(e.comments.posted) != 0 {
			t.Error("posted for another account")
		}
	})
}

func TestCommentRefused(t *testing.T) {
	set := func(name, value string) func(*formEnv, url.Values) {
		return func(_ *formEnv, f url.Values) { f.Set(name, value) }
	}
	for name, tt := range map[string]struct {
		change func(*formEnv, url.Values)
		text   string
		status int
		handle bool
	}{
		"other key":         {set("idempotency_key", strings.Repeat("A", 43)), "SECRET", 403, false},
		"other version":     {set("version_id", testRepository[:25]+"9"), "SECRET", 403, false},
		"other context":     {set("context", strings.Repeat("A", 64)), "SECRET", 403, false},
		"wrong token":       {set("csrf", "x"), "SECRET", 403, true},
		"empty token":       {set("csrf", ""), "SECRET", 403, true},
		"malformed key":     {set("idempotency_key", "SECRET"), "SECRET", 400, false},
		"unknown field":     {set("SECRET", "SECRET"), "SECRET", 400, false},
		"9000 quotes":       {nil, "SECRET" + strings.Repeat(`"`, 9000), 413, true},
		"over 64 KiB":       {nil, "SECRET" + strings.Repeat("x", 64<<10), 413, false},
		"not UTF-8":         {nil, "SECRET\xff", 400, true},
		"empty":             {func(e *formEnv, _ url.Values) { e.comments.before = refused(422) }, "", 422, true},
		"write denied":      {func(e *formEnv, _ url.Values) { e.store.writeAccess = writeDenied }, "SECRET", 403, true},
		"write check fails": {func(e *formEnv, _ url.Values) { e.store.writeAccess = callerStatus(503) }, "SECRET", 503, true},
		"no ReadSelf":       {func(e *formEnv, _ url.Values) { e.store.caller = callerStatus(403) }, "SECRET", 403, true},
		"exchange fails":    {func(e *formEnv, _ url.Values) { e.store.exchangeStatus = 503 }, "SECRET", 503, true},
		"forge secret":      {func(e *formEnv, _ url.Values) { e.store.exchangeStatus = 403 }, "SECRET", 503, true},
		"session ended":     {func(e *formEnv, _ url.Values) { e.store.exchangeStatus = 401 }, "SECRET", 401, true},
		"malformed cookie":  {func(e *formEnv, _ url.Values) { e.b[sessionCookie] = "x" }, "SECRET", 401, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newFormEnv(t)
			form := e.open(t)
			if tt.change != nil {
				tt.change(e, form)
			}
			body := e.send(t, form, tt.text, tt.status)
			if got := commentForm(t, body); (got != nil) != tt.handle {
				t.Errorf("handle %v, want %v:\n%s", got, tt.handle, body)
			} else if tt.handle {
				wantHandle(t, body, form)
			}
			if len(e.comments.posted) != 0 {
				t.Error("a refused form posted a comment")
			}
		})
	}
}

func TestCommentOrigin(t *testing.T) {
	e := newFormEnv(t)
	form := e.open(t)
	calls := len(e.store.calls)
	for name, headers := range map[string]map[string]string{
		"other site":      {"Origin": "https://evil.example.com", "Sec-Fetch-Site": "cross-site"},
		"sibling":         {"Origin": "null", "Sec-Fetch-Site": "same-site"},
		"null alone":      {"Origin": "null"},
		"nothing":         {},
		"other, same tag": {"Origin": "https://evil.example.com", "Sec-Fetch-Site": "same-origin"},
	} {
		r := e.request(t, form, "SECRET")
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
	if len(e.comments.posted) != 0 || len(e.store.calls) != calls {
		t.Errorf("a request from another site reached storage or posted")
	}
	r := e.request(t, form, "SECRET")
	r.Header.Del("Sec-Fetch-Site")
	r.Header.Set("Origin", forgeOrigin)
	w, body := e.b.do(t, e.pod, r)
	e.check(t, w, body, http.StatusSeeOther)
}

// The page stays readable for a visitor who can't comment, and when the write
// check fails.
func TestCommentFormHidden(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*sessionStore)
		want   string
	}{
		"write denied":  {func(s *sessionStore) { s.writeAccess = writeDenied }, "You can&#39;t comment on or close pull requests here."},
		"older session": {func(s *sessionStore) { clear(s.writable) }, "You can&#39;t comment on or close pull requests here."},
		"no account":    {func(s *sessionStore) { s.caller = callerAnswer("human", profileSubject, nil) }, "You can&#39;t comment on or close pull requests here."},
		"older storage": {func(s *sessionStore) { s.writeAccess = callerStatus(404) }, "close this pull request right now"},
		"outage":        {func(s *sessionStore) { s.writeAccess = callerStatus(503) }, "close this pull request right now"},
		"caller outage": {func(s *sessionStore) { s.caller = callerStatus(503) }, "close this pull request right now"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newFormEnv(t)
			tt.change(e.store)
			w, body := e.b.get(t, e.pod, secretPull)
			e.check(t, w, body, http.StatusOK)
			contains(t, body, "Really.", tt.want)
			if commentForm(t, body) != nil {
				t.Errorf("the page has a form:\n%s", body)
			}
		})
	}
}

// Storage can refuse the session after the pull request was read. The answer is
// then the 401 of any refused session, with nothing of the pull request.
func TestCommentFormSessionRefused(t *testing.T) {
	for name, change := range map[string]func(*sessionStore){
		"caller":       func(s *sessionStore) { s.caller = callerStatus(http.StatusUnauthorized) },
		"write access": func(s *sessionStore) { s.writeAccess = callerStatus(http.StatusUnauthorized) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newFormEnv(t)
			change(e.store)
			w, body := e.b.get(t, e.pod, secretPull)
			e.check(t, w, body, http.StatusUnauthorized)
			contains(t, body, "Session ended", "Sign in again")
			body = withoutReturn(t, body, secretPull)
			for _, s := range []string{"Really.", "Add search", "topic", pullID, "acme", testVersionID} {
				if strings.Contains(body, s) {
					t.Errorf("%q in the page:\n%s", s, body)
				}
			}
			if commentForm(t, body) != nil {
				t.Errorf("the page has a comment form:\n%s", body)
			}
		})
	}
}

// Without the flag there is no form and no route, and a session can't prove
// write access.
func TestCommentsOff(t *testing.T) {
	e := newFormEnv(t)
	form := e.open(t)
	e.auth.AddComment, e.auth.ClosePull = nil, nil
	off := e.pullPod(newPullStore())
	if _, body := e.b.get(t, off, secretPull); commentForm(t, body) != nil || strings.Contains(body, "You can") {
		t.Errorf("the page offers a form:\n%s", body)
	}
	if w, _ := e.b.do(t, off, e.request(t, form, "SECRET")); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("status %d, want 405", w.Code)
	}

	plain := newAuthEnv(t)
	plain.signIn(t, browser{})
	for id, writable := range plain.store.writable {
		if writable {
			t.Errorf("session %s was created with write", id)
		}
	}
	if len(e.store.writable) != 1 || !e.store.writable["01J"+strings.Repeat("0", 23)] {
		t.Errorf("sessions %v, want one created with write", e.store.writable)
	}
}

const (
	firstComment  = "01JW0000000000000000000001"
	secondComment = "01JW0000000000000000000002"
	olderComment  = "01JV0000000000000000000009" // on an earlier page
)

// newReplyEnv is newFormEnv with a page of two comments. The first is a reply to
// the second, as after a clock that differs, and the second one is a reply to a
// comment on another page.
func newReplyEnv(t *testing.T) *formEnv {
	t.Helper()
	e := newFormEnv(t)
	s := newPullStore()
	s.details.VersionID = testVersionID
	s.details.Comments = []webui.PullComment{
		{ID: firstComment, ParentID: secondComment, Body: "Early."},
		{ID: secondComment, ParentID: olderComment, Body: "Late."},
	}
	e.pod = e.pullPod(s)
	return e
}

// replyForm returns the fields of the form that replies to id.
func replyForm(t *testing.T, body, id string) url.Values {
	t.Helper()
	_, item, _ := strings.Cut(body, `<li id="comment-`+id+`">`)
	item, _, _ = strings.Cut(item, "</li>")
	_, form, ok := strings.Cut(item, `<form class="reply" action="`+commentsPath+`" method="post">`)
	if !ok {
		t.Fatalf("no form to reply to %s in:\n%s", id, body)
	}
	contains(t, form, `aria-label="Reply to comment `+id+`"`, "></textarea>")
	fields := url.Values{}
	for _, m := range formField.FindAllStringSubmatch(form, -1) {
		fields.Add(m[1], html.UnescapeString(m[2]))
	}
	if len(fields) != 5 || fields.Get("parent_id") != id {
		t.Fatalf("hidden fields %v, want five with parent %s", fields, id)
	}
	return fields
}

func (e *formEnv) openReply(t *testing.T, id string) url.Values {
	t.Helper()
	_, body := e.b.get(t, e.pod, secretPull)
	return replyForm(t, body, id)
}

func TestReplyPage(t *testing.T) {
	e := newReplyEnv(t)
	_, body := e.b.get(t, e.pod, secretPull)
	contains(t, body,
		`In reply to <a href="#comment-`+secondComment+`"><code>`+secondComment+`</code></a></p><div class="message" dir="auto">Early.`,
		`In reply to <code>`+olderComment+`</code> on another page</p><div class="message" dir="auto">Late.`)
	keys := map[string]bool{commentForm(t, body).Get("idempotency_key"): true}
	for _, id := range []string{firstComment, secondComment} {
		keys[replyForm(t, body, id).Get("idempotency_key")] = true
	}
	if len(keys) != 3 {
		t.Errorf("%d keys for three forms", len(keys))
	}

	e.store.writeAccess = writeDenied
	if _, body = e.b.get(t, e.pod, secretPull); strings.Contains(body, "<textarea") || !strings.Contains(body, "In reply to") {
		t.Errorf("want replies and no form without write access:\n%s", body)
	}
}

// TestReplyRetry loses the reply to a stored reply. The page asks for the parent
// again, doesn't repeat it, and says where to find it after a refresh.
func TestReplyRetry(t *testing.T) {
	e := newReplyEnv(t)
	form := e.openReply(t, firstComment)
	resend := func(body, parent string) url.Values {
		t.Helper()
		if strings.Contains(body+e.logs.String(), firstComment) {
			t.Errorf("the parent is in the page or the log:\n%s\n%s", body, e.logs.String())
		}
		contains(t, body, `name="parent_id" required`, `aria-describedby="parent-help"`,
			`<p class="notice" id="parent-help">This form replies to a comment on version <code>`+testVersionID+`</code>.`,
			`<a href="`+secretPull+`" target="_blank" rel="noopener">current discussion</a>`,
			`<code>GET /-/forge/v1/repos`+secretPull+`/versions/`+testVersionID+`/comments</code>`)
		fields := wantHandle(t, body, form)
		fields.Set("parent_id", parent)
		return fields
	}

	e.comments.after = errors.New("reply lost")
	body := e.send(t, form, "SECRET", http.StatusServiceUnavailable)
	contains(t, body, "may have been posted")
	got := e.comments.posted[form.Get("idempotency_key")]
	if got.ParentID == nil || *got.ParentID != firstComment || got.VersionID != testVersionID || got.Body != "SECRET" {
		t.Fatalf("posted %+v", got)
	}

	e.comments.after = nil
	e.signIn(t, e.b)
	body = e.send(t, resend(body, firstComment), "SECRET", http.StatusForbidden)
	contains(t, body, "Form out of date")
	e.send(t, resend(body, firstComment), "SECRET", http.StatusSeeOther)
	if len(e.comments.posted) != 1 || e.comments.accepted != 2 {
		t.Errorf("%d comments after %d accepted posts, want 1 after 2", len(e.comments.posted), e.comments.accepted)
	}
}

func TestReplyRefused(t *testing.T) {
	const comment, reply = false, true
	parent := func(ids ...string) func(url.Values) { return func(f url.Values) { f["parent_id"] = ids } }
	for name, tt := range map[string]struct {
		reply  bool
		change func(url.Values)
		text   string
		status int
		handle bool
	}{
		"other parent":       {reply, parent(secondComment), "SECRET", 403, false},
		"no parent":          {reply, func(f url.Values) { f.Del("parent_id") }, "SECRET", 403, false},
		"parent on comment":  {comment, parent(firstComment), "SECRET", 403, false},
		"empty parent":       {reply, parent(""), "SECRET", 400, false},
		"malformed parent":   {reply, parent("SECRET"), "SECRET", 400, false},
		"two parents":        {reply, parent(firstComment, secondComment), "SECRET", 400, false},
		"wrong token":        {reply, func(f url.Values) { f.Set("csrf", "x") }, "SECRET", 403, true},
		"9000 quotes":        {reply, nil, "SECRET" + strings.Repeat(`"`, 9000), 413, true},
		"quotes, bad parent": {reply, parent(secondComment), "SECRET" + strings.Repeat(`"`, 9000), 403, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newReplyEnv(t)
			form := e.open(t)
			if tt.reply {
				form = e.openReply(t, firstComment)
			}
			if tt.change != nil {
				tt.change(form)
			}
			body := e.send(t, form, tt.text, tt.status)
			if got := commentForm(t, body); (got != nil) != tt.handle {
				t.Errorf("handle %v, want %v:\n%s", got, tt.handle, body)
			}
			if strings.Contains(body, firstComment) || strings.Contains(body, secondComment) {
				t.Errorf("a parent in the page:\n%s", body)
			}
			if len(e.comments.posted) != 0 {
				t.Error("a refused form posted a reply")
			}
		})
	}
}
