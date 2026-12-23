package signing

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha512"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Algorithm names recorded in margitv1.Signature.
const (
	MLDSA87   = "ML-DSA-87"
	ECDSAP384 = "ECDSA-P384-SHA384"
)

// Private key files in the directory LoadSigner reads.
const (
	MLDSA87File   = "ml-dsa-87.pem"
	ECDSAP384File = "ecdsa-p384.pem"
)

// Signer signs with one ML-DSA-87 key and one ECDSA P-384 key.
type Signer struct {
	mldsa      *mldsa.PrivateKey
	ecdsa      *ecdsa.PrivateKey
	mldsaID    string
	ecdsaID    string
	publicKeys [][]byte
}

// LoadSigner reads the two PKCS#8 PEM private keys from dir. It refuses keys
// of any other algorithm, curve or parameter set.
func LoadSigner(dir string) (*Signer, error) {
	mk, err := readPKCS8(filepath.Join(dir, MLDSA87File))
	if err != nil {
		return nil, err
	}
	m, ok := mk.(*mldsa.PrivateKey)
	if !ok || m.PublicKey().Parameters() != mldsa.MLDSA87() {
		return nil, fmt.Errorf("signing: %s doesn't hold an ML-DSA-87 key", MLDSA87File)
	}
	ek, err := readPKCS8(filepath.Join(dir, ECDSAP384File))
	if err != nil {
		return nil, err
	}
	e, ok := ek.(*ecdsa.PrivateKey)
	if !ok || e.Curve != elliptic.P384() {
		return nil, fmt.Errorf("signing: %s doesn't hold an ECDSA P-384 key", ECDSAP384File)
	}

	s := &Signer{mldsa: m, ecdsa: e}
	for _, pub := range []any{m.PublicKey(), &e.PublicKey} {
		der, err := x509.MarshalPKIXPublicKey(pub)
		if err != nil {
			return nil, fmt.Errorf("signing: encode public key: %w", err)
		}
		s.publicKeys = append(s.publicKeys, der)
	}
	s.mldsaID = KeyID(s.publicKeys[0])
	s.ecdsaID = KeyID(s.publicKeys[1])
	return s, nil
}

func readPKCS8(path string) (any, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: LoadSigner joins the operator's key directory and a constant file name.
	if err != nil {
		return nil, fmt.Errorf("signing: read key: %w", err)
	}
	block, _ := pem.Decode(b)
	if block == nil {
		return nil, fmt.Errorf("signing: %s holds no PKCS#8 PEM block", filepath.Base(path))
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("signing: parse %s: %w", filepath.Base(path), err)
	}
	return k, nil
}

// Sign signs msg with both keys and returns one signature per algorithm.
func (s *Signer) Sign(msg []byte) ([]*margitv1.Signature, error) {
	m, err := s.mldsa.Sign(rand.Reader, msg, nil)
	if err != nil {
		return nil, fmt.Errorf("signing: sign %s: %w", MLDSA87, err)
	}
	h := sha512.Sum384(msg)
	e, err := ecdsa.SignASN1(rand.Reader, s.ecdsa, h[:])
	if err != nil {
		return nil, fmt.Errorf("signing: sign %s: %w", ECDSAP384, err)
	}
	return []*margitv1.Signature{
		{Algorithm: MLDSA87, KeyId: s.mldsaID, Value: m},
		{Algorithm: ECDSAP384, KeyId: s.ecdsaID, Value: e},
	}, nil
}

// PublicKeys returns the signer's public keys as PKIX DER, for Publish and
// KeyID.
func (s *Signer) PublicKeys() [][]byte {
	return [][]byte{s.publicKeys[0], s.publicKeys[1]}
}

// Algorithm returns the signature algorithm of a PKIX DER public key, or ""
// for a key of any other algorithm, curve or parameter set.
func Algorithm(pkix []byte) string {
	pub, err := x509.ParsePKIXPublicKey(pkix)
	if err != nil {
		return ""
	}
	switch k := pub.(type) {
	case *mldsa.PublicKey:
		if k.Parameters() == mldsa.MLDSA87() {
			return MLDSA87
		}
	case *ecdsa.PublicKey:
		if k.Curve == elliptic.P384() {
			return ECDSAP384
		}
	}
	return ""
}

// KeyID returns the ID of a PKIX DER public key: the lowercase hex SHA-384 of
// the DER.
func KeyID(pkix []byte) string {
	h := sha512.Sum384(pkix)
	return hex.EncodeToString(h[:])
}
