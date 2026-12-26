package wal

import (
	"bytes"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/KimNorgaard/margit/internal/manifest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// refPolicyPrefix separates ref policy hashes from other SHA-384 digests.
const refPolicyPrefix = "margit.v1.RefPolicy\x00"

// RefPolicyHash returns the SHA-384 of p's revision and rules, or
// manifest.ErrRefPolicy if p is missing or invalid. See
// docs/adr/0093-ref-policy.md.
func RefPolicyHash(p *margitv1.RefPolicy) ([]byte, error) {
	if err := manifest.CheckRefPolicy(p); err != nil {
		return nil, err
	}

	h := sha512.New384()
	h.Write([]byte(refPolicyPrefix))
	if err := writeField(h, []byte(p.GetRevision()), math.MaxUint32); err != nil {
		return nil, fmt.Errorf("revision: %w", err)
	}
	for i, r := range p.GetRules() {
		if err := writeField(h, r.GetRef(), math.MaxUint32); err != nil {
			return nil, fmt.Errorf("rule %d: %w", i, err)
		}
		h.Write(binary.BigEndian.AppendUint64(nil, r.GetRequiredApprovals()))
	}
	return h.Sum(nil), nil
}

// CheckRefPolicyHash returns an error unless e, the entry at m's seq, signs the
// ref policy in m, or signs none and m has none. The error completes a sentence
// that starts with the entry.
func CheckRefPolicyHash(m *margitv1.Manifest, e *margitv1.Entry) error {
	signed := e.GetRefPolicySha384()
	if m.GetRefPolicy() == nil {
		if len(signed) > 0 {
			return errors.New("signs a ref policy, and the manifest has none")
		}
		return nil
	}
	if len(signed) == 0 {
		return errors.New("signs no ref policy, and the manifest has one")
	}
	want, err := RefPolicyHash(m.GetRefPolicy())
	if err != nil {
		return fmt.Errorf("signs a ref policy, and the manifest's has no hash: %w", err)
	}
	if !bytes.Equal(signed, want) {
		return errors.New("signs another ref policy")
	}
	return nil
}
