package token

import (
	"errors"
	"net/http"
	"net/http/httptest"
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
		p, err := a.Authenticate(r)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if p.Subject != alice.Subject || p.TokenID != id || !slices.Equal(p.Groups, alice.Groups) || !slices.Equal(p.Scopes, alice.Scopes) {
			t.Errorf("%s: principal %+v", name, p)
		}
	}
	if p, err := a.Authenticate(request(t)); err != nil || !p.Anonymous() {
		t.Errorf("no header: %+v, %v, want anonymous", p, err)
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
		"bad MAC":        request(t, "Bearer "+flipLast(tok)),
		"truncated":      request(t, "Bearer "+tok[:len(tok)-5]),
	} {
		_, err := a.Authenticate(r)
		if !errors.Is(err, authn.ErrUnauthenticated) {
			t.Errorf("%s: %v, want ErrUnauthenticated", name, err)
			continue
		}
		_, cred, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		for _, secret := range []string{tok, forged, legacy, strings.TrimSpace(cred)} {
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
	_, err = a.Authenticate(request(t, "Bearer "+tok))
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
	_, err = a.Authenticate(request(t, "Bearer "+tok))
	if e, ok := errors.AsType[*authn.RefusedError](err); !ok || *e != (authn.RefusedError{Subject: alice.Subject, TokenID: id, Reason: "expired"}) {
		t.Errorf("expired: %v, want the subject and token ID", err)
	}
	_, err = a.Authenticate(request(t, "Bearer "+flipLast(tok)))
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
	_, err = a.Authenticate(request(t, "Bearer "+tok))
	if err == nil || errors.Is(err, authn.ErrUnauthenticated) {
		t.Fatalf("got %v, want a non-authentication error", err)
	}

	// The Storage API logs this error.
	if leaks(err.Error(), tok) {
		t.Errorf("error %q holds part of the token", err)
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
		p, err := a.Authenticate(r)
		if err == nil && p.Subject != alice.Subject {
			t.Fatalf("authenticated %+v from %q", p, h)
		}
	})
}
