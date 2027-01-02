package webui_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	organizationsPage = "/-/organizations"

	memberOrgID  = "01JF0000000000000000000011"
	memberOrgID2 = "01JF0000000000000000000012"
	memberTeamID = "01JF0000000000000000000013"

	ownMemberships = `{"organizations":[` +
		`{"id":"` + memberOrgID + `","name":"netic","role":"owner","source":"operator","teams":[{"id":"` + memberTeamID + `","name":"platform","source":"operator"}]},` +
		`{"id":"` + memberOrgID2 + `","name":"research","role":"member","source":"operator","teams":[]}]}`
)

func TestOrganizationsPage(t *testing.T) {
	const unavailable = "Organizations unavailable"
	own := callerBody(200, ownMemberships)
	for name, tt := range map[string]struct {
		memberships http.HandlerFunc
		change      func(e *authEnv, b browser)

		status int
		body   string
		log    string
	}{
		"own":  {memberships: own, status: 200, body: `<a href="/netic">netic</a></td><td>Owner</td><td><div>platform</div></td></tr>`},
		"none": {memberships: callerBody(200, `{"organizations":[]}`), status: 200, body: "You don't belong to any organization."},

		"old server":   {status: 404, body: "<h1>Not found</h1>"},
		"denied":       {memberships: callerStatus(403), status: 403, body: "Access denied"},
		"busy":         {memberships: callerStatus(429), status: 503, body: unavailable, log: "status 429"},
		"failed":       {memberships: callerStatus(500), status: 503, body: unavailable, log: "status 500"},
		"cut":          {memberships: callerCut, status: 503, body: unavailable, log: "status 0"},
		"no list":      {memberships: callerBody(200, `{}`), status: 503, body: unavailable, log: "status 0"},
		"hostile name": {memberships: callerBody(200, strings.Replace(ownMemberships, "netic", "<b>netic", 1)), status: 503, body: unavailable, log: "status 0"},

		"token refused":   {memberships: callerStatus(401), status: 401, body: "Session ended"},
		"session expired": {memberships: own, change: func(e *authEnv, _ browser) { e.store.exchangeStatus = 401 }, status: 401, body: "Session ended"},
		"exchange 403":    {memberships: own, change: func(e *authEnv, _ browser) { e.store.exchangeStatus = 403 }, status: 503, body: "Sign-in unavailable"},
		"exchange 404":    {memberships: own, change: func(e *authEnv, _ browser) { e.store.exchangeStatus = 404 }, status: 503, body: "Sign-in unavailable"},
		"signed out":      {memberships: own, change: func(_ *authEnv, b browser) { delete(b, sessionCookie) }, status: 401, body: "Sign in to see your organizations"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAuthEnv(t)
			b := browser{}
			e.signIn(t, b)
			if tt.memberships != nil {
				e.store.memberships = func(w http.ResponseWriter, r *http.Request) {
					if r.URL.RawQuery != "limit=30" {
						t.Errorf("storage got the query %q", r.URL.RawQuery)
					}
					tt.memberships(w, r)
				}
			}
			if tt.change != nil {
				tt.change(e, b)
			}

			// The query must not select an account. This pod has no database and no SSH.
			before := b[sessionCookie]
			w, body := b.get(t, e.pods[0], organizationsPage+"?account_id="+profileAccount+"&subject=other")
			if w.Code != tt.status {
				t.Errorf("status %d, want %d", w.Code, tt.status)
			}
			contains(t, body, tt.body)
			for text, want := range map[string]bool{
				"netic</a>":                   name == "own",
				"You don't belong to any":     name == "none",
				"Operators of this server":    tt.status == http.StatusOK,
				"Sign in again":               tt.body == "Session ended",
				`href="/-/login">Sign in</a>`: name == "signed out",
			} {
				if got := strings.Contains(body, text); got != want {
					t.Errorf("%q on the page: %v, want %v\n%s", text, got, want, body)
				}
			}
			if got := w.Header().Get("Retry-After"); (got == "10") != (tt.status == http.StatusServiceUnavailable) {
				t.Errorf("Retry-After %q with status %d", got, tt.status)
			}
			if b[sessionCookie] != before {
				t.Error("the session cookie changed")
			}
			if n := len(e.store.public.requests); n != 0 {
				t.Errorf("%d anonymous requests, want none", n)
			}

			log := e.logs.String()
			if !strings.Contains(log, tt.log) || tt.status == http.StatusOK && log != "" {
				t.Errorf("no %q in the log:\n%s", tt.log, log)
			}
			if strings.Contains(log, "netic") || strings.Contains(log, "platform") {
				t.Errorf("a membership is in the log:\n%s", log)
			}
			for _, s := range append(e.store.tokens(), profileAccount, memberOrgID, memberOrgID2, memberTeamID, "storage detail") {
				if strings.Contains(log+body, s) {
					t.Errorf("%q in the log or the page:\n%s\n%s", s, log, body)
				}
			}
		})
	}
}

func TestOrganizationsPageInvalidSession(t *testing.T) {
	e := newAuthEnv(t)
	signedIn := browser{}
	e.signIn(t, signedIn)
	e.store.memberships = callerBody(200, ownMemberships)
	headers := badCookieHeaders(sessionCookie, signedIn[sessionCookie])
	headers["empty"] = []string{sessionCookie + "="}
	headers["no secret"] = []string{sessionCookie + "=01J00000000000000000000000"}

	e.store.calls = nil
	for name, cookies := range headers {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, organizationsPage, nil)
			r.Header["Cookie"] = cookies
			w, body := (browser{}).do(t, e.pods[0], r)
			if w.Code != http.StatusUnauthorized {
				t.Errorf("status %d, want 401", w.Code)
			}
			contains(t, body, "Session ended", "Sign in again")
		})
	}
	if len(e.store.calls) != 0 || len(e.store.public.requests) != 0 {
		t.Errorf("session requests %v, %d anonymous requests, want none", e.store.calls, len(e.store.public.requests))
	}
}

func TestOrganizationsTimeout(t *testing.T) {
	e := newAuthEnv(t)
	b := browser{}
	e.signIn(t, b)
	synctest.Test(t, func(t *testing.T) {
		const storageURL = "https://git.example.com"
		hc := &http.Client{Transport: slowTransport{e.store, map[string]time.Duration{"/-/api/v1/caller/memberships": time.Hour}}}
		e.api = client.New(storageURL, nil, hc)
		e.auth.Sessions = client.NewSessions(storageURL, forgeSecret, hc)
		start := time.Now()
		w, body := b.get(t, e.pod(e.auth), organizationsPage)
		if took := time.Since(start); w.Code != http.StatusServiceUnavailable || took != 40*time.Second {
			t.Errorf("status %d after %v, want 503 after 40s", w.Code, took)
		}
		contains(t, body, "Organizations unavailable")
		contains(t, e.logs.String(), "timeout true")
	})
}

// TestOrganizationsTab checks that the links to the page follow what storage advertised
// last, and that only the page itself reads memberships.
func TestOrganizationsTab(t *testing.T) {
	const (
		tab      = `<a href="/-/organizations">Organizations</a>`
		current  = `<a href="/-/organizations" aria-current="page">Organizations</a>`
		fallback = `<a class="account" href="/-/organizations">Account settings</a>`
		profile  = `<a href="/-/profile">Profile</a>`
		sshKeys  = `<a href="/-/ssh-keys">SSH keys</a>`
	)
	e := newAuthEnv(t)
	b := browser{}
	e.signIn(t, b)
	e.store.caller = callerAnswer("human", profileSubject, profileAccount)
	reads := 0
	e.store.memberships = func(w http.ResponseWriter, r *http.Request) {
		reads++
		callerBody(200, ownMemberships)(w, r)
	}

	// bare has no profiles and no SSH. Both pods share one sessions client.
	bare := e.pods[0]
	e.auth.SSHLoginURL = "https://git.example.com/-/ssh/login"
	pod := e.lookupPod(t, func(context.Context, string) (string, error) { return "kn_netic_dk", nil })

	// Each step starts with what the one before it learned.
	for _, tt := range []struct {
		name       string
		advertised []string
		exchange   int
		want       bool
	}{
		{name: "older server"},
		{name: "supported", advertised: []string{"1"}, want: true},
		{name: "outage keeps the links", exchange: http.StatusServiceUnavailable, want: true},
		{name: "support removed"},
		{name: "outage shows no links", advertised: []string{"1"}, exchange: http.StatusServiceUnavailable},
		{name: "supported again", advertised: []string{"1"}, want: true},
		{name: "repeated header", advertised: []string{"1", "1"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e.store.advertised, e.store.exchangeStatus, e.store.calls = tt.advertised, tt.exchange, nil
			_, body := b.get(t, bare, "/acme")
			if strings.Contains(body, fallback) != tt.want || strings.Contains(body, "Account settings") != tt.want {
				t.Errorf("link in the header, want %v:\n%s", tt.want, body)
			}
			for _, page := range []struct{ path, other string }{{"/-/profile", sshKeys}, {"/-/ssh-keys", profile}} {
				_, body := b.get(t, pod, page.path)
				contains(t, body, page.other)
				if got := strings.Contains(body, tab); got != tt.want {
					t.Errorf("tab on %s: %v, want %v\n%s", page.path, got, tt.want, body)
				}
			}
			if n := len(e.store.calls); n != 2 {
				t.Errorf("session requests %v, want one each for /acme and the profile", e.store.calls)
			}
		})
	}

	e.store.advertised = []string{"1"}
	b.get(t, pod, "/acme")
	for _, target := range []string{"/acme", "/-/ssh-keys"} {
		if _, body := (browser{}).get(t, pod, target); strings.Contains(body, organizationsPage) {
			t.Errorf("an anonymous visitor gets a link on %s:\n%s", target, body)
		}
	}
	if reads != 0 {
		t.Errorf("other pages read memberships %d times", reads)
	}

	e.store.calls = nil
	_, body := b.get(t, pod, organizationsPage)
	contains(t, body, current, profile, sshKeys)
	if reads != 1 || len(e.store.calls) != 1 {
		t.Errorf("the page read memberships %d times and sent the session requests %v, want one of each", reads, e.store.calls)
	}

	e.store.memberships = callerStatus(http.StatusInternalServerError)
	w, body := b.get(t, pod, organizationsPage)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("outage of the route: status %d, want 503", w.Code)
	}
	contains(t, body, current, profile, sshKeys)

	// The route is gone although storage still advertises it.
	e.store.memberships = nil
	w, body = b.get(t, pod, organizationsPage)
	if w.Code != http.StatusNotFound || strings.Contains(body, `href="`+organizationsPage) {
		t.Errorf("no route: status %d, want 404 without the tab\n%s", w.Code, body)
	}
	contains(t, body, "Not found", profile, sshKeys)
	if _, body := b.get(t, bare, organizationsPage); strings.Contains(body, "Account settings") {
		t.Errorf("no route: the header links to the page:\n%s", body)
	}
}
