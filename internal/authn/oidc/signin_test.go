package oidc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/pkg/client"
)

// fakePolicy records what it is asked and answers with admitErr and confirmErr.
type fakePolicy struct {
	admitErr, confirmErr error

	admitted, confirmed []Login
	issued              []time.Time
}

func (p *fakePolicy) Admit(_ context.Context, l Login) error {
	p.admitted = append(p.admitted, l)
	return p.admitErr
}

func (p *fakePolicy) Confirm(_ context.Context, l Login, issued time.Time) error {
	p.confirmed = append(p.confirmed, l)
	p.issued = append(p.issued, issued)
	return p.confirmErr
}

// signInResult is the outcome of one sign-in of alice.
type signInResult struct {
	w      *httptest.ResponseRecorder
	log    string
	issuer string
	// credentials counts the tokens or sessions created.
	credentials int
	// issued is the issue time of the credential.
	issued time.Time
}

// signInFlow signs alice in with an ID token issued at iat.
type signInFlow struct {
	run func(t *testing.T, p AccountPolicy, iat time.Time) signInResult
	// unavailable is the status when there is no decision.
	unavailable int
	// success is the status of a sign-in.
	success int
}

// signInFlows are all the flows that turn an ID token into a credential.
var signInFlows = map[string]signInFlow{
	"storage login": {func(t *testing.T, p AccountPolicy, iat time.Time) signInResult {
		t.Helper()
		e := newBrowser(t, nil)
		e.provider.cfg.Accounts = p
		e.handler = requestid.Middleware(e.handler)
		e.idClaims["iat"] = iat.Unix()
		c, q := e.login(t)
		w := e.callback(t, c, "code=c1&state="+url.QueryEscape(q.Get("state")))
		return signInResult{w, e.log.String(), e.is.URL, e.issued, now}
	}, http.StatusInternalServerError, http.StatusOK},
	"CLI exchange": {func(t *testing.T, p AccountPolicy, iat time.Time) signInResult {
		t.Helper()
		e := newExchange(t, nil)
		e.provider.cfg.Accounts = p
		e.handler = requestid.Middleware(e.handler)
		c := e.is.claimsFor()
		c["iat"] = iat.Unix()
		w := e.post(t, "/-/auth/token", urlencoded, exchangeForm(sign(t, keys[0], "", c)))
		return signInResult{w, e.log.String(), e.is.URL, e.issued, now}
	}, http.StatusInternalServerError, http.StatusOK},
	"approval": {func(t *testing.T, p AccountPolicy, iat time.Time) signInResult {
		t.Helper()
		e := newApprovals(t)
		e.provider.cfg.Accounts = p
		e.idClaims["iat"] = iat.Unix()
		w := e.signIn(t)
		return signInResult{w, e.log.String(), e.is.URL, len(e.grants(t)), now}
	}, http.StatusInternalServerError, http.StatusSeeOther},
	"merge": {func(t *testing.T, p AccountPolicy, iat time.Time) signInResult {
		t.Helper()
		e := newMerges(t)
		e.provider.cfg.Accounts = p
		e.idClaims["iat"] = iat.Unix()
		w := e.signIn(t, mergeTicket())
		return signInResult{w, e.log.String(), e.is.URL, len(e.grants(t)), now}
	}, http.StatusInternalServerError, http.StatusSeeOther},
	"browser session": {func(t *testing.T, p AccountPolicy, iat time.Time) signInResult {
		t.Helper()
		e := newSessions(t, b64(1))
		e.provider.cfg.Accounts = p
		raw := e.idToken(t, map[string]any{"iat": iat.Unix()})
		w := e.post(t, sessionsPath, createBody(raw, sessionNonce, b64(9)))
		return signInResult{w, e.log.String(), e.is.URL, e.calls, ulid.Time(sessionULID)}
	}, http.StatusServiceUnavailable, http.StatusOK},
}

func holdsCredential(w *httptest.ResponseRecorder) bool {
	body := w.Body.String()
	return strings.Contains(body, token.Prefix) || strings.Contains(body, sessionULID) || confirmationCookie(w) != nil || setCookie(w, mergeCookie) != nil
}

// Both checks see the verified login, and Confirm the credential's issue time.
func TestSignInAccounts(t *testing.T) {
	iat := now.Add(-time.Minute)
	for name, flow := range signInFlows {
		t.Run(name, func(t *testing.T) {
			p := &fakePolicy{}
			got := flow.run(t, p, iat)
			if got.w.Code != flow.success || !holdsCredential(got.w) || got.credentials != 1 {
				t.Fatalf("%d with %d credentials\n%s", got.w.Code, got.credentials, got.w.Body)
			}
			if len(p.admitted) != 1 || len(p.confirmed) != 1 {
				t.Fatalf("admitted %v, confirmed %v, want one each", p.admitted, p.confirmed)
			}
			rid := got.w.Header().Get(requestid.Header)
			for _, l := range []Login{p.admitted[0], p.confirmed[0]} {
				if l.Issuer != got.issuer || l.Subject != "alice" || !ulid.Valid(l.RequestID) || l.RequestID != rid || !l.IDTokenIssued.Equal(iat) {
					t.Errorf("login %+v, want alice at %s in request %s with iat %v", l, got.issuer, rid, iat)
				}
			}
			if !p.issued[0].Equal(got.issued) {
				t.Errorf("confirmed a credential issued at %v, want %v", p.issued[0], got.issued)
			}
		})
	}
}

// Both checks get the time of the claim named exactly iat, without its
// fraction. TestVerifyIssuedAtCase covers which claims Verify accepts.
func TestSignInIssuedAt(t *testing.T) {
	e := newExchange(t, nil)
	c := e.is.claimsFor()
	delete(c, "iat")
	rest, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	post := func(members string) (*httptest.ResponseRecorder, *fakePolicy) {
		p := &fakePolicy{}
		e.provider.cfg.Accounts = p
		raw := sign(t, keys[0], "", json.RawMessage("{"+members+","+string(rest[1:])))
		return e.post(t, "/-/auth/token", urlencoded, exchangeForm(raw)), p
	}

	issued := now.Add(-time.Minute)
	iat, fresh := issued.Unix(), now.Unix()
	for _, members := range []string{
		fmt.Sprintf(`"iat":%d`, iat),
		fmt.Sprintf(`"iat":%d.999999999`, iat),
		fmt.Sprintf(`"iat":"%d.999999999"`, iat),
		fmt.Sprintf(`"iat":%d,"IAT":%d`, iat, fresh),
		fmt.Sprintf(`"IAT":%d,"iat":%d`, fresh, iat),
	} {
		w, p := post(members)
		if w.Code != http.StatusOK || len(p.admitted) != 1 || len(p.confirmed) != 1 {
			t.Errorf("%s: %d %s, admitted %v, confirmed %v, want 200 and one each", members, w.Code, w.Body, p.admitted, p.confirmed)
			continue
		}
		admitted, confirmed := p.admitted[0].IDTokenIssued, p.confirmed[0].IDTokenIssued
		if !admitted.Equal(issued) || !confirmed.Equal(issued) {
			t.Errorf("%s: admitted with iat %v and confirmed with %v, want %v", members, admitted, confirmed, issued)
		}
	}

	e.issued = 0
	w, p := post(fmt.Sprintf(`"IAT":%d`, fresh))
	if w.Code != http.StatusBadRequest || strings.TrimSpace(w.Body.String()) != `{"error":"invalid_grant"}` {
		t.Errorf("only IAT: %d %s, want 400 with invalid_grant", w.Code, w.Body)
	}
	if e.issued+len(p.admitted)+len(p.confirmed) != 0 {
		t.Errorf("only IAT: issued %d, admitted %v, confirmed %v, want none", e.issued, p.admitted, p.confirmed)
	}
}

// Every flow answers one policy alike, returns no credential after either check
// fails, and doesn't log who was refused.
func TestSignInAccountsFail(t *testing.T) {
	refused := fmt.Errorf("%w: alice has no account", ErrRefused)
	refusedInvalid := fmt.Errorf("%w: alice has no account: %w", ErrRefused, ErrInvalid)
	down := errors.New("directory unavailable")

	// ErrInvalid from the policy says nothing about the ID token.
	invalid := fmt.Errorf("directory unreadable: %w", ErrInvalid)
	for name, tc := range map[string]struct {
		policy fakePolicy
		// credentials are created before the failure.
		credentials int
		// logged is the reason in the log. ErrRefused means a refusal.
		logged error
	}{
		"admit refuses":              {fakePolicy{admitErr: refused}, 0, ErrRefused},
		"admit refuses as invalid":   {fakePolicy{admitErr: refusedInvalid}, 0, ErrRefused},
		"admit unavailable":          {fakePolicy{admitErr: down}, 0, down},
		"admit fails as invalid":     {fakePolicy{admitErr: invalid}, 0, invalid},
		"confirm refuses":            {fakePolicy{confirmErr: refused}, 1, ErrRefused},
		"confirm refuses as invalid": {fakePolicy{confirmErr: refusedInvalid}, 1, ErrRefused},
		"confirm unavailable":        {fakePolicy{confirmErr: down}, 1, down},
		"confirm fails as invalid":   {fakePolicy{confirmErr: invalid}, 1, invalid},
	} {
		for flowName, flow := range signInFlows {
			t.Run(name+"/"+flowName, func(t *testing.T) {
				p := tc.policy
				got := flow.run(t, &p, now)
				status, reason := flow.unavailable, tc.logged.Error()
				if errors.Is(tc.logged, ErrRefused) {
					status = http.StatusForbidden
				}
				if got.w.Code != status || holdsCredential(got.w) {
					t.Errorf("%d, want %d without a credential\n%s", got.w.Code, status, got.w.Body)
				}
				if got.credentials != tc.credentials || len(p.confirmed) != tc.credentials {
					t.Errorf("%d credentials and %d confirmations, want %d of each", got.credentials, len(p.confirmed), tc.credentials)
				}
				if !strings.Contains(got.log, reason) || strings.Contains(got.log, "alice") {
					t.Errorf("log %q, want %q and no identity", got.log, reason)
				}
				if s := got.w.Body.String(); strings.Contains(s, "alice") || strings.Contains(s, reason) {
					t.Errorf("the body tells the reason: %s", s)
				}
			})
		}
	}
}

// The token exchange names a refusal by its OAuth error code.
func TestExchangeAccessDenied(t *testing.T) {
	got := signInFlows["CLI exchange"].run(t, &fakePolicy{admitErr: ErrRefused}, now)
	if strings.TrimSpace(got.w.Body.String()) != `{"error":"access_denied"}` {
		t.Errorf("body %s", got.w.Body)
	}
}

// The forge's client tells a refused person from a wrong forge secret, though
// both are 403.
func TestSessionRefusalInClient(t *testing.T) {
	e := newSessions(t, b64(1))
	e.provider.cfg.Accounts = &fakePolicy{admitErr: ErrRefused}
	srv := httptest.NewTLSServer(e.handler)
	defer srv.Close()
	for secret, want := range map[string]bool{b64(1): true, b64(2): false} {
		_, _, err := client.NewSessions(srv.URL, secret, srv.Client()).Create(t.Context(), e.idToken(t, nil), sessionNonce, b64(9))
		var ce *client.Error
		if !errors.As(err, &ce) || ce.StatusCode != http.StatusForbidden || errors.Is(err, client.ErrSignInRefused) != want {
			t.Errorf("%v, want 403 with ErrSignInRefused %v", err, want)
		}
	}
}

// A closed Provider refuses every login and gives the CLI no issuer.
// Existing sessions still go through their own checks.
func TestClosed(t *testing.T) {
	reason := errors.New("accounts are closed")
	if _, err := Closed(reason).Verify(t.Context(), "x", "cli", ""); !errors.Is(err, reason) || errors.Is(err, ErrInvalid) {
		t.Errorf("Verify: %v, want %v", err, reason)
	}

	b := newBrowser(t, nil)
	c, q := b.login(t)
	*b.provider = *Closed(reason)
	state := url.QueryEscape(q.Get("state"))
	for name, tc := range map[string]struct {
		cookie *http.Cookie
		query  string
		status int
		clear  bool
	}{
		"no cookie":      {nil, "code=c1&state=" + state, http.StatusBadRequest, false},
		"wrong state":    {c, "code=c1&state=other", http.StatusBadRequest, false},
		"IdP error":      {c, "error=access_denied&state=" + state, http.StatusBadRequest, true},
		"matching state": {c, "code=c1&state=" + state, http.StatusInternalServerError, true},
	} {
		w := b.callback(t, tc.cookie, tc.query)
		if !tc.clear && w.Header().Get("Set-Cookie") != "" {
			t.Errorf("%s: callback changed the login cookie", name)
		}
		if w.Code != tc.status || cleared(w) != tc.clear || holdsCredential(w) {
			t.Errorf("%s: callback: %d, cleared %v, want %d, cleared %v\n%s", name, w.Code, cleared(w), tc.status, tc.clear, w.Body)
		}
	}
	w := httptest.NewRecorder()
	b.handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/-/auth/login", nil))
	pageHeaders(t, w)
	if w.Code != http.StatusInternalServerError || w.Header().Get("Location") != "" || w.Header().Get("Set-Cookie") != "" {
		t.Errorf("login: %d, want 500 without a redirect or cookie", w.Code)
	}
	if b.posts.Load() != 0 || b.issued != 0 {
		t.Errorf("%d codes redeemed and %d tokens issued, want none", b.posts.Load(), b.issued)
	}
	if !strings.Contains(b.log.String(), reason.Error()) {
		t.Errorf("log %q, want the reason", b.log.String())
	}

	x := newExchange(t, nil)
	*x.provider = *Closed(reason)
	form := exchangeForm(sign(t, keys[0], "", x.is.claimsFor()))
	if w := x.post(t, "/-/auth/token", urlencoded, form); w.Code != http.StatusInternalServerError || x.issued != 0 || !strings.Contains(w.Body.String(), "server_error") {
		t.Errorf("exchange: %d %s, %d tokens issued", w.Code, w.Body, x.issued)
	}
	w = httptest.NewRecorder()
	x.handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/-/auth/config", nil))
	if w.Code != http.StatusInternalServerError || strings.TrimSpace(w.Body.String()) != `{"error":"server_error"}` ||
		w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Type") != "application/json" {
		t.Errorf("config: %d %v %s", w.Code, w.Header(), w.Body)
	}

	s := newSessions(t, b64(1))
	*s.provider = *Closed(reason)
	refused(t, "create", s.post(t, sessionsPath, s.body(t, sessionsPath)), http.StatusServiceUnavailable)
	if s.calls != 0 {
		t.Error("create: started a session")
	}
	for _, route := range []string{"/-/sessions/token", "/-/sessions/end"} {
		if w := s.post(t, route, s.body(t, route)); w.Code >= 300 {
			t.Errorf("%s: %d %s", route, w.Code, w.Body)
		}
	}
}

// Using and ending a session aren't sign-ins.
func TestSessionRoutesSkipPolicy(t *testing.T) {
	e := newSessions(t, b64(1))
	p := &fakePolicy{admitErr: ErrRefused, confirmErr: ErrRefused}
	e.provider.cfg.Accounts = p
	for _, route := range []string{"/-/sessions/token", "/-/sessions/end"} {
		if w := e.post(t, route, e.body(t, route)); w.Code >= 300 {
			t.Errorf("%s: %d %s", route, w.Code, w.Body)
		}
	}
	if len(p.admitted)+len(p.confirmed) != 0 {
		t.Errorf("admitted %v, confirmed %v, want neither", p.admitted, p.confirmed)
	}
}

// The policy never sees an unverified login or a credential without an issue
// time.
func TestSignInBeforePolicy(t *testing.T) {
	is := newIssuer(t)
	p := &fakePolicy{}
	cfg := is.config(t)
	cfg.Accounts = p
	provider := is.provider(t, cfg)
	if _, err := provider.signIn(t.Context(), sign(t, keys[0], "", is.claimsFor()), "web", ""); !errors.Is(err, ErrInvalid) {
		t.Errorf("another client's ID token: %v, want ErrInvalid", err)
	}
	if err := provider.confirm(t.Context(), Login{}, "x"); err == nil {
		t.Error("confirmed a credential whose ID isn't a ULID")
	}
	if len(p.admitted)+len(p.confirmed) != 0 {
		t.Errorf("admitted %v, confirmed %v, want neither", p.admitted, p.confirmed)
	}
}
