package signing_test

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	"github.com/KimNorgaard/margit/internal/signing"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Key IDs of testdata/valid, computed with
// openssl pkey -pubout -outform DER | openssl dgst -sha384.
const (
	validMLDSAID = "f56f02b599eb7d58f2254a248fcefd988adc393e6f59bc41f1d5898a1be0c860ba18b8203c035bf6abe563aa0f50ede6"
	validECDSAID = "20cea396306cd08dddd24e36e1c70b9c9c1f9311ca087ff407380b8c439425e7f029f2e547883af7af94743a3020fe4a"
)

// newSigner writes a fresh key pair to a directory and loads it.
func newSigner(t *testing.T) *signing.Signer {
	t.Helper()
	m, err := mldsa.GenerateKey(mldsa.MLDSA87())
	if err != nil {
		t.Fatal(err)
	}
	e, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := signing.LoadSigner(keyDir(t, map[string][]byte{
		signing.MLDSA87File:   pkcs8PEM(t, m),
		signing.ECDSAP384File: pkcs8PEM(t, e),
	}))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func ids(s *signing.Signer) []string {
	out := make([]string, 0, 2)
	for _, k := range s.PublicKeys() {
		out = append(out, signing.KeyID(k))
	}
	return out
}

func TestLoadSignerOpenSSLKeys(t *testing.T) {
	s, err := signing.LoadSigner("testdata/valid")
	if err != nil {
		t.Fatal(err)
	}
	got := ids(s)
	if len(got) != 2 || got[0] != validMLDSAID || got[1] != validECDSAID {
		t.Errorf("key IDs = %q, want the OpenSSL fingerprints", got)
	}
}

// keyDir returns a directory with the valid OpenSSL keys, where each file in
// replace is overwritten with the given contents.
func keyDir(t *testing.T, replace map[string][]byte) string {
	t.Helper()
	dir := t.TempDir()
	for _, f := range []string{signing.MLDSA87File, signing.ECDSAP384File} {
		b, ok := replace[f]
		if !ok {
			var err error
			if b, err = os.ReadFile(filepath.Join("testdata/valid", f)); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, f), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// noFile returns a directory with the valid keys except f.
func noFile(t *testing.T, f string) string {
	t.Helper()
	dir := keyDir(t, nil)
	if err := os.Remove(filepath.Join(dir, f)); err != nil {
		t.Fatal(err)
	}
	return dir
}

func pkcs8PEM(t *testing.T, k any) []byte {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func TestLoadSignerRefuses(t *testing.T) {
	p256, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	mldsa65, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	// OpenSSL's default output holds the seed and the expanded key.
	expanded, err := os.ReadFile("testdata/ml-dsa-87-expanded.pem")
	if err != nil {
		t.Fatal(err)
	}
	valid := func(f string) []byte {
		b, err := os.ReadFile(filepath.Join("testdata/valid", f))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	for name, dir := range map[string]string{
		"ECDSA P-256":                  keyDir(t, map[string][]byte{signing.ECDSAP384File: pkcs8PEM(t, p256)}),
		"ML-DSA-65":                    keyDir(t, map[string][]byte{signing.MLDSA87File: pkcs8PEM(t, mldsa65)}),
		"ML-DSA with the expanded key": keyDir(t, map[string][]byte{signing.MLDSA87File: expanded}),
		"files swapped": keyDir(t, map[string][]byte{
			signing.MLDSA87File:   valid(signing.ECDSAP384File),
			signing.ECDSAP384File: valid(signing.MLDSA87File),
		}),
		"no PEM":        keyDir(t, map[string][]byte{signing.MLDSA87File: []byte("not a key")}),
		"no files":      t.TempDir(),
		"no ECDSA file": noFile(t, signing.ECDSAP384File),
	} {
		if _, err := signing.LoadSigner(dir); err == nil {
			t.Errorf("%s: LoadSigner succeeded", name)
		}
	}
}

func TestSign(t *testing.T) {
	s, err := signing.LoadSigner("testdata/valid")
	if err != nil {
		t.Fatal(err)
	}
	sigs, err := s.Sign([]byte("message"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{signing.MLDSA87: validMLDSAID, signing.ECDSAP384: validECDSAID}
	if len(sigs) != 2 {
		t.Fatalf("got %d signatures, want 2", len(sigs))
	}
	for _, sig := range sigs {
		if want[sig.GetAlgorithm()] != sig.GetKeyId() || len(sig.GetValue()) == 0 {
			t.Errorf("signature %s by %s, want the key of its algorithm", sig.GetAlgorithm(), sig.GetKeyId())
		}
	}

	// Signing is randomized, so the same message signs differently.
	again, err := s.Sign([]byte("message"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(mldsaValue(t, again), mldsaValue(t, sigs)) {
		t.Errorf("two %s signatures of one message are equal", signing.MLDSA87)
	}
}

// mldsaValue returns the value of the ML-DSA-87 signature in sigs.
func mldsaValue(t *testing.T, sigs []*margitv1.Signature) []byte {
	t.Helper()
	for _, sig := range sigs {
		if sig.GetAlgorithm() == signing.MLDSA87 {
			return sig.GetValue()
		}
	}
	t.Fatalf("no %s signature in %v", signing.MLDSA87, sigs)
	return nil
}

func TestAlgorithm(t *testing.T) {
	s := newSigner(t)
	if got := signing.Algorithm(s.PublicKeys()[0]); got != signing.MLDSA87 {
		t.Errorf("ML-DSA-87 key: %q", got)
	}
	if got := signing.Algorithm(s.PublicKeys()[1]); got != signing.ECDSAP384 {
		t.Errorf("ECDSA P-384 key: %q", got)
	}
	p256, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	m65, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	for name, pub := range map[string]any{"P-256": &p256.PublicKey, "ML-DSA-65": m65.PublicKey()} {
		der, err := x509.MarshalPKIXPublicKey(pub)
		if err != nil {
			t.Fatal(err)
		}
		if got := signing.Algorithm(der); got != "" {
			t.Errorf("%s: %q, want none", name, got)
		}
	}
	if got := signing.Algorithm([]byte("not a key")); got != "" {
		t.Errorf("garbage: %q, want none", got)
	}
}
