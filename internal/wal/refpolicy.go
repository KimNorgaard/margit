package wal

import (
	"crypto/sha512"
	"encoding/binary"
	"fmt"
	"math"

	"github.com/KimNorgaard/margit/internal/manifest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// refPolicyPrefix separates ref policy hashes from other SHA-384 digests.
const refPolicyPrefix = "margit.v1.RefPolicy\x00"

// RefPolicyHash returns the SHA-384 of p's revision and rules, or
// manifest.ErrRefPolicy if p is missing or invalid. No entry signs it yet. See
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
