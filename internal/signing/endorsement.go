package signing

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Scopes other than a repository ID. See docs/adr/0031-signing-key-revocation.md.
const (
	ScopeAudit        = "audit"
	ScopeEndorsements = "endorsements"
)

// EndorsementSchemaVersion is the only endorsement schema version this code
// reads and writes.
const EndorsementSchemaVersion = 1

const endorsementPrefix = "margit.v1.Endorsement\x00"

// maxEndorsementSize bounds an endorsement read: about 1.4 million digests.
const maxEndorsementSize = 64 << 20

// endorsementTimeout bounds one endorsement read, with time for the largest one
// over a slow connection.
const endorsementTimeout = time.Minute

// EndorsementKey returns the bucket key of the endorsement for a revoked key
// ID and a scope.
func EndorsementKey(keyID, scope string) string {
	return "auth/endorsements/" + keyID + "/" + scope
}

// Digest returns the SHA-384 of a signed message, as endorsements list it.
func Digest(msg []byte) []byte {
	d := sha512.Sum384(msg)
	return d[:]
}

// Endorse returns an encoded SignedEndorsement of digests for the revoked key
// ID and scope, signed by s.
func Endorse(s *Signer, keyID, scope string, digests [][]byte) ([]byte, error) {
	sorted := slices.Clone(digests)
	slices.SortFunc(sorted, bytes.Compare)
	e, err := proto.Marshal(&margitv1.Endorsement{
		SchemaVersion: EndorsementSchemaVersion,
		KeyId:         keyID,
		Scope:         scope,
		Digests:       sorted,
	})
	if err != nil {
		return nil, fmt.Errorf("signing: encode endorsement: %w", err)
	}
	sigs, err := s.Sign(EndorsementMessage(e))
	if err != nil {
		return nil, err
	}
	b, err := proto.Marshal(&margitv1.SignedEndorsement{Endorsement: e, Signatures: sigs})
	if err != nil {
		return nil, fmt.Errorf("signing: encode endorsement: %w", err)
	}
	return b, nil
}

// EndorsementMessage returns the signed message of an encoded Endorsement.
func EndorsementMessage(e []byte) []byte {
	return append([]byte(endorsementPrefix), e...)
}

// endorsed reports whether the endorsement for the revoked key ID and scope
// lists digest. depth bounds the endorsements that verifying it may follow.
func (v *Verifier) endorsed(ctx context.Context, keyID, scope string, digest []byte, depth int) (bool, error) {
	ck := EndorsementKey(keyID, scope)
	v.emu.Lock()
	set, ok := v.endorsements[ck]
	v.emu.Unlock()
	if ok {
		return set[string(digest)], nil
	}
	if depth == 0 {
		return false, fmt.Errorf("%w: endorsement %s needs more endorsements than there are revoked keys", ErrSignature, ck)
	}

	_, e, err := v.loadEndorsement(ctx, keyID, scope, depth)
	if errors.Is(err, objectstore.ErrNotFound) {
		// Not cached, so an endorsement written later is found.
		return false, nil
	}
	if err != nil {
		return false, err
	}
	set = make(map[string]bool, len(e.GetDigests()))
	for _, d := range e.GetDigests() {
		set[string(d)] = true
	}
	v.emu.Lock()
	v.endorsements[ck] = set
	v.emu.Unlock()
	return set[string(digest)], nil
}

// ReadEndorsement reads the endorsement for a revoked key ID and scope, and
// checks it as Verify does before it trusts a digest in it. Every error but a
// failed read wraps ErrSignature.
func (v *Verifier) ReadEndorsement(ctx context.Context, keyID, scope string) (*margitv1.SignedEndorsement, *margitv1.Endorsement, error) {
	return v.loadEndorsement(ctx, keyID, scope, len(v.revoked))
}

// GetEndorsement reads and decodes the signed endorsement at key without
// verifying it. An object too large or that doesn't decode is ErrSignature.
func GetEndorsement(ctx context.Context, g objectstore.Getter, key string) (*margitv1.SignedEndorsement, error) {
	ctx, cancel := context.WithTimeout(ctx, endorsementTimeout)
	defer cancel()
	o, err := g.Get(ctx, key, "")
	if err != nil {
		return nil, fmt.Errorf("signing: read %s: %w", key, err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(o.Body, maxEndorsementSize+1))
	if err != nil {
		return nil, fmt.Errorf("signing: read %s: %w", key, err)
	}
	if len(b) > maxEndorsementSize {
		return nil, fmt.Errorf("%w: %s is over %d bytes", ErrSignature, key, maxEndorsementSize)
	}
	se := &margitv1.SignedEndorsement{}
	if err := proto.Unmarshal(b, se); err != nil {
		return nil, fmt.Errorf("%w: decode %s: %w", ErrSignature, key, err)
	}
	return se, nil
}

// loadEndorsement reads, verifies and decodes one endorsement.
func (v *Verifier) loadEndorsement(ctx context.Context, keyID, scope string, depth int) (*margitv1.SignedEndorsement, *margitv1.Endorsement, error) {
	key := EndorsementKey(keyID, scope)
	se, err := GetEndorsement(ctx, v.g, key)
	if err != nil {
		return nil, nil, err
	}

	for _, sig := range se.GetSignatures() {
		if sig.GetKeyId() == keyID {
			return nil, nil, fmt.Errorf("%w: %s is signed by the key it endorses", ErrSignature, key)
		}
	}
	if err := v.check(ctx, ScopeEndorsements, EndorsementMessage(se.GetEndorsement()), se.GetSignatures(), depth-1); err != nil {
		return nil, nil, fmt.Errorf("signing: read %s: %w", key, err)
	}

	e, err := DecodeEndorsement(se.GetEndorsement())
	if err != nil {
		return nil, nil, fmt.Errorf("signing: read %s: %w", key, err)
	}
	if e.GetKeyId() != keyID || e.GetScope() != scope {
		return nil, nil, fmt.Errorf("%w: %s holds the endorsement for key %s, scope %q", ErrSignature, key, e.GetKeyId(), e.GetScope())
	}
	return se, e, nil
}

// DecodeEndorsement decodes an Endorsement and checks its schema version. It
// doesn't verify anything.
func DecodeEndorsement(b []byte) (*margitv1.Endorsement, error) {
	e := &margitv1.Endorsement{}
	if err := proto.Unmarshal(b, e); err != nil {
		return nil, fmt.Errorf("%w: decode endorsement: %w", ErrSignature, err)
	}
	if v := e.GetSchemaVersion(); v != EndorsementSchemaVersion {
		return nil, fmt.Errorf("%w: %w: endorsement has %d", ErrSignature, ErrSchemaVersion, v)
	}
	return e, nil
}
