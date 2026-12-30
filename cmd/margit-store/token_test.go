package main

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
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
		"status wildcard":             issue("", "-scope=acme/*:status"),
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

// Each case breaks one object prepareStore needs, and the pod refuses to start.
func TestPrepareStoreRefused(t *testing.T) {
	signer, err := signing.LoadSigner(keyDir)
	if err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	marshal := func(m proto.Message) []byte {
		b, err := proto.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for name, tc := range map[string]struct {
		key  string
		body []byte
		rule fake.Rule
		want error
	}{
		"clean store": {},
		"key set schema version": {
			key: signing.KeySetKey, body: marshal(&margitv1.KeySet{SchemaVersion: 2}), want: signing.ErrSchemaVersion,
		},
		"keys not published": {
			rule: fake.Rule{Op: fake.OpPut, Key: signing.KeySetKey, Fault: fake.Fail(boom)}, want: boom,
		},
		"revocations schema version": {
			key: token.RevocationsKey, body: marshal(&margitv1.Revocations{SchemaVersion: 2}), want: token.ErrSchemaVersion,
		},
		"revocations unreadable": {
			rule: fake.Rule{Op: fake.OpGet, Key: token.RevocationsKey, Fault: fake.Fail(boom)}, want: boom,
		},
		"revocations not created": {
			rule: fake.Rule{Op: fake.OpPut, Key: token.RevocationsKey, Fault: fake.Fail(boom)}, want: boom,
		},
	} {
		// The bubble's fake clock runs out publishTimeout at once when a
		// refusal retries until its deadline.
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				st := fake.New(nil)
				if tc.body != nil {
					if _, err := st.Put(t.Context(), tc.key, bytes.NewReader(tc.body), int64(len(tc.body)), objectstore.CreateOnly()); err != nil {
						t.Fatal(err)
					}
				}
				if tc.rule.Op != fake.OpAny {
					st.Add(tc.rule)
				}

				err := prepareStore(t.Context(), st, signer, audit.NewWriter(st, signer, time.Now))
				if tc.want == nil && err != nil || tc.want != nil && !errors.Is(err, tc.want) {
					t.Errorf("prepareStore = %v, want %v", err, tc.want)
				}
			})
		})
	}
}

func TestAPITokens(t *testing.T) {
	keys, err := token.LoadKeys(tokenKeyDir)
	if err != nil {
		t.Fatal(err)
	}
	st := fake.New(nil)
	if err := token.EnsureRevocations(t.Context(), st, time.Now()); err != nil {
		t.Fatal(err)
	}
	api := apiTokens{st, audit.NewWriter(st, signingtest.Signer(), time.Now), keys, tokenKeyID(t)}
	actor := wal.Actor{Subject: "serviceaccount:admin", TokenID: "01JF0000000000000000000001", RequestID: "01JF000000000000000000000R"}

	tok, id, expires, err := api.Issue(t.Context(), actor, "ci", []string{"acme/*:read", "acme/app:check", "acme/app:status"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	at, err := token.Verify(keys, tok, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if at.GetSubject() != "serviceaccount:ci" || !slices.Equal(at.GetScopes(), []string{"acme/*:read", "acme/app:check", "acme/app:status"}) || at.GetId() != id || !at.GetExpiresAt().AsTime().Equal(expires) {
		t.Errorf("token %v", at)
	}
	if _, err := api.Revoke(t.Context(), actor, id, ""); err != nil {
		t.Fatal(err)
	}
	before, err := api.Revoke(t.Context(), actor, "", "serviceaccount:other")
	if err != nil || before.Before(time.Now()) {
		t.Fatalf("subject revocation: %v, %v, want a time ahead", before, err)
	}
	if revoked, err := token.NewRevocationCache(st, time.Now).Revoked(t.Context(), at); !revoked || err != nil {
		t.Errorf("issued token after its revocation: %v, %v, want revoked", revoked, err)
	}
	events := auditEvents(t, st)
	got := make([]string, 0, len(events))
	for _, e := range events {
		if e.GetActor() != actor.Subject || e.GetActorTokenId() != actor.TokenID || e.GetRequestId() != actor.RequestID {
			t.Errorf("event %v, want the caller as actor", e)
		}
		got = append(got, e.GetTokenIssued().GetTokenId()+"|"+e.GetTokenRevoked().GetTokenId()+"|"+e.GetTokenRevoked().GetSubject())
	}
	slices.Sort(got)
	want := []string{"|" + id + "|", "||serviceaccount:other", id + "||"}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}

	for name, c := range map[string]struct {
		name   string
		scopes []string
		ttl    time.Duration
	}{
		"bad name":        {"Ci", nil, time.Hour},
		"bad scope":       {"ci", []string{"acme/app:owner"}, time.Hour},
		"status wildcard": {"ci", []string{"acme/*:status"}, time.Hour},
		"host:admin":      {"ci", []string{"acme/*:read", "host:admin"}, time.Hour},
		"zero ttl":        {"ci", nil, 0},
		"negative ttl":    {"ci", nil, -time.Hour},
		"too long":        {"ci", nil, token.MaxLifetime + time.Second},
		"token over 4KiB": {"ci", slices.Repeat([]string{"acme/" + strings.Repeat("r", 60) + ":read"}, 80), time.Hour},
	} {
		if _, _, _, err := api.Issue(t.Context(), actor, c.name, c.scopes, c.ttl); !errors.Is(err, storageapi.ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}
	if _, err := api.Revoke(t.Context(), actor, "", "user:alice"); !errors.Is(err, storageapi.ErrInvalid) {
		t.Errorf("bad subject: %v, want ErrInvalid", err)
	}
	for name, keyID := range map[string]string{"no key": "", "unknown key": strings.Repeat("0", 96)} {
		api.keyID = keyID
		if _, _, _, err := api.Issue(t.Context(), actor, "ci", nil, time.Hour); !errors.Is(err, storageapi.ErrNoIssueKey) {
			t.Errorf("%s: %v, want ErrNoIssueKey", name, err)
		}
	}
}
