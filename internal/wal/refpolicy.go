package wal

import (
	"bytes"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"fmt"
	"math"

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
)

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
// entry b has too many rules or bytes. It allocates nothing for them, and decoding
// allocates every rule and copies its name.
func checkStoredPolicies(b []byte) error {
	for _, policy := range []protowire.Number{oldPolicyField, newPolicyField} {
		rules, _, err := countFields(b, setRefPolicyField, policy, policyRulesField)
		if err != nil {
			return err
		}
		if rules > manifest.MaxRefPolicyRules {
			return fmt.Errorf("%w: more than %d rules", manifest.ErrRefPolicy, manifest.MaxRefPolicyRules)
		}

		_, size, err := countFields(b, setRefPolicyField, policy)
		if err != nil {
			return err
		}
		if size > manifest.MaxRefPolicyJSON {
			return fmt.Errorf("%w: over %d stored bytes", manifest.ErrRefPolicy, manifest.MaxRefPolicyJSON)
		}
	}
	return nil
}

// countFields returns how often field occurs in the encoded message b and the
// bytes of its values without their tags and lengths, or, with path, those of the
// last field of path inside it. It walks b as eachField does.
func countFields(b []byte, field protowire.Number, path ...protowire.Number) (count, size int, err error) {
	err = eachField(b, func(value []byte) error {
		count++
		size += len(value)
		return nil
	}, field, path...)
	return count, size, err
}

// eachField calls visit with every value of field in the encoded message b, or,
// with path, with those of the last field of path inside it. It stops at the
// first error. It visits every occurrence of the messages on the way, because
// decoders join them, and refuses one of these fields if it isn't
// length-delimited.
func eachField(b []byte, visit func(value []byte) error, field protowire.Number, path ...protowire.Number) error {
	for len(b) > 0 {
		num, typ, tag := protowire.ConsumeTag(b)
		if tag < 0 {
			return protowire.ParseError(tag)
		}
		n := protowire.ConsumeFieldValue(num, typ, b[tag:])
		if n < 0 {
			return protowire.ParseError(n)
		}
		value := b[tag : tag+n]
		b = b[tag+n:]
		if num != field {
			continue
		}
		if typ != protowire.BytesType {
			return fmt.Errorf("field %d has wire type %d", num, typ)
		}
		inner, _ := protowire.ConsumeBytes(value)
		if len(path) == 0 {
			if err := visit(inner); err != nil {
				return err
			}
			continue
		}
		if err := eachField(inner, visit, path[0], path[1:]...); err != nil {
			return err
		}
	}
	return nil
}
