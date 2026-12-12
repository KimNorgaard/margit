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
	dir, err := os.MkdirTemp("", "signingtest")
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	m, err := mldsa.GenerateKey(mldsa.MLDSA87())
	if err != nil {
		panic(err)
	}
	e, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		panic(err)
	}
	for name, k := range map[string]any{signing.MLDSA87File: m, signing.ECDSAP384File: e} {
		der, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			panic(err)
		}
		b := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			panic(err)
		}
	}
	s, err := signing.LoadSigner(dir)
	if err != nil {
		panic(err)
	}
	return s
})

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
