package main

import (
	"errors"
	"io"
	"maps"
	"os"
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
		"bad scope":                   issue("", "-scope=acme/app:owner"),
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
