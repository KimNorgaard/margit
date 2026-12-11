package signing

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/sha512"
	"crypto/x509"
	"errors"
	"fmt"
	"sync"

	"github.com/KimNorgaard/margit/internal/objectstore"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// ErrSignature means the signatures don't prove that a trusted key pair
// signed the message.
var ErrSignature = errors.New("signing: signature not valid")

// Verifier checks signatures against trusted keys from the key set.
type Verifier struct {
	g       objectstore.Getter
	trusted map[string]bool

	// ponytail: one lock, held across the key set read on a cache miss. Misses
	// happen only after a rotation, so verifications rarely wait on it.
	mu      sync.Mutex
	version objectstore.Version
	keys    map[string]any
}

// NewVerifier returns a Verifier that accepts signatures only from the
// trusted key IDs. It reads public keys from the key set in g.
func NewVerifier(g objectstore.Getter, trusted []string) *Verifier {
	t := make(map[string]bool, len(trusted))
	for _, id := range trusted {
		t[id] = true
	}
	return &Verifier{g: g, trusted: t, keys: map[string]any{}}
}

// Verify returns nil if sigs prove that trusted keys of both algorithms signed
// msg. It skips signatures of algorithms it doesn't know or from untrusted key
// IDs. Every other signature must verify, or Verify returns ErrSignature.
func (v *Verifier) Verify(ctx context.Context, msg []byte, sigs []*margitv1.Signature) error {
	covered := map[string]bool{}
	for _, sig := range sigs {
		alg := sig.GetAlgorithm()
		if (alg != MLDSA87 && alg != ECDSAP384) || !v.trusted[sig.GetKeyId()] {
			continue
		}
		pub, err := v.key(ctx, sig.GetKeyId())
		if err != nil {
			return err
		}
		if !verify(alg, pub, msg, sig.GetValue()) {
			return fmt.Errorf("%w: %s signature by key %s", ErrSignature, alg, sig.GetKeyId())
		}
		covered[alg] = true
	}
	for _, alg := range []string{MLDSA87, ECDSAP384} {
		if !covered[alg] {
			return fmt.Errorf("%w: no valid %s signature from a trusted key", ErrSignature, alg)
		}
	}
	return nil
}

// verify reports whether sig is a valid alg signature of msg by pub. A key of
// another algorithm never verifies.
func verify(alg string, pub any, msg, sig []byte) bool {
	switch alg {
	case MLDSA87:
		k, ok := pub.(*mldsa.PublicKey)
		return ok && k.Parameters() == mldsa.MLDSA87() && mldsa.Verify(k, msg, sig, nil) == nil
	case ECDSAP384:
		k, ok := pub.(*ecdsa.PublicKey)
		h := sha512.Sum384(msg)
		return ok && k.Curve == elliptic.P384() && ecdsa.VerifyASN1(k, h[:], sig)
	}
	return false
}

// key returns the public key with id, reading the key set again if the cache
// doesn't hold it.
func (v *Verifier) key(ctx context.Context, id string) (any, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if k, ok := v.keys[id]; ok {
		return k, nil
	}

	ks, version, err := readKeySet(ctx, v.g, v.version)
	switch {
	case errors.Is(err, objectstore.ErrNotModified), errors.Is(err, objectstore.ErrNotFound):
		return nil, fmt.Errorf("%w: key %s isn't in the key set", ErrSignature, id)
	case err != nil:
		return nil, err
	}
	v.version = version
	for _, der := range ks.GetKeys() {
		// Keys of algorithms this code doesn't know stay in the set, unused.
		if pub, err := x509.ParsePKIXPublicKey(der); err == nil {
			v.keys[KeyID(der)] = pub
		}
	}
	if k, ok := v.keys[id]; ok {
		return k, nil
	}
	return nil, fmt.Errorf("%w: key %s isn't in the key set", ErrSignature, id)
}
