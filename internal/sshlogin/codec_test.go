package sshlogin_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/sshlogin"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const prefix = "margit.v1.SSHLoginKeys\x00"

func marshal(tb testing.TB, m proto.Message) []byte {
	tb.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		tb.Fatal(err)
	}
	return b
}

func signed(tb testing.TB, domain string, payload []byte) *margitv1.SignedSSHLoginKeys {
	tb.Helper()
	sigs, err := signingtest.Signer().Sign(append([]byte(domain), payload...))
	if err != nil {
		tb.Fatal(err)
	}
	return &margitv1.SignedSSHLoginKeys{SshLoginKeys: payload, Signatures: sigs}
}

func TestRegistryCodec(t *testing.T) {
	s, v := signingtest.Signer(), signingtest.Verifier(t, fake.New(nil))
	r := registry(8192)
	for i, k := range r.GetKeys() {
		if i < 512 {
			k.Grant = grant()
		} else {
			k.Revoked, k.Exempt = true, true
		}
	}
	b, err := sshlogin.Encode(t.Context(), s, v, directory, r)
	if err != nil {
		t.Fatal(err)
	}
	got, err := sshlogin.Decode(t.Context(), v, directory, b)
	if err != nil || !proto.Equal(got, r) {
		t.Fatalf("round trip: %v", err)
	}
	env := new(margitv1.SignedSSHLoginKeys)
	if err := proto.Unmarshal(b, env); err != nil {
		t.Fatal(err)
	}
	if err := v.VerifyTrusted(t.Context(), append([]byte(prefix), marshal(t, r)...), env.GetSignatures()); err != nil {
		t.Fatalf("signed another message: %v", err)
	}
	if bad, err := sshlogin.Decode(t.Context(), v, account, b); bad != nil || !errors.Is(err, sshlogin.ErrCorrupt) {
		t.Errorf("decode for another directory: %v", err)
	}
	if bad, err := sshlogin.Encode(t.Context(), s, v, account, r); bad != nil || !errors.Is(err, sshlogin.ErrCorrupt) {
		t.Errorf("encode for another directory: %v", err)
	}
}

func TestRegistryTrust(t *testing.T) {
	st := fake.New(nil)
	v := signingtest.Verifier(t, st)
	r := registry(1)
	good := signed(t, prefix, marshal(t, r))
	b := marshal(t, good)
	sigs := good.GetSignatures()
	distrust := signing.NewVerifier(st, []string{sigs[0].GetKeyId()}, []string{sigs[1].GetKeyId()})
	if got, err := sshlogin.Encode(t.Context(), signingtest.Signer(), distrust, directory, r); got != nil || !errors.Is(err, signing.ErrSignature) {
		t.Errorf("encoded with revoked key: %v", err)
	}
	if got, err := sshlogin.Decode(t.Context(), distrust, directory, b); got != nil || !errors.Is(err, signing.ErrSignature) {
		t.Errorf("decoded with revoked key: %v", err)
	}
	unavailable := errors.New("key set unavailable")
	st.Add(fake.Rule{Op: fake.OpGet, Times: 1, Fault: fake.Fail(unavailable)})
	if got, err := sshlogin.Decode(t.Context(), v, directory, b); got != nil || !errors.Is(err, unavailable) {
		t.Errorf("lost key set error: %v", err)
	}

	sigs[0], sigs[1] = sigs[1], sigs[0]
	if got, err := sshlogin.Decode(t.Context(), v, directory, marshal(t, good)); err != nil || !proto.Equal(got, r) {
		t.Fatalf("reversed signature order: %v", err)
	}

	for name, damage := range map[string]func(*margitv1.SignedSSHLoginKeys){
		"wrong domain": func(e *margitv1.SignedSSHLoginKeys) {
			e.Signatures = signed(t, "margit.v1.SignerKeys\x00", e.GetSshLoginKeys()).GetSignatures()
		},
		"verify before parsing": func(e *margitv1.SignedSSHLoginKeys) { e.SshLoginKeys = []byte{0xff} },
		"unknown ID":            func(e *margitv1.SignedSSHLoginKeys) { e.GetSignatures()[1].KeyId = "secret" },
		"first signature":       func(e *margitv1.SignedSSHLoginKeys) { e.GetSignatures()[0].GetValue()[0] ^= 1 },
		"second signature":      func(e *margitv1.SignedSSHLoginKeys) { e.GetSignatures()[1].GetValue()[0] ^= 1 },
		"same algorithm":        func(e *margitv1.SignedSSHLoginKeys) { e.GetSignatures()[1] = e.GetSignatures()[0] },
	} {
		e := proto.CloneOf(good)
		damage(e)
		got, err := sshlogin.Decode(t.Context(), v, directory, marshal(t, e))
		if got != nil || !errors.Is(err, signing.ErrSignature) || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: want signature failure without input", name)
		}
	}
}

func TestRegistryBounds(t *testing.T) {
	v := signingtest.Verifier(t, fake.New(nil))
	raw := marshal(t, registry(1))
	e := signed(t, prefix, raw)
	good := marshal(t, e)
	damaged := func(name string, b []byte) {
		t.Helper()
		if got, err := sshlogin.Decode(t.Context(), v, directory, b); got != nil || !errors.Is(err, sshlogin.ErrCorrupt) {
			t.Errorf("%s: want ErrCorrupt, got %v", name, err)
		}
	}
	damaged("empty", nil)
	damaged("truncated", good[:len(good)-1])
	damaged("wrong type", append(bytes.Clone(good), 8, 1))
	damaged("empty field", append(bytes.Clone(good), 18, 0))
	damaged("two payloads", append(bytes.Clone(good), 10, 1, 0))
	damaged("extra signature", append(bytes.Clone(good), 18, 1, 0))
	damaged("missing signature", marshal(t, &margitv1.SignedSSHLoginKeys{SshLoginKeys: raw, Signatures: e.GetSignatures()[:1]}))
	unknown := proto.CloneOf(e)
	unknown.GetSignatures()[1].ProtoReflect().SetUnknown([]byte{120, 1})
	damaged("unknown signature field", marshal(t, unknown))
	large := proto.CloneOf(e)
	large.GetSignatures()[0].Value = make([]byte, 5<<10)
	damaged("large signature", marshal(t, large))

	// A bad signature at exactly 4 MiB gets as far as verification.
	e.SshLoginKeys = make([]byte, sshlogin.MaxSize)
	overhead := proto.Size(e) - sshlogin.MaxSize
	e.SshLoginKeys = e.GetSshLoginKeys()[:sshlogin.MaxSize-overhead]
	if got, err := sshlogin.Decode(t.Context(), v, directory, marshal(t, e)); got != nil || !errors.Is(err, signing.ErrSignature) {
		t.Errorf("at limit: %v", err)
	}
	e.SshLoginKeys = append(e.GetSshLoginKeys(), 0)
	damaged("over limit", marshal(t, e))

	for name, b := range map[string][]byte{
		"malformed":         {0xff},
		"duplicate version": append(bytes.Clone(raw), 8, 1),
		"long varint":       append([]byte{8, 129, 0}, raw[2:]...),
		"wrong wire type":   {10, 0},
		"too many keys":     marshal(t, registry(8193)),
		"large entry":       protowire.AppendBytes(append(bytes.Clone(raw), 50), make([]byte, 4<<10)),
		"bad key":           append(bytes.Clone(raw), 50, 0),
	} {
		damaged(name, marshal(t, signed(t, prefix, b)))
	}
}

func FuzzDecode(f *testing.F) {
	v := signingtest.Verifier(f, fake.New(nil))
	r := registry(2)
	r.GetKeys()[0].Grant = grant()
	raw := marshal(f, r)
	f.Add(marshal(f, signed(f, prefix, raw)), false)
	f.Add(raw, true)
	f.Add([]byte{0xff}, false)
	f.Fuzz(func(t *testing.T, b []byte, payload bool) {
		if payload && len(b) <= sshlogin.MaxSize {
			b = marshal(t, signed(t, prefix, b))
		}
		got, err := sshlogin.Decode(t.Context(), v, directory, b)
		if err != nil {
			if got != nil {
				t.Fatal("returned an unverified registry")
			}
			return
		}
		env := new(margitv1.SignedSSHLoginKeys)
		if len(b) > sshlogin.MaxSize || proto.Unmarshal(b, env) != nil || !bytes.Equal(marshal(t, got), env.GetSshLoginKeys()) {
			t.Fatal("payload doesn't match verified registry")
		}
	})
}
