package sshlogin_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/sshlogin"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const directory = "01JF000000000000000000000B"

func registry(n int) *margitv1.SSHLoginKeys {
	r := &margitv1.SSHLoginKeys{
		SchemaVersion: 1, WriterToken: []byte("0123456789abcdef"),
		DirectoryId: directory, Epoch: "01JF000000000000000000000C", Generation: 1,
	}
	for i := range n {
		r.Keys = append(r.Keys, &margitv1.SSHLoginKey{
			Fingerprint: fmt.Appendf(nil, "%032d", i), Algorithm: ssh.KeyAlgoMLDSA44Ed25519,
			AccountId: fmt.Sprintf("%026d", i%200), EventId: fmt.Sprintf("%026d", i),
		})
	}
	return r
}

func grant() *margitv1.SSHGrant {
	// The ULID truncates to milliseconds. The expiry keeps the exact time.
	start := time.Date(2026, 12, 31, 12, 0, 0, 999999, time.UTC)
	return &margitv1.SSHGrant{
		Subject: authn.HumanSubject(server, "alice"), TokenId: ulid.New(start),
		SignedInAt: timestamppb.New(start), ExpiresAt: timestamppb.New(start.Add(8 * time.Hour)),
		Scopes: []string{"acme/*:read", "acme/app:write"},
	}
}

func checkRegistry(t *testing.T, r *margitv1.SSHLoginKeys, valid bool) {
	t.Helper()
	err := sshlogin.Validate(directory, r)
	if valid && err != nil || !valid && !errors.Is(err, sshlogin.ErrCorrupt) {
		t.Errorf("Validate: %v, want valid=%t", err, valid)
	}
}

func TestRegistry(t *testing.T) {
	checkRegistry(t, nil, false)
	checkRegistry(t, registry(0), true)
	r := registry(3)
	r.GetKeys()[0].Algorithm = ssh.KeyAlgoRSA
	r.GetKeys()[1].Algorithm = ssh.KeyAlgoED25519
	r.GetKeys()[2].Grant = grant()
	checkRegistry(t, r, true)
	empty := registry(0)
	empty.DirectoryId = ""
	if !errors.Is(sshlogin.Validate("", empty), sshlogin.ErrCorrupt) {
		t.Error("accepted a missing directory ID")
	}

	unknown := []byte{0x78, 1}
	for name, damage := range map[string]func(*margitv1.SSHLoginKeys){
		"missing version":   func(r *margitv1.SSHLoginKeys) { r.SchemaVersion = 0 },
		"future version":    func(r *margitv1.SSHLoginKeys) { r.SchemaVersion = 1<<32 + 1 },
		"writer token":      func(r *margitv1.SSHLoginKeys) { r.WriterToken = nil },
		"other directory":   func(r *margitv1.SSHLoginKeys) { r.DirectoryId = account },
		"epoch":             func(r *margitv1.SSHLoginKeys) { r.Epoch = "" },
		"generation":        func(r *margitv1.SSHLoginKeys) { r.Generation = 0 },
		"unknown":           func(r *margitv1.SSHLoginKeys) { r.ProtoReflect().SetUnknown(unknown) },
		"unknown key field": func(r *margitv1.SSHLoginKeys) { r.GetKeys()[0].ProtoReflect().SetUnknown(unknown) },
		"missing key":       func(r *margitv1.SSHLoginKeys) { r.GetKeys()[0] = nil },
		"fingerprint":       func(r *margitv1.SSHLoginKeys) { r.GetKeys()[0].Fingerprint = make([]byte, 31) },
		"two owners": func(r *margitv1.SSHLoginKeys) {
			r.GetKeys()[0].Revoked = true
			r.GetKeys()[1].Fingerprint = r.GetKeys()[0].GetFingerprint()
		},
		"owner":              func(r *margitv1.SSHLoginKeys) { r.GetKeys()[0].AccountId = "" },
		"event":              func(r *margitv1.SSHLoginKeys) { r.GetKeys()[0].EventId = "" },
		"signature format":   func(r *margitv1.SSHLoginKeys) { r.GetKeys()[0].Algorithm = ssh.KeyAlgoRSASHA256 },
		"active exemption":   func(r *margitv1.SSHLoginKeys) { r.GetKeys()[0].Exempt = true },
		"revoked with grant": func(r *margitv1.SSHLoginKeys) { r.GetKeys()[2].Revoked = true },
	} {
		t.Run(name, func(t *testing.T) {
			bad := proto.CloneOf(r)
			damage(bad)
			checkRegistry(t, bad, false)
		})
	}
}

func TestGrant(t *testing.T) {
	unknown := []byte{0x78, 1}
	for name, damage := range map[string]func(*margitv1.SSHGrant){
		"service":        func(g *margitv1.SSHGrant) { g.Subject = "serviceaccount:ci" },
		"UTF-8":          func(g *margitv1.SSHGrant) { g.Subject += "\xff" },
		"subject size":   func(g *margitv1.SSHGrant) { g.Subject = authn.HumanSubject(server, strings.Repeat("x", 256)) },
		"token":          func(g *margitv1.SSHGrant) { g.TokenId = "" },
		"before sign-in": func(g *margitv1.SSHGrant) { g.TokenId = ulid.New(g.GetSignedInAt().AsTime().Add(-time.Millisecond)) },
		"issued at expiry": func(g *margitv1.SSHGrant) {
			g.GetSignedInAt().Nanos, g.GetExpiresAt().Nanos = 0, 0
			g.TokenId = ulid.New(g.GetExpiresAt().AsTime())
		},
		"no sign-in":         func(g *margitv1.SSHGrant) { g.SignedInAt = nil },
		"no expiry":          func(g *margitv1.SSHGrant) { g.ExpiresAt = nil },
		"expiry plus one ns": func(g *margitv1.SSHGrant) { g.GetExpiresAt().Nanos++ },
		"unknown":            func(g *margitv1.SSHGrant) { g.ProtoReflect().SetUnknown(unknown) },
		"unknown sign-in":    func(g *margitv1.SSHGrant) { g.GetSignedInAt().ProtoReflect().SetUnknown(unknown) },
		"unknown expiry":     func(g *margitv1.SSHGrant) { g.GetExpiresAt().ProtoReflect().SetUnknown(unknown) },
		"no scopes":          func(g *margitv1.SSHGrant) { g.Scopes = nil },
		"duplicate scope":    func(g *margitv1.SSHGrant) { g.Scopes = []string{"a/*:read", "a/*:read"} },
		"unsorted":           func(g *margitv1.SSHGrant) { g.Scopes = []string{"b/*:write", "a/*:read"} },
	} {
		t.Run(name, func(t *testing.T) {
			r := registry(1)
			g := grant()
			damage(g)
			r.GetKeys()[0].Grant = g
			checkRegistry(t, r, false)
		})
	}
	for _, scope := range []string{"host:admin", "a/*:admin", "a/b:status", "a/b:check", "a/:write", "api/b:read", "*/b:read", "a/b/c:read"} {
		t.Run(scope, func(t *testing.T) {
			r := registry(1)
			r.GetKeys()[0].Grant = grant()
			r.GetKeys()[0].GetGrant().Scopes = []string{scope}
			checkRegistry(t, r, false)
		})
	}
}

func TestRegistryOwnerLimits(t *testing.T) {
	r := registry(51)
	for i, k := range r.GetKeys() {
		k.AccountId = account
		k.Revoked = i >= 5
	}
	checkRegistry(t, r, false)
	r.GetKeys()[50].Exempt = true
	checkRegistry(t, r, true)
	r.GetKeys()[5].Revoked = false
	checkRegistry(t, r, false)
}

func TestRegistryCapacity(t *testing.T) {
	g := grant()
	g.Subject = authn.HumanSubject(server, strings.Repeat("x", 255))
	start := time.Date(9999, 12, 30, 0, 0, 0, 999999999, time.UTC)
	g.SignedInAt, g.ExpiresAt = timestamppb.New(start), timestamppb.New(start.Add(8*time.Hour))
	g.TokenId = ulid.New(start)
	// Each 126-byte scope takes 128 bytes including its tag and length.
	g.Scopes = make([]string, 16)
	for i := range g.GetScopes() {
		g.GetScopes()[i] = fmt.Sprintf("org%016d/%s:write", i, strings.Repeat("r", 100))
	}
	if proto.Size(&margitv1.SSHGrant{Scopes: g.GetScopes()}) != 2<<10 {
		t.Fatal("wrong size of test scopes")
	}

	r := registry(8192)
	for i, k := range r.GetKeys() {
		if i >= 512 {
			k.Revoked, k.Exempt = true, true
		}
	}
	checkRegistry(t, r, true)
	for _, k := range r.GetKeys()[:512] {
		k.Grant = g
	}
	checkRegistry(t, r, true)
	// Measure the repeated field with its tag and length on each entry.
	active := proto.Size(&margitv1.SSHLoginKeys{Keys: r.GetKeys()[:1]})
	tombstone := proto.Size(&margitv1.SSHLoginKeys{Keys: r.GetKeys()[512:513]})
	if active > 4<<10 || tombstone > 192 {
		t.Fatalf("entry sizes: active %d, revoked %d", active, tombstone)
	}
	g.GetScopes()[0] = "a" + g.GetScopes()[0]
	checkRegistry(t, r, false)
	g.GetScopes()[0] = strings.TrimPrefix(g.GetScopes()[0], "a")

	k := r.GetKeys()[512]
	k.Revoked, k.Exempt = false, false
	checkRegistry(t, r, false)
	k.Revoked, k.Exempt = true, true
	extra := proto.CloneOf(k)
	extra.Fingerprint = []byte(strings.Repeat("x", 32))
	r.Keys = append(r.Keys, extra)
	checkRegistry(t, r, false)
}

func TestCanAdd(t *testing.T) {
	r := registry(50)
	for i, k := range r.GetKeys() {
		k.AccountId = account
		k.Revoked = i >= 5
	}
	if sshlogin.CanAdd(r, account) || !sshlogin.CanAdd(r, directory) {
		t.Fatal("wrong owner count")
	}
	r.GetKeys()[5].Exempt = true
	if sshlogin.CanAdd(r, account) {
		t.Fatal("five active keys")
	}
	r.GetKeys()[5].Exempt = false
	r.GetKeys()[0].Revoked = true
	if sshlogin.CanAdd(r, account) {
		t.Fatal("50 keys including revoked")
	}
	r.GetKeys()[0].Exempt = true
	if !sshlogin.CanAdd(r, account) {
		t.Fatal("exemption did not free a place")
	}
	r = registry(8192)
	for _, k := range r.GetKeys() {
		k.Revoked = true
	}
	if sshlogin.CanAdd(r, account) || sshlogin.CanAdd(registry(512), account) {
		t.Fatal("global limit")
	}
}
