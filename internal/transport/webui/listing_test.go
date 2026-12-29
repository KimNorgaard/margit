package webui_test

import (
	"context"
	"errors"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/transport/webui"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	listingPath  = "/acme/secret/reviewers"
	withdrawPath = listingPath + "/withdraw"
	noticeText   = "Writers can still see your assignments after the listing ends or you withdraw it."
)

// listingStore is behind the forms of the listing page. It makes the checks of
// the real one in the same order, with the visitor's client.
type listingStore struct {
	repository string            // the ID that storage names
	keys       map[string]string // the operation of each used idempotency key
	listed     bool

	// accepted counts the posts that passed every check, including retries.
	accepted int

	// after is returned once the change is made.
	after error
}

func (s *listingStore) change(operation string, listed bool) func(context.Context, *client.Client, webui.ListingPost) error {
	return func(ctx context.Context, c *client.Client, p webui.ListingPost) error {
		if p.Org != "acme" || p.Repo != "secret" {
			return refused(http.StatusNotFound)
		}
		if err := checkForm(ctx, c, s.repository, p.Confirm, p.WriteAccess); err != nil {
			return err
		}
		s.accepted++
		switch s.keys[p.IdempotencyKey] {
		case "":
			s.keys[p.IdempotencyKey], s.listed = operation, listed
		case operation: // A retry changes nothing.
		default:
			return refused(http.StatusConflict)
		}
		return s.after
	}
}

type listingEnv struct {
	*formEnv
	listings *listingStore
}

// newListingEnv returns a signed-in browser of a person with write access, who
// isn't listed.
func newListingEnv(t *testing.T) *listingEnv {
	t.Helper()
	e := &listingEnv{newFormEnv(t), &listingStore{repository: testRepository, keys: map[string]string{}}}
	for i := range e.store.private.repos {
		e.store.private.repos[i].Id = testRepository
	}
	e.auth.ListReviewer = e.listings.change("list", true)
	e.auth.WithdrawReviewer = e.listings.change("withdraw", false)
	e.pod = e.pullPod(e.pulls)
	return e
}

// listingForm returns the fields of the page's form that posts to path, or nil
// if it has none. The form to opt in must come with the notice.
func listingForm(t *testing.T, body, path string) url.Values {
	t.Helper()
	_, form, ok := strings.Cut(body, ` action="`+path+`" method="post">`)
	if !ok {
		return nil
	}
	if path == listingPath {
		contains(t, body, noticeText, "find your handle and assign you", "ends after 30 days")
	}
	form, _, _ = strings.Cut(form, "</form>")
	contains(t, form, `<button type="submit"`)
	fields := url.Values{}
	for _, m := range formField.FindAllStringSubmatch(form, -1) {
		fields.Add(m[1], html.UnescapeString(m[2]))
	}
	if len(fields) != 3 || strings.Count(form, "<input") != 3 || !fields.Has("csrf") {
		t.Fatalf("hidden fields %v, want the form token, the key and the context", fields)
	}
	return fields
}

func (e *listingEnv) openForm(t *testing.T, path string) url.Values {
	t.Helper()
	w, body := e.b.get(t, e.pod, listingPath)
	e.check(t, w, body, http.StatusOK)
	form := listingForm(t, body, path)
	if form == nil {
		t.Fatalf("no form for %s in:\n%s", path, body)
	}
	return form
}

func listingRequest(t *testing.T, path string, form url.Values) *http.Request {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "null")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	return r
}

func (e *listingEnv) post(t *testing.T, path string, form url.Values, status int) string {
	t.Helper()
	w, body := e.b.do(t, e.pod, listingRequest(t, path, form))
	e.check(t, w, body, status)
	if got := w.Header().Get("Location"); status == http.StatusSeeOther && got != listingPath {
		t.Errorf("Location %q, want %q", got, listingPath)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control %q", w.Header().Get("Cache-Control"))
	}
	return body
}

// wantForm checks that body offers the form for path with the handle of form.
func wantForm(t *testing.T, body, path string, form url.Values) url.Values {
	t.Helper()
	got := listingForm(t, body, path)
	if got == nil || got.Get("idempotency_key") != form.Get("idempotency_key") || got.Get("context") != form.Get("context") {
		t.Fatalf("got the form %v, want the handle of %v, in:\n%s", got, form, body)
	}
	return got
}

// wantListingLink checks that body has a link to the listing page and neither a
// form for a listing nor the handle of form.
func wantListingLink(t *testing.T, body string, form url.Values) {
	t.Helper()
	if href(t, body, "Open the reviewer listing") != listingPath || listingForm(t, body, listingPath) != nil || listingForm(t, body, withdrawPath) != nil ||
		strings.Contains(body, form.Get("idempotency_key")) || strings.Contains(body, form.Get("context")) {
		t.Errorf("want a link to the listing page and no handle:\n%s", body)
	}
}

func TestListingPage(t *testing.T) {
	e := newListingEnv(t)
	_, body := e.b.get(t, e.pod, "/acme/secret/pulls")
	if got := href(t, body, "Reviewer listing"); got != listingPath {
		t.Errorf("link %q, want %q", got, listingPath)
	}

	_, before := e.b.get(t, e.pod, listingPath)
	list, withdraw := listingForm(t, before, listingPath), listingForm(t, before, withdrawPath)
	if list == nil || withdraw == nil || list.Get("idempotency_key") == withdraw.Get("idempotency_key") {
		t.Fatalf("want two forms with keys of their own:\n%s", before)
	}
	contains(t, before, "can't show whether you are listed")

	// The page is the same for a listed person, but for the handles.
	e.post(t, listingPath, list, http.StatusSeeOther)
	_, after := e.b.get(t, e.pod, listingPath)
	hide := func(body string) string { return formField.ReplaceAllString(body, "") }
	if !e.listings.listed || hide(before) != hide(after) {
		t.Errorf("listed %v, and the page changed:\n%s", e.listings.listed, after)
	}

	e.post(t, withdrawPath, withdraw, http.StatusSeeOther)
	if e.listings.listed {
		t.Error("still listed after withdrawing")
	}

	// The first form again is a retry, which restores nothing.
	e.post(t, listingPath, list, http.StatusSeeOther)
	if e.listings.listed {
		t.Error("a retry restored a withdrawn listing")
	}
}

func TestListingPageRefused(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*listingEnv)
		status int
	}{
		"anonymous":        {func(e *listingEnv) { delete(e.b, sessionCookie) }, 401},
		"session ended":    {func(e *listingEnv) { e.store.exchangeStatus = 401 }, 401},
		"reader":           {func(e *listingEnv) { e.store.writeAccess = writeDenied }, 403},
		"no account":       {func(e *listingEnv) { e.store.caller = callerAnswer("human", profileSubject, nil) }, 403},
		"service account":  {func(e *listingEnv) { e.store.caller = callerAnswer("service", "serviceaccount:ci", nil) }, 403},
		"no ReadSelf":      {func(e *listingEnv) { e.store.caller = callerStatus(403) }, 403},
		"repository 500":   {func(e *listingEnv) { e.store.private.status = 500 }, 503},
		"repository 503":   {func(e *listingEnv) { e.store.private.status = 503 }, 503},
		"repository 429":   {func(e *listingEnv) { e.store.private.status = 429 }, 503},
		"repository 401":   {func(e *listingEnv) { e.store.private.status = 401 }, 401},
		"repository 403":   {func(e *listingEnv) { e.store.private.status = 403 }, 404},
		"caller fails":     {func(e *listingEnv) { e.store.caller = callerStatus(500) }, 503},
		"write fails":      {func(e *listingEnv) { e.store.writeAccess = callerStatus(503) }, 503},
		"older storage":    {func(e *listingEnv) { e.store.writeAccess = callerStatus(404) }, 503},
		"forge secret":     {func(e *listingEnv) { e.store.writeAccess = callerStatus(403) }, 503},
		"two repositories": {func(e *listingEnv) { e.store.private.repos[0].Id, e.store.private.repos[2].Id = "01J", "01J" }, 503},
	} {
		t.Run(name, func(t *testing.T) {
			e := newListingEnv(t)
			tt.change(e)
			w, body := e.b.get(t, e.pod, listingPath)
			e.check(t, w, body, tt.status)
			if listingForm(t, body, listingPath) != nil || listingForm(t, body, withdrawPath) != nil || strings.Contains(body, "idempotency_key") {
				t.Errorf("the page has a form:\n%s", body)
			}
		})
	}

	// A repository that the visitor can't read looks like a missing one, and
	// storage isn't asked for write access.
	e := newListingEnv(t)
	calls := len(e.store.calls)
	w, body := e.b.get(t, e.pod, "/acme/missing/reviewers")
	e.check(t, w, body, http.StatusNotFound)
	for _, path := range e.store.calls[calls:] {
		if path == "/-/sessions/write-access" {
			t.Error("write access was checked for a missing repository")
		}
	}
}

// TestListingPageDeadline lets each storage call of the page hang.
func TestListingPageDeadline(t *testing.T) {
	for step, path := range map[string]string{
		"read repository":    "/-/api/v1/repos/acme/secret",
		"read caller":        "/-/api/v1/caller",
		"check write access": "/-/sessions/write-access",
	} {
		t.Run(step, func(t *testing.T) {
			e := newListingEnv(t)
			synctest.Test(t, func(t *testing.T) {
				const storageURL = "https://git.example.com"
				hc := &http.Client{Transport: slowTransport{e.store, map[string]time.Duration{path: time.Hour}}}
				e.api = client.New(storageURL, nil, hc)
				e.auth.Sessions = client.NewSessions(storageURL, forgeSecret, hc)
				w, body := e.b.get(t, e.pullPod(e.pulls), listingPath)
				e.check(t, w, body, http.StatusServiceUnavailable)
				contains(t, e.logs.String(), step+": status 0, timeout true")
				if strings.Contains(e.logs.String(), storageURL) {
					t.Errorf("the log quotes the client's error:\n%s", e.logs.String())
				}
			})
		})
	}
}

// TestListingRetry loses the reply to each form in every way, and sends the same
// handle again.
func TestListingRetry(t *testing.T) {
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
		for path, maybe := range map[string]string{
			listingPath:  "may have listed you or renewed your listing",
			withdrawPath: "may have withdrawn your listing",
		} {
			t.Run(name+path, func(t *testing.T) {
				e := newListingEnv(t)
				form := e.openForm(t, path)
				e.listings.after = tt.err
				body := e.post(t, path, form, tt.status)
				contains(t, body, maybe)
				if signIn := strings.Contains(body, `<a href="/-/login" target="_blank" rel="noopener">Sign in again</a>`); signIn != (tt.status == 401 || tt.status == 403) {
					t.Errorf("sign-in link %v:\n%s", signIn, body)
				}
				e.listings.after = nil
				e.pod = e.pullPod(e.pulls) // another pod
				e.post(t, path, wantForm(t, body, path, form), http.StatusSeeOther)
				if len(e.listings.keys) != 1 || e.listings.accepted != 2 {
					t.Errorf("%d keys after %d accepted posts, want 1 after 2", len(e.listings.keys), e.listings.accepted)
				}
			})
		}
	}
}

// TestListingRetryAfterNewDecision loses the reply to a form, makes the opposite
// decision with a new form and then sends the first one again. The retry changes
// nothing, so the page that offers it must not promise the first result.
func TestListingRetryAfterNewDecision(t *testing.T) {
	for path, tt := range map[string]struct {
		opposite, warning string
		listed            bool // after the opposite decision
	}{
		listingPath:  {withdrawPath, "undo a later withdrawal", false},
		withdrawPath: {listingPath, "withdraw a listing that you made later", true},
	} {
		t.Run(path, func(t *testing.T) {
			e := newListingEnv(t)
			e.listings.listed = path == withdrawPath
			form := e.openForm(t, path)
			e.listings.after = errors.New("reply lost")
			body := e.post(t, path, form, http.StatusServiceUnavailable)
			contains(t, body, "repeats the same request", tt.warning)
			if strings.Contains(body, "To make sure") {
				t.Errorf("the page promises the result of a retry:\n%s", body)
			}
			if got := href(t, body, "Open the reviewer listing"); got != listingPath {
				t.Errorf("link %q, want %q", got, listingPath)
			}

			e.listings.after = nil
			e.post(t, tt.opposite, e.openForm(t, tt.opposite), http.StatusSeeOther)
			e.post(t, path, wantForm(t, body, path, form), http.StatusSeeOther)
			if e.listings.listed != tt.listed {
				t.Error("the retry undid the newer decision")
			}

			// The linked page has a form for a new decision.
			e.post(t, path, e.openForm(t, path), http.StatusSeeOther)
			if e.listings.listed == tt.listed {
				t.Error("a new form changed nothing")
			}
		})
	}
}

// TestListingStaleToken sends forms whose token is stale, as after a restore. A
// form to opt in never comes back, also when storage can't say who the visitor
// is. A withdrawal comes back with a new token.
func TestListingStaleToken(t *testing.T) {
	changes := map[string]func(*testing.T, *listingEnv){
		"new sign-in": func(t *testing.T, e *listingEnv) { t.Helper(); e.signIn(t, e.b) },
		"new key": func(_ *testing.T, e *listingEnv) {
			e.auth.CSRFKey = [32]byte{9}
			e.pod = e.pullPod(e.pulls)
		},
	}
	outages := map[string]func(*sessionStore){
		"storage works":       func(*sessionStore) {},
		"caller fails":        func(s *sessionStore) { s.caller = callerStatus(500) },
		"exchange fails":      func(s *sessionStore) { s.exchangeStatus = 503 },
		"session ended":       func(s *sessionStore) { s.exchangeStatus = 401 },
		"write access denied": func(s *sessionStore) { s.writeAccess = writeDenied },
		"another account": func(s *sessionStore) {
			s.caller = callerAnswer("human", profileSubject, "01JF0000000000000000000009")
		},
	}
	for name, change := range changes {
		for outage, fail := range outages {
			t.Run("list/"+name+"/"+outage, func(t *testing.T) {
				e := newListingEnv(t)
				form := e.openForm(t, listingPath)
				change(t, e)
				fail(e.store)
				body := e.post(t, listingPath, form, http.StatusForbidden)
				contains(t, body, "Form out of date", "An earlier attempt may have worked")
				wantListingLink(t, body, form)
				if strings.Contains(body, "<form") || strings.Contains(body, `name="csrf"`) {
					t.Errorf("the page has a form, such as the one to sign out, or a form token:\n%s", body)
				}
				if e.listings.accepted != 0 {
					t.Error("a stale form passed the checks")
				}
			})
		}
		t.Run("withdraw/"+name, func(t *testing.T) {
			e := newListingEnv(t)
			form := e.openForm(t, withdrawPath)
			e.listings.listed = true
			change(t, e)
			fresh := wantForm(t, e.post(t, withdrawPath, form, http.StatusForbidden), withdrawPath, form)
			if fresh.Get("csrf") == form.Get("csrf") || !e.listings.listed {
				t.Error("the stale token was repeated or accepted")
			}
			e.post(t, withdrawPath, fresh, http.StatusSeeOther)
			if e.listings.listed {
				t.Error("still listed")
			}
		})
	}

	t.Run("signed out", func(t *testing.T) {
		e := newListingEnv(t)
		list, withdraw := e.openForm(t, listingPath), e.openForm(t, withdrawPath)
		delete(e.b, sessionCookie)
		wantListingLink(t, e.post(t, listingPath, list, http.StatusUnauthorized), list)
		wantForm(t, e.post(t, withdrawPath, withdraw, http.StatusUnauthorized), withdrawPath, withdraw)
	})
}

// TestListingRetryStaleToken loses the reply to a form and sends it again on
// another pod with a stale token, after the opposite decision. A withdrawal comes
// back with a new token, and its retry leaves the newer listing alone. A form to
// opt in never comes back, also when the account lookup fails, and only the form
// of the linked page lists the visitor again.
func TestListingRetryStaleToken(t *testing.T) {
	signIn := func(t *testing.T, e *listingEnv) { t.Helper(); e.signIn(t, e.b) }
	newKey := func(_ *testing.T, e *listingEnv) { e.auth.CSRFKey = [32]byte{9} }
	for name, changes := range map[string][]func(*testing.T, *listingEnv){
		"new sign-in":             {signIn},
		"new key":                 {newKey},
		"new sign-in and new key": {signIn, newKey},
	} {
		t.Run("withdraw/"+name, func(t *testing.T) {
			e := newListingEnv(t)
			e.listings.listed = true
			form := e.openForm(t, withdrawPath)
			e.listings.after = errors.New("reply lost")
			lost := wantForm(t, e.post(t, withdrawPath, form, http.StatusServiceUnavailable), withdrawPath, form)
			if e.listings.listed || e.listings.accepted != 1 {
				t.Fatalf("listed %v after %d accepted posts, want a withdrawal after 1", e.listings.listed, e.listings.accepted)
			}

			e.listings.after = nil
			for _, change := range changes {
				change(t, e)
			}
			e.pod = e.pullPod(e.pulls) // another pod
			e.post(t, listingPath, e.openForm(t, listingPath), http.StatusSeeOther)

			fresh := wantForm(t, e.post(t, withdrawPath, lost, http.StatusForbidden), withdrawPath, form)
			if fresh.Get("csrf") == lost.Get("csrf") || e.listings.accepted != 2 {
				t.Error("the stale token was repeated or accepted")
			}
			e.post(t, withdrawPath, fresh, http.StatusSeeOther)
			if !e.listings.listed || len(e.listings.keys) != 2 || e.listings.accepted != 3 {
				t.Errorf("listed %v, %d keys after %d accepted posts, want the new listing and 2 keys after 3",
					e.listings.listed, len(e.listings.keys), e.listings.accepted)
			}
		})
		for lookup, caller := range map[string]http.HandlerFunc{
			"account lookup works": nil,
			"account lookup fails": callerStatus(http.StatusInternalServerError),
		} {
			t.Run("list/"+name+"/"+lookup, func(t *testing.T) {
				e := newListingEnv(t)
				form := e.openForm(t, listingPath)
				e.listings.after = errors.New("reply lost")
				lost := wantForm(t, e.post(t, listingPath, form, http.StatusServiceUnavailable), listingPath, form)
				if !e.listings.listed || e.listings.accepted != 1 {
					t.Fatalf("listed %v after %d accepted posts, want a listing after 1", e.listings.listed, e.listings.accepted)
				}

				e.listings.after = nil
				for _, change := range changes {
					change(t, e)
				}
				e.pod = e.pullPod(e.pulls) // another pod
				e.post(t, withdrawPath, e.openForm(t, withdrawPath), http.StatusSeeOther)

				works := e.store.caller
				if caller != nil {
					e.store.caller = caller
				}
				body := e.post(t, listingPath, lost, http.StatusForbidden)
				contains(t, body, "Form out of date", "An earlier attempt may have worked")
				wantListingLink(t, body, form)
				if strings.Contains(body, "<form") || strings.Contains(body, `name="csrf"`) {
					t.Errorf("the page has a form or a form token:\n%s", body)
				}
				if e.listings.listed || len(e.listings.keys) != 2 || e.listings.accepted != 2 {
					t.Errorf("listed %v, %d keys after %d accepted posts, want no listing and 2 keys after 2",
						e.listings.listed, len(e.listings.keys), e.listings.accepted)
				}

				e.store.caller = works
				e.post(t, listingPath, e.openForm(t, listingPath), http.StatusSeeOther)
				if !e.listings.listed || len(e.listings.keys) != 3 {
					t.Errorf("listed %v with %d keys, want a new listing with a third key", e.listings.listed, len(e.listings.keys))
				}
			})
		}
	}
}

func TestListingFormRefused(t *testing.T) {
	const none, handle = 0, 1 // whether the page offers the form again
	set := func(name, value string) func(*listingEnv, url.Values) {
		return func(_ *listingEnv, f url.Values) { f.Set(name, value) }
	}
	store := func(change func(*sessionStore)) func(*listingEnv, url.Values) {
		return func(e *listingEnv, _ url.Values) { change(e.store) }
	}
	for name, tt := range map[string]struct {
		change func(*listingEnv, url.Values)
		status int
		offer  int
	}{
		"other account": {store(func(s *sessionStore) {
			s.caller = callerAnswer("human", profileSubject, "01JF0000000000000000000009")
		}), 403, none},
		"other repository":  {func(e *listingEnv, _ url.Values) { e.listings.repository = testRepository[:25] + "9" }, 403, none},
		"other context":     {set("context", strings.Repeat("A", 64)), 403, none},
		"malformed key":     {set("idempotency_key", "SECRET"), 400, none},
		"version ID":        {set("version_id", testVersionID), 400, none},
		"unknown field":     {set("SECRET", "SECRET"), 400, none},
		"repeated field":    {func(_ *listingEnv, f url.Values) { f.Add("context", f.Get("context")) }, 400, none},
		"over 64 KiB":       {set("SECRET", strings.Repeat("x", 64<<10)), 413, none},
		"write denied":      {store(func(s *sessionStore) { s.writeAccess = writeDenied }), 403, handle},
		"write check fails": {store(func(s *sessionStore) { s.writeAccess = callerStatus(503) }), 503, handle},
		"no ReadSelf":       {store(func(s *sessionStore) { s.caller = callerStatus(403) }), 403, handle},
		"forge secret":      {store(func(s *sessionStore) { s.exchangeStatus = 403 }), 503, handle},
		"session ended":     {store(func(s *sessionStore) { s.exchangeStatus = 401 }), 401, handle},
	} {
		for _, path := range []string{listingPath, withdrawPath} {
			t.Run(name+path, func(t *testing.T) {
				e := newListingEnv(t)
				form := e.openForm(t, path)
				tt.change(e, form)
				body := e.post(t, path, form, tt.status)
				if tt.offer == handle {
					wantForm(t, body, path, form)
				} else {
					wantListingLink(t, body, form)
				}
				if e.listings.accepted != 0 {
					t.Error("a refused form passed the checks")
				}
			})
		}
	}

	t.Run("other action", func(t *testing.T) {
		e := newListingEnv(t)
		list, withdraw := e.openForm(t, listingPath), e.openForm(t, withdrawPath)
		wantListingLink(t, e.post(t, withdrawPath, list, http.StatusForbidden), list)
		wantListingLink(t, e.post(t, listingPath, withdraw, http.StatusForbidden), withdraw)
	})
	t.Run("used key", func(t *testing.T) {
		e := newListingEnv(t)
		form := e.openForm(t, listingPath)
		e.listings.keys[form.Get("idempotency_key")] = "comment"
		body := e.post(t, listingPath, form, http.StatusConflict)
		contains(t, body, "already used for another request")
		wantListingLink(t, body, form)
	})
	t.Run("no profile", func(t *testing.T) {
		e := newListingEnv(t)
		e.listings.after = refused(http.StatusUnprocessableEntity)
		contains(t, e.post(t, listingPath, e.openForm(t, listingPath), http.StatusUnprocessableEntity), "Only a person with a profile can be listed")
	})
}

// A form from another site, or for a path that can't name a repository, asks
// storage nothing and gets no form.
func TestListingOriginAndPath(t *testing.T) {
	e := newListingEnv(t)
	forms := map[string]url.Values{"": e.openForm(t, listingPath), "/withdraw": e.openForm(t, withdrawPath)}
	calls := len(e.store.calls)
	for route, form := range forms {
		for name, headers := range map[string]map[string]string{
			"other site": {"Origin": "https://evil.example.com", "Sec-Fetch-Site": "cross-site"},
			"sibling":    {"Origin": "null", "Sec-Fetch-Site": "same-site"},
			"null alone": {"Origin": "null"},
			"nothing":    {},
		} {
			r := listingRequest(t, listingPath+route, form)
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
		for _, repo := range []string{"/api/secret", "/acme/a%2Fb", "/acme/Secret", "/acme/secret.git"} {
			w, body := e.b.do(t, e.pod, listingRequest(t, repo+"/reviewers"+route, form))
			e.check(t, w, body, http.StatusNotFound)
			if strings.Contains(body, "idempotency_key") {
				t.Errorf("%s: the page has a form:\n%s", repo, body)
			}
		}
	}
	if len(e.store.calls) != calls || e.listings.accepted != 0 {
		t.Error("a refused request reached storage or changed the listing")
	}
}

// Without the flag there is no page, no link and no route.
func TestListingHidden(t *testing.T) {
	e := newListingEnv(t)
	form := e.openForm(t, listingPath)
	e.auth.ListReviewer, e.auth.WithdrawReviewer = nil, nil
	e.pod = e.pullPod(e.pulls)
	if w, _ := e.b.get(t, e.pod, listingPath); w.Code != http.StatusNotFound {
		t.Errorf("page: status %d, want 404", w.Code)
	}
	if _, body := e.b.get(t, e.pod, "/acme/secret/pulls"); strings.Contains(body, listingPath) {
		t.Errorf("a link with the flag off:\n%s", body)
	}
	if w, _ := e.b.do(t, e.pod, listingRequest(t, listingPath, form)); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("post: status %d, want 405", w.Code)
	}
}
