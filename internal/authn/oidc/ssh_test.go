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

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func TestSSHAuthTime(t *testing.T) {
	start, arrival := now, now.Add(3*time.Minute)
	low, high := start.Add(-time.Minute), arrival.Add(time.Minute)
	for input, want := range map[string]time.Time{
		fmt.Sprint(low.Unix()):                      low,
		fmt.Sprintf("%d.9999999999", low.Unix()-1):  {},
		fmt.Sprint(high.Unix()):                     arrival,
		fmt.Sprintf("%d.0000000001", high.Unix()):   {},
		fmt.Sprintf("%d123e-3", start.Unix()):       start.Add(123 * time.Millisecond),
		fmt.Sprintf("%d.0000000019", start.Unix()):  start.Add(time.Nanosecond),
		fmt.Sprintf("%q", fmt.Sprint(start.Unix())): {},
		"null": {}, "true": {}, "": {}, "1e100": {},
	} {
		got, err := signedInAt(json.RawMessage(input), start, arrival)
		if !got.Equal(want) || errors.Is(err, ErrInvalid) != want.IsZero() {
			t.Errorf("auth_time %q: %v, %v, want %v", input, got, err, want)
		}
	}
}

// Use a callback that also recognizes approval logins. Neither purpose
// may issue the credential of another.
func newSSHLogin(t *testing.T) *approvalEnv {
	t.Helper()
	e := newApprovals(t)
	var k token.Key
	for _, k = range e.keys {
	}
	aw := audit.NewWriter(e.store, signingtest.Signer(), clock)
	epoch, account := ulid.New(now), ulid.New(now)
	e.idClaims["auth_time"] = now.Unix()
	e.cfg.Now = func() time.Time { return *e.at.Load() }
	e.cfg.SSH = &SSHConfig{
		SealLogin: func(ls *margitv1.LoginState) (string, error) { return token.SealSSHLogin(k, ls, e.cfg.Now()) },
		OpenLogin: func(s string) (*margitv1.LoginState, error) { return token.OpenSSHLogin(e.keys, s, e.cfg.Now()) },
		Epoch:     func() string { return epoch },
		ReadEpoch: func(context.Context) (string, error) { return epoch, nil },
		Account: func(_ context.Context, subject, id string) (string, error) {
			if subject != e.is.alice() || !ulid.Valid(id) {
				return "", ErrRefused
			}
			return account, nil
		},
		Revoked: func(context.Context, *margitv1.AccessToken) (bool, error) { return false, nil },
		Issue: func(ctx context.Context, c *margitv1.SSHLoginConfirmation) (string, error) {
			return token.IssueSSHLoginConfirmation(ctx, aw, k, c)
		},
	}
	return e
}

func (e *approvalEnv) startSSH(t *testing.T) (*http.Cookie, string) {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/-/ssh/login", nil)
	if err := StartSSHLogin(e.cfg, w, r); err != nil {
		t.Fatal(err)
	}
	c, q := e.started(t, w)
	if q.Get("max_age") != "0" || q.Get("code_challenge_method") != "S256" {
		t.Fatal("missing fresh authentication or PKCE")
	}
	return c, "code=c1&state=" + url.QueryEscape(q.Get("state"))
}

func TestSSHLoginCallback(t *testing.T) {
	e := newSSHLogin(t)
	_, ordinary := e.login(t)
	if ordinary.Has("max_age") {
		t.Fatal("ordinary sign-in asked for fresh authentication")
	}
	c, query := e.startSSH(t)
	arrival := now.Add(time.Second + 123*time.Microsecond)
	e.at.Store(&arrival)
	var checkedID, checkedSubject string
	e.cfg.SSH.Revoked = func(_ context.Context, tok *margitv1.AccessToken) (bool, error) {
		checkedID, checkedSubject = tok.GetId(), tok.GetSubject()
		return false, nil
	}
	e.idClaims["auth_time"] = now.Add(time.Minute).Unix()
	e.is.token = func(w http.ResponseWriter, r *http.Request) {
		later := arrival.Add(12 * time.Second)
		e.at.Store(&later)
		e.tokenEndpoint(t)(w, r)
	}
	e.handler = requestid.Middleware(NewHandler(e.cfg))
	w := e.finish(t, c, query)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/-/ssh/keys" || !cleared(w) ||
		w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("SSH callback status %d, location %q", w.Code, w.Header().Get("Location"))
	}
	cookie := setCookie(w, "__Host-margit-ssh")
	if cookie == nil || !cookie.Secure || !cookie.HttpOnly || cookie.Path != "/" || cookie.Domain != "" ||
		cookie.SameSite != http.SameSiteLaxMode || cookie.MaxAge != 588 || len(w.Result().Cookies()) != 2 || e.issued != 0 {
		t.Fatal("wrong confirmation or extra credential")
	}
	got, err := token.OpenSSHLoginConfirmation(e.keys, cookie.Value, e.cfg.Now())
	if err != nil {
		t.Fatal(err)
	}
	if checkedID != got.GetTokenId() || checkedSubject != got.GetSubject() {
		t.Fatal("revocation check missed the confirmation's token ID or subject")
	}
	if got.GetEpoch() != e.cfg.SSH.Epoch() || got.GetSubject() != e.is.alice() || !got.GetSignedInAt().AsTime().Equal(arrival) ||
		!ulid.Time(got.GetTokenId()).Equal(arrival.Truncate(time.Millisecond)) {
		t.Fatal("confirmation not bound to the sign-in")
	}
	if len(e.policy.admitted) != 1 || len(e.policy.confirmed) != 1 || e.policy.admitted[0] != e.policy.confirmed[0] ||
		!e.policy.issued[0].Equal(ulid.Time(got.GetTokenId())) {
		t.Fatal("account checks missed the callback issue time")
	}
	for o, err := range e.store.List(t.Context(), audit.Prefix, "") {
		if err != nil {
			t.Fatal(err)
		}
		_, ev, err := audit.Read(t.Context(), e.store, signingtest.Verifier(t, fake.New(nil)), o.Key)
		if err != nil || ev.GetRequestId() != w.Header().Get(requestid.Header) || ev.GetSshLoginIssued().GetTokenId() != got.GetTokenId() {
			t.Fatalf("wrong audit event: %v", err)
		}
		return
	}
	t.Fatal("missing audit event")
}

func TestSSHLoginRefused(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		status, admitted, events int
		change                   func(*approvalEnv)
	}{
		{"wrong case", 400, 0, 0, func(e *approvalEnv) {
			delete(e.idClaims, "auth_time")
			e.idClaims["AUTH_TIME"] = now.Unix()
		}},
		{"too old", 400, 0, 0, func(e *approvalEnv) { e.idClaims["auth_time"] = now.Unix() - 61 }},
		{"no policy", 500, 0, 0, func(e *approvalEnv) { e.provider.cfg.Accounts = nil }},
		{"admission", 403, 1, 0, func(e *approvalEnv) { e.policy.admitErr = ErrRefused }},
		{"registry unavailable", 500, 1, 0, func(e *approvalEnv) {
			e.cfg.SSH.ReadEpoch = func(context.Context) (string, error) { return "", errors.New("down") }
		}},
		{"account unavailable", 500, 1, 0, func(e *approvalEnv) {
			e.cfg.SSH.Account = func(context.Context, string, string) (string, error) { return "", errors.New("down") }
		}},
		{"revocations unavailable", 500, 1, 0, func(e *approvalEnv) {
			e.cfg.SSH.Revoked = func(context.Context, *margitv1.AccessToken) (bool, error) { return false, errors.New("down") }
		}},
		{"disabled before audit", 400, 1, 0, func(e *approvalEnv) {
			read := e.cfg.SSH.ReadEpoch
			e.cfg.SSH.ReadEpoch = func(ctx context.Context) (string, error) {
				e.cfg.SSH.Epoch = func() string { return "" }
				return read(ctx)
			}
		}},
		{"disabled after audit", 400, 1, 1, func(e *approvalEnv) {
			issue := e.cfg.SSH.Issue
			e.cfg.SSH.Issue = func(ctx context.Context, c *margitv1.SSHLoginConfirmation) (string, error) {
				s, err := issue(ctx, c)
				e.cfg.SSH.Epoch = func() string { return "" }
				return s, err
			}
		}},
		{"restored", 400, 1, 0, func(e *approvalEnv) {
			e.cfg.SSH.ReadEpoch = func(context.Context) (string, error) { return ulid.New(now), nil }
		}},
		{"missing account", 403, 1, 0, func(e *approvalEnv) {
			e.cfg.SSH.Account = func(context.Context, string, string) (string, error) { return "", nil }
		}},
		{"revoked", 400, 1, 0, func(e *approvalEnv) {
			e.cfg.SSH.Revoked = func(context.Context, *margitv1.AccessToken) (bool, error) { return true, nil }
		}},
		{"audit", 500, 1, 0, func(e *approvalEnv) {
			e.store.Add(fake.Rule{Op: fake.OpPut, Key: "audit/*", Fault: fake.Fail(errors.New("down"))})
		}},
		{"suspended", 403, 1, 1, func(e *approvalEnv) { e.policy.confirmErr = ErrRefused }},
		{"expired", 400, 1, 1, func(e *approvalEnv) {
			issue := e.cfg.SSH.Issue
			e.cfg.SSH.Issue = func(ctx context.Context, c *margitv1.SSHLoginConfirmation) (string, error) {
				end := now.Add(token.SSHConfirmationLifetime)
				e.at.Store(&end)
				return issue(ctx, c)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newSSHLogin(t)
			c, query := e.startSSH(t)
			tc.change(e)
			e.handler = requestid.Middleware(NewHandler(e.cfg))
			w := e.finish(t, c, query)
			pageHeaders(t, w)
			if w.Code != tc.status || !cleared(w) || len(w.Result().Cookies()) != 1 || e.issued != 0 ||
				strings.Contains(w.Body.String(), "/-/auth/login") || !strings.Contains(w.Body.String(), string(purposeSSH)) ||
				strings.Contains(e.log.String(), "alice") {
				t.Fatalf("status %d, page %q", w.Code, w.Body.String())
			}
			reason := map[string]string{
				"restored": "SSH login epoch changed", "revoked": "SSH login revoked",
				"disabled after audit": "SSH login epoch unavailable", "expired": "SSH login confirmation expired",
			}[tc.name]
			if reason != "" && (!strings.Contains(e.log.String(), reason) || strings.Contains(w.Body.String(), reason)) {
				t.Errorf("reason %q should appear only in the log", reason)
			}
			n := 0
			for _, err := range e.store.List(t.Context(), audit.Prefix, "") {
				if err != nil {
					t.Fatal(err)
				}
				n++
			}
			if len(e.policy.admitted) != tc.admitted || n != tc.events {
				t.Errorf("%d admissions and %d events", len(e.policy.admitted), n)
			}
		})
	}
}

func TestSSHLoginCold(t *testing.T) {
	e := newSSHLogin(t)
	for _, epoch := range []string{"", ulid.New(now)} {
		original := e.cfg.SSH.Epoch
		c, query := e.startSSH(t)
		e.cfg.SSH.Epoch = func() string { return epoch }
		e.handler = requestid.Middleware(NewHandler(e.cfg))
		w := e.finish(t, c, query)
		if w.Code != http.StatusBadRequest || !cleared(w) || e.posts.Load() != 0 || len(e.policy.admitted) != 0 || strings.Contains(w.Body.String(), "/-/auth/login") {
			t.Fatal("callback without the original epoch must consume the login without exchange or admission")
		}
		e.cfg.SSH.Epoch = original
	}
}

func TestSSHLoginOff(t *testing.T) {
	e := newSSHLogin(t)
	c, query := e.startSSH(t)
	// The callback of another pod has no SSH configuration.
	w := e.finish(t, c, query)
	if w.Code != http.StatusBadRequest || cleared(w) || e.posts.Load() != 0 || e.issued != 0 {
		t.Fatal("disabled callback accepted an SSH login")
	}
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/-/ssh/login", nil)
	e.provider.cfg.Accounts = nil
	if err := StartSSHLogin(e.cfg, httptest.NewRecorder(), r); err == nil {
		t.Fatal("started a sign-in without accounts")
	}
	e.provider.cfg.Accounts = e.policy
	e.cfg.SSH.Epoch = func() string { return "" }
	if err := StartSSHLogin(e.cfg, httptest.NewRecorder(), r); err == nil {
		t.Fatal("started a sign-in without a verified epoch")
	}
}
