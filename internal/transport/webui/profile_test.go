package webui_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	profileIssuer  = "https://idp.example.com"
	profileAccount = "01JF0000000000000000000000"

	// profileSubject is what storage calls idp-subject of profileIssuer. The
	// digest is a known answer that internal/authn tests too.
	profileSubject = "oidc-6e2977ae82314db30124ba2850e1a8d5:idp-subject"
)

func callerAnswer(kind, subject string, account any) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		newStorage().write(w, map[string]any{"kind": kind, "subject": subject, "account_id": account})
	}
}

func callerStatus(status int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { newStorage().error(w, status) }
}

// callerBody answers the caller route with a literal body.
func callerBody(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// callerCut loses the connection in the middle of the answer.
func callerCut(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Length", "200")
	_, _ = io.WriteString(w, `{"kind":"human",`)
}

// validCaller is the body of a human with an account.
const validCaller = `{"kind":"human","subject":"` + profileSubject + `","account_id":"` + profileAccount + `"}`

// profilePod returns a pod of e with profiles on.
func (e *authEnv) profilePod(assign func(context.Context, string, map[string]any) error) http.Handler {
	auth := e.auth
	auth.Issuer = profileIssuer
	auth.AssignProfile = assign
	return e.pod(auth)
}

func TestSignInProfile(t *testing.T) {
	bound := callerAnswer("human", profileSubject, profileAccount)
	for name, tt := range map[string]struct {
		caller    http.HandlerFunc
		change    func(s *sessionStore)
		assignErr error

		status   int
		assigned bool
		log      string
	}{
		"bound account": {caller: bound, status: 303, assigned: true},
		"assign fails":  {caller: bound, assignErr: errors.New("safe text"), status: 303, assigned: true, log: "safe text"},

		"no account":      {caller: callerAnswer("human", profileSubject, nil), status: 303, log: "no human account"},
		"service account": {caller: callerAnswer("service", profileSubject, profileAccount), status: 303, log: "no human account"},
		"unknown kind":    {caller: callerAnswer("workload", profileSubject, profileAccount), status: 303, log: "no human account"},

		"other subject": {caller: callerAnswer("human", profileSubject+"x", profileAccount), status: 400, log: "another subject"},
		"other unbound": {caller: callerAnswer("human", profileSubject+"x", nil), status: 400, log: "another subject"},
		"other issuer":  {caller: callerAnswer("human", "oidc-d36c3be4d3fed734f7d833ccbe7061d3:idp-subject", profileAccount), status: 400, log: "another subject"},
		"no issuer key": {caller: callerAnswer("human", "oidc:idp-subject", profileAccount), status: 400, log: "another subject"},
		"bare subject":  {caller: callerAnswer("human", "idp-subject", profileAccount), status: 400, log: "another subject"},

		"caller 401":       {caller: callerStatus(401), status: 400, log: "status 401"},
		"caller 403":       {caller: callerStatus(403), status: 400, log: "status 403"},
		"caller 404":       {caller: callerStatus(404), status: 303, log: `"status":404`},
		"caller 429":       {caller: callerStatus(429), status: 303, log: `"status":429`},
		"caller 500":       {caller: callerStatus(500), status: 303, log: `"status":500`},
		"caller malformed": {caller: func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"subject":["idp-subject"]}`) }, status: 303, log: "read caller"},
		"token revoked":    {caller: bound, change: func(s *sessionStore) { s.tokenRevoked = true }, status: 400, log: "status 401"},

		"exchange 401":       {caller: bound, change: func(s *sessionStore) { s.exchangeStatus = 401 }, status: 400, log: "refused the new session"},
		"exchange 403":       {caller: bound, change: func(s *sessionStore) { s.exchangeStatus = 403 }, status: 503, log: "Forbidden"},
		"exchange 503":       {caller: bound, change: func(s *sessionStore) { s.exchangeStatus = 503 }, status: 303, log: `"status":503`},
		"exchange malformed": {caller: bound, change: func(s *sessionStore) { s.badToken = true }, status: 303, log: "exchange session"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAuthEnv(t)
			e.store.caller = tt.caller
			if tt.change != nil {
				tt.change(e.store)
			}
			calls := 0
			pod := e.profilePod(func(ctx context.Context, account string, claims map[string]any) error {
				calls++
				want := map[string]any{"email": "person@example.com", "email_verified": true}
				if account != profileAccount || !reflect.DeepEqual(claims, want) {
					t.Errorf("assign got account %q and claims %v", account, claims)
				}
				if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 2*time.Second {
					t.Errorf("deadline %v, %v, want one within 2 seconds", deadline, ok)
				}
				return tt.assignErr
			})

			b := browser{}
			q := e.begin(t, b, pod)
			w, body := b.get(t, pod, "/-/callback?"+q.Encode())
			if w.Code != tt.status || (b[sessionCookie] != "") != (tt.status == http.StatusSeeOther) {
				t.Errorf("status %d, cookies %v, want %d", w.Code, b, tt.status)
			}
			if (calls == 1) != tt.assigned || calls > 1 {
				t.Errorf("assigned %d times, want assigned %v", calls, tt.assigned)
			}

			log := e.logs.String()
			if !strings.Contains(log, tt.log) || (tt.log == "" && log != "") {
				t.Errorf("no %q in the log:\n%s", tt.log, log)
			}
			for _, s := range append(e.store.tokens(), "idp-subject", "person@example.com", profileAccount, "storage detail") {
				if strings.Contains(log+body, s) {
					t.Errorf("%q in the log or the page:\n%s\n%s", s, log, body)
				}
			}
		})
	}
}

// stall waits for d, or until ctx ends.
func stall(ctx context.Context, d time.Duration) error {
	select {
	case <-time.After(d):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// slowTransport calls handler without a network, because synctest's clock
// stands still while a goroutine waits for a connection. It delays the
// requests for the paths in delays.
type slowTransport struct {
	handler http.Handler
	delays  map[string]time.Duration
}

func (s slowTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := stall(r.Context(), s.delays[r.URL.Path]); err != nil {
		return nil, err
	}
	w := httptest.NewRecorder()
	s.handler.ServeHTTP(w, r)
	return w.Result(), nil
}

// TestProfileDeadline checks that one deadline of two seconds covers all steps
// together, and that the cookie lasts for what is left of the session after
// them.
func TestProfileDeadline(t *testing.T) {
	const (
		hang     = time.Hour
		lifetime = 8 * time.Hour
	)
	for name, tt := range map[string]struct {
		exchange, caller, assign time.Duration // The delay of each step.
		lifetime                 time.Duration

		took     time.Duration
		assigned bool
		log      string
	}{
		"all in time":    {exchange: 500 * time.Millisecond, caller: 500 * time.Millisecond, assign: 500 * time.Millisecond, lifetime: lifetime, took: 1500 * time.Millisecond, assigned: true},
		"exchange hangs": {exchange: hang, lifetime: lifetime, took: 2 * time.Second, log: `"step":"exchange session","status":0,"timeout":true`},
		"caller hangs":   {exchange: 1500 * time.Millisecond, caller: hang, lifetime: lifetime, took: 2 * time.Second, log: `"step":"read caller","status":0,"timeout":true`},
		"assign hangs":   {exchange: 900 * time.Millisecond, caller: 900 * time.Millisecond, assign: hang, lifetime: lifetime, took: 2 * time.Second, assigned: true, log: `"step":"assign profile"`},

		"session expires meanwhile": {exchange: hang, lifetime: 2 * time.Second, took: 2 * time.Second, log: "the new session has expired"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAuthEnv(t)
			synctest.Test(t, func(t *testing.T) {
				const storageURL = "https://git.example.com"
				hc := &http.Client{Transport: slowTransport{e.store, map[string]time.Duration{
					"/-/sessions/token": tt.exchange,
					"/-/api/v1/caller":  tt.caller,
				}}}
				e.api = client.New(storageURL, nil, hc)
				e.auth.Sessions = client.NewSessions(storageURL, forgeSecret, hc)
				e.auth.Now = time.Now
				e.store.now, e.store.lifetime = time.Now(), tt.lifetime
				e.store.caller = callerAnswer("human", profileSubject, profileAccount)
				assigned := false
				pod := e.profilePod(func(ctx context.Context, _ string, _ map[string]any) error {
					assigned = true
					return stall(ctx, tt.assign)
				})

				b := browser{}
				q := e.begin(t, b, pod)
				start := time.Now()
				w, _ := b.get(t, pod, "/-/callback?"+q.Encode())
				if took := time.Since(start); took != tt.took {
					t.Errorf("the callback took %v, want %v", took, tt.took)
				}
				if assigned != tt.assigned {
					t.Errorf("assigned %v, want %v", assigned, tt.assigned)
				}

				maxAge := 0
				for _, c := range w.Result().Cookies() {
					if c.Name == sessionCookie {
						maxAge = c.MaxAge
					}
				}
				status, wantAge := http.StatusSeeOther, int((tt.lifetime - tt.took).Seconds())
				if wantAge == 0 {
					status = http.StatusServiceUnavailable
				}
				if w.Code != status || maxAge != wantAge || (b[sessionCookie] != "") != (wantAge > 0) {
					t.Errorf("status %d, Max-Age %d, cookies %v, want %d and %d", w.Code, maxAge, b, status, wantAge)
				}
				if log := e.logs.String(); !strings.Contains(log, tt.log) || (tt.log == "" && log != "") {
					t.Errorf("no %q in the log:\n%s", tt.log, log)
				}
			})
		})
	}
}

// lookupPod returns a pod of e with a profile page, which must assign nothing.
func (e *authEnv) lookupPod(t *testing.T, lookup func(context.Context, string) (string, error)) http.Handler {
	t.Helper()
	auth := e.auth
	auth.Issuer = profileIssuer
	auth.AssignProfile = func(context.Context, string, map[string]any) error {
		t.Error("the profile page assigns a profile")
		return nil
	}
	auth.LookupProfile = lookup
	return e.pod(auth)
}

func TestProfilePage(t *testing.T) {
	const (
		handle = "kn_netic_dk"

		// The query must not select a profile.
		target = "/-/profile?account_id=01JF0000000000000000000009&subject=other&handle=other"
	)
	bound := callerAnswer("human", profileSubject, profileAccount)
	for name, tt := range map[string]struct {
		caller    http.HandlerFunc
		change    func(e *authEnv, b browser)
		missing   bool
		lookupErr error

		status int
		looked bool
		body   string
		log    string
	}{
		"own handle":    {caller: bound, status: 200, looked: true, body: "<dd>" + handle + "</dd>"},
		"no profile":    {caller: bound, missing: true, status: 404, looked: true, body: "You have no profile."},
		"database down": {caller: bound, lookupErr: errors.New("safe text"), status: 503, looked: true, body: "Profile unavailable", log: "safe text"},

		"no account":           {caller: callerAnswer("human", profileSubject, nil), status: 404, body: "You have no profile."},
		"service account":      {caller: callerAnswer("service", "serviceaccount:ci", nil), status: 404, body: "You have no profile."},
		"missing service name": {caller: callerAnswer("service", "serviceaccount:", nil), status: 503, body: "Profile unavailable", log: "read caller"},
		"service with binding": {caller: callerAnswer("service", "serviceaccount:ci", profileAccount), status: 503, body: "Profile unavailable", log: "read caller"},
		"unknown kind":         {caller: callerAnswer("workload", profileSubject, profileAccount), status: 404, body: "You have no profile."},

		"caller 401":       {caller: callerStatus(401), status: 401, body: "Session ended"},
		"caller 403":       {caller: callerStatus(403), status: 403, body: "Access denied"},
		"caller 404":       {caller: callerStatus(404), status: 503, body: "Profile unavailable", log: "status 404"},
		"caller 429":       {caller: callerStatus(429), status: 503, body: "Profile unavailable", log: "status 429"},
		"caller 500":       {caller: callerStatus(500), status: 503, body: "Profile unavailable", log: "status 500"},
		"caller malformed": {caller: func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"subject":["idp-subject"]}`) }, status: 503, body: "Profile unavailable", log: "read caller"},
		"token revoked":    {caller: bound, change: func(e *authEnv, _ browser) { e.store.tokenRevoked = true }, status: 401, body: "Session ended"},

		"caller cut":           {caller: callerCut, status: 503, body: "Profile unavailable", log: "read caller"},
		"caller 202":           {caller: callerBody(202, validCaller), status: 503, body: "Profile unavailable", log: "status 202"},
		"caller empty":         {caller: callerBody(200, `{}`), status: 503, body: "Profile unavailable", log: "read caller"},
		"no caller kind":       {caller: callerBody(200, `{"subject":"`+profileSubject+`","account_id":"`+profileAccount+`"}`), status: 503, body: "Profile unavailable", log: "read caller"},
		"malformed kind":       {caller: callerAnswer("Human ", profileSubject, profileAccount), status: 503, body: "Profile unavailable", log: "read caller"},
		"no subject":           {caller: callerBody(200, `{"kind":"human","account_id":"`+profileAccount+`"}`), status: 503, body: "Profile unavailable", log: "read caller"},
		"bare subject":         {caller: callerAnswer("human", "idp-subject", profileAccount), status: 503, body: "Profile unavailable", log: "malformed subject"},
		"subject without sub":  {caller: callerAnswer("human", strings.TrimSuffix(profileSubject, "idp-subject"), profileAccount), status: 503, body: "Profile unavailable", log: "malformed subject"},
		"bare, no account":     {caller: callerAnswer("human", "idp-subject", nil), status: 503, body: "Profile unavailable", log: "malformed subject"},
		"no account ID field":  {caller: callerBody(200, `{"kind":"human","subject":"`+profileSubject+`"}`), status: 503, body: "Profile unavailable", log: "read caller"},
		"empty account ID":     {caller: callerAnswer("human", profileSubject, ""), status: 503, body: "Profile unavailable", log: "read caller"},
		"malformed account ID": {caller: callerAnswer("human", profileSubject, profileAccount+"0"), status: 503, body: "Profile unavailable", log: "read caller"},

		"exchange 401":       {caller: bound, change: func(e *authEnv, _ browser) { e.store.exchangeStatus = 401 }, status: 401, body: "Session ended"},
		"exchange 403":       {caller: bound, change: func(e *authEnv, _ browser) { e.store.exchangeStatus = 403 }, status: 503, body: "Sign-in unavailable"},
		"exchange 503":       {caller: bound, change: func(e *authEnv, _ browser) { e.store.exchangeStatus = 503 }, status: 503, body: "Sign-in unavailable"},
		"exchange malformed": {caller: bound, change: func(e *authEnv, _ browser) { e.store.badToken = true }, status: 503, body: "Sign-in unavailable"},

		"signed out":       {caller: bound, change: func(_ *authEnv, b browser) { delete(b, sessionCookie) }, status: 401, body: "Session ended"},
		"malformed cookie": {caller: bound, change: func(_ *authEnv, b browser) { b[sessionCookie] = "." }, status: 401, body: "Session ended"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAuthEnv(t)
			b := browser{}
			e.signIn(t, b)
			e.store.caller = tt.caller
			if tt.change != nil {
				tt.change(e, b)
			}
			looked := false
			pod := e.lookupPod(t, func(ctx context.Context, account string) (string, error) {
				looked = true
				if account != profileAccount {
					t.Errorf("lookup of account %q, want the caller's", account)
				}
				if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 2*time.Second {
					t.Errorf("deadline %v, %v, want one within 2 seconds", deadline, ok)
				}
				if tt.missing {
					return "", nil
				}
				return handle, tt.lookupErr
			})

			before := b[sessionCookie]
			w, body := b.get(t, pod, target)
			if w.Code != tt.status || looked != tt.looked {
				t.Errorf("status %d, looked up %v, want %d and %v", w.Code, looked, tt.status, tt.looked)
			}
			contains(t, body, tt.body)
			if got := strings.Contains(body, handle); got != (tt.status == http.StatusOK) {
				t.Errorf("handle on the page: %v\n%s", got, body)
			}
			if got := strings.Contains(body, "Sign in again"); got != (tt.status == http.StatusUnauthorized) {
				t.Errorf("offers sign-in: %v\n%s", got, body)
			}
			if got := w.Header().Get("Retry-After"); (got == "10") != (tt.status == http.StatusServiceUnavailable) {
				t.Errorf("Retry-After %q with status %d", got, tt.status)
			}
			if b[sessionCookie] != before {
				t.Error("the session cookie changed")
			}

			log := e.logs.String()
			if !strings.Contains(log, tt.log) || (tt.status == http.StatusOK && log != "") {
				t.Errorf("no %q in the log:\n%s", tt.log, log)
			}
			if strings.Contains(log, handle) {
				t.Errorf("the handle is in the log:\n%s", log)
			}
			for _, s := range append(e.store.tokens(), "idp-subject", "person@example.com", profileAccount, "storage detail") {
				if strings.Contains(log+body, s) {
					t.Errorf("%q in the log or the page:\n%s\n%s", s, log, body)
				}
			}
		})
	}
}

// TestProfilePageFresh checks that each request asks storage again who the
// caller is.
func TestProfilePageFresh(t *testing.T) {
	const otherAccount = "01JF0000000000000000000001"
	e := newAuthEnv(t)
	b := browser{}
	e.signIn(t, b)
	pod := e.lookupPod(t, func(_ context.Context, account string) (string, error) {
		return map[string]string{profileAccount: "first_handle", otherAccount: "second_handle"}[account], nil
	})
	for _, tt := range []struct {
		caller http.HandlerFunc
		status int
		want   string
	}{
		{callerAnswer("human", profileSubject, profileAccount), 200, "first_handle"},
		{callerAnswer("human", profileSubject, otherAccount), 200, "second_handle"},
		{callerStatus(401), 401, "Session ended"},
	} {
		e.store.caller = tt.caller
		w, body := b.get(t, pod, "/-/profile")
		if w.Code != tt.status {
			t.Errorf("status %d, want %d", w.Code, tt.status)
		}
		contains(t, body, tt.want)
	}
}

func TestProfileLink(t *testing.T) {
	const link = `<a class="account" href="/-/profile">Account settings</a>`
	e := newAuthEnv(t)
	on := e.lookupPod(t, func(context.Context, string) (string, error) { return "kn_netic_dk", nil })
	b := browser{}
	e.signIn(t, b)
	e.store.caller = callerAnswer("human", profileSubject, profileAccount)

	_, body := b.get(t, on, "/")
	contains(t, body, link)
	_, body = b.get(t, on, "/-/profile")
	contains(t, body, `<a class="account" href="/-/profile" aria-current="true">Account settings</a>`, `<a href="/-/profile" aria-current="page">Profile</a>`, `action="/-/logout"`)
	if strings.Contains(body, "/-/ssh-keys") {
		t.Errorf("links to SSH keys with SSH login off:\n%s", body)
	}

	if _, body := (browser{}).get(t, on, "/"); strings.Contains(body, "/-/profile") {
		t.Errorf("an anonymous visitor gets the link:\n%s", body)
	}
	if _, body := b.get(t, e.pods[0], "/"); strings.Contains(body, "/-/profile") {
		t.Errorf("the link is there with profiles off:\n%s", body)
	}
	if w, _ := b.get(t, e.pods[0], "/-/profile"); w.Code != http.StatusNotFound {
		t.Errorf("profiles off: status %d, want 404", w.Code)
	}
}

func TestSSHKeysPage(t *testing.T) {
	const (
		page    = "/-/ssh-keys"
		storage = "https://git.example.com/-/ssh/login"
		profile = `<a href="/-/profile">Profile</a>`
	)
	e := newAuthEnv(t)
	signedIn := browser{}
	e.signIn(t, signedIn)
	e.store.caller = callerStatus(http.StatusServiceUnavailable)
	e.auth.SSHLoginURL = storage
	noProfiles := e.pod(e.auth)
	profiles := e.lookupPod(t, func(context.Context, string) (string, error) { return "kn_netic_dk", nil })

	for name, tt := range map[string]struct {
		b        browser
		pod      http.Handler
		settings string
	}{
		"signed in":               {signedIn, profiles, "/-/profile"},
		"signed in, no database":  {signedIn, noProfiles, page},
		"signed out":              {browser{}, profiles, page},
		"signed out, no database": {browser{}, noProfiles, page},
	} {
		t.Run(name, func(t *testing.T) {
			_, body := tt.b.get(t, tt.pod, "/acme")
			contains(t, body, `<a class="account" href="`+tt.settings+`">Account settings</a>`)
			if strings.Contains(body, storage) {
				t.Errorf("another page links straight to storage:\n%s", body)
			}

			e.store.calls = nil
			w, body := tt.b.get(t, tt.pod, page)
			if w.Code != http.StatusOK || len(e.store.calls) != 0 {
				t.Errorf("status %d, session requests %v, want 200 and none", w.Code, e.store.calls)
			}
			contains(t, body, `<nav class="tabs" aria-label="Account settings">`, `<a href="/-/ssh-keys" aria-current="page">SSH keys</a>`,
				`<a href="`+storage+`" target="_blank" rel="noopener noreferrer">Continue to storage to manage login keys (opens in a new tab)</a><br><code>`+storage+`</code>`,
				"If you cancel the sign-in or storage is unavailable, return to this page", "Check your current grants on storage.",
				"eight hours", "sign in again", "margit signer-key add")
			if got, want := strings.Contains(body, profile), tt.settings == "/-/profile"; got != want {
				t.Errorf("profile tab: %v, want %v", got, want)
			}
		})
	}

	// The test browser removes the theme form, which leads back to the page.
	raw := httptest.NewRecorder()
	noProfiles.ServeHTTP(raw, httptest.NewRequestWithContext(t.Context(), http.MethodGet, page, nil))
	contains(t, raw.Body.String(), `name="to" value="`+page+`"`)

	// SSH keys stay reachable if the profile can't be read.
	w, body := signedIn.get(t, profiles, "/-/profile")
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("profile: status %d, want 503", w.Code)
	}
	contains(t, body, `<a href="/-/ssh-keys">SSH keys</a>`)

	w, body = signedIn.get(t, e.pods[0], page)
	if w.Code != http.StatusNotFound || strings.Contains(body, "Account settings") {
		t.Errorf("SSH login off: status %d\n%s", w.Code, body)
	}
}

// TestSSHKeysPageInvalidSession checks that a bad session cookie never gets the
// page of an anonymous visitor, and that the refusal asks storage nothing.
func TestSSHKeysPageInvalidSession(t *testing.T) {
	const (
		page    = "/-/ssh-keys"
		storage = "https://git.example.com/-/ssh/login"
	)
	e := newAuthEnv(t)
	signedIn := browser{}
	e.signIn(t, signedIn)
	e.auth.SSHLoginURL = storage
	pod := e.pod(e.auth)

	headers := badCookieHeaders(sessionCookie, signedIn[sessionCookie])
	id, secret, _ := strings.Cut(signedIn[sessionCookie], ".")
	for name, value := range map[string]string{
		"empty":        "",
		"no secret":    id,
		"short secret": id + ".AAAA",
		"bad ID":       "../../x." + secret,
	} {
		headers[name] = []string{sessionCookie + "=" + value}
	}

	e.store.calls = nil
	for name, cookies := range headers {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, page, nil)
			r.Header["Cookie"] = cookies
			w, body := (browser{}).do(t, pod, r)
			if w.Code != http.StatusUnauthorized || len(w.Result().Cookies()) != 0 {
				t.Errorf("status %d, cookies %v, want 401 and none", w.Code, w.Result().Cookies())
			}
			contains(t, body, "Session ended", `<a href="/-/login">Sign in again</a>`)
			if strings.Contains(body, storage) {
				t.Errorf("the refusal shows the page:\n%s", body)
			}
		})
	}
	if len(e.store.calls) != 0 || len(e.store.public.requests) != 0 {
		t.Errorf("session requests %v, %d anonymous requests, want none", e.store.calls, len(e.store.public.requests))
	}
}

func TestProfilesOff(t *testing.T) {
	e := newAuthEnv(t)
	e.store.caller = func(w http.ResponseWriter, _ *http.Request) {
		t.Error("sign-in asks for the caller")
		w.WriteHeader(http.StatusUnauthorized)
	}
	e.signIn(t, browser{})
	if want := []string{"/-/sessions"}; !reflect.DeepEqual(e.store.calls, want) {
		t.Errorf("session requests %v, want %v", e.store.calls, want)
	}
}
