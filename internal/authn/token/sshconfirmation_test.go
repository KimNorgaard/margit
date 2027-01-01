package token

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha512"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func sshConfirmation() *margitv1.SSHLoginConfirmation {
	return &margitv1.SSHLoginConfirmation{
		SchemaVersion: 1, Epoch: ulid.New(now), AccountId: ulid.New(now),
		Subject: authn.HumanSubject("https://idp.example", "alice"), TokenId: ulid.New(now),
		SignedInAt: timestamppb.New(now), Scopes: []string{"acme/app:write"},
	}
}

func TestSSHScopes(t *testing.T) {
	in := []string{
		"host:admin", "acme/*:read", "acme/app:admin", "acme/app:write", "acme/app:check",
		"acme/app:status", "a/*:admin", "foo:read", "a//b:read", "a/b.git:write", "a/b:read:admin",
	}
	if got := SSHScopes(in); !slices.Equal(got, []string{"a/*:write", "acme/*:read", "acme/app:write"}) {
		t.Errorf("reduced scopes %q", got)
	}

	// Each field takes 128 bytes including its tag and length.
	full := make([]string, 0, 16)
	for i := range 16 {
		full = append(full, fmt.Sprintf("org%016d/%s:write", i, strings.Repeat("x", 100)))
	}
	c := sshConfirmation()
	c.Subject = authn.HumanSubject("https://idp.example", strings.Repeat("a", 255))
	c.Scopes = SSHScopes(full)
	if !slices.Equal(c.GetScopes(), full) || proto.Size(&margitv1.SSHGrant{Scopes: full}) != 2048 {
		t.Fatal("lost scopes at the grant limit")
	}
	k := key(t, 1)
	roundTrip := func(want []string) {
		t.Helper()
		s, err := SealSSHLoginConfirmation(k, c)
		if err != nil || len(s) > maxSSHConfirmation {
			t.Fatalf("seal: size %d, %v", len(s), err)
		}
		got, err := OpenSSHLoginConfirmation(Keys{k.ID: k}, s, now)
		if err != nil || !slices.Equal(got.GetScopes(), want) {
			t.Fatalf("open: %d scopes, want %d, %v", len(got.GetScopes()), len(want), err)
		}
	}
	roundTrip(full)

	// One byte over the limit leaves listing and revocation available.
	full[0] = "a" + full[0]
	c.Scopes = full
	if _, err := SealSSHLoginConfirmation(k, c); !errors.Is(err, ErrInvalid) {
		t.Errorf("sealed an oversized grant: %v", err)
	}
	c.Scopes = SSHScopes(full)
	roundTrip(nil)
}

func TestSSHConfirmation(t *testing.T) {
	old, next := key(t, 1), key(t, 2)
	keys := Keys{old.ID: old, next.ID: next}
	want := sshConfirmation()
	issued := ulid.Time(want.GetTokenId())
	// A full ten-minute login plus the provider's minute of skew.
	want.SignedInAt = timestamppb.New(issued.Add(-11 * time.Minute))
	s, err := SealSSHLoginConfirmation(old, want)
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range []time.Time{issued.Add(-MaxSkew), issued.Add(10*time.Minute - 1)} {
		got, err := OpenSSHLoginConfirmation(keys, s, at)
		if err != nil || !proto.Equal(got, want) {
			t.Errorf("open at %v: %v, %v", at, got, err)
		}
	}
	for _, at := range []time.Time{issued.Add(-MaxSkew - 1), issued.Add(10 * time.Minute)} {
		if _, err := OpenSSHLoginConfirmation(keys, s, at); !errors.Is(err, ErrInvalid) {
			t.Errorf("open at %v: %v", at, err)
		}
	}

	body := marshal(t, want)
	if _, err := Verify(keys, "mgt_"+s, now); !errors.Is(err, ErrInvalid) {
		t.Errorf("confirmation as access token: %v", err)
	}
	if _, err := OpenSSHLoginConfirmation(Keys{next.ID: next}, s, now); !errors.Is(err, ErrInvalid) {
		t.Errorf("retired key: %v", err)
	}
	for name, bad := range map[string]string{
		"login":   sign(t, old, body, old.macWith(loginPrefix, body)),
		"access":  sign(t, old, body, old.mac(body)),
		"changed": sign(t, old, body, old.macWith(sshConfirmationPrefix, body[1:])),
		"padded":  s + "=", "line": s + "\n", "oversize": strings.Repeat("x", maxSSHConfirmation+1),
	} {
		if _, err := OpenSSHLoginConfirmation(keys, bad, now); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Pods of two releases share these cookies. Encode the fields and MAC
// independently of the generated types and the issuer.
func TestSSHConfirmationFormat(t *testing.T) {
	str := func(b []byte, n protowire.Number, v string) []byte {
		return protowire.AppendString(protowire.AppendTag(b, n, protowire.BytesType), v)
	}
	num := func(b []byte, n protowire.Number, v uint64) []byte {
		return protowire.AppendVarint(protowire.AppendTag(b, n, protowire.VarintType), v)
	}
	k := key(t, 1)
	want := sshConfirmation()
	want.Scopes = []string{"acme/*:read", "acme/app:write"}
	at := want.GetSignedInAt()
	stamp := num(num(nil, 1, uint64(at.GetSeconds())), 2, uint64(at.GetNanos()))
	body := str(str(num(nil, 1, 1), 2, want.GetEpoch()), 3, want.GetAccountId())
	body = str(str(body, 4, want.GetSubject()), 5, want.GetTokenId())
	body = str(str(str(body, 6, string(stamp)), 7, "acme/*:read"), 7, "acme/app:write")
	h := hmac.New(sha512.New384, bytes.Repeat([]byte{1}, 48))
	h.Write([]byte("margit.v1.SSHLoginConfirmation\x00"))
	h.Write(body)
	mac := str(str(str(nil, 1, "HMAC-SHA-384"), 2, k.ID), 3, string(h.Sum(nil)))
	cookie := encoding.EncodeToString(str(str(nil, 1, string(body)), 2, string(mac)))

	if got, err := OpenSSHLoginConfirmation(Keys{k.ID: k}, cookie, now); err != nil || !proto.Equal(got, want) {
		t.Errorf("got %v, %v, want %v", got, err, want)
	}
}

func TestSSHCookieEnvelope(t *testing.T) {
	k := key(t, 1)
	keys := Keys{k.ID: k}
	for _, body := range []proto.Message{sshLogin(now.Add(LoginLifetime)), sshConfirmation()} {
		b := marshal(t, body)
		for _, change := range []func(*margitv1.SignedToken){
			func(s *margitv1.SignedToken) { s.ProtoReflect().SetUnknown(unknown()) },
			func(s *margitv1.SignedToken) { s.GetMac().ProtoReflect().SetUnknown(unknown()) },
			func(s *margitv1.SignedToken) { s.GetMac().Algorithm = "private" },
		} {
			prefix := sshConfirmationPrefix
			_, login := body.(*margitv1.LoginState)
			if login {
				prefix = loginPrefix
			}
			s := &margitv1.SignedToken{Token: b, Mac: &margitv1.Signature{Algorithm: Algorithm, KeyId: k.ID, Value: k.macWith(prefix, b)}}
			change(s)
			cookie := encoding.EncodeToString(marshal(t, s))
			var err error
			if login {
				_, err = OpenSSHLogin(keys, cookie, now)
			} else {
				_, err = OpenSSHLoginConfirmation(keys, cookie, now)
			}
			if !errors.Is(err, ErrInvalid) || strings.Contains(err.Error(), "private") {
				t.Errorf("invalid envelope for %T accepted or echoed", body)
			}
		}
	}
}

func TestSSHConfirmationFields(t *testing.T) {
	k := key(t, 1)
	for name, change := range map[string]func(*margitv1.SSHLoginConfirmation){
		"version":      func(c *margitv1.SSHLoginConfirmation) { c.SchemaVersion++ },
		"account":      func(c *margitv1.SSHLoginConfirmation) { c.AccountId = "" },
		"epoch":        func(c *margitv1.SSHLoginConfirmation) { c.Epoch = "bad" },
		"token":        func(c *margitv1.SSHLoginConfirmation) { c.TokenId = "" },
		"subject":      func(c *margitv1.SSHLoginConfirmation) { c.Subject = "serviceaccount:alice" },
		"long subject": func(c *margitv1.SSHLoginConfirmation) { c.Subject += strings.Repeat("a", 251) },
		"time":         func(c *margitv1.SSHLoginConfirmation) { c.SignedInAt = nil },
		"old": func(c *margitv1.SSHLoginConfirmation) {
			c.SignedInAt = timestamppb.New(ulid.Time(c.GetTokenId()).Add(-11*time.Minute - 1))
		},
		"future":       func(c *margitv1.SSHLoginConfirmation) { c.SignedInAt = timestamppb.New(now.Add(time.Millisecond)) },
		"unknown":      func(c *margitv1.SSHLoginConfirmation) { c.ProtoReflect().SetUnknown(unknown()) },
		"unknown time": func(c *margitv1.SSHLoginConfirmation) { c.GetSignedInAt().ProtoReflect().SetUnknown(unknown()) },
		"admin":        func(c *margitv1.SSHLoginConfirmation) { c.Scopes = []string{"acme/app:admin"} },
		"order":        func(c *margitv1.SSHLoginConfirmation) { c.Scopes = append(c.GetScopes(), "acme/*:write") },
		"duplicate":    func(c *margitv1.SSHLoginConfirmation) { c.Scopes = append(c.GetScopes(), c.GetScopes()[0]) },
	} {
		c := sshConfirmation()
		change(c)
		body := marshal(t, c)
		_, seal := SealSSHLoginConfirmation(k, c)
		_, open := OpenSSHLoginConfirmation(Keys{k.ID: k}, sign(t, k, body, k.macWith(sshConfirmationPrefix, body)), now)
		if !errors.Is(seal, ErrInvalid) || !errors.Is(open, ErrInvalid) {
			t.Errorf("%s: sealed with %v, opened with %v", name, seal, open)
		}
	}
}

func FuzzOpenSSHLoginConfirmation(f *testing.F) {
	k, err := NewKey(make([]byte, 48))
	if err != nil {
		f.Fatal(err)
	}
	f.Add(marshal(f, sshConfirmation()))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		for _, s := range []string{string(data), sign(t, k, data, k.macWith(sshConfirmationPrefix, data))} {
			c, err := OpenSSHLoginConfirmation(Keys{k.ID: k}, s, now)
			if err == nil {
				if _, err := SealSSHLoginConfirmation(k, c); err != nil {
					t.Fatalf("accepted a confirmation that cannot be sealed: %v", err)
				}
			}
		}
	})
}
