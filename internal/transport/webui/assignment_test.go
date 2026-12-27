package webui_test

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/transport/webui"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	removePath = reviewersPath + "/remove"

	// annHandle is long, because a random key or token in a page can contain a
	// short handle.
	annHandle = "ann_sentinel"
)

// change is behind the forms of the reviewers page. It makes the checks of the
// real one in the same order, with the visitor's client and the session.
func (s *reviewerStore) change(operation string, assigned bool) func(context.Context, *client.Client, webui.AssignmentPost) error {
	return func(ctx context.Context, c *client.Client, p webui.AssignmentPost) error {
		if p.Org != "acme" || p.Repo != "secret" {
			return refused(http.StatusNotFound)
		}
		check := p.WriteAccess
		if assigned {
			check = func(ctx context.Context) (string, error) {
				id, active, err := p.ActiveAccounts(ctx, reviewerSecret, []string{profileAccount})
				if err == nil && !slices.Equal(active, []string{profileAccount}) {
					err = errors.New("no active account")
				}
				return id, err
			}
		}
		if err := checkForm(ctx, c, s.repository, p.Confirm, check); err != nil {
			return err
		}
		if p.PullRequestID != pullID {
			return refused(http.StatusNotFound)
		}
		if s.before != nil {
			return s.before
		}
		s.accepted++
		switch s.keys[p.IdempotencyKey] {
		case "":
			s.keys[p.IdempotencyKey], s.assigned[p.Handle] = operation+" "+p.Handle, assigned
		case operation + " " + p.Handle: // A retry changes nothing.
		default:
			return refused(http.StatusConflict)
		}
		return s.after
	}
}

// reviewerForm returns the fields of the first form in body that posts to path,
// for handle unless it is "", or nil if there is none. An error page has an empty
// field for the handle, which must not be filled in.
func reviewerForm(t *testing.T, body, path, handle string) url.Values {
	t.Helper()
	for {
		_, rest, ok := strings.Cut(body, `<form action="`+path+`" method="post">`)
		if !ok {
			return nil
		}
		form, _, _ := strings.Cut(rest, "</form>")
		body = rest
		fields := url.Values{}
		for _, m := range formField.FindAllStringSubmatch(form, -1) {
			fields.Add(m[1], html.UnescapeString(m[2]))
		}
		if handle == "" {
			contains(t, form, `<label for="reviewer">`, `<input id="reviewer" name="handle" required`, ">Retry ")
			if len(fields) != 3 || strings.Count(form, "<input") != 4 {
				t.Fatalf("hidden fields %v, want the form token, the key and the context", fields)
			}
			return fields
		}
		if fields.Get("handle") == handle {
			if len(fields) != 4 || strings.Count(form, "<input") != 4 {
				t.Fatalf("hidden fields %v, want four", fields)
			}
			return fields
		}
	}
}

// openReviewer returns the form for ann that posts to path, from the view of the
// page that has it.
func (e *formEnv) openReviewer(t *testing.T, path string) url.Values {
	t.Helper()
	page := reviewersPath
	if path == reviewersPath {
		page += "?q="
	}
	w, body := e.b.get(t, e.pod, page)
	e.check(t, w, body, http.StatusOK)
	form := reviewerForm(t, body, path, annHandle)
	if form == nil {
		t.Fatalf("no form for %s in:\n%s", path, body)
	}
	return form
}

// sendReviewer posts form and checks the status, and that neither the answer to a
// refusal nor the log has a handle.
func (e *formEnv) sendReviewer(t *testing.T, path string, form url.Values, status int) string {
	t.Helper()
	w, body := e.b.do(t, e.pod, listingRequest(t, path, form))
	e.check(t, w, body, status)
	if got := w.Header().Get("Location"); status == http.StatusSeeOther && got != reviewersPath {
		t.Errorf("Location %q, want %q", got, reviewersPath)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control %q", w.Header().Get("Cache-Control"))
	}
	if sent := form.Get("handle"); sent != "" && (strings.Contains(body, sent) || strings.Contains(e.logs.String(), sent)) {
		t.Errorf("the handle is in the page or the log:\n%s\n%s", body, e.logs.String())
	}
	return body
}

// wantReviewerForm checks that body asks for the reviewer again with the retry
// handle of form, and returns the form filled in with annHandle.
func wantReviewerForm(t *testing.T, body, path string, form url.Values) url.Values {
	t.Helper()
	got := reviewerForm(t, body, path, "")
	if got == nil || got.Get("idempotency_key") != form.Get("idempotency_key") || got.Get("context") != form.Get("context") {
		t.Fatalf("got the form %v, want the retry handle of %v, in:\n%s", got, form, body)
	}
	got.Set("handle", annHandle)
	return got
}

// wantReviewersLink checks that body has a link to the reviewers page and nothing
// of form.
func wantReviewersLink(t *testing.T, body string, form url.Values) {
	t.Helper()
	if href(t, body, "Open the reviewers page") != reviewersPath || strings.Contains(body, `name="handle"`) ||
		strings.Contains(body, form.Get("idempotency_key")) || strings.Contains(body, form.Get("context")) {
		t.Errorf("want a link to the reviewers page and no form:\n%s", body)
	}
}

func TestReviewerForms(t *testing.T) {
	e, s := newReviewersEnv(t)
	assign, remove := e.openReviewer(t, reviewersPath), e.openReviewer(t, removePath)
	if assign.Get("idempotency_key") == remove.Get("idempotency_key") {
		t.Error("two forms have the same key")
	}
	e.sendReviewer(t, reviewersPath, assign, http.StatusSeeOther)
	if !s.assigned[annHandle] {
		t.Error("ann isn't assigned")
	}
	e.sendReviewer(t, removePath, remove, http.StatusSeeOther)

	// The first form again is a retry, which assigns nobody.
	e.sendReviewer(t, reviewersPath, assign, http.StatusSeeOther)
	if s.assigned[annHandle] || len(s.assigned) != 1 || len(s.keys) != 2 {
		t.Errorf("assigned %v with the keys %v", s.assigned, s.keys)
	}

	// Each row has a retry handle of its own, which doesn't fit another person.
	_, body := e.b.get(t, e.pod, reviewersPath+"?q=")
	ann, zz := reviewerForm(t, body, reviewersPath, annHandle), reviewerForm(t, body, reviewersPath, "zz_private")
	if ann.Get("idempotency_key") == zz.Get("idempotency_key") || ann.Get("context") == zz.Get("context") {
		t.Errorf("two people share a retry handle:\n%s", body)
	}
}

// TestReviewerFormRetry loses the reply to each form in every way, and sends the
// same retry handle again on another pod.
func TestReviewerFormRetry(t *testing.T) {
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
		for path, maybe := range map[string]string{reviewersPath: "may have assigned the reviewer", removePath: "may have removed the reviewer"} {
			t.Run(name+path, func(t *testing.T) {
				e, s := newReviewersEnv(t)
				form := e.openReviewer(t, path)
				s.after = tt.err
				body := e.sendReviewer(t, path, form, tt.status)
				contains(t, body, maybe, "enter the same reviewer&#39;s handle", "and the database still has its record, the retry changes nothing", "the retry can make the change again", `target="_blank" rel="noopener">Open the reviewers page</a>`)
				if signIn := strings.Contains(body, `<a href="/-/login" target="_blank" rel="noopener">Sign in again</a>`); signIn != (tt.status == 401 || tt.status == 403) {
					t.Errorf("sign-in link %v:\n%s", signIn, body)
				}

				s.after = nil
				e.pod = e.pullPod(e.pulls)
				again := wantReviewerForm(t, body, path, form)

				// Somebody makes the opposite change in between.
				s.assigned[annHandle] = path == removePath
				e.sendReviewer(t, path, again, http.StatusSeeOther)
				if len(s.keys) != 1 || s.accepted != 2 || s.assigned[annHandle] != (path == removePath) {
					t.Errorf("%d keys after %d accepted posts, assigned %v", len(s.keys), s.accepted, s.assigned)
				}

				// Another person's handle is refused and the form is lost, for a listed one
				// like for one that doesn't exist or isn't well-formed.
				for _, handle := range []string{"zz_private", "zz_nobody", annHandle[:len(annHandle)-1], "A" + annHandle[1:], annHandle + " ", annHandle + "\x00", ""} {
					again.Set("handle", handle)
					body := e.sendReviewer(t, path, again, http.StatusForbidden)
					contains(t, body, "belongs to another account, repository, pull request, reviewer or action")
					wantReviewersLink(t, body, form)
				}
				if s.accepted != 2 {
					t.Error("another handle passed the checks")
				}
			})
		}
	}
}

// TestReviewerFormRetryStaleToken loses the reply to a change, and sends the retry
// handle again on another pod once the form token is stale. The first attempt
// there is refused, and the second one gets the first result.
func TestReviewerFormRetryStaleToken(t *testing.T) {
	signIn := func(t *testing.T, e *formEnv) { t.Helper(); e.signIn(t, e.b) }
	newKey := func(_ *testing.T, e *formEnv) { e.auth.CSRFKey = [32]byte{9} }
	for name, changes := range map[string][]func(*testing.T, *formEnv){
		"new sign-in":             {signIn},
		"new key":                 {newKey},
		"new sign-in and new key": {signIn, newKey},
	} {
		for _, path := range []string{reviewersPath, removePath} {
			t.Run(name+path, func(t *testing.T) {
				e, s := newReviewersEnv(t)
				assign := path == reviewersPath
				s.assigned[annHandle] = !assign
				form := e.openReviewer(t, path)
				s.after = errors.New("reply lost")
				lost := wantReviewerForm(t, e.sendReviewer(t, path, form, http.StatusServiceUnavailable), path, form)
				if len(s.keys) != 1 || s.accepted != 1 || s.assigned[annHandle] != assign {
					t.Fatalf("%d keys after %d accepted posts, assigned %v", len(s.keys), s.accepted, s.assigned)
				}

				s.after = nil
				for _, change := range changes {
					change(t, e)
				}
				e.pod = e.pullPod(e.pulls)

				// Somebody makes the opposite change in between.
				s.assigned[annHandle] = !assign
				fresh := wantReviewerForm(t, e.sendReviewer(t, path, lost, http.StatusForbidden), path, form)
				if fresh.Get("csrf") == lost.Get("csrf") || s.accepted != 1 {
					t.Error("the stale token was repeated or accepted")
				}
				e.sendReviewer(t, path, fresh, http.StatusSeeOther)
				if len(s.keys) != 1 || s.accepted != 2 || s.assigned[annHandle] == assign {
					t.Errorf("%d keys after %d accepted posts, assigned %v", len(s.keys), s.accepted, s.assigned)
				}
			})
		}
	}
}

// TestReviewerFormStaleToken sends a form whose token is stale, as after a
// restore. It changes nothing, and the page has a new token and asks again.
func TestReviewerFormStaleToken(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *formEnv){
		"new sign-in": func(t *testing.T, e *formEnv) { t.Helper(); e.signIn(t, e.b) },
		"new key": func(_ *testing.T, e *formEnv) {
			e.auth.CSRFKey = [32]byte{9}
			e.pod = e.pullPod(e.pulls)
		},
	} {
		for _, path := range []string{reviewersPath, removePath} {
			t.Run(name+path, func(t *testing.T) {
				e, s := newReviewersEnv(t)
				form := e.openReviewer(t, path)
				change(t, e)
				body := e.sendReviewer(t, path, form, http.StatusForbidden)
				contains(t, body, "Form out of date", "Look at who is assigned first", "restored from an older backup")
				fresh := wantReviewerForm(t, body, path, form)
				if fresh.Get("csrf") == form.Get("csrf") || len(s.keys) != 0 {
					t.Error("the stale token was repeated or accepted")
				}

				// With a stale token, another handle doesn't get the form back either.
				form.Set("handle", "zz_private")
				wantReviewersLink(t, e.sendReviewer(t, path, form, http.StatusForbidden), form)
				if s.accepted != 0 {
					t.Error("a stale form passed the checks")
				}
				e.sendReviewer(t, path, fresh, http.StatusSeeOther)
				if len(s.keys) != 1 {
					t.Errorf("keys %v, want one", s.keys)
				}
			})
		}
	}
}

// A pending merge can be canceled, so the page asks for the reviewer again, and the
// same key then makes the change. After a merge the refusal is final.
func TestReviewerFormMerging(t *testing.T) {
	merging := fmt.Errorf("%w: %w", webui.ErrMerging, refused(http.StatusConflict))
	merged := fmt.Errorf("%w: %w", webui.ErrMerged, refused(http.StatusConflict))
	for name, end := range map[string]error{"canceled": nil, "merged": merged} {
		for path, nothing := range map[string]string{reviewersPath: "This attempt assigned nobody", removePath: "This attempt removed nobody"} {
			t.Run(name+path, func(t *testing.T) {
				e, s := newReviewersEnv(t)
				assign := path == reviewersPath
				form := e.openReviewer(t, path)
				s.before = merging
				for range 2 {
					body := e.sendReviewer(t, path, form, http.StatusConflict)
					contains(t, body, "Merge pending", nothing)
					if strings.Contains(body, "is closed") {
						t.Errorf("the page calls the pull request closed:\n%s", body)
					}
					form = wantReviewerForm(t, body, path, form)
				}
				s.before = end
				if end == nil {
					e.sendReviewer(t, path, form, http.StatusSeeOther)
					if s.assigned[annHandle] != assign || len(s.keys) != 1 {
						t.Errorf("assigned %v with the keys %v", s.assigned, s.keys)
					}
					return
				}
				body := e.sendReviewer(t, path, form, http.StatusConflict)
				contains(t, body, "Pull request merged", nothing)
				if strings.Contains(body, "is closed") {
					t.Errorf("the page calls the pull request closed:\n%s", body)
				}
				wantReviewersLink(t, body, form)
				if len(s.keys) != 0 {
					t.Errorf("a refused form used the keys %v", s.keys)
				}
			})
		}
	}
}

func TestReviewerFormRefused(t *testing.T) {
	const none, form = 0, 1 // whether the page offers the form again
	set := func(name, value string) func(*formEnv, *reviewerStore, url.Values) {
		return func(_ *formEnv, _ *reviewerStore, f url.Values) { f.Set(name, value) }
	}
	session := func(change func(*formEnv)) func(*formEnv, *reviewerStore, url.Values) {
		return func(e *formEnv, _ *reviewerStore, _ url.Values) { change(e) }
	}
	before := func(err error) func(*formEnv, *reviewerStore, url.Values) {
		return func(_ *formEnv, s *reviewerStore, _ url.Values) { s.before = err }
	}
	for name, tt := range map[string]struct {
		change func(*formEnv, *reviewerStore, url.Values)
		status int
		offer  int
		want   string
	}{
		"other account": {session(func(e *formEnv) {
			e.store.caller = callerAnswer("human", profileSubject, "01JF0000000000000000000009")
		}), 403, none, "belongs to another"},
		"other repository":  {func(_ *formEnv, s *reviewerStore, _ url.Values) { s.repository = testRepository[:25] + "9" }, 403, none, "belongs to another"},
		"other context":     {set("context", strings.Repeat("A", 64)), 403, none, "belongs to another"},
		"malformed key":     {set("idempotency_key", "SECRET"), 400, none, "malformed"},
		"version ID":        {set("version_id", testVersionID), 400, none, "malformed"},
		"no handle":         {func(_ *formEnv, _ *reviewerStore, f url.Values) { f.Del("handle") }, 400, none, "malformed"},
		"two handles":       {func(_ *formEnv, _ *reviewerStore, f url.Values) { f.Add("handle", annHandle) }, 400, none, "malformed"},
		"over 64 KiB":       {set("handle", strings.Repeat("x", 64<<10)), 413, none, "too large"},
		"signed out":        {session(func(e *formEnv) { delete(e.b, sessionCookie) }), 401, form, "Session ended"},
		"session ended":     {session(func(e *formEnv) { e.store.exchangeStatus = 401 }), 401, form, "Session ended"},
		"write denied":      {session(func(e *formEnv) { refuseSession(e, writeDenied) }), 403, form, "Write access needed"},
		"write check fails": {session(func(e *formEnv) { refuseSession(e, callerStatus(503)) }), 503, form, "not confirmed"},
		"no ReadSelf":       {session(func(e *formEnv) { e.store.caller = callerStatus(403) }), 403, form, "Write access needed"},
		"forge secret":      {session(func(e *formEnv) { e.store.exchangeStatus = 403 }), 503, form, "not confirmed"},
		"closed or used":    {before(refused(409)), 409, none, "the pull request is closed, or the key"},
		"not assignable":    {before(refused(422)), 422, form, "the forge doesn&#39;t say why"},
	} {
		for _, path := range []string{reviewersPath, removePath} {
			t.Run(name+path, func(t *testing.T) {
				e, s := newReviewersEnv(t)
				f := e.openReviewer(t, path)
				tt.change(e, s, f)
				body := e.sendReviewer(t, path, f, tt.status)
				contains(t, body, tt.want)
				if tt.offer == form {
					wantReviewerForm(t, body, path, f)
				} else {
					wantReviewersLink(t, body, f)
				}
				if s.accepted != 0 {
					t.Error("a refused form passed the checks")
				}
			})
		}
	}

	// A form for one action or pull request doesn't fit another.
	e, s := newReviewersEnv(t)
	assign, remove := e.openReviewer(t, reviewersPath), e.openReviewer(t, removePath)
	wantReviewersLink(t, e.sendReviewer(t, removePath, assign, http.StatusForbidden), assign)
	wantReviewersLink(t, e.sendReviewer(t, reviewersPath, remove, http.StatusForbidden), remove)
	const other = "/acme/secret/pulls/01JP0000000000000000000009/reviewers"
	w, body := e.b.do(t, e.pod, listingRequest(t, other, assign))
	e.check(t, w, body, http.StatusForbidden)
	if href(t, body, "Open the reviewers page") != other || strings.Contains(body, assign.Get("idempotency_key")) {
		t.Errorf("want a link to the other pull request's reviewers and no form:\n%s", body)
	}
	if s.accepted != 0 {
		t.Error("a form for something else passed the checks")
	}
}

// A form from another site, or for a path that can't name a pull request, asks
// storage nothing and gets no form.
func TestReviewerFormOriginAndPath(t *testing.T) {
	e, s := newReviewersEnv(t)
	forms := map[string]url.Values{"": e.openReviewer(t, reviewersPath), "/remove": e.openReviewer(t, removePath)}
	calls := len(e.store.calls)
	for route, form := range forms {
		for name, headers := range map[string]map[string]string{
			"other site": {"Origin": "https://evil.example.com", "Sec-Fetch-Site": "cross-site"},
			"sibling":    {"Origin": "null", "Sec-Fetch-Site": "same-site"},
			"nothing":    {},
		} {
			r := listingRequest(t, reviewersPath+route, form)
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
		for _, pull := range []string{"/api/secret/pulls/" + pullID, "/acme/secret.git/pulls/" + pullID, "/acme/secret/pulls/x"} {
			w, body := e.b.do(t, e.pod, listingRequest(t, pull+"/reviewers"+route, form))
			e.check(t, w, body, http.StatusNotFound)
			if strings.Contains(body, "idempotency_key") {
				t.Errorf("%s: the page has a form:\n%s", pull, body)
			}
		}
	}
	if len(e.store.calls) != calls || s.accepted != 0 {
		t.Error("a refused request reached storage or changed a reviewer")
	}
}
