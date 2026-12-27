package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/oidc"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// signInRoute signs alice in and returns the reply that would hold her
// credential.
type signInRoute struct {
	run func(t *testing.T, srv *httptest.Server, idp *forgeIdP) reply
	// unavailable is the status when there is no decision.
	unavailable int
}

var signInRoutes = map[string]signInRoute{
	"storage login": {func(t *testing.T, srv *httptest.Server, _ *forgeIdP) reply {
		t.Helper()
		return storageCallback(t, srv)
	}, http.StatusInternalServerError},
	"CLI exchange":  {cliExchange, http.StatusInternalServerError},
	"forge session": {createSession, http.StatusServiceUnavailable},
}

// createSession returns the reply to the forge's request for a session of alice.
func createSession(t *testing.T, srv *httptest.Server, idp *forgeIdP) reply {
	t.Helper()
	body, err := json.Marshal(map[string]string{"id_token": idp.idToken(t, "forge", "n1"), "nonce": "n1", "digest": digestOf("browser secret")})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/-/sessions", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+forgeSecret(1))
	return send(t, srv, req)
}

// signInWith signs alice in through route on a new pod with policy p, and
// returns the reply and the pod's log.
func signInWith(t *testing.T, idp *forgeIdP, st *fake.Store, p oidc.AccountPolicy, route signInRoute) (reply, string) {
	t.Helper()
	var log bytes.Buffer
	srv := policyPod(t, idp, st, podOptions{accounts: p, log: slog.New(slog.NewTextHandler(&log, nil))})
	got := route.run(t, srv, idp)

	// Close waits for the handler, which writes the log.
	srv.Close()
	return got, log.String()
}

// returnsCredential reports whether r holds a token or the ID of a session in st.
// The forge has the session's secret already, so the ID alone completes it.
func returnsCredential(t *testing.T, st *fake.Store, r reply) bool {
	t.Helper()
	return strings.Contains(r.body, "mgt_") || slices.ContainsFunc(sessionIDs(t, st), func(id string) bool {
		return strings.Contains(r.body, id)
	})
}

// credentialEvents returns how many tokens and sessions the audit log in st
// names.
func credentialEvents(t *testing.T, st *fake.Store) int {
	t.Helper()
	n := 0
	for _, e := range auditEvents(t, st) {
		if e.GetTokenIssued() != nil || e.GetSessionGrant() != nil {
			n++
		}
	}
	return n
}

// newDirectory initializes a version 1 directory for issuer and the clients of
// policyPod. Its events have the signer that auditEvents trusts.
func newDirectory(t *testing.T, issuer string) (b accountBootstrap, live, archive *fake.Store) {
	t.Helper()
	live = newSessionStore(t)
	b, archive = newBootstrap(t, live)
	b.signer, b.verifier = signingtest.Signer(), signingtest.Verifier(t, fake.New(nil))
	b.config.Issuer, b.config.BrowserClientID = issuer, "web"
	if err := initV1(t, &b); err != nil {
		t.Fatal(err)
	}
	return b, live, archive
}

func newResolver(t *testing.T, b accountBootstrap, m accounts.Mode) *accounts.Resolver {
	t.Helper()
	r, err := accounts.NewResolver(pinnedRepository(t, b), m)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// The real resolver decides on every route. An admitted sign-in still ends
// without a credential, because a version 1 directory can't confirm one.
func TestAccountPolicyResolver(t *testing.T) {
	const (
		refused   = "account policy refused the sign-in"
		noStates  = "unsupported directory schema version"
		mismatch  = "directory doesn't match the configuration"
		storeDown = "store down"
	)
	down := fake.Fail(errors.New(storeDown))
	idp := newForgeIdP(t)
	for name, tc := range map[string]struct {
		mode accounts.Mode
		// bound provisions alice before the sign-in.
		bound bool
		// issuer is the directory's, if it isn't the IdP's.
		issuer        string
		live, archive []fake.Rule

		// credentials are created before the sign-in fails.
		credentials int
		// logged is the reason in the log.
		logged string
	}{
		"restricted, unbound": {mode: accounts.ModeRestricted, logged: refused},
		"disabled, unbound":   {mode: accounts.ModeDisabled, logged: refused},
		"restricted, bound":   {mode: accounts.ModeRestricted, bound: true, credentials: 1, logged: noStates},
		"disabled, bound":     {mode: accounts.ModeDisabled, bound: true, credentials: 1, logged: noStates},
		"automatic, unbound":  {mode: accounts.ModeAutomatic, credentials: 1, logged: noStates},

		"other issuer, restricted": {mode: accounts.ModeRestricted, issuer: "https://other.example.com", logged: mismatch},
		"other issuer, automatic":  {mode: accounts.ModeAutomatic, issuer: "https://other.example.com", logged: mismatch},
		"directory down": {
			mode:   accounts.ModeRestricted,
			live:   []fake.Rule{{Op: fake.OpGet, Key: accounts.Key, Fault: down}},
			logged: storeDown,
		},
		"directory down after admission": {
			mode:        accounts.ModeRestricted,
			bound:       true,
			live:        []fake.Rule{{Op: fake.OpGet, Key: accounts.Key, Skip: 1, Fault: down}},
			credentials: 1,
			logged:      storeDown,
		},
		"archive down": {
			mode:    accounts.ModeRestricted,
			bound:   true,
			archive: []fake.Rule{{Op: fake.OpGet, Fault: down}},
			logged:  storeDown,
		},
		"audit log down": {
			mode:   accounts.ModeAutomatic,
			live:   []fake.Rule{{Op: fake.OpPut, Key: "audit/*", Fault: down}},
			logged: storeDown,
		},
		"unknown outcome": {
			mode:   accounts.ModeAutomatic,
			live:   []fake.Rule{{Op: fake.OpPut, Key: accounts.Key, Fault: fake.Fail(objectstore.ErrUnknownOutcome)}},
			logged: accounts.ErrUnknownOutcome.Error(),
		},
	} {
		for routeName, route := range signInRoutes {
			t.Run(name+"/"+routeName, func(t *testing.T) {
				issuer := tc.issuer
				if issuer == "" {
					issuer = idp.URL
				}
				b, live, archive := newDirectory(t, issuer)
				if tc.bound {
					if _, err := newResolver(t, b, accounts.ModeRestricted).Preprovision(t.Context(), issuer, "alice"); err != nil {
						t.Fatal(err)
					}
				}
				for _, r := range tc.live {
					live.Add(r)
				}
				for _, r := range tc.archive {
					archive.Add(r)
				}

				got, log := signInWith(t, idp, live, accountPolicy{newResolver(t, b, tc.mode)}, route)
				want := route.unavailable
				if tc.logged == refused {
					want = http.StatusForbidden
				}
				if got.status != want || returnsCredential(t, live, got) {
					t.Errorf("status %d, want %d without a credential\n%s", got.status, want, got.body)
				}
				if n := credentialEvents(t, live); n != tc.credentials {
					t.Errorf("%d credentials created, want %d", n, tc.credentials)
				}
				if !strings.Contains(log, tc.logged) || strings.Contains(log, "alice") {
					t.Errorf("log %q, want %q and no subject", log, tc.logged)
				}
			})
		}
	}
}

// Only an automatic sign-in binds, and its audit intent names the login and the
// request that the client saw.
func TestAccountPolicyBinds(t *testing.T) {
	idp := newForgeIdP(t)
	for _, mode := range []accounts.Mode{accounts.ModeRestricted, accounts.ModeAutomatic, accounts.ModeDisabled} {
		for name, route := range signInRoutes {
			t.Run(string(mode)+"/"+name, func(t *testing.T) {
				b, live, _ := newDirectory(t, idp.URL)
				got, _ := signInWith(t, idp, live, accountPolicy{newResolver(t, b, mode)}, route)

				var binds []*margitv1.AuditEvent
				for _, e := range auditEvents(t, live) {
					if e.GetAccountDirectoryIntent().GetMutation() == margitv1.AccountMutation_ACCOUNT_MUTATION_BIND {
						binds = append(binds, e)
					}
				}
				bindings := loadPinned(t, b).Directory().GetBindings()
				if mode != accounts.ModeAutomatic {
					if len(binds)+len(bindings) != 0 {
						t.Errorf("%d intents and %d bindings, want none", len(binds), len(bindings))
					}
					return
				}
				if len(binds) != 1 || len(bindings) != 1 || bindings[0].GetSubject() != "alice" {
					t.Fatalf("intents %v and bindings %v, want one of alice", binds, bindings)
				}
				e := binds[0]
				if got.requestID == "" || e.GetRequestId() != got.requestID || e.GetActor() != authn.HumanSubject(idp.URL, "alice") {
					t.Errorf("event %v, want alice in request %q", e, got.requestID)
				}
			})
		}
	}
}

// No directory can hold a subject of over 255 bytes, so no mode admits one. Only
// automatic tries to bind it, which fails without a decision and before any write.
func TestAccountPolicyLongSubject(t *testing.T) {
	const issuer = "https://idp.example.com"
	for _, mode := range []accounts.Mode{accounts.ModeRestricted, accounts.ModeAutomatic, accounts.ModeDisabled} {
		t.Run(string(mode), func(t *testing.T) {
			b, live, _ := newDirectory(t, issuer)
			before := len(auditEvents(t, live))
			err := accountPolicy{newResolver(t, b, mode)}.Admit(t.Context(), oidc.Login{
				Issuer: issuer, Subject: strings.Repeat("a", accounts.MaxSubjectSize+1), RequestID: ulid.New(time.Now()),
			})
			want := oidc.ErrRefused
			if mode == accounts.ModeAutomatic {
				want = accounts.ErrIntent
			}
			if !errors.Is(err, want) || errors.Is(err, oidc.ErrRefused) == (mode == accounts.ModeAutomatic) || errors.Is(err, oidc.ErrInvalid) {
				t.Errorf("%v, want only %v", err, want)
			}
			if n := len(auditEvents(t, live)) - before; n != 0 || len(loadPinned(t, b).Directory().GetBindings()) != 0 {
				t.Errorf("%d new audit events, want none and no binding", n)
			}
		})
	}
}

// cutoffResolver has an active account for alice, with a cutoff of any time. A
// reactivation can only set one that is a minute ahead.
type cutoffResolver struct{ cutoff time.Time }

func (cutoffResolver) SignIn(_ context.Context, _, subject, _ string) (string, error) {
	if subject != "alice" {
		return "", accounts.ErrRefused
	}
	return "01JF000000000000000000000A", nil
}

func (r cutoffResolver) Confirm(_ context.Context, _, subject string, idTokenIssued, issued time.Time) error {
	if subject != "alice" || idTokenIssued.Before(r.cutoff) || issued.Before(r.cutoff) {
		return accounts.ErrRefused
	}
	return nil
}

func TestAccountPolicyConfirms(t *testing.T) {
	idp := newForgeIdP(t)
	for name, route := range signInRoutes {
		for _, tc := range []struct {
			cutoff time.Duration
			status int
		}{{-time.Hour, http.StatusOK}, {time.Hour, http.StatusForbidden}} {
			st := newSessionStore(t)
			got, _ := signInWith(t, idp, st, accountPolicy{cutoffResolver{time.Now().Add(tc.cutoff)}}, route)
			if got.status != tc.status || returnsCredential(t, st, got) != (tc.status == http.StatusOK) {
				t.Errorf("%s, cutoff in %v: status %d, want %d\n%s", name, tc.cutoff, got.status, tc.status, got.body)
			}
			if n := credentialEvents(t, st); n != 1 {
				t.Errorf("%s, cutoff in %v: %d credentials created, want 1", name, tc.cutoff, n)
			}
		}
	}
}

// The ID token and the credential each have to be as new as the cutoff.
func TestAccountPolicyTimes(t *testing.T) {
	cutoff := time.Unix(1_800_000_000, 0)
	early := cutoff.Add(-time.Second)
	p := accountPolicy{cutoffResolver{cutoff}}
	for name, tc := range map[string]struct {
		idToken, issued time.Time
		want            error
	}{
		"both at the cutoff": {cutoff, cutoff, nil},
		"early ID token":     {early, cutoff, oidc.ErrRefused},
		"early credential":   {cutoff, early, oidc.ErrRefused},
	} {
		if err := p.Confirm(t.Context(), oidc.Login{Subject: "alice", IDTokenIssued: tc.idToken}, tc.issued); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
}
