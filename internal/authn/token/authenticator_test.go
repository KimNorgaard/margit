package token

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
)

func authenticator(t *testing.T) (*Authenticator, *fake.Store, Key) {
	t.Helper()
	k := key(t, 1)
	s := fake.New(clock)
	if err := EnsureRevocations(t.Context(), s, now); err != nil {
		t.Fatal(err)
	}
	return &Authenticator{Keys: Keys{k.ID: k}, Revocations: NewRevocationCache(s, clock), Now: clock}, s, k
}

func request(t *testing.T, auth ...string) *http.Request {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/acme/app.git/info/refs", nil)
	for _, a := range auth {
		r.Header.Add("Authorization", a)
	}
	return r
}

func TestAuthenticate(t *testing.T) {
	a, _, k := authenticator(t)
	tok, id, err := Issue(k, alice, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	basic := request(t)
	basic.SetBasicAuth("ignored", tok)
	for name, r := range map[string]*http.Request{
		"bearer":           request(t, "Bearer "+tok),
		"lowercase bearer": request(t, "bearer "+tok),
		"basic":            basic,
	} {
		p, _, err := a.Authenticate(r)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if p.Subject != alice.Subject || p.TokenID != id || !slices.Equal(p.Groups, alice.Groups) || !slices.Equal(p.Scopes, alice.Scopes) {
			t.Errorf("%s: principal %+v", name, p)
		}
	}
	if p, account, err := a.Authenticate(request(t)); err != nil || !p.Anonymous() || account != "" {
		t.Errorf("no header: %+v, %q, %v, want anonymous without an account", p, account, err)
	}
}

func TestAuthenticateRefused(t *testing.T) {
	a, _, k := authenticator(t)
	tok, _, err := Issue(k, alice, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	other := key(t, 2)
	forged, _, err := Issue(other, alice, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	legacy, _, err := Issue(k, Claims{Subject: "oidc:alice"}, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	at := claims(now, time.Hour)
	at.Subject = "forge:web"
	reserved := craft(t, k, at, Algorithm)

	// Basic ignores the user name, so only the cap refuses a long one.
	long := request(t)
	long.SetBasicAuth(strings.Repeat("u", 7<<10), tok)
	for name, r := range map[string]*http.Request{
		"long user name": long,
		"two headers":    request(t, "Bearer "+tok, "Bearer "+tok),
		"empty":          request(t, ""),
		"over 8 KiB":     request(t, "Bearer "+tok+strings.Repeat(" ", maxHeader)),
		"other scheme":   request(t, "Token "+tok),
		"no token":       request(t, "Bearer"),
		"basic garbage":  request(t, "Basic !!!"),
		"unknown key":    request(t, "Bearer "+forged),
		"GitHub token":   request(t, "Bearer ghp_0123456789"),
		"legacy OIDC":    request(t, "Bearer "+legacy),
		"forge actor":    request(t, "Bearer "+reserved),
		"bad MAC":        request(t, "Bearer "+flipLast(tok)),
		"truncated":      request(t, "Bearer "+tok[:len(tok)-5]),
	} {
		_, _, err := a.Authenticate(r)
		if !errors.Is(err, authn.ErrUnauthenticated) {
			t.Errorf("%s: %v, want ErrUnauthenticated", name, err)
			continue
		}
		_, cred, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		for _, secret := range []string{tok, forged, legacy, reserved, strings.TrimSpace(cred)} {
			if leaks(err.Error(), secret) {
				t.Errorf("%s: error %q holds part of a credential", name, err)
			}
		}
	}
}

// flipLast changes the last character of tok, so its MAC no longer matches.
func flipLast(tok string) string {
	c := byte('A')
	if tok[len(tok)-1] == c {
		c = 'B'
	}
	return tok[:len(tok)-1] + string(c)
}

// leaks reports whether msg holds any 12 consecutive characters of secret.
// Callers log authentication errors, so they must not carry a credential or
// a piece of one.
func leaks(msg, secret string) bool {
	const window = 12
	for i := 0; i+window <= len(secret); i++ {
		if strings.Contains(msg, secret[i:i+window]) {
			return true
		}
	}
	return false
}

func TestAuthenticateRevoked(t *testing.T) {
	a, s, k := authenticator(t)
	tok, id, err := Issue(k, alice, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := RevokeID(t.Context(), s, id, now); err != nil {
		t.Fatal(err)
	}
	_, _, err = a.Authenticate(request(t, "Bearer "+tok))
	if !errors.Is(err, authn.ErrUnauthenticated) {
		t.Errorf("revoked: %v, want ErrUnauthenticated", err)
	}
	if e, ok := errors.AsType[*authn.RefusedError](err); !ok || *e != (authn.RefusedError{Subject: alice.Subject, TokenID: id, Reason: "is revoked"}) {
		t.Errorf("revoked: %v, want the subject and token ID for the log", err)
	}
}

// Only a token whose MAC verified names its subject in the log.
func TestAuthenticateRefusedSubject(t *testing.T) {
	a, _, k := authenticator(t)
	tok, id, err := Issue(k, alice, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	a.Now = func() time.Time { return now.Add(2 * time.Hour) }
	_, _, err = a.Authenticate(request(t, "Bearer "+tok))
	if e, ok := errors.AsType[*authn.RefusedError](err); !ok || *e != (authn.RefusedError{Subject: alice.Subject, TokenID: id, Reason: "expired"}) {
		t.Errorf("expired: %v, want the subject and token ID", err)
	}
	_, _, err = a.Authenticate(request(t, "Bearer "+flipLast(tok)))
	if _, ok := errors.AsType[*authn.RefusedError](err); ok || !errors.Is(err, authn.ErrUnauthenticated) {
		t.Errorf("bad MAC: %v, want no subject", err)
	}
}

// A request fails, without ErrUnauthenticated, when the revocations can't be
// read, so the client gets a 500 and retries.
func TestAuthenticateRevocationsUnreadable(t *testing.T) {
	k := key(t, 1)
	a := &Authenticator{Keys: Keys{k.ID: k}, Revocations: NewRevocationCache(fake.New(clock), clock), Now: clock}
	tok, _, err := Issue(k, alice, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = a.Authenticate(request(t, "Bearer "+tok))
	if err == nil || errors.Is(err, authn.ErrUnauthenticated) {
		t.Fatalf("got %v, want a non-authentication error", err)
	}

	// The Storage API logs this error.
	if leaks(err.Error(), tok) {
		t.Errorf("error %q holds part of the token", err)
	}
}

type accountState struct {
	id        string
	suspended bool
	notBefore time.Time
}

// fakeAccounts is an AccountChecker over states by subject. A subject without
// a state is active and has no account.
type fakeAccounts struct {
	states map[string]accountState
	err    error
}

// Accepts answers true with err, so a caller that ignores the error lets the
// credential through and fails its test. It names the account even when it
// refuses.
func (f fakeAccounts) Accepts(_ context.Context, subject string, issued time.Time) (string, bool, error) {
	s := f.states[subject]
	return s.id, f.err != nil || !s.suspended && !issued.Before(s.notBefore), f.err
}

// countingAccounts counts the checks that reach its AccountChecker.
type countingAccounts struct {
	AccountChecker
	calls int
}

func (c *countingAccounts) Accepts(ctx context.Context, subject string, issued time.Time) (string, bool, error) {
	c.calls++
	return c.AccountChecker.Accepts(ctx, subject, issued)
}

type accountCase struct {
	accounts AccountChecker
	refused  bool
	err      error

	// account is the ID that must come back with the principal.
	account string
}

// accountCases are the outcomes of the account check for a credential of
// sessionSubject issued at now.
func accountCases() map[string]accountCase {
	issued := now.Truncate(time.Millisecond)
	only := func(subject string, s accountState) fakeAccounts {
		return fakeAccounts{states: map[string]accountState{subject: s}}
	}
	return map[string]accountCase{
		"disabled":              {accounts: nil},
		"unbound":               {accounts: fakeAccounts{}},
		"active":                {accounts: only(sessionSubject, accountState{id: "A1"}), account: "A1"},
		"suspended":             {accounts: only(sessionSubject, accountState{id: "A1", suspended: true}), refused: true},
		"issued at the cutoff":  {accounts: only(sessionSubject, accountState{id: "A1", notBefore: issued}), account: "A1"},
		"issued before it":      {accounts: only(sessionSubject, accountState{id: "A1", notBefore: issued.Add(time.Millisecond)}), refused: true},
		"other issuer's alice":  {accounts: only("oidc-ffffffffffffffffffffffffffffffff:alice", accountState{id: "A2", suspended: true})},
		"state can't be loaded": {accounts: fakeAccounts{states: map[string]accountState{sessionSubject: {id: "A1"}}, err: errStore}, err: errStore},
	}
}

func TestAuthenticateAccount(t *testing.T) {
	a, _, k := authenticator(t)
	claims := Claims{Subject: sessionSubject, Groups: []string{"dev", "ops"}, Scopes: []string{"acme/app:write", "acme/lib:read"}}
	tok, id, err := Issue(k, claims, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	want := authn.Principal{Subject: claims.Subject, Groups: claims.Groups, Scopes: claims.Scopes, TokenID: id}
	for name, tc := range accountCases() {
		a.Accounts = nil
		checks := &countingAccounts{AccountChecker: tc.accounts}
		if tc.accounts != nil {
			a.Accounts = checks
		}
		p, account, err := a.Authenticate(request(t, "Bearer "+tok))
		switch {
		case tc.err != nil:
			// No decision is neither a refusal nor a principal.
			if !errors.Is(err, tc.err) || errors.Is(err, authn.ErrUnauthenticated) || !p.Anonymous() || account != "" {
				t.Errorf("%s: %+v, %q, %v, want %v", name, p, account, err, tc.err)
			}
		case tc.refused:
			e, ok := errors.AsType[*authn.RefusedError](err)
			if !errors.Is(err, authn.ErrUnauthenticated) || !ok || *e != (authn.RefusedError{Subject: sessionSubject, TokenID: id, Reason: "is refused by its account"}) || !p.Anonymous() || account != "" {
				t.Errorf("%s: %+v, %q, %v, want a refusal for the log", name, p, account, err)
			}
		case err != nil || !reflect.DeepEqual(p, want) || account != tc.account:
			t.Errorf("%s: %+v, %q, %v, want %+v with account %q", name, p, account, err, want, tc.account)
		}
		if tc.accounts != nil && checks.calls != 1 {
			t.Errorf("%s: %d account checks, want 1", name, checks.calls)
		}
	}
}

// Service accounts and anonymous clients work while no account can be checked.
func TestAuthenticateAccountBypass(t *testing.T) {
	a, _, k := authenticator(t)
	checks := &countingAccounts{AccountChecker: fakeAccounts{states: map[string]accountState{alice.Subject: {id: "A1"}}, err: errStore}}
	a.Accounts = checks
	tok, _, err := Issue(k, alice, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if p, account, err := a.Authenticate(request(t, "Bearer "+tok)); err != nil || p.Subject != alice.Subject || account != "" {
		t.Errorf("service account: %+v, %q, %v", p, account, err)
	}
	if p, account, err := a.Authenticate(request(t)); err != nil || !p.Anonymous() || account != "" {
		t.Errorf("no header: %+v, %q, %v, want anonymous without an account", p, account, err)
	}
	if checks.calls != 0 {
		t.Errorf("%d account checks, want none", checks.calls)
	}
}

// A human credential that an earlier check rejects never reaches the account
// check, so it gets no 500 when that check fails.
func TestAuthenticateRejectedBeforeAccount(t *testing.T) {
	a, s, k := authenticator(t)
	checks := &countingAccounts{AccountChecker: fakeAccounts{err: errStore}}
	a.Accounts = checks
	issue := func(k Key, subject string, at time.Time) (tok, id string) {
		t.Helper()
		tok, id, err := Issue(k, Claims{Subject: subject}, at, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return tok, id
	}
	good, _ := issue(k, sessionSubject, now)
	revoked, id := issue(k, sessionSubject, now)
	if err := RevokeID(t.Context(), s, id, now); err != nil {
		t.Fatal(err)
	}
	expired, _ := issue(k, sessionSubject, now.Add(-2*time.Hour))
	forged, _ := issue(key(t, 2), sessionSubject, now)
	legacy, _ := issue(k, "oidc:alice", now)
	for name, r := range map[string]*http.Request{
		"revoked":      request(t, "Bearer "+revoked),
		"expired":      request(t, "Bearer "+expired),
		"unknown key":  request(t, "Bearer "+forged),
		"bad MAC":      request(t, "Bearer "+flipLast(good)),
		"legacy OIDC":  request(t, "Bearer "+legacy),
		"two headers":  request(t, "Bearer "+good, "Bearer "+good),
		"other scheme": request(t, "Token "+good),
	} {
		p, account, err := a.Authenticate(r)
		if !errors.Is(err, authn.ErrUnauthenticated) || !p.Anonymous() || account != "" {
			t.Errorf("%s: %+v, %q, %v, want ErrUnauthenticated", name, p, account, err)
		}
	}

	// Without the revocations there is no decision to pass on.
	a.Revocations = NewRevocationCache(fake.New(clock), clock)
	p, account, err := a.Authenticate(request(t, "Bearer "+good))
	if err == nil || errors.Is(err, authn.ErrUnauthenticated) || !p.Anonymous() || account != "" {
		t.Errorf("unreadable revocations: %+v, %q, %v, want a non-authentication error", p, account, err)
	}
	if checks.calls != 0 {
		t.Errorf("%d account checks, want none", checks.calls)
	}
}

func FuzzAuthenticate(f *testing.F) {
	k, err := NewKey(make([]byte, 48))
	if err != nil {
		f.Fatal(err)
	}
	s := fake.New(clock)
	if err := EnsureRevocations(f.Context(), s, now); err != nil {
		f.Fatal(err)
	}
	a := &Authenticator{Keys: Keys{k.ID: k}, Revocations: NewRevocationCache(s, clock), Now: clock}
	tok, _, err := Issue(k, alice, now, time.Hour)
	if err != nil {
		f.Fatal(err)
	}
	f.Add("Bearer " + tok)
	f.Add("Basic Og==")
	f.Add("")
	f.Fuzz(func(t *testing.T, h string) {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
		r.Header.Set("Authorization", h)
		p, _, err := a.Authenticate(r)
		if err == nil && p.Subject != alice.Subject {
			t.Fatalf("authenticated %+v from %q", p, h)
		}
	})
}
