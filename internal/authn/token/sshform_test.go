package token

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha512"
	"errors"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func TestSSHLoginForm(t *testing.T) {
	// Rotation between the callback and the page leaves both keys usable.
	old, next := key(t, 1), key(t, 2)
	keys := Keys{old.ID: old, next.ID: next}
	c := sshConfirmation()
	cookie, err := SealSSHLoginConfirmation(old, c)
	if err != nil {
		t.Fatal(err)
	}
	f := SSHLoginForm{Action: "add", Key: sshsig.Key{Algorithm: ssh.KeyAlgoRSA, RSABits: 3072, Fingerprint: sshsig.Fingerprint{1}}}
	value, err := SealSSHLoginForm(next, keys, cookie, f, now)
	if err != nil {
		t.Fatal(err)
	}

	// The HTML contains only a Signature. Check its format and domain
	// independently of the verifier.
	h := hmac.New(sha512.New384, next.secret)
	h.Write([]byte("margit.v1.SSHLoginForm\x00" + cookie + "\x00add\x00" + f.Key.Fingerprint.String() + "\x00ssh-rsa\x003072\x00"))
	want := &margitv1.Signature{Algorithm: "HMAC-SHA-384", KeyId: next.ID, Value: h.Sum(nil)}
	if value != encoding.EncodeToString(marshal(t, want)) {
		t.Fatal("wrong SSH form encoding")
	}

	end := ulid.Time(c.GetTokenId()).Add(10 * time.Minute)
	if err := CheckSSHLoginForm(keys, cookie, f, value, end.Add(-time.Nanosecond)); err != nil {
		t.Fatal(err)
	}
	for _, ks := range []Keys{{old.ID: old}, {next.ID: next}} {
		if CheckSSHLoginForm(ks, cookie, f, value, now) == nil {
			t.Error("accepted a retired key")
		}
	}
	if _, err := SealSSHLoginForm(next, keys, cookie, f, end); err == nil || CheckSSHLoginForm(keys, cookie, f, value, end) == nil {
		t.Error("accepted an expired cookie")
	}
	f.Key.RSABits = 4096
	if _, err := SealSSHLoginForm(next, keys, cookie, f, now); err != nil || CheckSSHLoginForm(keys, cookie, f, value, now) == nil {
		t.Fatal("RSA size not bound to the form")
	}
}

func TestSSHLoginFormBinding(t *testing.T) {
	k := key(t, 1)
	keys := Keys{k.ID: k}
	c := sshConfirmation()
	seal := func(c *margitv1.SSHLoginConfirmation) string {
		t.Helper()
		s, err := SealSSHLoginConfirmation(k, c)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	cookie := seal(c)
	f := SSHLoginForm{Action: "renew", Key: sshsig.Key{Algorithm: ssh.KeyAlgoED25519}, EventID: ulid.New(now)}
	value, err := SealSSHLoginForm(k, keys, cookie, f, now)
	if err != nil || CheckSSHLoginForm(keys, cookie, f, value, now) != nil {
		t.Fatal("renew refused")
	}
	for name, change := range map[string]func(*margitv1.SSHLoginConfirmation){
		"epoch":        func(c *margitv1.SSHLoginConfirmation) { c.Epoch = ulid.New(now) },
		"account":      func(c *margitv1.SSHLoginConfirmation) { c.AccountId = ulid.New(now) },
		"subject":      func(c *margitv1.SSHLoginConfirmation) { c.Subject += "2" },
		"sign-in":      func(c *margitv1.SSHLoginConfirmation) { c.TokenId = ulid.New(now) },
		"grant expiry": func(c *margitv1.SSHLoginConfirmation) { c.SignedInAt = timestamppb.New(now.Add(-time.Nanosecond)) },
		"scopes":       func(c *margitv1.SSHLoginConfirmation) { c.Scopes = []string{"acme/app:read"} },
	} {
		other := proto.CloneOf(c)
		change(other)
		if CheckSSHLoginForm(keys, seal(other), f, value, now) == nil {
			t.Errorf("accepted changed %s", name)
		}
	}
	for name, change := range map[string]func(*SSHLoginForm){
		"operation":   func(f *SSHLoginForm) { f.Action = "revoke" },
		"event":       func(f *SSHLoginForm) { f.EventID = ulid.New(now) },
		"absence":     func(f *SSHLoginForm) { f.Action = "add"; f.EventID = "" },
		"fingerprint": func(f *SSHLoginForm) { f.Key.Fingerprint[0]++ },
		"algorithm":   func(f *SSHLoginForm) { f.Key.Algorithm = ssh.KeyAlgoMLDSA44Ed25519 },
	} {
		other := f
		change(&other)
		if _, err := SealSSHLoginForm(k, keys, cookie, other, now); err != nil || CheckSSHLoginForm(keys, cookie, other, value, now) == nil {
			t.Errorf("invalid binding of %s", name)
		}
	}
	c.Scopes = nil
	cookie = seal(c)
	for _, action := range []string{"add", "renew", "revoke"} {
		f.Action = action
		f.EventID = ulid.New(now)
		if action == "add" {
			f.EventID = ""
		}
		s, err := SealSSHLoginForm(k, keys, cookie, f, now)
		if (err == nil) != (action == "revoke") || (err == nil && CheckSSHLoginForm(keys, cookie, f, s, now) != nil) {
			t.Errorf("%s without scopes: %v", action, err)
		}
	}
}

func TestSSHLoginFormRefused(t *testing.T) {
	k := key(t, 1)
	keys := Keys{k.ID: k}
	cookie, err := SealSSHLoginConfirmation(k, sshConfirmation())
	if err != nil {
		t.Fatal(err)
	}
	f := SSHLoginForm{Action: "add", Key: sshsig.Key{Algorithm: ssh.KeyAlgoED25519}}
	for name, change := range map[string]func(*SSHLoginForm){
		"add existing":     func(f *SSHLoginForm) { f.EventID = ulid.New(now) },
		"renew absent":     func(f *SSHLoginForm) { f.Action = "renew" },
		"revoke malformed": func(f *SSHLoginForm) { f.Action = "revoke"; f.EventID = "x" },
		"unknown":          func(f *SSHLoginForm) { f.Action = "add\x00revoke" },
		"wrong key type":   func(f *SSHLoginForm) { f.Key.Algorithm = "ssh-rsa\x00" },
		"small RSA":        func(f *SSHLoginForm) { f.Key.Algorithm = ssh.KeyAlgoRSA; f.Key.RSABits = 2048 },
		"unexpected size":  func(f *SSHLoginForm) { f.Key.RSABits = 4096 },
	} {
		other := f
		change(&other)
		if s, err := SealSSHLoginForm(k, keys, cookie, other, now); s != "" || !errors.Is(err, ErrInvalid) {
			t.Errorf("sealed %s", name)
		}
	}
	if s, err := SealSSHLoginForm(Key{}, keys, cookie, f, now); s != "" || err == nil {
		t.Fatal("sealed without a key")
	}
	value, err := SealSSHLoginForm(k, keys, cookie, f, now)
	if err != nil {
		t.Fatal(err)
	}
	b, err := encoding.DecodeString(value)
	if err != nil {
		t.Fatal(err)
	}
	var sig margitv1.Signature
	if err := proto.Unmarshal(b, &sig); err != nil {
		t.Fatal(err)
	}
	// A repeated algorithm before the real one leaves the decoded signature
	// unchanged. One more raw byte takes the token from 256 to 258 bytes.
	for _, size := range []int{256, 258} {
		n := encoding.DecodedLen(size) - len(b) - 2 // tag and one-byte length
		raw := marshal(t, &margitv1.Signature{Algorithm: strings.Repeat("x", n)})
		raw = append(raw, b...)
		s := encoding.EncodeToString(raw)
		var decoded margitv1.Signature
		if len(s) != size || proto.Unmarshal(raw, &decoded) != nil || !proto.Equal(&decoded, &sig) {
			t.Fatalf("bad %d-byte fixture", size)
		}
		if err := CheckSSHLoginForm(keys, cookie, f, s, now); (err == nil) != (size == 256) {
			t.Errorf("%d-byte form token: %v", size, err)
		}
	}
	sig.Algorithm = "other"
	bad := append(bytes.Clone(b), 0x20, 0)
	b[len(b)-1] ^= 1
	for _, s := range []string{"", cookie, value + "\r\n", encoding.EncodeToString(bad), encoding.EncodeToString(b), encoding.EncodeToString(marshal(t, &sig))} {
		if err := CheckSSHLoginForm(keys, cookie, f, s, now); !errors.Is(err, ErrInvalid) {
			t.Error("accepted malformed form token")
		}
	}
}

func FuzzCheckSSHLoginForm(f *testing.F) {
	k, err := NewKey(make([]byte, 48))
	if err != nil {
		f.Fatal(err)
	}
	keys := Keys{k.ID: k}
	// Keep the signed inputs stable across corpus replays.
	c := sshConfirmation()
	c.Epoch, c.AccountId, c.TokenId = "01JF0000000000000000000001", "01JF0000000000000000000002", "01JF0000000000000000000003"
	at := ulid.Time(c.GetTokenId())
	c.SignedInAt = timestamppb.New(at)
	cookie, err := SealSSHLoginConfirmation(k, c)
	if err != nil {
		f.Fatal(err)
	}
	form := SSHLoginForm{Action: "add", Key: sshsig.Key{Algorithm: ssh.KeyAlgoMLDSA44Ed25519}}
	value, err := SealSSHLoginForm(k, keys, cookie, form, at)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(value)
	f.Add("")
	f.Add(cookie)
	f.Fuzz(func(t *testing.T, s string) {
		if CheckSSHLoginForm(keys, cookie, form, s, at) == nil {
			other := form
			other.Key.Fingerprint[0]++
			if CheckSSHLoginForm(keys, cookie, other, s, at) == nil {
				t.Fatal("one token confirmed two keys")
			}
		}
	})
}
