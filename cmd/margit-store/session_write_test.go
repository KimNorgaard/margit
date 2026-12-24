package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/oidc"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/pkg/client"
)

// sessionPost sends in to a session route of srv with the forge's secret, and
// returns the status and the body.
func sessionPost(t *testing.T, srv *httptest.Server, path string, in map[string]any) (int, map[string]string) {
	t.Helper()
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+path, bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+forgeSecret(1))
	r.Header.Set("Content-Type", "application/json")
	resp, err := srv.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, out
}

// newWriteSession signs alice in on srv and returns the ID of the session, whose
// digest is digestOf("x").
func newWriteSession(t *testing.T, srv *httptest.Server, idp *forgeIdP, write bool) string {
	t.Helper()
	in := map[string]any{"id_token": idp.idToken(t, "forge", "n1"), "nonce": "n1", "digest": digestOf("x")}
	if write {
		in["write"] = true
	}
	code, out := sessionPost(t, srv, "/-/sessions", in)
	if code != http.StatusOK {
		t.Fatalf("create: %d %v", code, out)
	}
	return out["id"]
}

func TestSessionWriteAccess(t *testing.T) {
	idp := newForgeIdP(t)
	b, live, _ := newServedDirectory(t, idp)
	repo := createApp(t, live)

	// Without setup, accounts are off.
	pod := func(setup func(*authSetup)) *httptest.Server {
		return policyPod(t, idp, live, podOptions{log: slog.New(slog.DiscardHandler), setup: func(f *authSetup) {
			m, err := oidc.ParseScopeMap([]byte(`{"dev": ["acme/app:admin", "acme/gone:write", "acme/*:read"]}`), builtin.CheckScope)
			if err != nil {
				t.Fatal(err)
			}
			f.scopeMap = m
			if setup != nil {
				setup(f)
			}
		}})
	}
	on := func(f *authSetup) {
		if err := f.useAccounts(t.Context(), b, accounts.ModeRestricted); err != nil {
			t.Fatal(err)
		}
	}
	check := func(name string, srv *httptest.Server, id, repoName string, want int, member, value string) {
		t.Helper()
		code, out := sessionPost(t, srv, "/-/sessions/write-access", map[string]any{"id": id, "digest": digestOf("x"), "org": "acme", "repo": repoName})
		if code != want || out[member] != value {
			t.Errorf("%s: %d %v, want %d with %s %q", name, code, out, want, member, value)
		}
		if _, ok := out["token"]; ok || want == http.StatusOK && len(out) != 1 {
			t.Errorf("%s: %v, want only the repository ID", name, out)
		}
	}
	const denied = "write_denied"

	// Alice has no account until bindAlice, and only a pod without accounts lets her
	// sign in before that.
	off := pod(nil)
	id := newWriteSession(t, off, idp, true)
	check("accounts off", off, id, "app", http.StatusServiceUnavailable, "message", "temporarily unavailable")
	check("no account", pod(on), id, "app", http.StatusForbidden, "code", denied)
	check("pin mismatch", pod((*authSetup).closeAccounts), id, "app", http.StatusServiceUnavailable, "message", "temporarily unavailable")

	account := bindAlice(t, b)
	srv := pod(on)
	id = newWriteSession(t, srv, idp, true)
	check("writable", srv, id, "app", http.StatusOK, "repository_id", repo)
	check("writable, no repository", srv, id, "gone", http.StatusNotFound, "message", "repository not found")
	check("read only, no repository", srv, id, "other", http.StatusForbidden, "code", denied)
	check("created without write", srv, newWriteSession(t, srv, idp, false), "app", http.StatusForbidden, "code", denied)

	// The session's own token stays read-only.
	code, out := sessionPost(t, srv, "/-/sessions/token", map[string]any{"id": id, "digest": digestOf("x")})
	if code != http.StatusOK {
		t.Fatalf("token: %d %v", code, out)
	}
	keys, err := token.LoadKeys(tokenKeyDir)
	if err != nil {
		t.Fatal(err)
	}
	at, err := token.Verify(keys, out["token"], time.Now())
	if err != nil {
		t.Fatal(err)
	}
	p := authn.Principal{Subject: at.GetSubject(), Scopes: at.GetScopes()}
	if ok, err := builtin.New().Check(t.Context(), p, authz.Write, authz.Resource{Org: "acme", Repo: "app"}); ok || err != nil {
		t.Errorf("the token %v can write: %v, %v", at, ok, err)
	}

	// The pod that ends a session isn't the one that is asked.
	ended := newWriteSession(t, srv, idp, true)
	if err := client.NewSessions(srv.URL, forgeSecret(1), srv.Client()).End(t.Context(), ended, digestOf("x")); err != nil {
		t.Fatal(err)
	}
	check("ended", pod(on), ended, "app", http.StatusUnauthorized, "message", "invalid session")
	suspendAccount(t, b, live, account)
	check("suspended", pod(on), id, "app", http.StatusUnauthorized, "message", "invalid session")
}

// A decision that can't be made is no denial, and a denial says nothing about
// the repository.
func TestRepoAccessWritable(t *testing.T) {
	st := newSessionStore(t)
	repo := createApp(t, st)
	writer := authn.Principal{Subject: "s", Scopes: []string{"acme/*:write"}, TokenID: "T1"}
	reader := authn.Principal{Subject: "s", Scopes: []string{"acme/*:read"}, TokenID: "T1"}
	boom := errors.New("boom")
	failing := authz.Func(func(context.Context, authn.Principal, authz.Action, authz.Resource) (bool, error) { return true, boom })
	for name, tc := range map[string]struct {
		p     authn.Principal
		authz authz.Authorizer
		repo  string
		fault string
		want  error
	}{
		"writer":                      {p: writer, repo: "app"},
		"reader":                      {p: reader, repo: "app", want: oidc.ErrWriteDenied},
		"writer, missing":             {p: writer, repo: "gone", want: oidc.ErrNoRepository},
		"reader, missing":             {p: reader, repo: "gone", want: oidc.ErrWriteDenied},
		"authorizer fails":            {p: writer, authz: failing, repo: "app", want: boom},
		"writer, name unreadable":     {p: writer, repo: "app", fault: names.Key("acme", "app"), want: boom},
		"reader, name unreadable":     {p: reader, repo: "app", fault: names.Key("acme", "app"), want: oidc.ErrWriteDenied},
		"writer, manifest unreadable": {p: writer, repo: "app", fault: "repos/*/manifest", want: boom},
		"reader, manifest unreadable": {p: reader, repo: "app", fault: "repos/*/manifest", want: oidc.ErrWriteDenied},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.authz == nil {
				tc.authz = builtin.New()
			}
			a := repoAccess{names.NewCache(st), wal.NewGuard(st, signingtest.Verifier(t, fake.New(nil))), tc.authz}
			if tc.fault != "" {
				st.Add(fake.Rule{Op: fake.OpGet, Key: tc.fault, Times: 1, Fault: fake.Fail(boom)})
			}
			got, err := a.writable(t.Context(), tc.p, "acme", tc.repo)
			if !errors.Is(err, tc.want) || (err == nil) != (got == repo) {
				t.Errorf("%q, %v, want %v", got, err, tc.want)
			}
		})
	}
}

// activeAccounts finds an active account for everyone.
type activeAccounts struct{}

func (activeAccounts) Accepts(context.Context, string, time.Time) (string, bool, error) {
	return "A1", true, nil
}

func (activeAccounts) Active(_ context.Context, ids []string) ([]string, error) { return ids, nil }

// deadlineRecorder lets the handler clear the read deadline, which a recorder
// has no connection for.
type deadlineRecorder struct{ *httptest.ResponseRecorder }

func (deadlineRecorder) SetReadDeadline(time.Time) error { return nil }

// One deadline covers the session checks and the repository lookup.
func TestSessionWriteAccessTimeout(t *testing.T) {
	keys, err := token.LoadKeys(tokenKeyDir)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := oidc.ParseSessionSecret(forgeSecret(1))
	if err != nil {
		t.Fatal(err)
	}
	const stall, slow = time.Hour, 20 * time.Second
	for name, delays := range map[string]map[string]time.Duration{
		"name":                         {names.Key("acme", "app"): stall},
		"manifest":                     {"repos/*/manifest": stall},
		"slow session, stalled lookup": {"sessions/*/record": slow, names.Key("acme", "app"): stall},
		"slow session, slow lookup":    {"sessions/*/record": slow, "repos/*/manifest": slow},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				st := newSessionStore(t)
				createApp(t, st)
				aw, revs := audit.NewWriter(st, signingtest.Signer(), time.Now), token.NewRevocationCache(st, time.Now)
				f := authSetup{
					oidcConfig: oidcConfig{forgeClientID: "forge"}, keys: keys, key: keys[tokenKeyID(t)],
					sessionSecrets: [][]byte{secret}, checker: activeAccounts{},
					repos: repoAccess{names.NewCache(st), wal.NewGuard(st, signingtest.Verifier(t, fake.New(nil))), builtin.New()},
				}
				digest := sha256.Sum256([]byte("x"))
				s := &token.Sessions{Store: st, Keys: keys, IssueKey: f.key, Revocations: revs, Accounts: f.checker, Audit: aw, Now: time.Now}
				id, _, err := s.Create(t.Context(), authn.HumanSubject("https://idp.example", "alice"), []string{"acme/app:write"}, true, digest[:])
				if err != nil {
					t.Fatal(err)
				}
				h := f.sessionsHandler(nil, st, revs, aw, slog.New(slog.DiscardHandler))
				post := func() *httptest.ResponseRecorder {
					body := `{"id":"` + id + `","digest":"` + digestOf("x") + `","org":"acme","repo":"app"}`
					r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/-/sessions/write-access", strings.NewReader(body))
					r.Header = http.Header{"Content-Type": {"application/json"}, "Authorization": {"Bearer " + forgeSecret(1)}}
					w := httptest.NewRecorder()
					h.ServeHTTP(deadlineRecorder{w}, r)
					return w
				}

				for key, d := range delays {
					st.Add(fake.Rule{Op: fake.OpGet, Key: key, Times: 1, Fault: fake.Delay(d)})
				}
				start := time.Now()
				w := post()
				if took := time.Since(start); w.Code != http.StatusServiceUnavailable || took != 30*time.Second {
					t.Errorf("stalled: %d %s after %v, want 503 after 30s", w.Code, w.Body, took)
				}
				if w := post(); w.Code != http.StatusOK {
					t.Errorf("after the stall: %d %s, want 200", w.Code, w.Body)
				}
			})
		})
	}
}
