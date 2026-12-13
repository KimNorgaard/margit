// Package signingtest provides WAL signing keys for tests.
package signingtest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/signing"
)

// signer is one signer per test binary, because ML-DSA key generation is slow.
var signer = sync.OnceValue(func() *signing.Signer {
	s, err := generate()
	if err != nil {
		panic(err)
	}
	return s
})

// NewSigner returns a signer with a new key pair, for tests that need keys
// other than Signer's, such as a rotation or a revocation.
func NewSigner(tb testing.TB) *signing.Signer {
	tb.Helper()
	s, err := generate()
	if err != nil {
		tb.Fatal(err)
	}
	return s
}

func generate() (*signing.Signer, error) {
	dir, err := os.MkdirTemp("", "signingtest")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	m, err := mldsa.GenerateKey(mldsa.MLDSA87())
	if err != nil {
		return nil, err
	}
	e, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		return nil, err
	}
	for name, k := range map[string]any{signing.MLDSA87File: m, signing.ECDSAP384File: e} {
		der, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			return nil, err
		}
		b := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			return nil, err
		}
	}
	return signing.LoadSigner(dir)
}

// Signer returns the test binary's signer.
func Signer() *signing.Signer {
	return signer()
}

// Verifier publishes Signer's keys to ks and returns a verifier that trusts
// them. A store of its own keeps the key set out of the store under test.
func Verifier(tb testing.TB, ks interface {
	objectstore.Getter
	objectstore.Putter
},
) *signing.Verifier {
	tb.Helper()
	s := signer()
	if _, err := signing.Publish(tb.Context(), ks, s.PublicKeys()); err != nil {
		tb.Fatal(err)
	}
	ids := make([]string, 0, 2)
	for _, k := range s.PublicKeys() {
		ids = append(ids, signing.KeyID(k))
	}
	return signing.NewVerifier(ks, ids, nil)
}
