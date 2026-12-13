package storageapi_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/wal"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// fakeTokens issues tokens named after their subject and records what it
// was asked to do.
type fakeTokens struct {
	noKey bool
	err   error
	calls []string
	actor wal.Actor
}

var tokenTime = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

func (f *fakeTokens) Issue(_ context.Context, a wal.Actor, name string, scopes []string, ttl time.Duration) (tok, id string, expires time.Time, err error) {
	f.actor = a
	f.calls = append(f.calls, fmt.Sprintf("issue %s %v %v", name, scopes, ttl))
	switch {
	case f.noKey:
		return "", "", time.Time{}, storageapi.ErrNoIssueKey
	case name == "Bad":
		return "", "", time.Time{}, fmt.Errorf("%w: name", storageapi.ErrInvalid)
	case f.err != nil:
		// A token alongside the error, so a handler that sends it is caught.
		return "tok-" + name, "", time.Time{}, f.err
	}
	return "tok-" + name, "01JF0000000000000000000005", tokenTime.Add(ttl), nil
}

func (f *fakeTokens) Revoke(_ context.Context, a wal.Actor, id, subject string) (time.Time, error) {
	f.actor = a
	f.calls = append(f.calls, "revoke "+id+subject)
	switch {
	case subject == "bad":
		return time.Time{}, fmt.Errorf("%w: subject", storageapi.ErrInvalid)
	case f.err != nil:
		return time.Time{}, f.err
	}
	return tokenTime, nil
}

// sameElements reports whether a and b hold the same strings in any order.
func sameElements(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

func newTokenEnv(t *testing.T, f *fakeTokens) *env {
	t.Helper()
	return newEnvWith(t, builtin.New(), func(c *storageapi.Config) { c.Tokens = f })
}

func TestIssueToken(t *testing.T) {
	f := &fakeTokens{}
	e := newTokenEnv(t, f)
	var got storageapiv1.IssuedToken
	e.do("POST", "/-/api/v1/tokens", "admin", `{"name": "ci", "scopes": ["acme/*:read", "acme/app:write"], "ttl": "3600s"}`).decode(t, http.StatusCreated, &got)
	if got.Token != "tok-ci" || got.Id != "01JF0000000000000000000005" || !apiTime(t, got.Expires).Equal(tokenTime.Add(time.Hour)) {
		t.Errorf("issued %v", &got)
	}
	if want := []string{"issue ci [acme/*:read acme/app:write] 1h0m0s"}; !slices.Equal(f.calls, want) {
		t.Errorf("calls %q, want %q", f.calls, want)
	}
	if f.actor.Subject != "serviceaccount:admin" || f.actor.TokenID != "01JF0000000000000000000001" || f.actor.RequestID == "" {
		t.Errorf("actor %+v", f.actor)
	}

	f.calls = nil
	for body, want := range map[string]int{
		`{"name": "ci", "scopes": ["host:admin"], "ttl": "60s"}`:                http.StatusUnprocessableEntity,
		`{"name": "ci", "scopes": ["acme/*:read", "host:admin"], "ttl": "60s"}`: http.StatusUnprocessableEntity,
		`{"name": "ci", "scopes": ["acme/*:read"]}`:                             http.StatusUnprocessableEntity,
		`{"name": "ci", "scopes": ["acme/*:read"], "ttl": "-1s"}`:               http.StatusCreated,
		`{"name": "Bad", "scopes": ["acme/*:read"], "ttl": "60s"}`:              http.StatusUnprocessableEntity,
		`{"name": "ci", "scopes": ["acme/*:read"], "ttl": "60s", "x": 1}`:       http.StatusBadRequest,
		`{"name": "ci", "scopes": ["acme/*:read"], "ttl": "1.5s"}`:              http.StatusCreated,
		`{"name": "ci", "scopes": ["acme/*:read"], "ttl": "1h"}`:                http.StatusBadRequest,
		`{"name": "ci", "scopes": ["acme/*:read"], "ttl": "60"}`:                http.StatusBadRequest,
		`{"name": "ci", "scopes": ["acme/*:read"], "ttl": ""}`:                  http.StatusBadRequest,
		`{"name": "ci", "scopes": ["acme/*:read"], "ttl": null}`:                http.StatusUnprocessableEntity,
		`{"name": "ci", "scopes": ["host:admin"], "ttl": "1h"}`:                 http.StatusBadRequest,
	} {
		if r := e.do("POST", "/-/api/v1/tokens", "admin", body); r.status != want {
			t.Errorf("%s: status %d, want %d: %s", body, r.status, want, r.body)
		}
	}
	// host:admin and a missing or malformed ttl never reach the issuer. A
	// negative one does, because the issuer checks the range.
	if want := []string{"issue ci [acme/*:read] -1s", "issue Bad [acme/*:read] 1m0s", "issue ci [acme/*:read] 1.5s"}; !sameElements(f.calls, want) {
		t.Errorf("calls %q, want %q", f.calls, want)
	}

	f.noKey = true
	if r := e.do("POST", "/-/api/v1/tokens", "admin", `{"name": "ci", "ttl": "60s"}`); r.status != http.StatusNotImplemented {
		t.Errorf("no issue key: status %d, want 501", r.status)
	}
	f.noKey, f.err = false, errors.New("boom")
	if r := e.do("POST", "/-/api/v1/tokens", "admin", `{"name": "ci", "ttl": "60s"}`); r.status != http.StatusInternalServerError || strings.Contains(string(r.body), "tok-") {
		t.Errorf("failed issue: status %d, want 500 without a token: %s", r.status, r.body)
	}
}

func TestRevokeToken(t *testing.T) {
	f := &fakeTokens{}
	e := newTokenEnv(t, f)
	var got storageapiv1.Revocation
	e.do("POST", "/-/api/v1/revocations", "admin", `{"token_id": "01JF0000000000000000000005"}`).decode(t, http.StatusOK, &got)
	if got.TokenId != "01JF0000000000000000000005" || got.Subject != "" || got.Before != nil {
		t.Errorf("revocation %v", &got)
	}
	got = storageapiv1.Revocation{}
	e.do("POST", "/-/api/v1/revocations", "admin", `{"subject": "serviceaccount:ci"}`).decode(t, http.StatusOK, &got)
	if got.Subject != "serviceaccount:ci" || !apiTime(t, got.Before).Equal(tokenTime) {
		t.Errorf("revocation %v", &got)
	}
	if want := []string{"revoke 01JF0000000000000000000005", "revoke serviceaccount:ci"}; !slices.Equal(f.calls, want) {
		t.Errorf("calls %q, want %q", f.calls, want)
	}
	if f.actor.Subject != "serviceaccount:admin" {
		t.Errorf("actor %+v", f.actor)
	}

	f.calls = nil
	for _, body := range []string{
		`{}`,
		`{"token_id": ""}`,
		`{"token_id": "01jf0000000000000000000005"}`,
		`{"subject": ""}`,
		`{"subject": "bad"}`,
	} {
		if r := e.do("POST", "/-/api/v1/revocations", "admin", body); r.status != http.StatusUnprocessableEntity {
			t.Errorf("%s: status %d, want 422", body, r.status)
		}
	}
	// protojson refused both members of the oneof as malformed JSON.
	if r := e.do("POST", "/-/api/v1/revocations", "admin", `{"token_id": "01JF0000000000000000000005", "subject": "serviceaccount:ci"}`); r.status != http.StatusBadRequest {
		t.Errorf("both targets: status %d, want 400", r.status)
	}
	if want := []string{"revoke bad"}; !slices.Equal(f.calls, want) {
		t.Errorf("calls %q, want only the subject the issuer checks", f.calls)
	}
	f.err = errors.New("boom")
	if r := e.do("POST", "/-/api/v1/revocations", "admin", `{"subject": "serviceaccount:ci"}`); r.status != http.StatusInternalServerError {
		t.Errorf("failed revoke: status %d, want 500", r.status)
	}
}

func TestTokensRefused(t *testing.T) {
	f := &fakeTokens{}
	e := newTokenEnv(t, f)
	for _, path := range []string{"/-/api/v1/tokens", "/-/api/v1/revocations"} {
		for who, want := range map[string]int{"": http.StatusUnauthorized, "acmeadmin": http.StatusForbidden} {
			if r := e.do("POST", path, who, `{"name": "ci", "ttl": "60s"}`); r.status != want {
				t.Errorf("%q on %s: status %d, want %d", who, path, r.status, want)
			}
		}
	}
	if len(f.calls) != 0 {
		t.Errorf("calls %q, want none", f.calls)
	}
}
