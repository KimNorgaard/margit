package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/oidc"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/sshlogin"
	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	sshStart = "/-/ssh/login"
	sshKeys  = "/-/ssh/keys"
)

func TestSSHPageOff(t *testing.T) {
	f := authSetup{}
	if f.sshConfig(nil, nil) != nil {
		t.Fatal("enabled SSH callback without SSH")
	}
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	h := f.withSSHPage(next, nil, nil, nil, nil)
	for _, path := range []string{sshStart, sshKeys} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		if w.Code != http.StatusTeapot {
			t.Errorf("%s reached SSH page while disabled", path)
		}
	}
}

// A refused credential never identifies an owner, even if the checker
// returned an account ID alongside its refusal.
func TestSSHPageRefused(t *testing.T) {
	st := fake.New(nil)
	id := ulid.New(time.Now())
	f := authSetup{
		checker:  &sessionPerson{account: id, suspended: true},
		sshLogin: sshlogin.NewWriter(st, signingtest.Signer(), signingtest.Verifier(t, fake.New(nil)), ulid.New(time.Now())),
	}
	cfg := f.sshConfig(nil, token.NewRevocationCache(st, time.Now))
	subject, tokenID := authn.HumanSubject("https://idp.example", "alice"), ulid.New(time.Now())
	if owner, err := f.sshAccount(t.Context(), subject, tokenID); err != nil || owner != "" {
		t.Fatal("page accepted a suspended owner")
	}
	if owner, err := cfg.Account(t.Context(), subject, tokenID); !errors.Is(err, oidc.ErrRefused) || owner != "" {
		t.Fatal("callback did not report a refusal")
	}
	if _, err := cfg.OpenLogin("invalid"); !errors.Is(err, oidc.ErrInvalid) {
		t.Fatal("callback did not report invalid state")
	}
}

// existingSSHKey registers an Ed25519 key with write access from a previous sign-in.
func existingSSHKey(t *testing.T, b accountBootstrap, id string, fp sshsig.Fingerprint) {
	t.Helper()
	w := sshlogin.NewWriter(b.live, b.signer, b.verifier, b.config.DirectoryID)
	if err := w.Initialize(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	r, _, err := w.Reader().Read(t.Context(), sshlogin.Browser)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-time.Hour)
	a := wal.Actor{Subject: authn.HumanSubject(b.config.Issuer, "alice"), TokenID: ulid.New(at), AccountID: id, RequestID: ulid.New(at)}
	owner := sshlogin.Owner{
		Actor: a, Epoch: r.GetEpoch(), Recheck: func(context.Context) error { return nil },
		Grant: &margitv1.SSHGrant{
			Subject: a.Subject, TokenId: a.TokenID, Scopes: []string{"acme/app:write"},
			SignedInAt: timestamppb.New(at), ExpiresAt: timestamppb.New(at.Add(8 * time.Hour)),
		},
	}
	if err := w.Add(t.Context(), owner, sshsig.Key{Algorithm: "ssh-ed25519", Fingerprint: fp}); err != nil {
		t.Fatal(err)
	}
}

func TestSSHPagePods(t *testing.T) {
	idp := newForgeIdP(t)
	idp.claims = map[string]any{"auth_time": time.Now().Unix()}
	b, live, _ := newServedDirectory(t, idp)
	id := bindAlice(t, b)
	existingSSHKey(t, b, id, sshsig.Fingerprint{1})
	pod := func() (*httptest.Server, *sshlogin.Reader) {
		var reader *sshlogin.Reader
		srv := policyPod(t, idp, live, podOptions{log: slog.New(slog.DiscardHandler), setup: func(f *authSetup) {
			f.sshSignatures = []string{"ssh-ed25519"}
			if err := f.useAccounts(t.Context(), b, accounts.ModeRestricted); err != nil {
				t.Fatal(err)
			}
			reader = f.sshLogin.Reader()
		}})
		for _, path := range []string{sshStart, sshKeys} {
			if send(t, srv, newRequest(t, http.MethodGet, srv.URL+path, nil)).status != 503 || reader.Epoch() != "" {
				t.Fatal("browser request enabled SSH before warm-up")
			}
		}
		if _, _, err := reader.Read(t.Context(), sshlogin.Command); err != nil {
			t.Fatal(err)
		}
		return srv, reader
	}
	first, reader := pod()
	second, _ := pod()
	p := registerPod{t: t, srv: first, idp: idp}
	login := p.followApproval(first.URL+sshStart, second)
	cookie := replyCookie(login, "__Host-margit-ssh")
	if login.status != 303 || login.location != sshKeys || cookie == nil || strings.Contains(login.body, token.Prefix) {
		t.Fatalf("SSH callback status %d, want only a confirmation", login.status)
	}
	page := p.get(first.URL+sshKeys, cookie)
	if page.status != 200 || !strings.Contains(page.body, id) {
		t.Fatalf("owner list status %d", page.status)
	}
	change := approvalFields(page)
	change.Set("action", "renew")
	post := func(srv *httptest.Server, form url.Values) reply {
		r := newRequest(t, http.MethodPost, srv.URL+sshKeys, form)
		r.Header.Set("Origin", "https://git.example.com")
		r.AddCookie(cookie)
		return send(t, srv, r)
	}
	confirm := post(second, change)
	if confirm.status != 200 || !strings.Contains(confirm.body, "acme/*:read") {
		t.Fatalf("renewal form status %d", confirm.status)
	}
	if got := post(first, approvalFields(confirm)); got.status != 303 || got.location != sshKeys {
		t.Fatalf("renewal status %d", got.status)
	}
	reg, _, err := reader.Read(t.Context(), sshlogin.Authentication)
	if err != nil {
		t.Fatal(err)
	}
	g := reg.GetKeys()[0].GetGrant()
	var issued *margitv1.SSHLoginIssued
	for _, e := range auditEvents(t, live) {
		if e.GetRequestId() == login.requestID {
			issued = e.GetSshLoginIssued()
		}
	}
	if issued == nil || issued.GetTokenId() != g.GetTokenId() || strings.Join(g.GetScopes(), ",") != "acme/*:read" {
		t.Fatal("grant does not match signed login")
	}
	// A new pod sees revocation immediately, without a cached decision.
	if err := token.RevokeID(t.Context(), live, g.GetTokenId(), time.Now()); err != nil {
		t.Fatal(err)
	}
	third, _ := pod()
	if got := p.get(third.URL+sshKeys, cookie); got.status != 403 {
		t.Fatalf("revoked login: %d", got.status)
	}
	if err := live.Delete(t.Context(), sshlogin.Key); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reader.Read(t.Context(), sshlogin.Command); err == nil {
		t.Fatal("missing registry accepted")
	}
	if p.get(first.URL+sshStart).status != 503 || p.get(first.URL+sshKeys, cookie).status != 503 || p.get(first.URL+"/-/auth/login").status != 302 {
		t.Fatal("registry loss should disable SSH alone")
	}
}
