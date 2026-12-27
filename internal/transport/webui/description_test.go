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
	"time"

	"github.com/KimNorgaard/margit/internal/transport/webui"
	"github.com/KimNorgaard/margit/pkg/client"
)

const descriptionPath = secretPull + "/description"

// editStore is behind the description form, as closeStore is behind the close
// form.
type editStore struct {
	repository string
	pulls      map[string]webui.DescriptionPost // by idempotency key
	before     error
	after      error
}

func (s *editStore) edit(ctx context.Context, c *client.Client, p webui.DescriptionPost) (maybeStored bool, err error) {
	if err := checkForm(ctx, c, s.repository, p.Confirm, p.WriteAccess); err != nil {
		return false, err
	}
	if s.before != nil {
		return false, s.before
	}
	s.pulls[p.IdempotencyKey] = p
	return true, s.after
}

// describe gives the pull request a description by the signed-in visitor.
func (e *formEnv) describe(text string) {
	d := e.pulls.details
	d.Description, d.DescriptionRevision, d.DescriptionEditedAt = text, 3, time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	d.OpenedBy = func(accountID string) bool { return accountID == profileAccount }
}

// descriptionForm returns the fields of the page's description form, or nil if
// it has none. It drops one line break at the start of the text, as a browser
// does.
func descriptionForm(t *testing.T, body string) url.Values {
	t.Helper()
	_, form, ok := strings.Cut(body, `<form class="describe" action="`+descriptionPath+`" method="post">`)
	if !ok {
		if strings.Contains(body, descriptionPath) || strings.Contains(body, "description_revision") {
			t.Fatalf("a part of a description form in:\n%s", body)
		}
		return nil
	}
	form, _, _ = strings.Cut(form, "</form>")
	fields := url.Values{}
	for _, m := range formField.FindAllStringSubmatch(form, -1) {
		fields.Add(m[1], html.UnescapeString(m[2]))
	}
	_, text, _ := strings.Cut(form, "<textarea ")
	_, text, _ = strings.Cut(text, ">")
	text, _, _ = strings.Cut(text, "</textarea>")
	fields.Set("description", html.UnescapeString(strings.TrimPrefix(text, "\n")))
	if len(fields) != 5 {
		t.Fatalf("fields %v, want five", fields)
	}
	return fields
}

func (e *formEnv) openDescription(t *testing.T) url.Values {
	t.Helper()
	_, body := e.b.get(t, e.pod, secretPull)
	form := descriptionForm(t, body)
	if form == nil {
		t.Fatalf("no description form in:\n%s", body)
	}
	return form
}

func (e *formEnv) sendDescription(t *testing.T, form url.Values, status int) string {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, descriptionPath, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "null")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	w, body := e.b.do(t, e.pod, r)
	e.check(t, w, body, status)
	if got := w.Header().Get("Location"); status == http.StatusSeeOther && got != secretPull {
		t.Errorf("Location %q, want %q", got, secretPull)
	}
	return body
}

func TestDescription(t *testing.T) {
	e := newFormEnv(t)
	const text = "\n\n<b>Why</b> \u202e</textarea><script>"
	e.describe(text)
	_, body := e.b.get(t, e.pod, secretPull)
	shown, _, _ := strings.Cut(body, `<form class="describe"`)
	contains(t, shown, "&lt;b&gt;Why&lt;/b&gt; \uFFFD&lt;/textarea&gt;&lt;script&gt;</div>", "Description edited 2026-12-24", "bidirectional", "Edit description")
	if strings.Contains(shown, "\u202e") || strings.Contains(body, "<script>") {
		t.Errorf("the text isn't escaped:\n%s", body)
	}

	// A browser sends every line break as CRLF.
	form := e.openDescription(t)
	if form.Get("description") != text || form.Get("description_revision") != "3" {
		t.Errorf("form %q, want the exact text at revision 3", form)
	}
	form.Set("description", strings.ReplaceAll(text, "\n", "\r\n"))
	e.sendDescription(t, form, http.StatusSeeOther)
	got := e.edits.pulls[form.Get("idempotency_key")]
	if got.Org != "acme" || got.Repo != "secret" || got.PullRequestID != pullID || got.Revision != "3" || got.Description != text {
		t.Errorf("stored %+v", got)
	}

	// An empty text removes the description, and a closed pull request keeps the form.
	form.Set("description", "")
	e.sendDescription(t, form, http.StatusSeeOther)
	e.describe("")
	e.pulls.details.State = "closed"
	_, body = e.b.get(t, e.pod, secretPull)
	contains(t, body, "Description removed 2026-12-24", "Add a description")
	if descriptionForm(t, body) == nil {
		t.Error("no form on a closed pull request")
	}
}

func TestDescriptionFormHidden(t *testing.T) {
	for name, change := range map[string]func(*formEnv){
		"other opener":  func(e *formEnv) { e.pulls.details.OpenedBy = func(string) bool { return false } },
		"no write":      func(e *formEnv) { e.store.writeAccess = writeDenied },
		"forms are off": func(e *formEnv) { e.auth.AddComment = nil; e.pod = e.pullPod(e.pulls) },
	} {
		e := newFormEnv(t)
		e.describe("Why")
		change(e)
		_, body := e.b.get(t, e.pod, secretPull)
		if descriptionForm(t, body) != nil || !strings.Contains(body, "Why</div>") {
			t.Errorf("%s: want the text without a form:\n%s", name, body)
		}
	}
}

// No answer but the redirect has the form or its handle.
func TestDescriptionRefused(t *testing.T) {
	const nothing, maybe = "stored nothing", "may have been stored"
	for name, tt := range map[string]struct {
		change func(*formEnv, url.Values)
		status int
		want   string
	}{
		"stale token":     {func(_ *formEnv, f url.Values) { f.Set("csrf", "x") }, 403, nothing},
		"other revision":  {func(_ *formEnv, f url.Values) { f.Set("description_revision", "2") }, 403, nothing},
		"zero":            {func(_ *formEnv, f url.Values) { f.Set("description_revision", "0") }, 400, nothing},
		"no text field":   {func(_ *formEnv, f url.Values) { f.Del("description") }, 400, nothing},
		"extra field":     {func(_ *formEnv, f url.Values) { f.Set("version_id", testVersionID) }, 400, nothing},
		"not UTF-8":       {func(_ *formEnv, f url.Values) { f.Set("description", "SECRET\xff") }, 400, nothing},
		"too long":        {func(_ *formEnv, f url.Values) { f.Set("description", strings.Repeat("\n", 9<<10)) }, 413, nothing},
		"changed":         {func(e *formEnv, _ url.Values) { e.edits.before = refused(409) }, 409, nothing},
		"NUL":             {func(e *formEnv, _ url.Values) { e.edits.before = refused(422) }, 422, nothing},
		"signed out":      {func(e *formEnv, _ url.Values) { delete(e.b, sessionCookie) }, 401, nothing},
		"session refused": {func(e *formEnv, _ url.Values) { e.store.exchangeStatus = 401 }, 401, nothing},
		"write refused":   {func(e *formEnv, _ url.Values) { e.edits.before = refused(401) }, 401, nothing},
		"write denied":    {func(e *formEnv, _ url.Values) { e.store.writeAccess = writeDenied }, 403, nothing},
		"no repository":   {func(e *formEnv, _ url.Values) { e.edits.before = refused(404) }, 404, nothing},
		"check busy":      {func(e *formEnv, _ url.Values) { e.edits.before = refused(429) }, 429, nothing},
		"check failed":    {func(e *formEnv, _ url.Values) { e.edits.before = errors.New("step failed") }, 503, nothing},
		"token refused":   {func(e *formEnv, _ url.Values) { e.edits.after = refused(401) }, 401, maybe},
		"access lost":     {func(e *formEnv, _ url.Values) { e.edits.after = refused(403) }, 403, maybe},
		"repository gone": {func(e *formEnv, _ url.Values) { e.edits.after = refused(404) }, 404, maybe},
		"storage busy":    {func(e *formEnv, _ url.Values) { e.edits.after = refused(429) }, 429, maybe},
		"outage":          {func(e *formEnv, _ url.Values) { e.edits.after = errors.New("step failed") }, 503, maybe},
	} {
		t.Run(name, func(t *testing.T) {
			e := newFormEnv(t)
			e.describe("Why")
			form := e.openDescription(t)
			form.Set("description", "SECRET")
			key, handle := form.Get("idempotency_key"), form.Get("context")
			tt.change(e, form)
			body := e.sendDescription(t, form, tt.status)
			contains(t, body, tt.want)
			if tt.want == nothing && strings.Contains(body, maybe) {
				t.Errorf("the page says that the text may have been stored:\n%s", body)
			}
			if descriptionForm(t, body) != nil || strings.Contains(body, key) || strings.Contains(body, handle) ||
				href(t, body, "Show the current version") != secretPull {
				t.Errorf("want a link to the pull request and no handle:\n%s", body)
			}
			if stored := len(e.edits.pulls) > 0; stored && tt.want == nothing {
				t.Error("the refused form stored something")
			}
		})
	}
}

func TestDescriptionOrigin(t *testing.T) {
	e := newFormEnv(t)
	e.describe("Why")
	form := e.openDescription(t)
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, descriptionPath, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	w, body := e.b.do(t, e.pod, r)
	e.check(t, w, body, http.StatusForbidden)
	if len(e.edits.pulls) != 0 || strings.Contains(body, "<form class") {
		t.Errorf("a form from another site was accepted or offered again:\n%s", body)
	}
}
