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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/transport/webui"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	pullsPath    = "/acme/secret/pulls"
	versionsPath = secretPull + "/versions"
)

// registerStore is behind the forms to open and to refresh. It makes the checks of
// the real functions in the same order, with the visitor's client and session.
type registerStore struct {
	repository string // the ID that storage names

	// opened and refreshed have what is published, by idempotency key.
	opened    map[string]webui.OpenPost
	refreshed map[string]webui.RefreshPost

	// accepted counts the posts that passed every check, including retries.
	accepted int

	// before is returned after the checks, and after once the result is stored.
	before, after error

	left time.Duration // until the deadline of the last call
}

// check takes a RefreshPost for either form, because it has every field that both
// need.
func (s *registerStore) check(ctx context.Context, c *client.Client, p webui.RefreshPost) error {
	deadline, _ := ctx.Deadline()
	s.left = time.Until(deadline)
	return checkForm(ctx, c, s.repository, p.Confirm, func(ctx context.Context) (string, error) {
		return p.Sessions.WriteAccess(ctx, p.SessionID, p.SessionDigest, p.Org, p.Repo)
	})
}

func (s *registerStore) open(ctx context.Context, c *client.Client, p webui.OpenPost) (string, error) {
	err := s.check(ctx, c, webui.RefreshPost{
		Org: p.Org, Repo: p.Repo, Confirm: p.Confirm, Sessions: p.Sessions, SessionID: p.SessionID, SessionDigest: p.SessionDigest,
	})
	if err != nil {
		return "", err
	}
	if s.before != nil {
		return "", s.before
	}
	if old, ok := s.opened[p.IdempotencyKey]; ok && old.Title != p.Title {
		return "", refused(http.StatusConflict)
	}
	s.accepted++
	s.opened[p.IdempotencyKey] = p
	return pullID, s.after
}

func (s *registerStore) refresh(ctx context.Context, c *client.Client, p webui.RefreshPost) error {
	if err := s.check(ctx, c, p); err != nil {
		return err
	}
	if s.before != nil {
		return s.before
	}
	if _, ok := s.refreshed[p.IdempotencyKey]; !ok && len(s.refreshed) > 0 {
		return refused(http.StatusConflict)
	}
	s.accepted++
	s.refreshed[p.IdempotencyKey] = p
	return s.after
}

func (s *registerStore) stored() int { return len(s.opened) + len(s.refreshed) }

type registerEnv struct {
	*formEnv
	registers *registerStore
}

// newRegisterEnv is newFormEnv with the forms to open and to refresh, and an
// outdated pull request.
func newRegisterEnv(t *testing.T) *registerEnv {
	t.Helper()
	e := &registerEnv{newFormEnv(t), &registerStore{
		repository: testRepository, opened: map[string]webui.OpenPost{}, refreshed: map[string]webui.RefreshPost{},
	}}
	e.auth.OpenPull, e.auth.RefreshPull = e.registers.open, e.registers.refresh
	e.moved(&webui.Movement{Outdated: true, SourceMoved: new(true), FastForward: new("possible")}, true)
	e.pod = e.pullPod(e.pulls)
	return e
}

// moved makes m the movement of the pull request.
func (e *registerEnv) moved(m *webui.Movement, refreshable bool) {
	d := e.pulls.details
	d.Outdated, d.Movement, d.Refreshable = m.Outdated, m, refreshable
}

// registerForm is one of the two forms, for the tests that both share.
type registerForm struct {
	page, path, class string
	fields            int // hidden ones
	location          string
	nothing, maybe    string
	link, target      string // of a page without the form
}

var registerForms = map[string]registerForm{
	"open": {
		pullsPath, pullsPath, "comment open", 3, secretPull,
		"opened nothing", "may have been opened", "Show pull requests", pullsPath,
	},
	"refresh": {
		secretPull, versionsPath, "refresh", 4, secretPull,
		"added no version", "may have been added", "Show the current version", secretPull,
	},
}

// read returns the hidden fields of the form in body, or nil if it has none.
func (f registerForm) read(t *testing.T, body string) url.Values {
	t.Helper()
	_, form, ok := strings.Cut(body, `<form class="`+f.class+`" action="`+f.path+`" method="post">`)
	if !ok {
		if strings.Contains(body, `<form class="`+f.class+`"`) {
			t.Fatalf("a form with another action in:\n%s", body)
		}
		return nil
	}
	form, _, _ = strings.Cut(form, "</form>")
	fields := url.Values{}
	for _, m := range formField.FindAllStringSubmatch(form, -1) {
		fields.Add(m[1], html.UnescapeString(m[2]))
	}
	if len(fields) != f.fields {
		t.Fatalf("hidden fields %v, want %d", fields, f.fields)
	}
	if f.path == pullsPath {
		contains(t, form, `name="title" required pattern="[\s\S]{1,256}"`, `name="source_ref" value="refs/heads/"`, `name="target_ref" value="refs/heads/"`, `></textarea>`)
	}
	return fields
}

// load returns the fields of the form as a visitor fills them in.
func (e *registerEnv) load(t *testing.T, f registerForm) url.Values {
	t.Helper()
	_, body := e.b.get(t, e.pod, f.page)
	form := f.read(t, body)
	if form == nil {
		t.Fatalf("no form in:\n%s", body)
	}
	return f.fill(form)
}

func (f registerForm) fill(form url.Values) url.Values {
	if f.path == pullsPath {
		form.Set("title", "SECRET title")
		form.Set("description", "SECRET\r\ntext")
		form.Set("source_ref", "refs/heads/SECRET")
		form.Set("target_ref", mainRef)
	}
	return form
}

func (f registerForm) request(t *testing.T, form url.Values) *http.Request {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, f.path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "null")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	return r
}

func (e *registerEnv) submit(t *testing.T, f registerForm, form url.Values, status int) string {
	t.Helper()
	w, body := e.b.do(t, e.pod, f.request(t, form))
	e.check(t, w, body, status)
	if got := w.Header().Get("Location"); status == http.StatusSeeOther && got != f.location {
		t.Errorf("Location %q, want %q", got, f.location)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Error("the answer can be cached")
	}
	return body
}

// again checks that body has the form with the handle of form, and fills it in.
func (f registerForm) again(t *testing.T, body string, form url.Values) url.Values {
	t.Helper()
	got := f.read(t, body)
	if got == nil {
		t.Fatalf("no form in:\n%s", body)
	}
	for _, name := range []string{"idempotency_key", "version_id", "context"} {
		if got.Get(name) != form.Get(name) {
			t.Errorf("%s %q, want %q", name, got.Get(name), form.Get(name))
		}
	}
	return f.fill(got)
}

func (f registerForm) gone(t *testing.T, body string, form url.Values) {
	t.Helper()
	if f.read(t, body) != nil || strings.Contains(body, form.Get("idempotency_key")) || strings.Contains(body, form.Get("context")) ||
		href(t, body, f.link) != f.target {
		t.Errorf("want a link to %s and no handle:\n%s", f.target, body)
	}
}

func TestOpen(t *testing.T) {
	e := newRegisterEnv(t)
	f := registerForms["open"]
	form, second := e.load(t, f), e.load(t, f)
	if form.Get("idempotency_key") == second.Get("idempotency_key") {
		t.Error("two forms have the same key")
	}
	e.submit(t, f, form, http.StatusSeeOther)
	got := e.registers.opened[form.Get("idempotency_key")]
	if got.Org != "acme" || got.Repo != "secret" || got.Title != "SECRET title" || got.Description != "SECRET\ntext" ||
		got.SourceRef != "refs/heads/SECRET" || got.TargetRef != mainRef {
		t.Errorf("opened %+v", got)
	}

	// Other values under the key are refused.
	form.Set("title", "SECRET other")
	body := e.submit(t, f, form, http.StatusConflict)
	contains(t, body, "already sent with other values")
	e.submit(t, f, f.again(t, body, form), http.StatusSeeOther)
	if len(e.registers.opened) != 1 {
		t.Errorf("%d pull requests, want 1", len(e.registers.opened))
	}
}

// A typing error in a retry must not cost the handle, because the registration of the
// first request can still be pending and nothing else can finish it.
func TestOpenRetryMistyped(t *testing.T) {
	e := newRegisterEnv(t)
	f := registerForms["open"]
	form := e.load(t, f)
	e.registers.after = errors.New("reply lost")
	retry := f.again(t, e.submit(t, f, form, http.StatusServiceUnavailable), form)
	e.registers.after = nil

	retry.Set("title", "SECRET typo")
	body := e.submit(t, f, retry, http.StatusConflict)
	contains(t, body, "may still open one", "exactly the values of the first request")
	if href(t, body, f.link) != f.target {
		t.Errorf("no link to the list:\n%s", body)
	}
	e.submit(t, f, f.again(t, body, form), http.StatusSeeOther)
	if e.registers.stored() != 1 || e.registers.accepted != 2 {
		t.Errorf("%d results of %d posts, want 1 of 2", e.registers.stored(), e.registers.accepted)
	}
}

// A retry of a refresh can record the commits of the first request, so its page must
// not promise those that the branches have now.
func TestRefreshRetryText(t *testing.T) {
	const now, repeats = "with the commits that the branches have now", "This repeats the same request"
	e := newRegisterEnv(t)
	f := registerForms["refresh"]
	_, first := e.b.get(t, e.pod, f.page)
	e.registers.after = errors.New("reply lost")
	retry := e.submit(t, f, e.load(t, f), http.StatusServiceUnavailable)
	if !strings.Contains(first, now) || strings.Contains(first, repeats) {
		t.Errorf("the first form:\n%s", first)
	}
	if strings.Contains(retry, now) || !strings.Contains(retry, repeats) {
		t.Errorf("the form to retry:\n%s", retry)
	}
}

// Stalled registrations, of both kinds together, leave page slots for browsing.
func TestRegisterBusy(t *testing.T) {
	e := newRegisterEnv(t)
	const limit, readers = 4, 12
	started, release := make(chan struct{}, limit), make(chan struct{})
	reading, read := make(chan struct{}, readers), make(chan struct{})
	var group sync.WaitGroup
	finish := sync.OnceFunc(func() {
		close(read)
		close(release)
		group.Wait()
	})
	defer finish()

	// Calls over the limit return at once, so a broken limit fails the test and
	// doesn't hang it.
	var calls atomic.Int32
	stall := func() {
		if calls.Add(1) <= limit {
			started <- struct{}{}
			<-release
		}
	}
	e.auth.OpenPull = func(context.Context, *client.Client, webui.OpenPost) (string, error) { stall(); return pullID, nil }
	e.auth.RefreshPull = func(context.Context, *client.Client, webui.RefreshPost) error { stall(); return nil }
	e.pod = e.pullPod(e.pulls)

	forms := map[string]url.Values{}
	for kind, f := range registerForms {
		forms[kind] = e.load(t, f)
	}
	for range limit / len(registerForms) {
		for kind, f := range registerForms {
			b, r := maps.Clone(e.b), f.request(t, forms[kind])
			group.Go(func() {
				if w, body := b.do(t, e.pod, r); w.Code != http.StatusSeeOther {
					t.Errorf("a stalled form got %d:\n%s", w.Code, body)
				}
			})
			await(t, started, "a registration to start")
		}
	}

	for kind, f := range registerForms {
		f.again(t, e.submit(t, f, forms[kind], http.StatusServiceUnavailable), forms[kind])
	}

	// Twelve pages at once still get a slot, with or without a session.
	for range readers {
		group.Go(func() {
			w := slowPage{httptest.NewRecorder(), reading, read}
			e.pod.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/acme", nil))
			if w.Code != http.StatusOK {
				t.Errorf("a page got %d", w.Code)
			}
		})
	}
	for range readers {
		await(t, reading, "a page to answer")
	}
	finish()

	// The slots are free again.
	for kind, f := range registerForms {
		e.submit(t, f, forms[kind], http.StatusSeeOther)
	}
}

// await fails the test if nothing arrives on c in time.
func await(t *testing.T, c <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// slowPage holds its page slot until read is closed.
type slowPage struct {
	*httptest.ResponseRecorder
	reading, read chan struct{}
}

func (s slowPage) WriteHeader(code int) {
	s.ResponseRecorder.WriteHeader(code)
	s.reading <- struct{}{}
	<-s.read
}

// A branch can move after the page offered the form.
func TestRefreshNotAllowed(t *testing.T) {
	f := registerForms["refresh"]
	for name, tt := range map[string]struct {
		err  error
		want []string
	}{
		"unchanged":     {webui.ErrUnchanged, []string{"Nothing to refresh", "/-/forge/v1/repos" + versionsPath}},
		"rebase needed": {webui.ErrRebaseNeeded, []string{"Rebase needed", "Rebase the source branch onto the target branch and push it."}},
		"integrated":    {webui.ErrIntegrated, []string{"Nothing to refresh", "already contains the source branch", "stays open"}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newRegisterEnv(t)
			form := e.load(t, f)
			e.registers.before = fmt.Errorf("%w: %w", tt.err, refused(http.StatusUnprocessableEntity))
			body := e.submit(t, f, form, http.StatusUnprocessableEntity)
			contains(t, body, append(tt.want, f.nothing)...)
			f.gone(t, body, form)
		})
	}
}

// The page hides why the branches couldn't be compared, so the log says it.
func TestPullCompareErrorLogged(t *testing.T) {
	e := newRegisterEnv(t)
	e.pulls.details.CompareErr, e.pulls.details.MatchErr = errors.New("comparison sentinel"), errors.New("record sentinel")
	_, body := e.b.get(t, e.pod, secretPull)
	if strings.Contains(body, "sentinel") || !strings.Contains(e.logs.String(), "without a comparison of the branches") ||
		!strings.Contains(e.logs.String(), "comparison sentinel") || !strings.Contains(e.logs.String(), "record sentinel") {
		t.Errorf("want the error only in the log:\n%s\n%s", e.logs.String(), body)
	}
}

// The page says what the branches have done, and has the form only where a refresh
// makes sense.
func TestPullMovement(t *testing.T) {
	const (
		diverged = "The branches have diverged"
		recorded = "since this version was recorded. The commits below are the recorded ones."
	)
	yes, forward := new(true), func(s string) *string { return &s }
	for name, tt := range map[string]struct {
		movement    *webui.Movement
		refreshable bool
		notices     []string // the start of each one, in order
	}{
		"unmoved, ahead":         {&webui.Movement{FastForward: forward("possible")}, false, nil},
		"unmoved, diverged":      {&webui.Movement{FastForward: forward("rebase_needed")}, false, []string{diverged}},
		"source moved, ahead":    {&webui.Movement{Outdated: true, SourceMoved: yes, FastForward: forward("possible")}, true, []string{"The source branch has moved or is gone " + recorded}},
		"target moved, ahead":    {&webui.Movement{Outdated: true, TargetMoved: yes, FastForward: forward("possible")}, true, []string{"The target branch has moved or is gone " + recorded}},
		"both moved, diverged":   {&webui.Movement{Outdated: true, SourceMoved: yes, TargetMoved: yes, FastForward: forward("rebase_needed")}, true, []string{"Both branches have moved or are gone " + recorded, diverged}},
		"target moved, diverged": {&webui.Movement{Outdated: true, TargetMoved: yes, FastForward: forward("rebase_needed")}, false, []string{"The target branch has moved", diverged}},
		"integrated":             {&webui.Movement{Outdated: true, TargetMoved: yes, FastForward: forward("integrated")}, false, []string{"The target branch has moved", "The target branch already contains the source branch, so there is nothing to refresh. The pull request stays open"}},
		"branch gone":            {&webui.Movement{Outdated: true, SourceMoved: yes, Reason: forward("branch_gone")}, false, []string{"The source branch has moved or is gone", "A branch is gone, so"}},
		"not comparable":         {&webui.Movement{Outdated: true, Reason: forward("not_comparable")}, false, []string{"A branch has moved or is gone", "A branch is gone or the branches have no common history"}},
		"too large":              {&webui.Movement{Outdated: true, SourceMoved: yes, Reason: forward("comparison_too_large")}, false, []string{"The source branch", "The comparison of the branches is too large"}},
		"failed":                 {&webui.Movement{Outdated: true, SourceMoved: yes, Reason: forward("comparison_failed")}, false, []string{"The source branch", "The branches can&#39;t be compared right now"}},
		"later reason":           {&webui.Movement{Outdated: true, SourceMoved: yes, Reason: forward("later")}, false, []string{"The source branch", "The branches can&#39;t be compared right now"}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newRegisterEnv(t)
			e.moved(tt.movement, tt.refreshable)
			check := func(notices []string, form bool) {
				t.Helper()
				w, body := e.b.get(t, e.pod, secretPull)
				e.check(t, w, body, http.StatusOK)
				got := strings.Split(body, `<p class="notice">`)[1:]
				if len(got) != len(notices) {
					t.Fatalf("%d notices, want %d:\n%s", len(got), len(notices), body)
				}
				for i, want := range notices {
					if !strings.HasPrefix(got[i], want) {
						t.Errorf("notice %d doesn't start with %q:\n%s", i, want, got[i])
					}
				}
				if got := registerForms["refresh"].read(t, body) != nil; got != form {
					t.Errorf("form to refresh %v, want %v:\n%s", got, form, body)
				}
			}
			check(tt.notices, tt.refreshable)

			// Someone who can't write sees the same guidance, but no form.
			e.store.writeAccess = writeDenied
			check(tt.notices, false)

			// In another state the page gives no advice, and the movement can be unknown.
			e.store.writeAccess = nil
			var generic []string
			if tt.movement.Outdated {
				generic = []string{"A branch has moved or is gone " + recorded}
			}
			for _, state := range []string{"merging", "merged", "closed"} {
				e.moved(tt.movement, tt.refreshable)
				e.pulls.details.State = state
				check(tt.notices[:min(len(tt.notices), len(generic))], false)
				e.pulls.details.Movement, e.pulls.details.Refreshable = nil, false
				check(generic, false)
			}
		})
	}
}

// The registration of the first account can be pending, and the list doesn't show it.
func TestOpenOtherAccount(t *testing.T) {
	e := newRegisterEnv(t)
	f := registerForms["open"]
	form := e.load(t, f)
	e.registers.before = errors.New("pending")
	form = f.again(t, e.submit(t, f, form, http.StatusServiceUnavailable), form)

	e.registers.before = nil
	e.store.caller = callerAnswer("human", profileSubject, "01JF0000000000000000000009")
	body := e.submit(t, f, form, http.StatusForbidden)
	contains(t, body, f.nothing, "may still open one that the list doesn&#39;t show yet", "could open a second pull request")
	f.gone(t, body, form)
}

func TestRefresh(t *testing.T) {
	e := newRegisterEnv(t)
	f := registerForms["refresh"]
	form, late := e.load(t, f), e.load(t, f)
	e.submit(t, f, form, http.StatusSeeOther)
	got := e.registers.refreshed[form.Get("idempotency_key")]
	if got.Org != "acme" || got.Repo != "secret" || got.PullRequestID != pullID || got.VersionID != testVersionID {
		t.Errorf("refreshed %+v", got)
	}

	// A retry keeps its version when another one is current, and another form loses.
	e.pulls.details.VersionID = testRepository
	e.submit(t, f, form, http.StatusSeeOther)
	body := e.submit(t, f, late, http.StatusConflict)
	contains(t, body, "added no version")
	f.gone(t, body, late)
}

// Registering can take storage longer than a page may take.
func TestRegisterDeadline(t *testing.T) {
	for kind, f := range registerForms {
		t.Run(kind, func(t *testing.T) {
			e := newRegisterEnv(t)
			e.submit(t, f, e.load(t, f), http.StatusSeeOther)
			if e.registers.left < 90*time.Second || e.registers.left > 95*time.Second {
				t.Errorf("%s until the deadline, want 90 to 95 seconds", e.registers.left)
			}
		})
	}
}

// TestRegisterRetry loses the reply in every way, and sends the same handle again.
func TestRegisterRetry(t *testing.T) {
	for kind, f := range registerForms {
		t.Run(kind, func(t *testing.T) {
			for status, err := range map[int]error{
				401: refused(401), 403: refused(403), 404: refused(404), 429: refused(429), 503: errors.New("step failed"),
			} {
				t.Run(http.StatusText(status), func(t *testing.T) {
					e := newRegisterEnv(t)
					form := e.load(t, f)
					e.registers.after = err
					body := e.submit(t, f, form, status)
					contains(t, body, f.maybe)
					if strings.Contains(body, f.nothing) {
						t.Errorf("the page denies the change:\n%s", body)
					}
					if signIn := strings.Contains(body, `<a href="/-/login" target="_blank" rel="noopener">Sign in again</a>`); signIn != (status == 401 || status == 403) {
						t.Errorf("sign-in link %v:\n%s", signIn, body)
					}

					e.registers.after = nil
					e.submit(t, f, f.again(t, body, form), http.StatusSeeOther)
					if e.registers.stored() != 1 || e.registers.accepted != 2 {
						t.Errorf("%d results of %d posts, want 1 of 2", e.registers.stored(), e.registers.accepted)
					}
				})
			}
		})
	}
}

// TestRegisterRetryStaleToken loses a reply and retries on another pod once the form
// token is stale. The first retry changes nothing and says that the lost attempt may
// have worked, and the second gets the result.
func TestRegisterRetryStaleToken(t *testing.T) {
	signIn := func(t *testing.T, e *registerEnv) { t.Helper(); e.signIn(t, e.b) }
	newKey := func(_ *testing.T, e *registerEnv) { e.auth.CSRFKey = [32]byte{9} }
	for name, changes := range map[string][]func(*testing.T, *registerEnv){
		"new sign-in":             {signIn},
		"new key":                 {newKey},
		"new sign-in and new key": {signIn, newKey},
	} {
		t.Run(name, func(t *testing.T) {
			for kind, f := range registerForms {
				t.Run(kind, func(t *testing.T) {
					e := newRegisterEnv(t)
					form := e.load(t, f)
					e.registers.after = errors.New("reply lost")
					lost := f.again(t, e.submit(t, f, form, http.StatusServiceUnavailable), form)
					e.registers.after = nil
					for _, change := range changes {
						change(t, e)
					}
					e.pod = e.pullPod(newPullStore())

					body := e.submit(t, f, lost, http.StatusForbidden)
					contains(t, body, "Form out of date", f.nothing, f.maybe)
					fresh := f.again(t, body, form)
					if fresh.Get("csrf") == lost.Get("csrf") || e.registers.accepted != 1 {
						t.Errorf("a stale token was repeated or accepted, %d posts", e.registers.accepted)
					}
					e.submit(t, f, fresh, http.StatusSeeOther)
					if e.registers.stored() != 1 {
						t.Errorf("%d results, want 1", e.registers.stored())
					}
				})
			}
		})
	}
}

// TestRegisterRetryOtherAccount loses the reply to a stored result and sends its handle
// as another account, first with a stale form token and then with one of that account's
// own session. Only the first account gets the result.
func TestRegisterRetryOtherAccount(t *testing.T) {
	for kind, f := range registerForms {
		t.Run(kind, func(t *testing.T) {
			e := newRegisterEnv(t)
			form := e.load(t, f)
			e.registers.after = errors.New("reply lost")
			lost := f.again(t, e.submit(t, f, form, http.StatusServiceUnavailable), form)
			e.registers.after = nil
			if e.registers.stored() != 1 || e.registers.accepted != 1 {
				t.Fatalf("%d results of %d posts before the retry, want 1 of 1", e.registers.stored(), e.registers.accepted)
			}

			first := maps.Clone(e.b)
			e.signIn(t, e.b)
			e.store.caller = callerAnswer("human", profileSubject, otherAccount)
			own := maps.Clone(lost)
			own.Set("csrf", e.load(t, f).Get("csrf"))
			for name, retry := range map[string]url.Values{"stale token": lost, "own token": own} {
				body := e.submit(t, f, retry, http.StatusForbidden)
				contains(t, body, "belongs to another account", f.nothing, "An earlier attempt may have")
				f.gone(t, body, lost)
				if e.registers.stored() != 1 || e.registers.accepted != 1 {
					t.Errorf("%s: %d results of %d posts, want 1 of 1", name, e.registers.stored(), e.registers.accepted)
				}
			}

			e.b = first
			e.store.caller = callerAnswer("human", profileSubject, profileAccount)
			e.submit(t, f, lost, http.StatusSeeOther)
			if e.registers.stored() != 1 || e.registers.accepted != 2 {
				t.Errorf("%d results of %d posts, want 1 of 2", e.registers.stored(), e.registers.accepted)
			}
		})
	}
}

// Another login of the account keeps the handle, because only the first login can
// finish the registration and a new key could make a second one.
func TestRegisterOtherLogin(t *testing.T) {
	for kind, f := range registerForms {
		t.Run(kind, func(t *testing.T) {
			e := newRegisterEnv(t)
			form := e.load(t, f)
			e.registers.before = fmt.Errorf("%w: %w", webui.ErrOtherLogin, refused(http.StatusConflict))
			body := e.submit(t, f, form, http.StatusConflict)
			contains(t, body, "Another login of your account", `<a href="/-/login" target="_blank" rel="noopener">Sign in again</a>`)
			form = f.again(t, body, form)

			e.registers.before = nil
			e.signIn(t, e.b)
			form = f.again(t, e.submit(t, f, form, http.StatusForbidden), form)
			e.submit(t, f, form, http.StatusSeeOther)
		})
	}
}

func TestRegisterRefused(t *testing.T) {
	set := func(name, value string) func(*registerEnv, url.Values) {
		return func(_ *registerEnv, v url.Values) { v.Set(name, value) }
	}
	before := func(err error) func(*registerEnv, url.Values) {
		return func(e *registerEnv, _ url.Values) { e.registers.before = err }
	}
	const kept, gone = true, false
	for name, tt := range map[string]struct {
		change func(*registerEnv, url.Values)
		status int
		handle bool
		want   string
	}{
		"other key":        {set("idempotency_key", strings.Repeat("A", 43)), 403, gone, "belongs to another account"},
		"other repository": {func(e *registerEnv, _ url.Values) { e.registers.repository = testVersionID }, 403, gone, "belongs to another account"},
		"other account": {func(e *registerEnv, _ url.Values) {
			e.store.caller = callerAnswer("human", profileSubject, "01JF0000000000000000000009")
		}, 403, gone, "belongs to another account"},
		"wrong token":       {set("csrf", "x"), 403, kept, "Form out of date"},
		"malformed key":     {set("idempotency_key", "SECRET"), 400, gone, "malformed"},
		"unknown field":     {set("SECRET", "SECRET"), 400, gone, "malformed"},
		"over 64 KiB":       {set("csrf", strings.Repeat("x", 64<<10)), 413, gone, ""},
		"signed out":        {func(e *registerEnv, _ url.Values) { delete(e.b, sessionCookie) }, 401, kept, "Session ended"},
		"session ended":     {func(e *registerEnv, _ url.Values) { e.store.exchangeStatus = 401 }, 401, kept, "Session ended"},
		"forge secret":      {func(e *registerEnv, _ url.Values) { e.store.exchangeStatus = 403 }, 503, kept, "not confirmed"},
		"write denied":      {func(e *registerEnv, _ url.Values) { e.store.writeAccess = writeDenied }, 403, kept, "write access"},
		"no ReadSelf":       {func(e *registerEnv, _ url.Values) { e.store.caller = callerStatus(403) }, 403, kept, "write access"},
		"bad branches":      {before(refused(422)), 422, kept, "common history"},
		"storage refused":   {before(fmt.Errorf("%w: %w", webui.ErrNotPending, refused(409))), 409, gone, "Storage refused to register"},
		"not registrable":   {before(fmt.Errorf("%w: %w", webui.ErrUnregistrable, refused(422))), 422, gone, "/-/forge/v1/repos/acme/secret/pulls"},
		"still registering": {before(errors.New("pending")), 503, kept, "earlier attempt"},
	} {
		t.Run(name, func(t *testing.T) {
			for kind, f := range registerForms {
				t.Run(kind, func(t *testing.T) {
					e := newRegisterEnv(t)
					form := e.load(t, f)
					tt.change(e, form)
					body := e.submit(t, f, form, tt.status)
					contains(t, body, tt.want)
					switch {
					case tt.handle:
						f.again(t, body, form)
					case f.read(t, body) != nil:
						t.Errorf("the page offers a form that can't succeed:\n%s", body)
					case tt.status == 409 || tt.status == 422 || tt.status == 403:
						f.gone(t, body, form)
					}
					if e.registers.stored() != 0 {
						t.Error("a refused form changed something")
					}
				})
			}
		})
	}
}

// A conflict without a reason is final for a refresh. For the form to open it means
// that the key was used with other values, as in TestOpenRetryMistyped.
func TestRefreshConflict(t *testing.T) {
	e := newRegisterEnv(t)
	f := registerForms["refresh"]
	form := e.load(t, f)
	e.registers.before = refused(http.StatusConflict)
	body := e.submit(t, f, form, http.StatusConflict)
	contains(t, body, "already used for another request")
	f.gone(t, body, form)
}

// A pending merge can be canceled, so the page keeps the form. The registration of an
// earlier attempt can be pending, and only the same key can finish it.
func TestRefreshMerging(t *testing.T) {
	f := registerForms["refresh"]
	for name, end := range map[string]error{"canceled": nil, "merged": refused(http.StatusConflict)} {
		t.Run(name, func(t *testing.T) {
			e := newRegisterEnv(t)
			form := e.load(t, f)
			e.registers.before = errors.New("pending")
			form = f.again(t, e.submit(t, f, form, http.StatusServiceUnavailable), form)

			e.registers.before = fmt.Errorf("%w: %w", webui.ErrMerging, refused(http.StatusConflict))
			for range 2 {
				body := e.submit(t, f, form, http.StatusConflict)
				contains(t, body, "Merge pending", "This repeats the same request")
				if strings.Contains(body, f.link) {
					t.Errorf("the page treats a pending merge as final:\n%s", body)
				}
				form = f.again(t, body, form)
			}

			e.registers.before = end
			if end == nil {
				e.submit(t, f, form, http.StatusSeeOther)
				if _, ok := e.registers.refreshed[form.Get("idempotency_key")]; !ok || e.registers.stored() != 1 {
					t.Errorf("refreshed %v, want one version under the first key", e.registers.refreshed)
				}
				return
			}
			body := e.submit(t, f, form, http.StatusConflict)
			contains(t, body, "closed, merged or refreshed")
			f.gone(t, body, form)
		})
	}
}

// Only the fields of the form to open can be at fault after its handle is known to
// be well-formed.
func TestOpenFieldsRefused(t *testing.T) {
	f := registerForms["open"]
	for name, tt := range map[string]struct {
		field, value string
		status       int
	}{
		"9000 quotes": {"description", "SECRET" + strings.Repeat(`"`, 9000), 413},
		"not UTF-8":   {"title", "SECRET\xff", 400},
	} {
		e := newRegisterEnv(t)
		form := e.load(t, f)
		form.Set(tt.field, tt.value)
		f.again(t, e.submit(t, f, form, tt.status), form)

		// Without a match, the same form loses its handle.
		form.Set("context", strings.Repeat("A", 64))
		f.gone(t, e.submit(t, f, form, http.StatusForbidden), form)
		if e.registers.stored() != 0 {
			t.Errorf("%s: a refused form opened something", name)
		}
	}
}

func TestRegisterOriginAndPath(t *testing.T) {
	for kind, f := range registerForms {
		t.Run(kind, func(t *testing.T) {
			e := newRegisterEnv(t)
			form := e.load(t, f)
			calls := len(e.store.calls)
			for name, headers := range map[string]map[string]string{
				"other site": {"Origin": "https://evil.example.com", "Sec-Fetch-Site": "cross-site"},
				"sibling":    {"Origin": "null", "Sec-Fetch-Site": "same-site"},
				"null alone": {"Origin": "null"},
				"nothing":    {},
			} {
				r := f.request(t, form)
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
			bad := f
			bad.path = strings.Replace(f.path, "secret", "secret.git", 1)
			w, body := e.b.do(t, e.pod, bad.request(t, form))
			e.check(t, w, body, http.StatusNotFound)
			if e.registers.stored() != 0 || len(e.store.calls) != calls {
				t.Error("a refused request reached storage or changed something")
			}
		})
	}
}

// The forms are only on the pages where they can work, and the pages stay readable
// without them.
func TestRegisterFormsHidden(t *testing.T) {
	for name, tt := range map[string]struct {
		change        func(*registerEnv)
		open, refresh bool
		note          string
	}{
		"outdated":     {func(*registerEnv) {}, true, true, ""},
		"current":      {func(e *registerEnv) { e.moved(&webui.Movement{FastForward: new("possible")}, false) }, true, false, ""},
		"closed":       {func(e *registerEnv) { e.pulls.details.State = "closed" }, true, false, ""},
		"merging":      {func(e *registerEnv) { e.pulls.details.State = "merging" }, true, false, ""},
		"merged":       {func(e *registerEnv) { e.pulls.details.State = "merged" }, true, false, ""},
		"write denied": {func(e *registerEnv) { e.store.writeAccess = writeDenied }, false, false, "You can&#39;t open pull requests here."},
		"no account":   {func(e *registerEnv) { e.store.caller = callerAnswer("human", profileSubject, nil) }, false, false, "You can&#39;t open pull requests here."},
		"outage":       {func(e *registerEnv) { e.store.writeAccess = callerStatus(503) }, false, false, "You can&#39;t open a pull request right now."},
	} {
		t.Run(name, func(t *testing.T) {
			e := newRegisterEnv(t)
			tt.change(e)
			w, body := e.b.get(t, e.pod, pullsPath)
			e.check(t, w, body, http.StatusOK)
			contains(t, body, "Add search", tt.note)
			if got := registerForms["open"].read(t, body) != nil; got != tt.open {
				t.Errorf("form to open %v, want %v:\n%s", got, tt.open, body)
			}
			w, body = e.b.get(t, e.pod, secretPull)
			e.check(t, w, body, http.StatusOK)
			if got := registerForms["refresh"].read(t, body) != nil; got != tt.refresh {
				t.Errorf("form to refresh %v, want %v:\n%s", got, tt.refresh, body)
			}
		})
	}

	// A session that storage refuses costs the page, as with a comment form.
	e := newRegisterEnv(t)
	e.store.writeAccess = callerStatus(http.StatusUnauthorized)
	w, body := e.b.get(t, e.pod, pullsPath)
	e.check(t, w, body, http.StatusUnauthorized)
	if strings.Contains(body, "Add search") {
		t.Errorf("the page of a refused session shows a pull request:\n%s", body)
	}
}

// The other forms don't turn these on.
func TestRegisterOff(t *testing.T) {
	for kind, f := range registerForms {
		t.Run(kind, func(t *testing.T) {
			e := newRegisterEnv(t)
			form := e.load(t, f)
			e.auth.OpenPull, e.auth.RefreshPull = nil, nil
			e.pod = e.pullPod(e.pulls)
			if _, body := e.b.get(t, e.pod, f.page); f.read(t, body) != nil || strings.Contains(body, "open pull requests here") {
				t.Errorf("the page offers a form or a note:\n%s", body)
			}
			w, _ := e.b.do(t, e.pod, f.request(t, form))
			if w.Code != http.StatusMethodNotAllowed && w.Code != http.StatusNotFound || e.registers.stored() != 0 {
				t.Errorf("status %d with %d results", w.Code, e.registers.stored())
			}
		})
	}
}

// The refresh form shares the page with formatted text, signatures and the other
// forms, and none of them replaces another. Neither form takes the other's fields.
func TestRefreshBesideOtherParts(t *testing.T) {
	e := newRegisterEnv(t)
	f := registerForms["refresh"]
	formatter := &fakeFormatter{}
	e.formatter = formatter.format
	var err error
	review := newReview()
	review.Changes.Commits[0] = signed(review.Changes.Commits[0], storageapiv1.SignatureResultStateVerified, profileAccount)
	e.auth.ReadReview = readReview(review, &err)
	e.describe("*Why*")
	e.pod = e.pullPod(e.pulls)

	_, body := e.b.get(t, e.pod, f.page)
	contains(t, body, `<section class="md" dir="auto"><i>*Why*</i></section>`, `<section class="md" dir="auto"><i>Why?</i>`, `<table class="unified"`)
	if labels(t, body) == "" {
		t.Errorf("no signature in:\n%s", body)
	}
	form, edit := f.read(t, body), descriptionForm(t, body)
	if form == nil || edit == nil || commentForm(t, body) == nil {
		t.Fatalf("a form is missing in:\n%s", body)
	}

	e.sendDescription(t, form, http.StatusBadRequest)
	e.submit(t, f, edit, http.StatusBadRequest)
	if e.registers.stored() != 0 || len(e.edits.pulls) != 0 {
		t.Error("a form took the fields of the other")
	}
	e.submit(t, f, form, http.StatusSeeOther)
	e.sendDescription(t, edit, http.StatusSeeOther)
	if len(e.registers.refreshed) != 1 || len(e.edits.pulls) != 1 {
		t.Errorf("%d refreshes and %d edits, want one of each", len(e.registers.refreshed), len(e.edits.pulls))
	}
}
