package main

import (
	"errors"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
)

func tokenKeyID(t *testing.T) string {
	t.Helper()
	keys, err := token.LoadKeys(tokenKeyDir)
	if err != nil {
		t.Fatal(err)
	}
	for id := range keys {
		return id
	}
	t.Fatal("no token key")
	return ""
}

func TestIssueIn(t *testing.T) {
	keys, err := token.LoadKeys(tokenKeyDir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	st := fake.New(nil)
	c := token.Claims{Subject: "serviceaccount:flux", Scopes: []string{"acme/*:write", "acme/app:read"}}
	tok, id, err := issueIn(t.Context(), audit.NewWriter(st, signingtest.Signer(), time.Now), keys[tokenKeyID(t)], c, 8784*time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	at, err := token.Verify(keys, tok, now)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if at.GetSubject() != c.Subject || !slices.Equal(at.GetScopes(), c.Scopes) || at.GetId() != id {
		t.Errorf("claims %v", at)
	}
	es := auditEvents(t, st)
	if len(es) != 1 {
		t.Fatalf("%d events, want 1", len(es))
	}
	ti := es[0].GetTokenIssued()
	if es[0].GetActor() != operator || ti.GetTokenId() != id || ti.GetSubject() != c.Subject ||
		!slices.Equal(ti.GetScopes(), c.Scopes) || !ti.GetExpires().AsTime().Equal(at.GetExpiresAt().AsTime()) {
		t.Errorf("event %v, want token %s of %s by %s", es[0], id, c.Subject, operator)
	}

	boom := errors.New("boom")
	failing := fake.New(nil)
	failing.Add(fake.Rule{Op: fake.OpPut, Fault: fake.Fail(boom)})
	if tok, _, err := issueIn(t.Context(), audit.NewWriter(failing, signingtest.Signer(), time.Now), keys[tokenKeyID(t)], c, time.Hour, now); !errors.Is(err, boom) || tok != "" {
		t.Errorf("failing audit: %q, %v, want no token and %v", tok, err, boom)
	}
}

func TestTokenUsage(t *testing.T) {
	isolate(t)
	issue := func(drop string, extra ...string) []string {
		args := []string{"token", "issue"}
		for _, a := range []string{"-store=s3", "-bucket=b", "-s3-endpoint=http://127.0.0.1:1", "-signing-key-dir=" + keyDir, "-token-key-dir=" + tokenKeyDir, "-key-id=" + tokenKeyID(t), "-name=flux", "-scope=acme/app:read", "-ttl=1h"} {
			if !strings.HasPrefix(a, drop+"=") {
				args = append(args, a)
			}
		}
		return append(args, extra...)
	}
	// A case that wrongly passes validation fails fast on this endpoint.
	revoke := func(extra ...string) []string {
		return append([]string{"token", "revoke", "-store=s3", "-bucket=b", "-s3-endpoint=http://127.0.0.1:1", "-signing-key-dir=" + keyDir}, extra...)
	}
	id := ulid.New(time.Now())
	for name, args := range map[string][]string{
		"no subcommand":               {"token"},
		"unknown subcommand":          {"token", "mint"},
		"no key dir":                  issue("-token-key-dir"),
		"no key ID":                   issue("-key-id"),
		"no name":                     issue("-name"),
		"no ttl":                      issue("-ttl"),
		"issue without signing keys":  issue("-signing-key-dir"),
		"issue without store":         issue("-store"),
		"issue without bucket":        issue("-bucket"),
		"revoke without signing keys": {"token", "revoke", "-store=s3", "-bucket=b", "-id=" + id},
		"negative ttl":                issue("-ttl", "-ttl=-1h"),
		"ttl over 366 days":           issue("-ttl", "-ttl=8785h"),
		"bad name":                    issue("-name", "-name=Flux"),
		"bad scope":                   issue("", "-scope=acme/app:admin"),
		"issue argument":              issue("", "x"),
		"no store":                    {"token", "revoke", "-bucket=b", "-signing-key-dir=" + keyDir, "-id=" + id},
		"neither":                     revoke(),
		"both":                        revoke("-id="+id, "-subject=serviceaccount:flux"),
		"lowercase ID":                revoke("-id=" + strings.ToLower(id)),
		"revoke argument":             revoke("-id="+id, "x"),
		"short issuer key":            revoke("-subject=oidc-" + strings.Repeat("a", 31) + ":alice"),
		"long issuer key":             revoke("-subject=oidc-" + strings.Repeat("a", 33) + ":alice"),
		"uppercase key":               revoke("-subject=oidc-" + strings.Repeat("A", 32) + ":alice"),
		"empty sub":                   revoke("-subject=oidc-" + strings.Repeat("a", 32) + ":"),
		"empty legacy sub":            revoke("-subject=oidc:"),
		"unknown prefix":              revoke("-subject=user:alice"),
		"bad account name":            revoke("-subject=serviceaccount:Flux"),
	} {
		if err := run(t.Context(), args, io.Discard, io.Discard); !errors.Is(err, errUsage) {
			t.Errorf("%s: %v, want errUsage", name, err)
		}
	}
	if err := run(t.Context(), issue("-key-id", "-key-id="+strings.Repeat("0", 96)), io.Discard, io.Discard); err == nil || errors.Is(err, errUsage) {
		t.Errorf("unknown key ID: %v, want an error", err)
	}
}

func TestValidSubject(t *testing.T) {
	key := strings.Repeat("0123456789abcdef", 2)
	for _, s := range []string{"serviceaccount:flux", "oidc-" + key + ":alice", "oidc-" + key + ":a:b", "oidc-" + key + ":\n", "oidc:alice"} {
		if !validSubject(s) {
			t.Errorf("%q refused", s)
		}
	}
}

func TestRevokeIn(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	st := fake.New(func() time.Time { return now })
	if err := token.EnsureRevocations(t.Context(), st, now); err != nil {
		t.Fatal(err)
	}
	c := token.NewRevocationCache(st, func() time.Time { return now })
	keys, err := token.LoadKeys(tokenKeyDir)
	if err != nil {
		t.Fatal(err)
	}
	k := keys[tokenKeyID(t)]
	aw := audit.NewWriter(st, signingtest.Signer(), time.Now)

	// A token issued within MaxSkew after the revocation is revoked too.
	tokA, id, err := token.Issue(k, token.Claims{Subject: "a"}, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	tokAhead, _, err := token.Issue(k, token.Claims{Subject: "s"}, now.Add(token.MaxSkew-time.Second), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := revokeIn(t.Context(), st, aw, id, "", now); err != nil {
		t.Fatal(err)
	}
	before, err := revokeIn(t.Context(), st, aw, "", "s", now)
	if err != nil {
		t.Fatal(err)
	}
	if !before.Equal(now.Add(token.MaxSkew)) {
		t.Errorf("before %v, want now+%v", before, token.MaxSkew)
	}
	if before, _ := revokeIn(t.Context(), st, aw, "", "s", now.Add(time.Millisecond)); !before.Equal(now.Add(token.MaxSkew + time.Second)) {
		t.Errorf("before %v, want the next whole second", before)
	}
	for name, tok := range map[string]string{"by ID": tokA, "issued ahead": tokAhead} {
		at, err := token.Verify(keys, tok, now)
		if err != nil {
			t.Fatal(err)
		}
		if revoked, err := c.Revoked(t.Context(), at); !revoked || err != nil {
			t.Errorf("%s: %v, %v, want revoked", name, revoked, err)
		}
	}

	es := auditEvents(t, st)
	got := make([]string, 0, len(es))
	for _, e := range es {
		r := e.GetTokenRevoked()
		if e.GetActor() != operator || r == nil {
			t.Fatalf("event %v, want a revocation by %s", e, operator)
		}
		before := "-"
		if r.GetBefore() != nil {
			before = r.GetBefore().AsTime().Sub(now).String()
		}
		got = append(got, r.GetTokenId()+"|"+r.GetSubject()+"|"+before)
	}
	slices.Sort(got)
	want := []string{"|s|" + token.MaxSkew.String(), "|s|" + (token.MaxSkew + time.Second).String(), id + "||-"}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
}

func TestRevokeInAuditFails(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	st := fake.New(func() time.Time { return now })
	if err := token.EnsureRevocations(t.Context(), st, now); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	st.Add(fake.Rule{Op: fake.OpPut, Key: "audit/*", Fault: fake.Fail(boom)})
	aw := audit.NewWriter(st, signingtest.Signer(), time.Now)
	id := ulid.New(now)
	if _, err := revokeIn(t.Context(), st, aw, id, "", now); !errors.Is(err, boom) {
		t.Fatalf("by ID: %v, want %v", err, boom)
	}
	if _, err := revokeIn(t.Context(), st, aw, "", "serviceaccount:flux", now); !errors.Is(err, boom) {
		t.Fatalf("by subject: %v, want %v", err, boom)
	}
	revs, err := st.Get(t.Context(), token.RevocationsKey, "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(revs.Body)
	if err != nil {
		t.Fatal(err)
	}
	r, err := token.DecodeRevocations(b)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.GetTokenIds()) != 0 || len(r.GetSubjects()) != 0 {
		t.Errorf("revocations %v, want none without an event", r)
	}
}

func TestPublishKeys(t *testing.T) {
	signer, err := signing.LoadSigner(keyDir)
	if err != nil {
		t.Fatal(err)
	}
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	st := fake.New(nil)
	aw := audit.NewWriter(st, signingtest.Signer(), time.Now)
	if err := publishKeys(t.Context(), st, signer, aw); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{}
	for _, k := range signer.PublicKeys() {
		want[signing.KeyID(k)] = signing.Algorithm(k)
	}
	got := map[string]string{}
	for _, e := range auditEvents(t, st) {
		if e.GetActor() != "pod:"+host {
			t.Errorf("actor %q, want pod:%s", e.GetActor(), host)
		}
		got[e.GetSigningKeyAdded().GetKeyId()] = e.GetSigningKeyAdded().GetAlgorithm()
	}
	if !maps.Equal(got, want) || got[""] != "" {
		t.Fatalf("events %v, want %v", got, want)
	}

	// A start that adds no key records nothing.
	if err := publishKeys(t.Context(), st, signer, aw); err != nil {
		t.Fatal(err)
	}
	if n := len(auditEvents(t, st)); n != 2 {
		t.Errorf("%d events after a second start, want 2", n)
	}

	boom := errors.New("boom")
	failing := fake.New(nil)
	failing.Add(fake.Rule{Op: fake.OpPut, Key: "audit/*", Fault: fake.Fail(boom)})
	if err := publishKeys(t.Context(), failing, signer, audit.NewWriter(failing, signingtest.Signer(), time.Now)); !errors.Is(err, boom) {
		t.Errorf("failing audit: %v, want %v", err, boom)
	}
}
