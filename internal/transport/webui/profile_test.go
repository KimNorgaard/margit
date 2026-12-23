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
			for _, s := range []string{"idp-subject", "person@example.com", profileAccount, "mgt_", "storage detail"} {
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
