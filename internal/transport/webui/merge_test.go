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
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/transport/webui"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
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

// form returns a merge form for the visitor, also where the page has none. Its token comes
// from another form of the same session.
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

	// Without a way to confirm the merge, the page has no form.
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

// The page has the form only for a version that storage could merge.
func TestMergeForm(t *testing.T) {
	e := newContinueEnv(t)
	e.pulls.details.Registered = true
	open := *e.pulls.details
	page := func() string {
		w, body := e.b.get(t, e.pod, secretPull)
		if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("status %d with Cache-Control %q, want 200 and no-store", w.Code, w.Header().Get("Cache-Control"))
		}
		if strings.Contains(body, "Confirm merge") {
			t.Errorf("a link to confirm a merge in:\n%s", body)
		}
		return body
	}

	form := readMergeForm(t, page())
	if form == nil || form.Get("version_id") != testVersionID {
		t.Fatalf("got the form %v, want one for the version of the page", form)
	}
	e.sendMerge(t, form, http.StatusSeeOther)
	if len(e.merges.reserved) != 1 || len(e.linked) != 0 {
		t.Errorf("%d reservations and %d links, want one and none", len(e.merges.reserved), len(e.linked))
	}

	for name, change := range map[string]func(*webui.PullDetails){
		"unregistered": func(p *webui.PullDetails) { p.Registered = false },
		"outdated":     func(p *webui.PullDetails) { p.Outdated = true },
		"merged":       func(p *webui.PullDetails) { p.State = "merged" },
		"closed":       func(p *webui.PullDetails) { p.State = "closed" },
		"later state":  func(p *webui.PullDetails) { p.State = "later" },
		"diverged":     func(p *webui.PullDetails) { p.MergeBaseOID = oid(2) },
		"target contains source": func(p *webui.PullDetails) {
			p.SourceOID, p.MergeBaseOID = oid(2), oid(2)
		},
		"equal tips": func(p *webui.PullDetails) { p.SourceOID = p.TargetOID },
	} {
		details := open
		change(&details)
		e.pulls.details = &details
		if readMergeForm(t, page()) != nil || len(e.linked) != 0 {
			t.Errorf("%s: a merge form or a lookup of a merge", name)
		}
	}
	e.pulls.details = &open

	for name, answer := range map[string]http.HandlerFunc{"write denied": writeDenied, "write check fails": callerStatus(503)} {
		e.store.writeAccess = answer
		if readMergeForm(t, page()) != nil {
			t.Errorf("%s: a merge form", name)
		}
	}
}

// The page offers a merge, a refresh or neither, but never both. A version that can't be
// merged gets a refresh only if a new version is of use, and otherwise only the guidance.
func TestMergeOrRefresh(t *testing.T) {
	const diverged, integrated = "The branches have diverged", "already contains the source branch"
	moved := new(true)
	for name, tt := range map[string]struct {
		base           string // the recorded merge base
		source, target *bool  // whether the branch has moved
		forward        string
		merge, refresh bool
		notice         string
	}{
		"current, ahead":           {"target", nil, nil, "possible", true, false, ""},
		"current, diverged":        {"other", nil, nil, "rebase_needed", false, false, diverged},
		"current, integrated":      {"source", nil, nil, "integrated", false, false, integrated},
		"target moved, diverged":   {"target", nil, moved, "rebase_needed", false, false, diverged},
		"target moved, integrated": {"target", nil, moved, "integrated", false, false, integrated},
		"source moved, ahead":      {"target", moved, nil, "possible", false, true, "The source branch has moved"},
		"source rebased":           {"other", moved, nil, "possible", false, true, "The source branch has moved"},
		"source moved, diverged":   {"other", moved, nil, "rebase_needed", false, true, diverged},
		"source moved, integrated": {"target", moved, nil, "integrated", false, false, integrated},
	} {
		t.Run(name, func(t *testing.T) {
			e := newContinueEnv(t)
			e.auth.RefreshPull = newRegisterEnv(t).auth.RefreshPull
			e.pod = e.pullPod(e.pulls)
			d := e.pulls.details
			d.Registered = true
			d.MergeBaseOID = map[string]string{"source": d.SourceOID, "target": d.TargetOID, "other": oid(9)}[tt.base]
			d.Outdated = tt.source != nil || tt.target != nil
			d.Movement = &webui.Movement{Outdated: d.Outdated, SourceMoved: tt.source, TargetMoved: tt.target, FastForward: &tt.forward}
			d.Refreshable = tt.refresh

			check := func(merge, refresh bool) {
				t.Helper()
				w, body := e.b.get(t, e.pod, secretPull)
				if w.Code != http.StatusOK {
					t.Errorf("status %d, want 200", w.Code)
				}
				if got := readMergeForm(t, body) != nil; got != merge {
					t.Errorf("merge form %v, want %v:\n%s", got, merge, body)
				}
				if got := registerForms["refresh"].read(t, body) != nil; got != refresh {
					t.Errorf("refresh form %v, want %v:\n%s", got, refresh, body)
				}
				if tt.notice == "" && strings.Contains(body, `<p class="notice">`) || !strings.Contains(body, tt.notice) {
					t.Errorf("want the notice %q:\n%s", tt.notice, body)
				}
			}
			check(tt.merge, tt.refresh)

			// The guidance needs no write access, but both forms do.
			e.store.writeAccess = writeDenied
			check(false, false)
		})
	}
}

// The page of a pending merge links the visitor who can confirm it to continueMerge, and
// shows nobody a form for another merge.
func TestConfirmMergeLink(t *testing.T) {
	const (
		label  = "Confirm merge"
		signIn = "Sign in again on storage to confirm the merge. Save any unsent comment first."
	)
	e := newContinueEnv(t)
	e.pulls.details.Registered = true
	e.pulls.details.State = "merging"
	page := func(name string, status int, link bool) string {
		t.Helper()
		w, body := e.b.get(t, e.pod, secretPull)
		if w.Code != status || strings.Contains(body, label) != link || strings.Contains(body, signIn) != link || strings.Contains(body, "Reserve merge") {
			t.Errorf("%s: status %d, want %d, a link with its sign-in text %v and no form:\n%s", name, w.Code, status, link, body)
		}
		return body
	}

	body := page("reserved here", http.StatusOK, true)
	if got := href(t, body, label); got != continueURL {
		t.Fatalf("the link goes to %q, want %q", got, continueURL)
	}
	contains(t, body, label+"</a>. "+signIn+" If you already confirmed, reload this page to check the result.")
	if got := e.linked[0]; got.Org != "acme" || got.Repo != "secret" || got.PullRequestID != pullID ||
		got.VersionID != testVersionID || got.Continuation != "" || got.CSRFKey != e.auth.CSRFKey {
		t.Errorf("asked for a link with %+v", got)
	}
	if len(e.asked) != 0 {
		t.Error("the page asked for a ticket")
	}
	e.follow(t, linkRequest(t, href(t, body, label)), http.StatusSeeOther)

	for name, tt := range map[string]struct {
		err    error
		status int
		note   bool
	}{
		"no such merge": {refused(404), 200, false},
		"write denied":  {refused(403), 200, false},
		"session ended": {refused(401), 401, false},
		"storage busy":  {refused(429), 200, true},
		"outage":        {errors.New("step failed"), 200, true},
	} {
		e.linkErr = tt.err
		body := page(name, tt.status, false)
		if strings.Contains(body, "whether you can confirm the pending merge") != tt.note {
			t.Errorf("%s: want a note %v:\n%s", name, tt.note, body)
		}
		if tt.status == http.StatusOK && !strings.Contains(body, `<span class="tag">Merging</span>`) {
			t.Errorf("%s: the page doesn't show the pending merge:\n%s", name, body)
		}
	}

	e.linkErr = nil
	calls := len(e.linked)
	e.store.writeAccess = writeDenied
	page("reader", http.StatusOK, false)
	e.store.writeAccess = nil
	delete(e.b, sessionCookie)
	page("signed out", http.StatusUnauthorized, false)
	if len(e.linked) != calls {
		t.Error("looked for the merge of a visitor who can't write")
	}
}

// The visitor loses the repository while the database answers. No result of the lookup may
// then bring the page, whether it is a link, none or an outage.
func TestConfirmMergeLinkLosesAccess(t *testing.T) {
	results := map[string]error{
		"link": nil, "no such merge": refused(404), "write denied": refused(403), "session ended": refused(401),
		"storage busy": refused(429), "outage": errors.New("step failed"), "too slow": context.DeadlineExceeded,
	}
	for name, tt := range map[string]struct {
		change func(*sessionStore)
		status int
	}{
		"name gone":        {func(s *sessionStore) { s.private.status = 404 }, 404},
		"turned private":   {func(s *sessionStore) { s.private.status = 403 }, 404},
		"token revoked":    {func(s *sessionStore) { s.tokenRevoked = true }, 401},
		"storage busy":     {func(s *sessionStore) { s.private.status = 429 }, 503},
		"storage fails":    {func(s *sessionStore) { s.private.status = 500 }, 503},
		"other repository": {func(s *sessionStore) { s.private.repos = otherSecret() }, 503},
	} {
		for result, err := range results {
			t.Run(name+"/"+result, func(t *testing.T) {
				e := newContinueEnv(t)
				e.pulls.details.State, e.linkErr = "merging", err
				e.during = func(ctx context.Context) {
					// The check afterwards needs a part of the page's time.
					if d, ok := ctx.Deadline(); !ok || time.Until(d) > 10*time.Second {
						t.Errorf("the lookup can take until %v", d)
					}
					tt.change(e.store)
				}
				w, body := e.b.get(t, e.pod, secretPull)
				e.check(t, w, body, tt.status)
				if len(e.linked) != 1 {
					t.Errorf("%d lookups, want one", len(e.linked))
				}
				for _, s := range []string{"Add search", "Really.", "Merging", "Confirm merge", continuation} {
					if strings.Contains(body+e.logs.String(), s) {
						t.Errorf("%q in the page or the log:\n%s\n%s", s, body, e.logs.String())
					}
				}
			})
		}
	}
}

// The lookup leaves the last check of access its time, however much of the page's 40
// seconds is gone, and the page depends on that check also without a lookup.
func TestConfirmMergeLinkLeavesTime(t *testing.T) {
	const (
		repoPath = "/-/api/v1/repos/acme/secret"
		hang     = time.Hour
	)
	type outcome struct {
		lookups, status int
		link            bool
		took            time.Duration
	}
	for name, tt := range map[string]struct {
		spent, lookup, check time.Duration // The time before the lookup, and that of each step.
		denied               bool          // The last check refuses the visitor.
		want                 outcome
	}{
		"fast page, lookup hangs":   {lookup: hang, want: outcome{1, 200, false, 10 * time.Second}},
		"slow page, lookup in time": {spent: 25 * time.Second, lookup: 4 * time.Second, check: 9 * time.Second, want: outcome{1, 200, true, 38 * time.Second}},
		"slow page, lookup hangs":   {spent: 25 * time.Second, lookup: hang, check: 9 * time.Second, want: outcome{1, 200, false, 39 * time.Second}},
		"no time left":              {spent: 30 * time.Second, check: 9 * time.Second, want: outcome{0, 200, false, 39 * time.Second}},
		"less than no time left":    {spent: 35 * time.Second, check: 4 * time.Second, want: outcome{0, 200, false, 39 * time.Second}},

		"lookup hangs, check refuses": {spent: 25 * time.Second, lookup: hang, denied: true, want: outcome{1, 404, false, 30 * time.Second}},
		"lookup hangs, check hangs":   {spent: 25 * time.Second, lookup: hang, check: hang, want: outcome{1, 503, false, 40 * time.Second}},
		"no lookup, check refuses":    {spent: 35 * time.Second, denied: true, want: outcome{0, 404, false, 35 * time.Second}},
		"no lookup, check hangs":      {spent: 35 * time.Second, check: hang, want: outcome{0, 503, false, 40 * time.Second}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newContinueEnv(t)
			e.pulls.details.State = "merging"
			synctest.Test(t, func(t *testing.T) {
				const storageURL = "https://git.example.com"
				delays := map[string]time.Duration{}
				hc := &http.Client{Transport: slowTransport{e.store, delays}}
				e.api = client.New(storageURL, nil, hc)
				e.auth.Sessions = client.NewSessions(storageURL, forgeSecret, hc)
				lookups := 0
				e.auth.MergeLink = func(ctx context.Context, _ *client.Client, _ webui.MergeContinuation) (string, error) {
					lookups++
					return continuation, stall(ctx, tt.lookup)
				}
				e.store.writeAccess = func(w http.ResponseWriter, _ *http.Request) {
					time.Sleep(tt.spent)

					// Only the last check reads the repository after this.
					delays[repoPath] = tt.check
					if tt.denied {
						e.store.private.status = http.StatusNotFound
					}
					e.store.public.write(w, map[string]string{"repository_id": testRepository})
				}
				pod := e.pullPod(e.pulls)

				start := time.Now()
				w, body := e.b.get(t, pod, secretPull)
				got := outcome{lookups, w.Code, strings.Contains(body, continueURL), time.Since(start)}
				if got != tt.want {
					t.Errorf("got %+v, want %+v", got, tt.want)
				}
				shown := w.Code == http.StatusOK
				if strings.Contains(body, "Merging") != shown || strings.Contains(body, "whether you can confirm the pending merge") != (shown && !got.link) {
					t.Errorf("status %d with the wrong page:\n%s", w.Code, body)
				}
			})
		})
	}
}

// otherSecret is another repository under the name of the private one.
func otherSecret() []storageapiv1.Repository {
	r := repo("secret", storageapiv1.Private)
	r.Id = testRepository[:25] + "9"
	return []storageapiv1.Repository{r}
}

// An outage before the lookup hides the link too, so the note says so, but only where the
// page could have one.
func TestConfirmMergeLinkCheckFails(t *testing.T) {
	const note, forms = "whether you can confirm the pending merge", "You can&#39;t comment on or close this pull request right now."
	for name, change := range map[string]func(*sessionStore){
		"caller":       func(s *sessionStore) { s.caller = callerStatus(503) },
		"write access": func(s *sessionStore) { s.writeAccess = callerStatus(503) },
	} {
		for state, want := range map[string]bool{"merging": true, "open": false, "merged": false, "closed": false} {
			e := newContinueEnv(t)
			e.pulls.details.State = state
			change(e.store)
			w, body := e.b.get(t, e.pod, secretPull)
			if w.Code != http.StatusOK || !strings.Contains(body, forms) || strings.Contains(body, note) != want ||
				strings.Contains(body, "Confirm merge") || len(e.linked) != 0 {
				t.Errorf("%s, %s: status %d, want 200 with a note on the merge %v and no lookup:\n%s", name, state, w.Code, want, body)
			}

			e.auth.MergeLink = nil
			if _, body := e.b.get(t, e.pullPod(e.pulls), secretPull); !strings.Contains(body, forms) || strings.Contains(body, note) {
				t.Errorf("%s, %s: a note on the merge without browser merges:\n%s", name, state, body)
			}
		}
	}
}

// If any part is missing, a person couldn't confirm a merge, so the page offers none.
func TestMergeControlsOff(t *testing.T) {
	for name, change := range map[string]func(*webui.Auth){
		"no form":   func(a *webui.Auth) { a.MergePull = nil },
		"no ticket": func(a *webui.Auth) { a.MergeTicket = nil },
		"no link":   func(a *webui.Auth) { a.MergeLink = nil },
		"no origin": func(a *webui.Auth) { a.StorageOrigin = "" },
	} {
		for _, state := range []string{"open", "merging"} {
			e := newContinueEnv(t)
			e.pulls.details.Registered, e.pulls.details.State = true, state
			change(&e.auth)
			e.pod = e.pullPod(e.pulls)
			w, body := e.b.get(t, e.pod, secretPull)
			if w.Code != http.StatusOK || readMergeForm(t, body) != nil || strings.Contains(body, "Confirm merge") || len(e.linked) != 0 {
				t.Errorf("%s, %s: status %d, want 200 without a form, a link or a lookup:\n%s", name, state, w.Code, body)
			}
		}
	}
}

// The page of a version only reads, also for the current version of a pending merge.
func TestMergeVersionPage(t *testing.T) {
	m := newContinueEnv(t)
	e, s := newVersionEnv(t)
	e.pulls.details.MergeBaseOID = e.pulls.details.TargetOID
	e.auth.MergePull, e.auth.MergeTicket, e.auth.MergeLink = m.auth.MergePull, m.auth.MergeTicket, m.auth.MergeLink
	e.pod = e.pullPod(e.pulls)
	if _, body := e.b.get(t, e.pod, secretPull); readMergeForm(t, body) == nil {
		t.Fatalf("the pull request has no merge form:\n%s", body)
	}
	for _, state := range []string{"open", "merging"} {
		for _, current := range []bool{false, true} {
			s.version.State, s.version.Current = state, current
			w, body := e.b.get(t, e.pod, versionPath)
			if w.Code != http.StatusOK || strings.Count(body, "<form") != 1 || strings.Contains(body, mergePath) || strings.Contains(body, "Confirm merge") {
				t.Errorf("%s, current %v: status %d, want 200 with only the sign-out form:\n%s", state, current, w.Code, body)
			}
		}
	}
	if len(m.linked) != 0 {
		t.Error("the page of a version looked for a merge")
	}
}
