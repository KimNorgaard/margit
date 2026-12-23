package accounts_test

import (
	"crypto/sha512"
	"errors"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// evidenceOf returns the evidence that names env as the generation d.
func evidenceOf(d *margitv1.AccountDirectory, env []byte) *margitv1.AccountEpochParent {
	sum := sha512.Sum384(env)
	return &margitv1.AccountEpochParent{Epoch: d.GetEpoch(), Generation: d.GetGeneration(), Sha384: sum[:]}
}

func TestCheckRecoveryCapacity(t *testing.T) {
	v := signingtest.Verifier(t, fake.New(now))
	full, states := fullV2(t)
	fits := len(states)
	for n, want := range map[int]error{0: nil, fits: nil, fits + 1: accounts.ErrFull, len(full): accounts.ErrFull} {
		d := directory(resign)
		d.Bindings = full[:n]
		env := signed(t, d).Envelope
		got, err := accounts.CheckRecoveryCapacity(t.Context(), v, env, evidenceOf(d, env))
		if !errors.Is(err, want) || got != n {
			t.Errorf("%d bindings: got %d, %v, want %v", n, got, err, want)
		}
	}
}

func TestCheckRecoveryCapacityRefuses(t *testing.T) {
	v := signingtest.Verifier(t, fake.New(now))
	d := directory(resign)
	env := signed(t, d).Envelope
	for name, change := range map[string]func(e *margitv1.AccountEpochParent){
		"other digest":     func(e *margitv1.AccountEpochParent) { e.Sha384 = make([]byte, sha512.Size384) },
		"no digest":        func(e *margitv1.AccountEpochParent) { e.Sha384 = nil },
		"other epoch":      func(e *margitv1.AccountEpochParent) { e.Epoch = id(90) },
		"other generation": func(e *margitv1.AccountEpochParent) { e.Generation++ },
	} {
		e := evidenceOf(d, env)
		change(e)
		if _, err := accounts.CheckRecoveryCapacity(t.Context(), v, env, e); !errors.Is(err, accounts.ErrParent) {
			t.Errorf("%s: got %v, want ErrParent", name, err)
		}
	}
	if _, err := accounts.CheckRecoveryCapacity(t.Context(), v, env, nil); !errors.Is(err, accounts.ErrParent) {
		t.Errorf("no evidence: got %v, want ErrParent", err)
	}

	// Matching evidence doesn't make malformed data pass.
	unsorted := proto.CloneOf(d)
	slices.Reverse(unsorted.GetBindings())
	for name, tt := range map[string]struct {
		env  []byte
		want error
	}{
		"empty":           {nil, accounts.ErrCorrupt},
		"truncated":       {env[:len(env)-1], accounts.ErrCorrupt},
		"trailing data":   {append(env[:len(env):len(env)], 0), accounts.ErrCorrupt},
		"no signatures":   {marshal(t, &margitv1.SignedAccountDirectory{Directory: marshal(t, d)}), accounts.ErrCorrupt},
		"payload only":    {marshal(t, d), accounts.ErrCorrupt},
		"unknown field":   {marshal(t, envelope(t, append(marshal(t, d), unknown()...))), accounts.ErrCorrupt},
		"unsorted":        {signed(t, unsorted).Envelope, accounts.ErrCorrupt},
		"over the limit":  {make([]byte, accounts.MaxSize+1), accounts.ErrCorrupt},
		"version 2":       {signed(t, directoryV2(resign)).Envelope, accounts.ErrSchemaVersion},
		"unknown version": {signed(t, &margitv1.AccountDirectory{SchemaVersion: 3}).Envelope, accounts.ErrSchemaVersion},
	} {
		if _, err := accounts.CheckRecoveryCapacity(t.Context(), v, tt.env, evidenceOf(d, tt.env)); !errors.Is(err, tt.want) {
			t.Errorf("%s: got %v, want %v", name, err, tt.want)
		}
	}
}

// Matching evidence doesn't make a signature by a revoked or untrusted key count.
// A payload that can't be decoded gives the same error, so nothing decoded it
// before the signatures were checked.
func TestCheckRecoveryCapacitySignatures(t *testing.T) {
	ks := fake.New(now)
	trusting := signingtest.Verifier(t, ks)
	ids := make([]string, 0, 2)
	for _, k := range signingtest.Signer().PublicKeys() {
		ids = append(ids, signing.KeyID(k))
	}

	d := directory(resign)
	valid := signed(t, d).Envelope
	malformed := marshal(t, envelope(t, []byte{0xff}))
	if _, err := accounts.CheckRecoveryCapacity(t.Context(), trusting, malformed, evidenceOf(d, malformed)); !errors.Is(err, accounts.ErrCorrupt) {
		t.Fatalf("malformed payload by a trusted signer: got %v, want ErrCorrupt", err)
	}
	for name, v := range map[string]accounts.Verifier{
		"revoked signer":     signing.NewVerifier(ks, nil, ids),
		"one key revoked":    signing.NewVerifier(ks, ids[1:], ids[:1]),
		"signer not trusted": signing.NewVerifier(ks, nil, nil),
	} {
		for payload, env := range map[string][]byte{"valid": valid, "malformed": malformed} {
			n, err := accounts.CheckRecoveryCapacity(t.Context(), v, env, evidenceOf(d, env))
			if n != 0 || !errors.Is(err, signing.ErrSignature) || errors.Is(err, accounts.ErrCorrupt) {
				t.Errorf("%s, %s payload: got %d, %v, want only ErrSignature", name, payload, n, err)
			}
		}
	}
}
