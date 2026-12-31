package manifest

import (
	"fmt"
	"math"

	"google.golang.org/protobuf/encoding/protowire"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Field numbers of Manifest, RefPolicy and RefPolicyRule.
const (
	schemaVersionField = 1
	sha384Field        = 10
	refPolicyField     = 12

	policyRulesField = 2

	ruleChecksField  = 3
	ruleSignersField = 4
)

// header is what open checks in the stored bytes before it decodes them,
// because decoding allocates every rule, check and pin in a policy.
type header struct {
	version     uint32
	sha384      []byte
	hasChecksum bool // also if sha384 is empty
	hasPolicy   bool // also if the policy is empty
	policyBytes int
	rules       int
	checks      int // in all rules
	signers     int // in all rules
}

// readHeader reads b without allocating for its fields. Like a protobuf
// decoder, it uses the last value of a field that occurs twice, joins policies
// and skips known fields with the wrong wire type.
func readHeader(b []byte) (header, error) {
	var h header
	err := eachField(b, func(num protowire.Number, typ protowire.Type, value []byte) error {
		switch {
		case num == schemaVersionField && typ == protowire.VarintType:
			// A decoder would keep only the low 32 bits.
			v, _ := protowire.ConsumeVarint(value)
			if v > math.MaxUint32 {
				return fmt.Errorf("%w: %d", ErrSchemaVersion, v)
			}
			h.version = uint32(v)
		case num == sha384Field && typ == protowire.BytesType:
			h.sha384, _ = protowire.ConsumeBytes(value)
			h.hasChecksum = true
		case num == refPolicyField && typ == protowire.BytesType:
			policy, _ := protowire.ConsumeBytes(value)
			h.hasPolicy = true
			h.policyBytes += len(policy)
			return eachField(policy, func(num protowire.Number, typ protowire.Type, value []byte) error {
				if num != policyRulesField || typ != protowire.BytesType {
					return nil
				}
				h.rules++
				rule, _ := protowire.ConsumeBytes(value)
				return eachField(rule, func(num protowire.Number, typ protowire.Type, _ []byte) error {
					switch {
					case num == ruleChecksField && typ == protowire.BytesType:
						h.checks++
					case num == ruleSignersField && typ == protowire.BytesType:
						h.signers++
					}
					return nil
				})
			})
		}
		return nil
	})
	return h, err
}

// checkUnknown refuses fields of Manifest among m's unknown fields. A decoder
// leaves them there if they have the wrong wire type. Encoding writes unknown
// fields last, so they could replace the values that were validated.
func checkUnknown(m *margitv1.Manifest) error {
	r := m.ProtoReflect()
	known := r.Descriptor().Fields()
	return eachField(r.GetUnknown(), func(num protowire.Number, _ protowire.Type, _ []byte) error {
		if known.ByNumber(num) != nil {
			return fmt.Errorf("%w: field %d among the unknown fields", ErrCorrupt, num)
		}
		return nil
	})
}

// eachField calls visit with each field in b and its encoded value, and stops
// at the first error. It returns ErrCorrupt if b isn't a protobuf message.
// ConsumeTag accepts field numbers that proto.Unmarshal refuses.
func eachField(b []byte, visit func(num protowire.Number, typ protowire.Type, value []byte) error) error {
	for len(b) > 0 {
		num, typ, tag := protowire.ConsumeTag(b)
		if tag < 0 {
			return fmt.Errorf("%w: decode: %w", ErrCorrupt, protowire.ParseError(tag))
		}
		if !num.IsValid() {
			return fmt.Errorf("%w: decode: invalid field number %d", ErrCorrupt, num)
		}
		n := protowire.ConsumeFieldValue(num, typ, b[tag:])
		if n < 0 {
			return fmt.Errorf("%w: decode: %w", ErrCorrupt, protowire.ParseError(n))
		}
		if err := visit(num, typ, b[tag:tag+n]); err != nil {
			return err
		}
		b = b[tag+n:]
	}
	return nil
}
