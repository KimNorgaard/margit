package oidc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
)

type exchangeEnv struct {
	is      *issuer
	keys    token.Keys
	handler http.Handler
	revs    *token.RevocationCache
	log     *bytes.Buffer
	// provider is the handler's, so a test can set its account policy.
	provider *Provider
	// issued counts the calls to Issue.
	issued int
	// issueErr, when set, is what Issue returns.
	issueErr error
}

func newExchange(t *testing.T, scopeMap ScopeMap) *exchangeEnv {
	t.Helper()
	is := newIssuer(t)
	s := fake.New(clock)
	if err := token.EnsureRevocations(t.Context(), s, now); err != nil {
		t.Fatal(err)
	}
	revs := token.NewRevocationCache(s, clock)
	cfg := is.config(t)
	cfg.RevokedBefore = revs.SubjectBefore
	if scopeMap != nil {
		cfg.ScopeMap = scopeMap
	}
	k, err := token.NewKey(bytes.Repeat([]byte{7}, 48))
	if err != nil {
		t.Fatal(err)
	}
	e := &exchangeEnv{is: is, keys: token.Keys{k.ID: k}, revs: revs, log: &bytes.Buffer{}, provider: is.provider(t, cfg)}
	e.handler = NewHandler(HandlerConfig{
		Provider:    e.provider,
		Issuer:      is.URL,
		CLIClientID: "cli",
		Scopes:      []string{"openid", "groups"},
		Issue: func(_ context.Context, c Claims) (string, string, error) {
			e.issued++
			if e.issueErr != nil {
				return "", "", e.issueErr
			}
			tok, id, err := token.Issue(k, token.Claims{Subject: c.Subject, Groups: c.Groups, Scopes: c.Scopes}, now, TokenLifetime)
			if err != nil {
				return "", "", fmt.Errorf("%w: %w", ErrInvalid, err)
			}
			return tok, id, nil
		},
		Log: slog.New(slog.NewTextHandler(e.log, nil)),
	})
	return e
}

func (e *exchangeEnv) post(t *testing.T, target, contentType, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, target, strings.NewReader(body))
	r.Header.Set("Content-Type", contentType)
	r.Header.Set("Authorization", "Bearer mgt_expired")
	w := httptest.NewRecorder()
	e.handler.ServeHTTP(deadlineRecorder{w}, r)
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Type") != "application/json" {
		t.Errorf("Cache-Control %q, Content-Type %q", w.Header().Get("Cache-Control"), w.Header().Get("Content-Type"))
	}
	return w
}

// deadlineRecorder lets readForm set read deadlines, which a recorder has no
// connection for.
type deadlineRecorder struct{ *httptest.ResponseRecorder }

func (deadlineRecorder) SetReadDeadline(time.Time) error { return nil }

func form(kv ...string) string {
	v := url.Values{}
	for i := 0; i < len(kv); i += 2 {
		v.Add(kv[i], kv[i+1])
	}
	return v.Encode()
}

const urlencoded = "application/x-www-form-urlencoded"

func exchangeForm(idToken string, extra ...string) string {
	return form(append([]string{"grant_type", grantTokenExchange, "subject_token", idToken, "subject_token_type", typeIDToken}, extra...)...)
}

func TestConfig(t *testing.T) {
	e := newExchange(t, nil)
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/-/auth/config", nil)
	w := httptest.NewRecorder()
	e.handler.ServeHTTP(w, r)
	var got struct {
		Issuer   string   `json:"issuer"`
		ClientID string   `json:"client_id"`
		Scopes   []string `json:"scopes"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || got.Issuer != e.is.URL || got.ClientID != "cli" || !slices.Equal(got.Scopes, []string{"openid", "groups"}) {
		t.Errorf("%d %+v", w.Code, got)
	}
}

func TestExchange(t *testing.T) {
	e := newExchange(t, nil)
	w := e.post(t, "/-/auth/token", urlencoded+"; charset=utf-8", exchangeForm(sign(t, keys[0], "", e.is.claimsFor())))
	if w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var got struct {
		AccessToken     string `json:"access_token"`
		IssuedTokenType string `json:"issued_token_type"`
		TokenType       string `json:"token_type"`
		ExpiresIn       int    `json:"expires_in"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.IssuedTokenType != typeAccessToken || got.TokenType != "Bearer" || got.ExpiresIn != 8*3600 {
		t.Errorf("reply %+v", got)
	}

	// The margit token passes the ADR 0022 authenticator.
	a := &token.Authenticator{Keys: e.keys, Revocations: e.revs, Now: clock}
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/acme/app.git/info/refs", nil)
	r.Header.Set("Authorization", "Bearer "+got.AccessToken)
	p, err := a.Authenticate(r)
	if err != nil {
		t.Fatal(err)
	}
	if p.Subject != e.is.alice() || !slices.Equal(p.Groups, []string{"dev", "ops"}) || !slices.Equal(p.Scopes, []string{"acme/*:write", "acme/app:read"}) {
		t.Errorf("principal %+v", p)
	}
}

func TestExchangeRefused(t *testing.T) {
	e := newExchange(t, nil)
	good := sign(t, keys[0], "", e.is.claimsFor())
	browser := e.is.claimsFor()
	browser["aud"] = "web"
	for name, tc := range map[string]struct {
		target, contentType, body string
		status                    int
		code                      string
	}{
		"query string":           {"/-/auth/token?subject_token=x", urlencoded, exchangeForm(good), 400, "invalid_request"},
		"query before grant":     {"/-/auth/token?x=1", urlencoded, form("grant_type", "password"), 400, "invalid_request"},
		"JSON body":              {"/-/auth/token", "application/json", exchangeForm(good), 400, "invalid_request"},
		"no content type":        {"/-/auth/token", "", exchangeForm(good), 400, "invalid_request"},
		"body over 16 KiB":       {"/-/auth/token", urlencoded, exchangeForm(good + strings.Repeat("a", maxForm)), 400, "invalid_request"},
		"repeated parameter":     {"/-/auth/token", urlencoded, exchangeForm(good, "subject_token", good), 400, "invalid_request"},
		"bad encoding":           {"/-/auth/token", urlencoded, "grant_type=%zz", 400, "invalid_request"},
		"password grant":         {"/-/auth/token", urlencoded, form("grant_type", "password", "scope", "x"), 400, "unsupported_grant_type"},
		"no grant type":          {"/-/auth/token", urlencoded, form("subject_token", good, "subject_token_type", typeIDToken), 400, "invalid_request"},
		"empty body":             {"/-/auth/token", urlencoded, "", 400, "invalid_request"},
		"scope":                  {"/-/auth/token", urlencoded, exchangeForm(good, "scope", "acme/app:read"), 400, "invalid_request"},
		"audience":               {"/-/auth/token", urlencoded, exchangeForm(good, "audience", "x"), 400, "invalid_request"},
		"no subject token":       {"/-/auth/token", urlencoded, form("grant_type", grantTokenExchange, "subject_token_type", typeIDToken), 400, "invalid_request"},
		"access token type":      {"/-/auth/token", urlencoded, form("grant_type", grantTokenExchange, "subject_token", good, "subject_token_type", typeAccessToken), 400, "invalid_request"},
		"browser client's token": {"/-/auth/token", urlencoded, exchangeForm(sign(t, keys[0], "", browser)), 400, "invalid_grant"},
		"garbage token":          {"/-/auth/token", urlencoded, exchangeForm("x.y.z"), 400, "invalid_grant"},
	} {
		e.log.Reset()
		w := e.post(t, tc.target, tc.contentType, tc.body)
		if !strings.Contains(e.log.String(), "token exchange refused") || strings.Contains(e.log.String(), good) {
			t.Errorf("%s: log %q", name, e.log.String())
		}
		var got struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &got)
		if w.Code != tc.status || got.Error != tc.code {
			t.Errorf("%s: %d %q, want %d %q", name, w.Code, got.Error, tc.status, tc.code)
		}
	}
}

// A login whose mapped scopes don't fit in a token is refused.
func TestExchangeTooLarge(t *testing.T) {
	scopes := make([]string, 0, 200)
	for i := range 200 {
		scopes = append(scopes, fmt.Sprintf("%s/r%d:read", strings.Repeat("a", 30), i))
	}
	e := newExchange(t, ScopeMap{"ops": scopes})
	w := e.post(t, "/-/auth/token", urlencoded, exchangeForm(sign(t, keys[0], "", e.is.claimsFor())))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "invalid_grant") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

func TestExchangeServerError(t *testing.T) {
	e := newExchange(t, nil)
	e.is.failing.Store(true)
	w := e.post(t, "/-/auth/token", urlencoded, exchangeForm(sign(t, keys[0], "", e.is.claimsFor())))
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "server_error") {
		t.Errorf("JWKS down: %d %s", w.Code, w.Body)
	}
}

func TestExchangeIssueFails(t *testing.T) {
	for name, tt := range map[string]struct {
		err    error
		status int
		code   string
	}{
		"invalid": {fmt.Errorf("%w: scopes", ErrInvalid), http.StatusBadRequest, invalidGrant},
		"audit":   {errors.New("audit: write failed"), http.StatusInternalServerError, "server_error"},
	} {
		e := newExchange(t, nil)
		e.issueErr = tt.err
		w := e.post(t, "/-/auth/token", urlencoded, exchangeForm(sign(t, keys[0], "", e.is.claimsFor())))
		if w.Code != tt.status || !strings.Contains(w.Body.String(), tt.code) || strings.Contains(w.Body.String(), token.Prefix) {
			t.Errorf("%s: %d %s, want %d %s", name, w.Code, w.Body, tt.status, tt.code)
		}
	}
}
