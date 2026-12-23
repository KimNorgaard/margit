package signing_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha512"
	"crypto/x509"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var msg = []byte("margit.v1.Entry\x00entry")

// published returns a store holding s's keys and a verifier that trusts them.
func published(t *testing.T, s *signing.Signer) (*fake.Store, *signing.Verifier) {
	t.Helper()
	st := fake.New(now)
	if _, err := signing.Publish(t.Context(), st, s.PublicKeys()); err != nil {
		t.Fatal(err)
	}
	return st, signing.NewVerifier(st, ids(s), nil)
}

func sign(t *testing.T, s *signing.Signer) []*margitv1.Signature {
	t.Helper()
	sigs, err := s.Sign(msg)
	if err != nil {
		t.Fatal(err)
	}
	return sigs
}

func TestVerify(t *testing.T) {
	s := newSigner(t)
	_, v := published(t, s)
	if err := v.Verify(t.Context(), "scope", msg, sign(t, s)); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyRejects(t *testing.T) {
	s := newSigner(t)
	other := newSigner(t)
	_, v := published(t, s)
	good := sign(t, s)
	ml, ec := good[0], good[1]

	flip := func(sig *margitv1.Signature) *margitv1.Signature {
		c := proto.CloneOf(sig)
		c.GetValue()[len(c.GetValue())/2] ^= 1
		return c
	}
	relabel := func(sig *margitv1.Signature, alg string) *margitv1.Signature {
		c := proto.CloneOf(sig)
		c.Algorithm = alg
		return c
	}

	tests := map[string]struct {
		msg  []byte
		sigs []*margitv1.Signature
	}{
		"other message":               {[]byte("other"), good},
		"ML-DSA flipped":              {msg, []*margitv1.Signature{flip(ml), ec}},
		"ECDSA flipped":               {msg, []*margitv1.Signature{ml, flip(ec)}},
		"ML-DSA missing":              {msg, []*margitv1.Signature{ec}},
		"ECDSA missing":               {msg, []*margitv1.Signature{ml}},
		"none":                        {msg, nil},
		"untrusted signer":            {msg, sign(t, other)},
		"bad copy next to a good one": {msg, []*margitv1.Signature{ml, flip(ml), ec}},
		"algorithm doesn't match key": {msg, []*margitv1.Signature{relabel(ml, signing.ECDSAP384), relabel(ec, signing.MLDSA87)}},
		"ECDSA relabeled as ML-DSA":   {msg, []*margitv1.Signature{ml, relabel(ec, signing.MLDSA87)}},
	}
	for name, tt := range tests {
		if err := v.Verify(t.Context(), "scope", tt.msg, tt.sigs); !errors.Is(err, signing.ErrSignature) {
			t.Errorf("%s: got %v, want ErrSignature", name, err)
		}
	}
}

func TestVerifySkips(t *testing.T) {
	s := newSigner(t)
	other := newSigner(t)
	_, v := published(t, s)
	good := sign(t, s)
	sigs := append(slices.Clone(good),
		&margitv1.Signature{Algorithm: "SLH-DSA", KeyId: good[0].GetKeyId(), Value: []byte("x")},
		&margitv1.Signature{Algorithm: signing.MLDSA87, KeyId: ids(other)[0], Value: []byte("x")},
	)
	if err := v.Verify(t.Context(), "scope", msg, sigs); err != nil {
		t.Errorf("got %v, want unknown algorithms and untrusted keys skipped", err)
	}
}

func TestVerifyTrusted(t *testing.T) {
	s, other := newSigner(t), newSigner(t)
	st, v := published(t, s)
	good := sign(t, s)
	ml, ec := good[0], good[1]
	if err := v.VerifyTrusted(t.Context(), msg, good); err != nil {
		t.Fatal(err)
	}

	flipped := proto.CloneOf(ec)
	flipped.GetValue()[len(flipped.GetValue())/2] ^= 1
	unknown := &margitv1.Signature{Algorithm: "SLH-DSA", KeyId: ec.GetKeyId(), Value: []byte("x")}
	for name, sigs := range map[string][]*margitv1.Signature{
		"none":                 nil,
		"one":                  {ml},
		"three":                {ml, ec, ec},
		"ML-DSA twice":         {ml, ml},
		"unknown algorithm":    {ml, unknown},
		"skippable third":      {ml, ec, unknown},
		"untrusted signer":     sign(t, other),
		"one untrusted signer": {ml, sign(t, other)[1]},
		"flipped":              {ml, flipped},
	} {
		if err := v.VerifyTrusted(t.Context(), msg, sigs); !errors.Is(err, signing.ErrSignature) {
			t.Errorf("%s: got %v, want ErrSignature", name, err)
		}
	}

	// Revocation wins if a key ID is in both lists.
	v = signing.NewVerifier(st, ids(s), ids(s))
	if err := v.VerifyTrusted(t.Context(), msg, good); !errors.Is(err, signing.ErrSignature) {
		t.Errorf("trusted and revoked: got %v, want ErrSignature", err)
	}
}

// An endorsement satisfies Verify but never VerifyTrusted.
func TestVerifyTrustedIgnoresEndorsements(t *testing.T) {
	r := newRevocation(t)
	r.endorse(t, r.cur, r.old, "", signing.Digest(msg))
	r.endorse(t, r.cur, r.old, "repo", signing.Digest(msg))
	sigs := sign(t, r.old)
	if err := r.v.Verify(t.Context(), "repo", msg, sigs); err != nil {
		t.Fatal(err)
	}
	if err := r.v.VerifyTrusted(t.Context(), msg, sigs); !errors.Is(err, signing.ErrSignature) {
		t.Errorf("got %v, want ErrSignature", err)
	}
}

func TestVerifyTrustedStoreError(t *testing.T) {
	s := newSigner(t)
	st, v := published(t, s)
	st.Add(fake.Rule{Op: fake.OpGet, Fault: fake.Fail(errors.New("503"))})
	err := v.VerifyTrusted(t.Context(), msg, sign(t, s))
	if err == nil || errors.Is(err, signing.ErrSignature) {
		t.Errorf("got %v, want the store error", err)
	}
}

// gets counts reads, to show which verifications reach the store.
type gets struct {
	objectstore.Getter
	n atomic.Int32
}

func (g *gets) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	g.n.Add(1)
	return g.Getter.Get(ctx, key, ifNoneMatch)
}

// A signature by a key ID that is neither trusted nor revoked reads nothing.
func TestVerifyUntrustedReadsNothing(t *testing.T) {
	s, other := newSigner(t), newSigner(t)
	st, _ := published(t, s)
	g := &gets{Getter: st}
	v := signing.NewVerifier(g, ids(s), nil)
	if err := v.Verify(t.Context(), "scope", msg, sign(t, other)); !errors.Is(err, signing.ErrSignature) {
		t.Errorf("got %v, want ErrSignature", err)
	}
	if n := g.n.Load(); n != 0 {
		t.Errorf("%d reads, want none", n)
	}
}

// TestVerifyWeakerKeys checks that a trusted ML-DSA-65 or P-256 key can't
// stand in for ML-DSA-87 or P-384.
func TestVerifyWeakerKeys(t *testing.T) {
	m, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	e, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	mPub, err := x509.MarshalPKIXPublicKey(m.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	ePub, err := x509.MarshalPKIXPublicKey(&e.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	mSig, err := m.Sign(rand.Reader, msg, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := sha512.Sum384(msg)
	eSig, err := ecdsa.SignASN1(rand.Reader, e, h[:])
	if err != nil {
		t.Fatal(err)
	}

	good := newSigner(t)
	st, _ := published(t, good)
	if _, err := signing.Publish(t.Context(), st, [][]byte{mPub, ePub}); err != nil {
		t.Fatal(err)
	}
	v := signing.NewVerifier(st, append(ids(good), signing.KeyID(mPub), signing.KeyID(ePub)), nil)
	goodSigs := sign(t, good)
	weakML := &margitv1.Signature{Algorithm: signing.MLDSA87, KeyId: signing.KeyID(mPub), Value: mSig}
	weakEC := &margitv1.Signature{Algorithm: signing.ECDSAP384, KeyId: signing.KeyID(ePub), Value: eSig}

	for name, sigs := range map[string][]*margitv1.Signature{
		"ML-DSA-65": {weakML, goodSigs[1]},
		"P-256":     {goodSigs[0], weakEC},
	} {
		if err := v.Verify(t.Context(), "scope", msg, sigs); !errors.Is(err, signing.ErrSignature) {
			t.Errorf("%s: got %v, want ErrSignature", name, err)
		}
	}
}

func TestVerifyOnlyOneKeyTrusted(t *testing.T) {
	s := newSigner(t)
	st, _ := published(t, s)
	v := signing.NewVerifier(st, ids(s)[:1], nil)
	if err := v.Verify(t.Context(), "scope", msg, sign(t, s)); !errors.Is(err, signing.ErrSignature) {
		t.Errorf("got %v, want ErrSignature", err)
	}
}

func TestVerifyReadsRotatedKeys(t *testing.T) {
	old, next := newSigner(t), newSigner(t)
	st, _ := published(t, old)
	v := signing.NewVerifier(st, append(ids(old), ids(next)...), nil)
	if err := v.Verify(t.Context(), "scope", msg, sign(t, old)); err != nil {
		t.Fatal(err)
	}

	// The verifier has cached a set without next's keys.
	if err := v.Verify(t.Context(), "scope", msg, sign(t, next)); !errors.Is(err, signing.ErrSignature) {
		t.Errorf("before publish: got %v, want ErrSignature", err)
	}
	if _, err := signing.Publish(t.Context(), st, next.PublicKeys()); err != nil {
		t.Fatal(err)
	}
	if err := v.Verify(t.Context(), "scope", msg, sign(t, next)); err != nil {
		t.Errorf("after publish: %v", err)
	}
	if err := v.Verify(t.Context(), "scope", msg, sign(t, old)); err != nil {
		t.Errorf("old key after rotation: %v", err)
	}
}

func TestVerifyKeyMissingAfterRefresh(t *testing.T) {
	old, next := newSigner(t), newSigner(t)
	st, _ := published(t, old)
	g := &gets{Getter: st}
	v := signing.NewVerifier(g, append(ids(old), ids(next)...), nil)
	if err := v.Verify(t.Context(), "scope", msg, sign(t, old)); err != nil {
		t.Fatal(err)
	}

	// A new version of the key set still lacks next's keys.
	if _, err := signing.Publish(t.Context(), st, newSigner(t).PublicKeys()); err != nil {
		t.Fatal(err)
	}
	g.n.Store(0)
	if err := v.Verify(t.Context(), "scope", msg, sign(t, next)); !errors.Is(err, signing.ErrSignature) {
		t.Errorf("got %v, want ErrSignature", err)
	}
	if n := g.n.Load(); n != 1 {
		t.Errorf("%d reads, want the key set read once", n)
	}
}

func TestVerifyNoKeySet(t *testing.T) {
	s := newSigner(t)
	v := signing.NewVerifier(fake.New(now), ids(s), nil)
	if err := v.Verify(t.Context(), "scope", msg, sign(t, s)); !errors.Is(err, signing.ErrSignature) {
		t.Errorf("got %v, want ErrSignature", err)
	}
}

// A hung read ends without a deadline from the caller, and says nothing about
// the signature.
func TestVerifyHungRead(t *testing.T) {
	r := newRevocation(t)
	r.endorse(t, r.cur, r.old, "repo", signing.Digest(msg))
	sigs := sign(t, r.old)
	for name, tt := range map[string]struct {
		key  string
		want time.Duration
	}{
		"key set":     {signing.KeySetKey, 10 * time.Second},
		"endorsement": {"auth/endorsements/*/*", time.Minute},
	} {
		synctest.Test(t, func(t *testing.T) {
			v := signing.NewVerifier(r.st, ids(r.cur), ids(r.old))
			r.st.Add(fake.Rule{Op: fake.OpGet, Key: tt.key, Times: 1, Fault: fake.Delay(time.Hour)})
			start := time.Now()
			err := v.Verify(t.Context(), "repo", msg, sigs)
			if took := time.Since(start); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, signing.ErrSignature) || took != tt.want {
				t.Errorf("%s: got %v after %v, want DeadlineExceeded after %v", name, err, took, tt.want)
			}
			if err := v.Verify(t.Context(), "repo", msg, sigs); err != nil {
				t.Errorf("%s: after the hung read: %v", name, err)
			}
		})
	}
}

func TestVerifyStoreError(t *testing.T) {
	s := newSigner(t)
	st, v := published(t, s)
	st.Add(fake.Rule{Op: fake.OpGet, Fault: fake.Fail(errors.New("503"))})
	err := v.Verify(t.Context(), "scope", msg, sign(t, s))
	if err == nil || errors.Is(err, signing.ErrSignature) {
		t.Errorf("got %v, want the store error", err)
	}
}
