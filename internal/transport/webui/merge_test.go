package webui_test

import (
	"context"
	"crypto/sha512"
	"encoding/base64"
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

const mergePath = secretPull + "/merge"

// mergeStore is behind the merge form. It makes the checks of the real one in the same
// order, with the visitor's client.
type mergeStore struct {
	repository string // the ID that storage names

	reserved []webui.MergePost // without retries

	// before is returned after the checks, and after once the merge is reserved.
	before, after error
}

func (s *mergeStore) merge(ctx context.Context, c *client.Client, p webui.MergePost) error {
	if err := checkForm(ctx, c, s.repository, p.Confirm, p.WriteAccess); err != nil {
		return err
	}
	if s.before != nil {
		return s.before
	}
	switch {
	case len(s.reserved) == 0:
		s.reserved = append(s.reserved, p)
	case s.reserved[0].IdempotencyKey != p.IdempotencyKey:
		return fmt.Errorf("%w: %w", webui.ErrMerging, refused(http.StatusConflict))
	}
	return s.after
}

type mergeEnv struct {
	*formEnv
	merges *mergeStore
}

func newMergeEnv(t *testing.T) *mergeEnv {
	t.Helper()
	e := &mergeEnv{newFormEnv(t), &mergeStore{repository: testRepository}}
	e.auth.MergePull = e.merges.merge
	e.pod = e.pullPod(e.pulls)
	return e
}

// form returns a merge form for the visitor. No page offers the first one yet, so its
// token comes from another form of the same session.
func (e *mergeEnv) form(t *testing.T, key byte) url.Values {
	t.Helper()
	k := base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat(string(rune(key)), 32)))
	sum := sha512.Sum384([]byte(strings.Join([]string{k, profileAccount, testRepository, "merge", pullID, testVersionID}, "\x00")))
	return url.Values{
		"csrf": {e.openClose(t).Get("csrf")}, "idempotency_key": {k}, "version_id": {testVersionID},
		"context": {base64.RawURLEncoding.EncodeToString(sum[:])},
	}
}

func mergeRequest(t *testing.T, form url.Values) *http.Request {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, mergePath, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "null")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	return r
}

// sendMerge posts form and makes the checks of send. No answer may lead to storage or
// change the policy that keeps a form on the forge.
func (e *mergeEnv) sendMerge(t *testing.T, form url.Values, status int) string {
	t.Helper()
	w, body := e.b.do(t, e.pod, mergeRequest(t, form))
	e.check(t, w, body, status)
	want := ""
	if status == http.StatusSeeOther {
		want = secretPull
	}
	if got := w.Header().Values("Location"); strings.Join(got, " ") != want {
		t.Errorf("Location %q, want %q", got, want)
	}
	for name, want := range map[string]string{
		"Content-Security-Policy": "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'",
		"Cache-Control":           "no-store",
		"Referrer-Policy":         "no-referrer",
	} {
		if got := w.Header().Get(name); got != want {
			t.Errorf("%s %q, want %q", name, got, want)
		}
	}
	return body
}

// readMergeForm returns the fields of the page's merge form, or nil if it has none.
func readMergeForm(t *testing.T, body string) url.Values {
	t.Helper()
	_, form, ok := strings.Cut(body, `<form class="merge" action="`+mergePath+`" method="post">`)
	if !ok {
		if strings.Contains(body, mergePath) || strings.Contains(body, "Reserve merge") {
			t.Fatalf("a part of a merge form in:\n%s", body)
		}
		return nil
	}
	form, _, _ = strings.Cut(form, "</form>")
	fields := url.Values{}
	for _, m := range formField.FindAllStringSubmatch(form, -1) {
		fields.Add(m[1], html.UnescapeString(m[2]))
	}
	if len(fields) != 4 || strings.Count(form, "<input") != 4 {
		t.Fatalf("hidden fields %v, want four", fields)
	}
	return fields
}

func wantMergeHandle(t *testing.T, body string, form url.Values) url.Values {
	t.Helper()
	got := readMergeForm(t, body)
	for _, name := range []string{"idempotency_key", "version_id", "context"} {
		if got.Get(name) != form.Get(name) {
			t.Errorf("%s %q, want %q", name, got.Get(name), form.Get(name))
		}
	}
	return got
}

// wantNoMergeHandle checks that body has no form but a link to the pull request.
func wantNoMergeHandle(t *testing.T, body string, form url.Values) {
	t.Helper()
	if readMergeForm(t, body) != nil || href(t, body, "Show the current version") != secretPull ||
		strings.Contains(body, form.Get("idempotency_key")) || strings.Contains(body, form.Get("context")) {
		t.Errorf("want a link to the pull request and no handle:\n%s", body)
	}
}

func TestMerge(t *testing.T) {
	e := newMergeEnv(t)
	form := e.form(t, 1)
	for range 2 {
		e.sendMerge(t, form, http.StatusSeeOther)
	}
	if len(e.merges.reserved) != 1 {
		t.Fatalf("%d reservations, want one", len(e.merges.reserved))
	}
	got := e.merges.reserved[0]
	if got.Org != "acme" || got.Repo != "secret" || got.PullRequestID != pullID ||
		got.VersionID != testVersionID || got.IdempotencyKey != form.Get("idempotency_key") {
		t.Errorf("reserved %+v", got)
	}

	// The page has no control for it yet.
	if _, body := e.b.get(t, e.pod, secretPull); readMergeForm(t, body) != nil {
		t.Errorf("a merge form in:\n%s", body)
	}
}

// Another pending merge can be canceled, so the page keeps the form. Any other conflict
// is final, and so is a version that can't be merged.
func TestMergeConflict(t *testing.T) {
	e := newMergeEnv(t)
	first, second := e.form(t, 1), e.form(t, 2)
	e.sendMerge(t, first, http.StatusSeeOther)
	body := e.sendMerge(t, second, http.StatusConflict)
	contains(t, body, "Merge pending", "reserved no merge")
	if strings.Contains(body, "Show the current version") {
		t.Errorf("the page treats a pending merge as final:\n%s", body)
	}
	second = wantMergeHandle(t, body, second)
	e.merges.reserved = nil
	e.sendMerge(t, second, http.StatusSeeOther)

	for _, status := range []int{http.StatusConflict, http.StatusUnprocessableEntity} {
		e.merges.before = refused(status)
		wantNoMergeHandle(t, e.sendMerge(t, second, status), second)
	}
}

// TestMergeRetry loses the reply to a reservation in every way, and sends the same
// handle again.
func TestMergeRetry(t *testing.T) {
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
			e := newMergeEnv(t)
			form := e.form(t, 1)
			e.merges.after = tt.err
			body := e.sendMerge(t, form, tt.status)
			contains(t, body, "may be reserved")
			if signIn := strings.Contains(body, `<a href="/-/login" target="_blank" rel="noopener">Sign in again</a>`); signIn != (tt.status == 401 || tt.status == 403) {
				t.Errorf("sign-in link %v:\n%s", signIn, body)
			}
			e.merges.after = nil
			e.sendMerge(t, wantMergeHandle(t, body, form), http.StatusSeeOther)
			if len(e.merges.reserved) != 1 {
				t.Errorf("%d reservations, want one", len(e.merges.reserved))
			}
		})
	}
}

// A form from before a new sign-in or a new CSRF key, as after a restore, reserves
// nothing until the visitor sends it again with a new token.
func TestMergeStaleToken(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *mergeEnv){
		"new sign-in": func(t *testing.T, e *mergeEnv) { t.Helper(); e.signIn(t, e.b) },
		"new key":     func(_ *testing.T, e *mergeEnv) { e.auth.CSRFKey = [32]byte{9} },
	} {
		t.Run(name, func(t *testing.T) {
			e := newMergeEnv(t)
			form := e.form(t, 1)
			change(t, e)
			e.pod = e.pullPod(newPullStore())
			body := e.sendMerge(t, form, http.StatusForbidden)
			contains(t, body, "Form out of date")
			fresh := wantMergeHandle(t, body, form)
			if fresh.Get("csrf") == form.Get("csrf") || len(e.merges.reserved) != 0 {
				t.Errorf("stale token repeated, or %d reservations", len(e.merges.reserved))
			}
			e.sendMerge(t, fresh, http.StatusSeeOther)
		})
	}

	t.Run("signed out", func(t *testing.T) {
		e := newMergeEnv(t)
		form := e.form(t, 1)
		delete(e.b, sessionCookie)
		body := e.sendMerge(t, form, http.StatusUnauthorized)
		if strings.Count(body, `href="/-/login"`) != strings.Count(body, `href="/-/login" target="_blank"`) {
			t.Errorf("a sign-in link leaves the page:\n%s", body)
		}
		wantMergeHandle(t, body, form)
	})
}

func TestMergeRefused(t *testing.T) {
	const none, handle, restart = 0, 1, 2 // what the page offers
	set := func(name, value string) func(*testing.T, *mergeEnv, url.Values) {
		return func(_ *testing.T, _ *mergeEnv, f url.Values) { f.Set(name, value) }
	}
	store := func(change func(*sessionStore)) func(*testing.T, *mergeEnv, url.Values) {
		return func(_ *testing.T, e *mergeEnv, _ url.Values) { change(e.store) }
	}
	for name, tt := range map[string]struct {
		change func(*testing.T, *mergeEnv, url.Values)
		status int
		offer  int
	}{
		"close handle": {func(t *testing.T, e *mergeEnv, f url.Values) {
			t.Helper()
			maps.Copy(f, e.openClose(t))
		}, 403, restart},
		"other account":     {store(func(s *sessionStore) { s.caller = callerAnswer("human", profileSubject, otherAccount) }), 403, restart},
		"other repository":  {func(_ *testing.T, e *mergeEnv, _ url.Values) { e.merges.repository = testRepository[:25] + "9" }, 403, restart},
		"other version":     {set("version_id", testVersionID[:25]+"9"), 403, restart},
		"wrong token":       {set("csrf", "x"), 403, handle},
		"empty token":       {set("csrf", ""), 403, handle},
		"no token":          {func(_ *testing.T, _ *mergeEnv, f url.Values) { f.Del("csrf") }, 400, none},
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
			e := newMergeEnv(t)
			form := e.form(t, 1)
			tt.change(t, e, form)
			body := e.sendMerge(t, form, tt.status)
			switch tt.offer {
			case handle:
				wantMergeHandle(t, body, form)
			case restart:
				wantNoMergeHandle(t, body, form)
			default:
				if readMergeForm(t, body) != nil {
					t.Errorf("the page has a form:\n%s", body)
				}
			}
			if len(e.merges.reserved) != 0 {
				t.Error("a refused form reserved a merge")
			}
		})
	}

	t.Run("close with a merge handle", func(t *testing.T) {
		e := newMergeEnv(t)
		e.sendClose(t, e.form(t, 1), http.StatusForbidden)
		if e.closes.closed() {
			t.Error("a merge form closed the pull request")
		}
	})
}

// The form needs exactly one Sec-Fetch-Site: same-origin, also with the forge's own
// Origin, which is enough for every other form.
func TestMergeOrigin(t *testing.T) {
	e := newMergeEnv(t)
	form := e.form(t, 1)
	calls := len(e.store.calls)
	own := e.auth.Origin
	for name, tt := range map[string]struct {
		origins, sites []string
		ok             bool
	}{
		"own origin and header":   {[]string{own}, []string{"same-origin"}, true},
		"header alone":            {nil, []string{"same-origin"}, true},
		"own origin alone":        {[]string{own}, nil, false},
		"null alone":              {[]string{"null"}, nil, false},
		"nothing":                 {nil, nil, false},
		"empty":                   {[]string{own}, []string{""}, false},
		"none":                    {[]string{own}, []string{"none"}, false},
		"same site":               {[]string{own}, []string{"same-site"}, false},
		"cross site":              {[]string{own}, []string{"cross-site"}, false},
		"other case":              {[]string{own}, []string{"Same-Origin"}, false},
		"twice":                   {[]string{own}, []string{"same-origin", "same-origin"}, false},
		"list":                    {[]string{own}, []string{"same-origin, same-origin"}, false},
		"other origin":            {[]string{"https://evil.example.com"}, []string{"same-origin"}, false},
		"own and another origin":  {[]string{own, "https://evil.example.com"}, []string{"same-origin"}, false},
		"other origin, no header": {[]string{"https://evil.example.com"}, nil, false},
	} {
		r := mergeRequest(t, form)
		r.Header["Origin"], r.Header["Sec-Fetch-Site"] = tt.origins, tt.sites
		w, body := e.b.do(t, e.pod, r)
		if tt.ok {
			e.check(t, w, body, http.StatusSeeOther)
			if len(e.merges.reserved) != 1 {
				t.Errorf("%s: %d reservations, want one", name, len(e.merges.reserved))
			}
			e.merges.reserved, calls = nil, len(e.store.calls)
			continue
		}
		e.check(t, w, body, http.StatusForbidden)
		if strings.Contains(body, "<form") || strings.Contains(body, `name="csrf"`) {
			t.Errorf("%s: the page has a form or a form token:\n%s", name, body)
		}
		if len(e.merges.reserved) != 0 || len(e.store.calls) != calls {
			t.Fatalf("%s: the request reached storage or reserved a merge", name)
		}
	}
}

func TestMergeMalformedPath(t *testing.T) {
	e := newMergeEnv(t)
	form := e.form(t, 1)
	calls := len(e.store.calls)
	for _, path := range []string{
		"/api/secret/pulls/" + pullID, "/acme/secret/pulls/x", "/acme/%2E%2E/pulls/" + pullID, "/acme/secret.git/pulls/" + pullID,
	} {
		u, err := url.Parse(path + "/merge")
		if err != nil {
			t.Fatal(err)
		}
		r := mergeRequest(t, form)
		r.URL = u
		w, body := e.b.do(t, e.pod, r)
		e.check(t, w, body, http.StatusNotFound)
		if strings.Contains(body, "idempotency_key") {
			t.Errorf("%s: the page has a form:\n%s", path, body)
		}
	}
	if len(e.store.calls) != calls || len(e.merges.reserved) != 0 {
		t.Error("a malformed path reached storage or reserved a merge")
	}
}

// Without Auth.MergePull there is no route, also for a form from before.
func TestMergeOff(t *testing.T) {
	e := newMergeEnv(t)
	form := e.form(t, 1)
	e.auth.MergePull = nil
	e.pod = e.pullPod(e.pulls)
	if w, _ := e.b.do(t, e.pod, mergeRequest(t, form)); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("status %d, want 405", w.Code)
	}
	if len(e.merges.reserved) != 0 {
		t.Error("the form reserved a merge")
	}
}
