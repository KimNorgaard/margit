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
	"reflect"
	"slices"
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
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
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
	if ok, err := builtin.New().Check(t.Context(), p, "", authz.Write, authz.Resource{Org: "acme", Repo: "app"}); ok || err != nil {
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
	failing := authz.Func(func(context.Context, authn.Principal, string, authz.Action, authz.Resource) (bool, error) {
		return true, boom
	})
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
			wantID := repo
			if tc.repo == "gone" || tc.fault == names.Key("acme", "app") {
				wantID = ""
			}
			checked := authz.Func(func(ctx context.Context, p authn.Principal, accountID string, act authz.Action, res authz.Resource) (bool, error) {
				if accountID != "A1" || res.RepoID != wantID {
					t.Errorf("checked account %q on repository %q, want A1 on %q", accountID, res.RepoID, wantID)
				}
				return tc.authz.Check(ctx, p, accountID, act, res)
			})
			a := repoAccess{names.NewCache(st), wal.NewGuard(st, signingtest.Verifier(t, fake.New(nil))), checked}
			if tc.fault != "" {
				st.Add(fake.Rule{Op: fake.OpGet, Key: tc.fault, Times: 1, Fault: fake.Fail(boom)})
			}
			got, err := a.writable(t.Context(), tc.p, "A1", "acme", tc.repo)
			if !errors.Is(err, tc.want) || (err == nil) != (got == repo) {
				t.Errorf("%q, %v, want %v", got, err, tc.want)
			}
		})
	}
}

// sessionActive is a request to the active accounts route of srv, for the session
// id and the repository acme/repo.
type sessionActive struct {
	srv               *httptest.Server
	session, reviewer string // the two secrets
	id, repo          string
}

// ask sends the request for ids, and returns the status and the body.
func (a sessionActive) ask(t *testing.T, ids []string) (int, map[string]any) {
	t.Helper()
	b, err := json.Marshal(map[string]any{"id": a.id, "digest": digestOf("x"), "org": "acme", "repo": a.repo, "account_ids": ids})
	if err != nil {
		t.Fatal(err)
	}
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, a.srv.URL+"/-/sessions/active-accounts", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+a.session)
	r.Header.Set("Content-Type", "application/json")
	if a.reviewer != "" {
		r.Header.Set("Margit-Reviewer-Client", a.reviewer)
	}
	resp, err := a.srv.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, out
}

// The active accounts route of the sessions answers from the pod's real
// directory, only for both secrets and a session that may write.
func TestSessionActiveAccounts(t *testing.T) {
	idp := newForgeIdP(t)
	b, live, _ := newServedDirectory(t, idp)
	repo := createApp(t, live)
	pod := func(setup func(*authSetup), secrets ...byte) *httptest.Server {
		return policyPod(t, idp, live, podOptions{log: slog.New(slog.DiscardHandler), setup: func(f *authSetup) {
			m, err := oidc.ParseScopeMap([]byte(`{"dev": ["acme/app:write", "acme/gone:write", "acme/*:read"]}`), builtin.CheckScope)
			if err != nil {
				t.Fatal(err)
			}
			f.scopeMap = m
			if setup != nil {
				setup(f)
			}
			for _, c := range secrets {
				f.reviewerSecrets = append(f.reviewerSecrets, bytes.Repeat([]byte{c}, 32))
			}
		}})
	}
	on := func(f *authSetup) {
		if err := f.useAccounts(t.Context(), b, accounts.ModeRestricted); err != nil {
			t.Fatal(err)
		}
	}
	refused := func(name string, code int, out map[string]any, want int, member, value string) {
		t.Helper()
		if code != want || out[member] != value {
			t.Errorf("%s: %d %v, want %d with %s %q", name, code, out, want, member, value)
		}
		for _, m := range []string{"repository_id", "account_ids"} {
			if _, ok := out[m]; ok {
				t.Errorf("%s: %v, want no %s", name, out, m)
			}
		}
	}
	session, reviewer := forgeSecret(1), forgeSecret(3)
	const denied, unavailable = "write_denied", "temporarily unavailable"

	// Only a pod without accounts lets alice sign in before she has one.
	off := pod(nil, 3)
	id := newWriteSession(t, off, idp, true)
	code, out := sessionActive{off, session, reviewer, id, "app"}.ask(t, []string{})
	refused("accounts off", code, out, http.StatusServiceUnavailable, "message", unavailable)
	code, out = sessionActive{pod(on, 3), session, reviewer, id, "app"}.ask(t, []string{})
	refused("no account", code, out, http.StatusForbidden, "code", denied)

	alice := bindAlice(t, b)
	r, err := accounts.NewResolver(served(t, b), accounts.ModeRestricted)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := r.Preprovision(t.Context(), b.config.Issuer, "bob")
	if err != nil {
		t.Fatal(err)
	}
	suspendAccount(t, b, live, bob)
	ids := []string{bob, alice, ulid.New(time.Now())}

	srv := pod(on, 3, 4)
	id = newWriteSession(t, srv, idp, true)
	for _, c := range []byte{3, 4} {
		code, out = sessionActive{srv, session, forgeSecret(c), id, "app"}.ask(t, ids)
		if want := (map[string]any{"repository_id": repo, "account_ids": []any{alice}}); code != http.StatusOK || !reflect.DeepEqual(out, want) {
			t.Errorf("secret %d: %d %v, want %v", c, code, out, want)
		}
	}
	sessions := client.NewSessions(srv.URL, session, srv.Client())
	if got, err := sessions.ActiveAccounts(t.Context(), client.SessionActiveQuery{ID: id, Digest: digestOf("x"), Org: "acme", Repo: "app", Credential: reviewer, AccountIDs: ids}); err != nil || got.RepositoryId != repo || !slices.Equal(got.AccountIds, []string{alice}) {
		t.Errorf("client: %+v, %v, want %s with %s", got, err, repo, alice)
	}
	if got, err := sessions.ActiveAccounts(t.Context(), client.SessionActiveQuery{ID: id, Digest: digestOf("x"), Org: "acme", Repo: "other", Credential: reviewer, AccountIDs: ids}); got != nil || !errors.Is(err, client.ErrWriteDenied) {
		t.Errorf("client, read only: %+v, %v, want %v", got, err, client.ErrWriteDenied)
	}
	if got, err := sessions.ActiveAccounts(t.Context(), client.SessionActiveQuery{ID: id, Digest: digestOf("x"), Org: "acme", Repo: "app", Credential: forgeSecret(5), AccountIDs: ids}); got != nil || err == nil {
		t.Errorf("client, wrong reviewer secret: %+v, %v, want an error", got, err)
	} else if e, ok := errors.AsType[*client.Error](err); !ok || e.Code != client.CodeInvalidReviewerClient {
		t.Errorf("client, wrong reviewer secret: %v, want code %s", err, client.CodeInvalidReviewerClient)
	}
	code, out = sessionActive{srv, session, reviewer, id, "app"}.ask(t, []string{})
	if want := (map[string]any{"repository_id": repo, "account_ids": []any{}}); code != http.StatusOK || !reflect.DeepEqual(out, want) {
		t.Errorf("no accounts: %d %v, want %v", code, out, want)
	}

	for name, tc := range map[string]struct {
		srv            *httptest.Server
		auth, reviewer string
		member, value  string
	}{
		"no session secret":       {srv, "", reviewer, "message", "invalid client credentials"},
		"wrong session secret":    {srv, forgeSecret(5), reviewer, "message", "invalid client credentials"},
		"no reviewer secret":      {srv, session, "", "code", client.CodeInvalidReviewerClient},
		"wrong reviewer secret":   {srv, session, forgeSecret(5), "code", client.CodeInvalidReviewerClient},
		"swapped":                 {srv, reviewer, session, "message", "invalid client credentials"},
		"replaced reviewer":       {pod(on, 4), session, reviewer, "code", client.CodeInvalidReviewerClient},
		"reviewer not configured": {pod(on), session, reviewer, "code", client.CodeInvalidReviewerClient},
	} {
		code, out := sessionActive{tc.srv, tc.auth, tc.reviewer, id, "app"}.ask(t, ids)
		refused(name, code, out, http.StatusForbidden, tc.member, tc.value)
	}

	code, out = sessionActive{srv, session, reviewer, id, "gone"}.ask(t, ids)
	refused("no repository", code, out, http.StatusNotFound, "message", "repository not found")
	code, out = sessionActive{srv, session, reviewer, id, "other"}.ask(t, ids)
	refused("read only, no repository", code, out, http.StatusForbidden, "code", denied)
	code, out = sessionActive{srv, session, reviewer, newWriteSession(t, srv, idp, false), "app"}.ask(t, ids)
	refused("read only", code, out, http.StatusForbidden, "code", denied)
	code, out = sessionActive{srv, session, reviewer, id, "app"}.ask(t, []string{alice, alice})
	refused("repeated ID", code, out, http.StatusBadRequest, "message", "malformed request")
	many := make([]string, 101)
	for i := range many {
		many[i] = ulid.New(time.Now())
	}
	code, out = sessionActive{srv, session, reviewer, id, "app"}.ask(t, many)
	refused("101 IDs", code, out, http.StatusBadRequest, "message", "malformed request")

	// A service account can't sign in, so its session is written directly.
	keys, err := token.LoadKeys(tokenKeyDir)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte("x"))
	s := &token.Sessions{Store: live, Keys: keys, IssueKey: keys[tokenKeyID(t)], Audit: audit.NewWriter(live, signingtest.Signer(), time.Now), Now: time.Now}
	service, _, err := s.Create(t.Context(), "serviceaccount:ci", []string{"acme/app:write"}, true, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	code, out = sessionActive{srv, session, reviewer, service, "app"}.ask(t, ids)
	refused("service account", code, out, http.StatusForbidden, "code", denied)

	// Without a decision from the directory there is no list, not even an empty one.
	code, out = sessionActive{pod((*authSetup).closeAccounts, 3), session, reviewer, id, "app"}.ask(t, ids)
	refused("pin mismatch", code, out, http.StatusServiceUnavailable, "message", unavailable)
	undecided := pod(func(f *authSetup) { f.checker = activeAccounts{err: errors.New("directory down")} }, 3)
	code, out = sessionActive{undecided, session, reviewer, id, "app"}.ask(t, ids)
	refused("account states unknown", code, out, http.StatusServiceUnavailable, "message", unavailable)
	code, out = sessionActive{undecided, session, reviewer, id, "app"}.ask(t, []string{})
	if code != http.StatusOK {
		t.Errorf("no accounts, states unknown: %d %v, want 200", code, out)
	}

	// A 503 here would mean that the states were read before write access was checked.
	code, out = sessionActive{undecided, session, reviewer, newWriteSession(t, srv, idp, false), "app"}.ask(t, ids)
	refused("read only, account states unknown", code, out, http.StatusForbidden, "code", denied)

	cold := pod(on, 3)
	live.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Times: 1, Fault: fake.Fail(errors.New("store down"))})
	code, out = sessionActive{cold, session, reviewer, id, "app"}.ask(t, ids)
	refused("directory down", code, out, http.StatusServiceUnavailable, "message", unavailable)

	// The pod that ends a session isn't the one that is asked.
	ended := newWriteSession(t, srv, idp, true)
	if err := client.NewSessions(srv.URL, session, srv.Client()).End(t.Context(), ended, digestOf("x")); err != nil {
		t.Fatal(err)
	}
	code, out = sessionActive{pod(on, 3), session, reviewer, ended, "app"}.ask(t, ids)
	refused("ended", code, out, http.StatusUnauthorized, "message", "invalid session")

	// suspendAccount would drop the state of bob.
	admin := wal.Actor{Subject: "serviceaccount:admin", TokenID: ulid.New(time.Now()), RequestID: ulid.New(time.Now())}
	if _, err := accounts.NewAdministrator(served(t, b)).Suspend(t.Context(), admin, authn.HumanSubject(idp.URL, "alice")); err != nil {
		t.Fatal(err)
	}
	code, out = sessionActive{pod(on, 3), session, reviewer, id, "app"}.ask(t, ids)
	refused("suspended", code, out, http.StatusUnauthorized, "message", "invalid session")
}

// activeAccounts finds an active account for everyone. Active first waits for
// delay, and fails with err if that is set.
type activeAccounts struct {
	delay time.Duration
	err   error
}

func (activeAccounts) Accepts(context.Context, string, time.Time) (string, bool, error) {
	return "A1", true, nil
}

func (a activeAccounts) Active(ctx context.Context, ids []string) ([]string, error) {
	select {
	case <-time.After(a.delay):
		return ids, a.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (activeAccounts) CountApprovals(context.Context, reviewindex.MergeReview) (int, error) {
	return 0, errors.New("no session route counts approvals")
}

// deadlineRecorder lets the handler clear the read deadline, which a recorder
// has no connection for.
type deadlineRecorder struct{ *httptest.ResponseRecorder }

func (deadlineRecorder) SetReadDeadline(time.Time) error { return nil }

// One deadline covers the session checks, the repository lookup and, on the
// active accounts route, the read of the account states.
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
	const access, active = "/-/sessions/write-access", "/-/sessions/active-accounts"
	for name, tc := range map[string]struct {
		route  string
		delays map[string]time.Duration
		states time.Duration
	}{
		"name":                         {route: access, delays: map[string]time.Duration{names.Key("acme", "app"): stall}},
		"manifest":                     {route: access, delays: map[string]time.Duration{"repos/*/manifest": stall}},
		"slow session, stalled lookup": {route: access, delays: map[string]time.Duration{"sessions/*/record": slow, names.Key("acme", "app"): stall}},
		"slow session, slow lookup":    {route: access, delays: map[string]time.Duration{"sessions/*/record": slow, "repos/*/manifest": slow}},
		"active, stalled lookup":       {route: active, delays: map[string]time.Duration{"repos/*/manifest": stall}},
		"active, slow states":          {route: active, delays: map[string]time.Duration{"sessions/*/record": slow}, states: slow},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				st := newSessionStore(t)
				createApp(t, st)
				aw, revs := audit.NewWriter(st, signingtest.Signer(), time.Now), token.NewRevocationCache(st, time.Now)
				f := authSetup{
					oidcConfig: oidcConfig{forgeClientID: "forge"}, keys: keys, key: keys[tokenKeyID(t)],
					sessionSecrets: [][]byte{secret}, reviewerSecrets: [][]byte{secret}, checker: activeAccounts{delay: tc.states},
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
					if tc.route == active {
						body = `{"account_ids":["` + id + `"],` + body[1:]
					}
					r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.route, strings.NewReader(body))
					r.Header = http.Header{"Content-Type": {"application/json"}, "Authorization": {"Bearer " + forgeSecret(1)}, "Margit-Reviewer-Client": {forgeSecret(1)}}
					w := httptest.NewRecorder()
					h.ServeHTTP(deadlineRecorder{w}, r)
					return w
				}

				for key, d := range tc.delays {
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
