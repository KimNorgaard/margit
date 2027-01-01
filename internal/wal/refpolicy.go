package wal

import (
	"bytes"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/KimNorgaard/margit/internal/manifest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// refPolicyPrefix separates ref policy hashes from other SHA-384 digests.
const refPolicyPrefix = "margit.v1.RefPolicy\x00"

// Field numbers on the way from Entry to the rules in its SetRefPolicy.
const (
	setRefPolicyField = 26
	oldPolicyField    = 1
	newPolicyField    = 2
	policyRulesField  = 2
	ruleChecksField   = 3
	ruleSignersField  = 4
)

// RefPolicyHash returns the SHA-384 of p's revision and rules, or
// manifest.ErrRefPolicy if p is missing or invalid. See
// docs/adr/0093-ref-policy.md and docs/spec/04-formats.md, section 3.6.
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

		// Neither marker can be the next ref's length. Omit empty lists so
		// policies signed before these fields existed keep their hashes.
		if checks := r.GetRequiredChecks(); len(checks) != 0 {
			h.Write(make([]byte, 4))
			n, err := fieldLength(uint64(len(checks)), math.MaxUint32)
			if err != nil {
				return nil, fmt.Errorf("rule %d: required checks: %w", i, err)
			}
			h.Write(n)
			for _, c := range checks {
				for _, s := range []string{c.GetContext(), c.GetReporter()} {
					if err := writeField(h, []byte(s), math.MaxUint32); err != nil {
						return nil, fmt.Errorf("rule %d: required check: %w", i, err)
					}
				}
			}
		}
		if pins := r.GetRequiredSshSigners(); len(pins) != 0 {
			h.Write(binary.BigEndian.AppendUint32(nil, math.MaxUint32))
			n, err := fieldLength(uint64(len(pins)), math.MaxUint32)
			if err != nil {
				return nil, fmt.Errorf("rule %d: required SSH signers: %w", i, err)
			}
			h.Write(n)
			for _, pin := range pins {
				h.Write([]byte(pin.GetAccountId()))
				h.Write(pin.GetFingerprint())
			}
		}
	}
	return h.Sum(nil), nil
}

// Release N may keep or remove pins from the policy it replaces. Check
// the exact branch and both parts of the pin, including during rotation.
// Signed history can already contain additions from N+1 (ADR 0134).
func addsSSHSigner(old, next *margitv1.RefPolicy) bool {
	for _, rule := range next.GetRules() {
		if len(rule.GetRequiredSshSigners()) == 0 {
			continue
		}
		i, found := slices.BinarySearchFunc(old.GetRules(), rule.GetRef(), func(r *margitv1.RefPolicyRule, ref []byte) int {
			return bytes.Compare(r.GetRef(), ref)
		})
		if !found {
			return true
		}
		pins := old.GetRules()[i].GetRequiredSshSigners()
		for _, pin := range rule.GetRequiredSshSigners() {
			if !slices.ContainsFunc(pins, func(p *margitv1.RequiredSSHSigner) bool {
				return p.GetAccountId() == pin.GetAccountId() && bytes.Equal(p.GetFingerprint(), pin.GetFingerprint())
			}) {
				return true
			}
		}
	}
	return false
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

// checkSetRefPolicy returns manifest.ErrRefPolicy if e sets a ref policy and one
// of its policies is invalid, the revision isn't new, or e signs another policy
// than the one it sets.
func checkSetRefPolicy(e *margitv1.Entry) error {
	body, ok := e.GetBody().(*margitv1.Entry_SetRefPolicy)
	if !ok {
		return nil
	}
	if body == nil {
		return fmt.Errorf("%w: missing change", manifest.ErrRefPolicy)
	}
	set := body.SetRefPolicy

	// An old policy with the wrong wire type is an unknown field, and would
	// otherwise read as no policy.
	if len(set.ProtoReflect().GetUnknown()) > 0 {
		return fmt.Errorf("%w: unknown field in the change", manifest.ErrRefPolicy)
	}
	hash, err := RefPolicyHash(set.GetNew())
	if err != nil {
		return fmt.Errorf("new policy: %w", err)
	}
	if set.GetOld() != nil {
		if err := manifest.CheckRefPolicy(set.GetOld()); err != nil {
			return fmt.Errorf("old policy: %w", err)
		}
		if set.GetOld().GetRevision() == set.GetNew().GetRevision() {
			return fmt.Errorf("%w: the change keeps the revision", manifest.ErrRefPolicy)
		}
	}
	if !bytes.Equal(e.GetRefPolicySha384(), hash) {
		return fmt.Errorf("%w: the entry doesn't sign the policy it sets", manifest.ErrRefPolicy)
	}
	return nil
}

// checkStoredPolicies returns an error if the old or the new policy in the encoded
// entry b has too many rules, checks, pins or bytes. It allocates nothing for
// them, and decoding allocates every rule, check and pin.
func checkStoredPolicies(b []byte) error {
	for _, policy := range []protowire.Number{oldPolicyField, newPolicyField} {
		rules, _, err := countPolicyFields(b, policy, policyRulesField)
		if err != nil {
			return err
		}
		if rules > manifest.MaxRefPolicyRules {
			return fmt.Errorf("%w: more than %d rules", manifest.ErrRefPolicy, manifest.MaxRefPolicyRules)
		}

		checks, _, err := countPolicyFields(b, policy, policyRulesField, ruleChecksField)
		if err != nil {
			return err
		}
		if checks > manifest.MaxRefPolicyChecks {
			return fmt.Errorf("%w: more than %d required checks", manifest.ErrRefPolicy, manifest.MaxRefPolicyChecks)
		}

		signers, _, err := countPolicyFields(b, policy, policyRulesField, ruleSignersField)
		if err != nil {
			return err
		}
		if signers > manifest.MaxRefPolicySigners {
			return fmt.Errorf("%w: more than %d required SSH signers", manifest.ErrRefPolicy, manifest.MaxRefPolicySigners)
		}

		_, size, err := countPolicyFields(b, policy)
		if err != nil {
			return err
		}
		if size > manifest.MaxRefPolicyJSON {
			return fmt.Errorf("%w: over %d stored bytes", manifest.ErrRefPolicy, manifest.MaxRefPolicyJSON)
		}
	}
	return nil
}

// countPolicyFields counts occurrences and value bytes at path in all
// SetRefPolicy bodies in b, without tags and lengths.
func countPolicyFields(b []byte, path ...protowire.Number) (count, size int, err error) {
	err = eachValue(b, func(value []byte) error {
		count++
		size += len(value)
		return nil
	}, setRefPolicyField, path...)
	return count, size, err
}

// eachValue calls visit with every value of field in the encoded message b, or,
// with path, with those of the last field of path inside it. It stops at the
// first error. It visits every occurrence of the messages on the way, because
// decoders join them, and refuses one of these fields if it isn't
// length-delimited.
func eachValue(b []byte, visit func(value []byte) error, field protowire.Number, path ...protowire.Number) error {
	return eachField(b, func(num protowire.Number, typ protowire.Type, value []byte) error {
		switch {
		case num != field:
			return nil
		case typ != protowire.BytesType:
			return fmt.Errorf("field %d has wire type %d", num, typ)
		case len(path) == 0:
			return visit(value)
		}
		return eachValue(value, visit, path[0], path[1:]...)
	})
}
