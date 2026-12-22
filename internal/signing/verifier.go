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
	revoked map[string]bool

	// ponytail: one lock, held across the key set read on a cache miss. Misses
	// happen only after a rotation, so verifications rarely wait on it.
	mu      sync.Mutex
	version objectstore.Version
	keys    map[string]any

	// ponytail: endorsements are cached forever, about 48 bytes per endorsed
	// message. Evict by scope if a deployment revokes keys of a huge history.
	emu          sync.Mutex
	endorsements map[string]map[string]bool
}

// NewVerifier returns a Verifier that accepts signatures from the trusted key
// IDs, and from the revoked key IDs for endorsed messages only. It reads public
// keys and endorsements from g.
func NewVerifier(g objectstore.Getter, trusted, revoked []string) *Verifier {
	set := func(ids []string) map[string]bool {
		m := make(map[string]bool, len(ids))
		for _, id := range ids {
			m[id] = true
		}
		return m
	}
	return &Verifier{g: g, trusted: set(trusted), revoked: set(revoked), keys: map[string]any{}, endorsements: map[string]map[string]bool{}}
}

// Verify returns nil if sigs prove that trusted keys of both algorithms signed
// msg. It skips signatures of algorithms it doesn't know or from key IDs that
// are neither trusted nor revoked. Every other signature must verify, and one
// by a revoked key needs an endorsement of msg in scope, or Verify returns
// ErrSignature.
func (v *Verifier) Verify(ctx context.Context, scope string, msg []byte, sigs []*margitv1.Signature) error {
	return v.check(ctx, scope, msg, sigs, len(v.revoked))
}

// VerifyTrusted returns nil if sigs are exactly one valid signature of msg per
// algorithm, both by trusted keys. Unlike Verify, it skips no signature and
// accepts none by a revoked key, endorsed or not. A bad signature is
// ErrSignature.
func (v *Verifier) VerifyTrusted(ctx context.Context, msg []byte, sigs []*margitv1.Signature) error {
	if len(sigs) != 2 {
		return fmt.Errorf("%w: %d signatures, want 2", ErrSignature, len(sigs))
	}
	for _, sig := range sigs {
		if id := sig.GetKeyId(); !v.trusted[id] || v.revoked[id] {
			return fmt.Errorf("%w: key %q isn't trusted", ErrSignature, id)
		}
	}

	// check requires both algorithms, so neither of the two can be of another.
	return v.check(ctx, "", msg, sigs, 0)
}

// check is Verify with a bound on the endorsements it may follow.
func (v *Verifier) check(ctx context.Context, scope string, msg []byte, sigs []*margitv1.Signature, depth int) error {
	covered := map[string]bool{}
	for _, sig := range sigs {
		alg, id := sig.GetAlgorithm(), sig.GetKeyId()
		if (alg != MLDSA87 && alg != ECDSAP384) || (!v.trusted[id] && !v.revoked[id]) {
			continue
		}
		pub, err := v.key(ctx, id)
		if err != nil {
			return err
		}
		if !verify(alg, pub, msg, sig.GetValue()) {
			return fmt.Errorf("%w: %s signature by key %s", ErrSignature, alg, id)
		}
		if v.revoked[id] {
			ok, err := v.endorsed(ctx, id, scope, Digest(msg), depth)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("%w: revoked key %s signed a message it has no endorsement for in scope %q", ErrSignature, id, scope)
			}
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
