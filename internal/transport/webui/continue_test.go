package webui_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/transport/webui"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	storageOrigin = "https://git.example.com:8443"
	mergeTicket   = "dGlja2V0-_"
)

var (
	continuation = strings.Repeat("aB3-_x", 11)[:64]
	continueURL  = mergePath + "/" + continuation
)

// continueEnv has a pod with the link's route. asked are the requests that passed the
// checks of access.
type continueEnv struct {
	*mergeEnv
	asked []webui.MergeContinuation
	err   error

	// linked are the requests for a link that passed the same checks.
	linked  []webui.MergeContinuation
	linkErr error

	// during runs while such a request looks for the merge.
	during func(context.Context)
}

func newContinueEnv(t *testing.T) *continueEnv {
	t.Helper()
	e := &continueEnv{mergeEnv: newMergeEnv(t)}
	e.auth.StorageOrigin = storageOrigin
	e.pulls.details.RepositoryID = testRepository
	e.pulls.details.MergeBaseOID = e.pulls.details.TargetOID // A fast-forward.
	for i := range e.store.private.repos {
		e.store.private.repos[i].Id = testRepository
	}
	e.auth.MergeTicket = func(ctx context.Context, c *client.Client, p webui.MergeContinuation) (string, error) {
		noForm := func(string, string) error { return nil }
		if err := checkForm(ctx, c, testRepository, noForm, p.WriteAccess); err != nil {
			return "", err
		}
		e.asked = append(e.asked, p)
		return mergeTicket, e.err
	}
	e.auth.MergeLink = func(ctx context.Context, c *client.Client, p webui.MergeContinuation) (string, error) {
		noForm := func(string, string) error { return nil }
		if err := checkForm(ctx, c, testRepository, noForm, p.WriteAccess); err != nil {
			return "", err
		}
		e.linked = append(e.linked, p)
		if e.during != nil {
			e.during(ctx)
		}
		if e.linkErr != nil {
			return "", e.linkErr
		}
		return continuation, nil
	}
	e.pod = e.pullPod(e.pulls)
	return e
}

func linkRequest(t *testing.T, target string) *http.Request {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	return r
}

// follow sends r and makes the checks that hold for every answer. Only a 303 names
// storage and holds the ticket, and only in its Location.
func (e *continueEnv) follow(t *testing.T, r *http.Request, status int) string {
	t.Helper()
	w, body := e.b.do(t, e.pod, r)
	e.check(t, w, body, status)
	h := w.Result().Header
	want := ""
	if status == http.StatusSeeOther {
		want = storageOrigin + "/-/review/merge?ticket=" + mergeTicket
		if body != "" || h.Get("Content-Type") != "" {
			t.Errorf("a redirect with the type %q and the body %q", h.Get("Content-Type"), body)
		}
	}
	if got := strings.Join(h.Values("Location"), " "); got != want {
		t.Errorf("Location %q, want %q", got, want)
	}
	h.Del("Location")
	for name, values := range h {
		if strings.Contains(strings.Join(values, " "), mergeTicket) {
			t.Errorf("the ticket is in %s", name)
		}
	}
	for _, s := range []string{mergeTicket, continuation} {
		if strings.Contains(body+e.logs.String(), s) {
			t.Errorf("%q in the page or the log:\n%s\n%s", s, body, e.logs.String())
		}
	}
	for name, want := range map[string]string{
		"Content-Security-Policy": "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'",
		"Cache-Control":           "no-store",
		"Referrer-Policy":         "no-referrer",
		"Set-Cookie":              "",
	} {
		if got := strings.Join(h.Values(name), " "); got != want {
			t.Errorf("%s %q, want %q", name, got, want)
		}
	}
	return body
}

// Each use of the link redirects to the configured origin, whatever host the request
// names.
func TestContinueMerge(t *testing.T) {
	e := newContinueEnv(t)
	for _, host := range []string{"", "evil.example.com"} {
		r := linkRequest(t, continueURL)
		if host != "" {
			r.Host = host
			r.Header.Set("X-Forwarded-Host", host)
		}
		e.follow(t, r, http.StatusSeeOther)
	}
	if len(e.asked) != 2 || len(e.merges.reserved) != 0 {
		t.Fatalf("%d ticket requests and %d reservations, want two and none", len(e.asked), len(e.merges.reserved))
	}
	if got := e.asked[0]; got.Org != "acme" || got.Repo != "secret" || got.PullRequestID != pullID ||
		got.Continuation != continuation || got.CSRFKey != e.auth.CSRFKey {
		t.Errorf("asked for %+v", got)
	}
}

func TestContinueMergeSite(t *testing.T) {
	e := newContinueEnv(t)
	calls := len(e.store.calls)
	for name, tt := range map[string]struct {
		sites []string
		ok    bool
	}{
		"same origin":      {[]string{"same-origin"}, true},
		"none":             {[]string{"none"}, true},
		"missing":          {nil, false},
		"empty":            {[]string{""}, false},
		"same site":        {[]string{"same-site"}, false},
		"cross site":       {[]string{"cross-site"}, false},
		"other case":       {[]string{"Same-Origin"}, false},
		"twice":            {[]string{"same-origin", "same-origin"}, false},
		"both":             {[]string{"none", "same-origin"}, false},
		"list":             {[]string{"same-origin, none"}, false},
		"surrounded space": {[]string{" same-origin"}, false},
	} {
		if tt.ok {
			r := linkRequest(t, continueURL)
			r.Header["Sec-Fetch-Site"] = tt.sites
			e.follow(t, r, http.StatusSeeOther)
			if len(e.asked) != 1 {
				t.Errorf("%s: %d ticket requests, want one", name, len(e.asked))
			}
			e.asked, calls = nil, len(e.store.calls)
			continue
		}

		// The site counts before a query or a malformed continuation, which are a 404.
		for _, target := range []string{continueURL, continueURL + "?x=SECRET", mergePath + "/" + continuation[:63]} {
			r := linkRequest(t, target)
			r.Header["Sec-Fetch-Site"] = tt.sites

			// The forge's own Origin doesn't replace the header.
			r.Header.Set("Origin", e.auth.Origin)
			body := e.follow(t, r, http.StatusForbidden)
			if href(t, body, "Show the current version") != secretPull {
				t.Errorf("%s, %s: no link to the pull request:\n%s", name, target, body)
			}
			if len(e.asked) != 0 || len(e.store.calls) != calls {
				t.Fatalf("%s, %s: the request reached storage", name, target)
			}
		}
	}
}

func TestContinueMergeMalformed(t *testing.T) {
	e := newContinueEnv(t)
	calls := len(e.store.calls)
	for target, link := range map[string]bool{
		continueURL + "?":                                             true,
		continueURL + "?x=SECRET":                                     true,
		continueURL + "?ticket=SECRET":                                true,
		mergePath + "/" + pullID:                                      true, // the form of an operation ID
		mergePath + "/" + continuation[:63]:                           true,
		mergePath + "/" + continuation + "a":                          true,
		mergePath + "/" + continuation + "%0A":                        true,
		mergePath + "/%2E" + continuation[1:]:                         true,
		"/api/secret/pulls/" + pullID + "/merge/" + continuation:      false,
		"/acme/secret.git/pulls/" + pullID + "/merge/" + continuation: false,
		"/acme/secret/pulls/x/merge/" + continuation:                  false,
	} {
		body := e.follow(t, linkRequest(t, target), http.StatusNotFound)
		if got := strings.Contains(body, `<a href="`+secretPull+`">Show the current version</a>`); got != link {
			t.Errorf("%s: link to the pull request %v, want %v:\n%s", target, got, link, body)
		}
		if link {
			continue
		}

		// A path that can't name a pull request is a 404 before the site counts.
		r := linkRequest(t, target)
		r.Header.Del("Sec-Fetch-Site")
		e.follow(t, r, http.StatusNotFound)
	}
	if len(e.asked) != 0 || len(e.store.calls) != calls {
		t.Error("a malformed link reached storage")
	}
}

func TestContinueMergeRefused(t *testing.T) {
	store := func(change func(*sessionStore)) func(*continueEnv) {
		return func(e *continueEnv) { change(e.store) }
	}
	fails := func(err error) func(*continueEnv) { return func(e *continueEnv) { e.err = err } }
	for name, tt := range map[string]struct {
		change func(*continueEnv)
		status int
		title  string
	}{
		"signed out":        {func(e *continueEnv) { delete(e.b, sessionCookie) }, 401, "Session ended"},
		"session ended":     {store(func(s *sessionStore) { s.exchangeStatus = 401 }), 401, "Session ended"},
		"forge secret":      {store(func(s *sessionStore) { s.exchangeStatus = 403 }), 503, "Merge not confirmed"},
		"no ReadSelf":       {store(func(s *sessionStore) { s.caller = callerStatus(403) }), 403, "Merge not confirmed"},
		"write denied":      {store(func(s *sessionStore) { s.writeAccess = writeDenied }), 403, "Merge not confirmed"},
		"write check fails": {store(func(s *sessionStore) { s.writeAccess = callerStatus(503) }), 503, "Merge not confirmed"},
		"no such merge":     {fails(refused(404)), 404, "No merge to confirm"},
		"ticket refused":    {fails(refused(409)), 409, "Merge not confirmed"},
		"storage busy":      {fails(refused(429)), 429, "Storage busy"},
		"outage":            {fails(errors.New("step failed")), 503, "Merge not confirmed"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newContinueEnv(t)
			tt.change(e)
			body := e.follow(t, linkRequest(t, continueURL), tt.status)
			contains(t, body, "<h1>"+tt.title+"</h1>")
			if href(t, body, "Show the current version") != secretPull {
				t.Errorf("no link to the pull request:\n%s", body)
			}
			if signIn := strings.Contains(body, ">Sign in again</a>"); signIn != (tt.status == 401 || tt.status == 403) {
				t.Errorf("sign-in link %v:\n%s", signIn, body)
			}
			if e.err == nil && len(e.asked) != 0 {
				t.Error("asked for a ticket")
			}
		})
	}
}

// The route needs the form, the ticket function and storage's origin, which is where the
// redirect leads.
func TestContinueMergeOff(t *testing.T) {
	for name, change := range map[string]func(*webui.Auth){
		"no form":   func(a *webui.Auth) { a.MergePull = nil },
		"no ticket": func(a *webui.Auth) { a.MergeTicket = nil },
		"no origin": func(a *webui.Auth) { a.StorageOrigin = "" },
	} {
		e := newContinueEnv(t)
		change(&e.auth)
		e.pod = e.pullPod(e.pulls)
		if w, _ := e.b.do(t, e.pod, linkRequest(t, continueURL)); w.Code != http.StatusNotFound || len(e.asked) != 0 {
			t.Errorf("%s: status %d and %d ticket requests, want 404 and none", name, w.Code, len(e.asked))
		}
	}
}
