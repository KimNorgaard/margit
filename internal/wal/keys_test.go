package wal_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
)

// signingKeys holds one signer for the whole test binary, and a verifier that trusts
// it, reading its key set from a store of its own. Keeping the key set out of
// the repository's store leaves the tests' key listings unchanged.
var signingKeys = sync.OnceValues(func() (*signing.Signer, *signing.Verifier) {
	dir, err := os.MkdirTemp("", "wal-keys")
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

	ks := fake.New(time.Now)
	if err := signing.Publish(context.Background(), ks, s.PublicKeys()); err != nil {
		panic(err)
	}
	ids := make([]string, 0, 2)
	for _, k := range s.PublicKeys() {
		ids = append(ids, signing.KeyID(k))
	}
	return s, signing.NewVerifier(ks, ids)
})

func signer() *signing.Signer {
	s, _ := signingKeys()
	return s
}

func verifier() *signing.Verifier {
	_, v := signingKeys()
	return v
}
