package manifest

import (
	"bytes"
	"errors"
	"math"
	"runtime"
	"slices"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// codec is an encoder and a decoder for manifests of one version.
type codec struct {
	version uint32
	valid   func() *margitv1.Manifest
	encode  func(m *margitv1.Manifest) ([]byte, error)
	decode  func(b []byte) (*margitv1.Manifest, error)
}

func codecs() []codec {
	encode := func(m *margitv1.Manifest) ([]byte, error) { return Encode(reviewRepo, m) }
	decode := func(b []byte) (*margitv1.Manifest, error) { return Decode(reviewRepo, b) }
	return []codec{
		{SchemaVersion, func() *margitv1.Manifest {
			m := reviewed()
			m.SchemaVersion, m.Review = SchemaVersion, nil
			return m
		}, encode, decode},
		{ReviewSchemaVersion, reviewed, encode, decode},
		{RefPolicySchemaVersion, protected, encode, decode},
		{AutomaticSchemaVersion, automatic, encode, decode},
	}
}

func marshal(t *testing.T, m *margitv1.Manifest) []byte {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func varintField(num protowire.Number, v uint64) []byte {
	return protowire.AppendVarint(protowire.AppendTag(nil, num, protowire.VarintType), v)
}

func bytesField(num protowire.Number, v []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(nil, num, protowire.BytesType), v)
}

// The low 32 bits of the stored version are a version the decoder knows.
func TestSchemaVersionOver32Bits(t *testing.T) {
	for _, c := range codecs() {
		b := marshal(t, c.valid())
		over := varintField(1, 1<<32+uint64(c.version))
		for name, stored := range map[string][]byte{
			"only":   slices.Concat(over, b[2:]),
			"first":  slices.Concat(over, b),
			"second": slices.Concat(b, over),
		} {
			if m, err := c.decode(withChecksum(stored)); m != nil || !errors.Is(err, ErrSchemaVersion) {
				t.Errorf("version %d, %s: got %v, %v, want ErrSchemaVersion", c.version, name, m, err)
			}
		}
	}

	// Version 1 has no checksum.
	old := codecs()[0].valid()
	old.SchemaVersion = uncheckedVersion
	if m, err := Decode(reviewRepo, slices.Concat(varintField(1, 1<<32+1), marshal(t, old)[2:])); m != nil || !errors.Is(err, ErrSchemaVersion) {
		t.Errorf("version 1: got %v, %v, want ErrSchemaVersion", m, err)
	}
}

// Decoding keeps a known field with the wrong wire type as an unknown one, and
// a caller can set any bytes as unknown fields.
func TestKnownFieldsAmongUnknown(t *testing.T) {
	for _, c := range codecs() {
		fields := (&margitv1.Manifest{}).ProtoReflect().Descriptor().Fields()
		for i := range fields.Len() {
			num := fields.Get(i).Number()
			group := protowire.AppendTag(protowire.AppendTag(nil, num, protowire.StartGroupType), num, protowire.EndGroupType)
			anyType := map[string][]byte{
				"varint":  varintField(num, 1),
				"bytes":   bytesField(num, nil),
				"fixed32": protowire.AppendFixed32(protowire.AppendTag(nil, num, protowire.Fixed32Type), 1),
				"fixed64": protowire.AppendFixed64(protowire.AppendTag(nil, num, protowire.Fixed64Type), 1),
				"group":   group,
			}
			right := "bytes"
			if k := fields.Get(i).Kind(); k == protoreflect.Uint32Kind || k == protoreflect.Uint64Kind || k == protoreflect.EnumKind {
				right = "varint"
			}
			for name, field := range anyType {
				if name == right {
					continue
				}
				stored := withChecksum(slices.Concat(marshal(t, c.valid()), unknownField(), field))
				if m, err := c.decode(stored); m != nil || !errors.Is(err, ErrCorrupt) {
					t.Errorf("version %d, field %d as %s: decode = %v, %v, want ErrCorrupt", c.version, num, name, m, err)
				}
			}

			for name, field := range anyType {
				m := c.valid()
				m.ProtoReflect().SetUnknown(slices.Concat(unknownField(), field))
				if b, err := c.encode(m); b != nil || !errors.Is(err, ErrCorrupt) {
					t.Errorf("version %d, field %d as %s: encode = %x, %v, want ErrCorrupt", c.version, num, name, b, err)
				}
			}
		}

		m := c.valid()
		m.ProtoReflect().SetUnknown([]byte{0x62, 0x01})
		if b, err := c.encode(m); b != nil || !errors.Is(err, ErrCorrupt) {
			t.Errorf("version %d, truncated unknown field: encode = %x, %v, want ErrCorrupt", c.version, b, err)
		}
	}
}

// A protobuf decoder refuses these field numbers, so a manifest encoded with one
// would be unreadable.
func TestInvalidFieldNumber(t *testing.T) {
	for _, c := range codecs() {
		for _, num := range []protowire.Number{protowire.MaxValidNumber + 1, math.MaxInt32} {
			field := varintField(num, 1)
			m := c.valid()
			m.ProtoReflect().SetUnknown(field)
			if b, err := c.encode(m); b != nil || !errors.Is(err, ErrCorrupt) {
				t.Errorf("version %d, field %d: encode = %x, %v, want ErrCorrupt", c.version, num, b, err)
			}
			if m, err := c.decode(withChecksum(slices.Concat(marshal(t, c.valid()), field))); m != nil || !errors.Is(err, ErrCorrupt) {
				t.Errorf("version %d, field %d: decode = %v, %v, want ErrCorrupt", c.version, num, m, err)
			}
		}
	}
}

// Version 1 has no checksum field, whatever its length, and also if an empty one
// follows a full one.
func TestChecksumInVersion1(t *testing.T) {
	m := codecs()[0].valid()
	m.SchemaVersion = uncheckedVersion
	b := marshal(t, m)
	if _, err := Decode(reviewRepo, b); err != nil {
		t.Fatalf("no checksum: %v", err)
	}
	empty := bytesField(sha384Field, nil)
	for name, stored := range map[string][]byte{
		"empty":            slices.Concat(b, empty),
		"empty, not last":  slices.Concat(empty, b),
		"full":             withChecksum(b),
		"full, then empty": slices.Concat(withChecksum(b), empty),
		"empty, then full": withChecksum(slices.Concat(b, empty)),
		"wrong wire type":  slices.Concat(b, varintField(sha384Field, 0)),
	} {
		if m, err := Decode(reviewRepo, stored); m != nil || !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: got %v, %v, want ErrCorrupt", name, m, err)
		}
	}
}

// A field from a newer release survives a rewrite byte for byte, also if a
// message inside it uses the numbers of review and ref_policy.
func TestUnrelatedUnknownFieldsKept(t *testing.T) {
	unknown := slices.Concat(
		varintField(13, 1<<40),
		bytesField(98, slices.Concat(varintField(11, 1), bytesField(refPolicyField, nil))),
		varintField(protowire.MaxValidNumber, 1),
		unknownField(),
	)
	for _, c := range codecs() {
		m, err := c.decode(withChecksum(slices.Concat(marshal(t, c.valid()), unknown)))
		if err != nil {
			t.Fatalf("version %d: decode: %v", c.version, err)
		}
		b, err := c.encode(m)
		if err != nil {
			t.Fatalf("version %d: encode: %v", c.version, err)
		}
		if m, err = c.decode(b); err != nil || !bytes.Equal(m.ProtoReflect().GetUnknown(), unknown) {
			t.Errorf("version %d: rewritten with unknown fields %x, %v, want %x", c.version, m.ProtoReflect().GetUnknown(), err, unknown)
		}
	}
}

// A refused policy costs no memory for its contents, whichever check refuses it.
func TestRefPolicyRefusedBeforeDecoding(t *testing.T) {
	const rules = 1 << 16
	many := bytesField(refPolicyField, bytes.Repeat(bytesField(policyRulesField, nil), rules))
	split := bytes.Repeat(bytesField(refPolicyField, bytesField(policyRulesField, nil)), rules)

	// With the two rules of the valid policy, these stay within the rule limit.
	const names = MaxRefPolicyRules - 2
	rule := func(size int) []byte { return bytesField(policyRulesField, bytesField(1, make([]byte, size))) }
	forms := map[string][]byte{
		"one policy":         many,
		"many policies":      split,
		"many checks":        bytesField(refPolicyField, bytesField(policyRulesField, bytes.Repeat(bytesField(ruleChecksField, nil), 20000))),
		"many signers":       bytesField(refPolicyField, bytesField(policyRulesField, bytes.Repeat(bytesField(ruleSignersField, nil), 20000))),
		"long name":          bytesField(refPolicyField, rule(8<<20)),
		"long names":         bytesField(refPolicyField, bytes.Repeat(rule(2<<10), names)),
		"names in policies":  bytes.Repeat(bytesField(refPolicyField, rule(2<<10)), names),
		"names in one rule":  bytesField(refPolicyField, bytesField(policyRulesField, bytes.Repeat(bytesField(1, make([]byte, 2<<10)), names))),
		"long revision":      bytesField(refPolicyField, bytesField(1, bytes.Repeat([]byte("0"), 8<<20))),
		"long unknown field": bytesField(refPolicyField, bytesField(98, make([]byte, 8<<20))),
	}

	all := codecs()
	plain, review, policy := all[0], all[1], all[2]
	for name, tc := range map[string]struct {
		m      *margitv1.Manifest
		decode func(b []byte) (*margitv1.Manifest, error)
		want   error
	}{
		"version 2": {plain.valid(), plain.decode, ErrCorrupt},
		"version 3": {review.valid(), review.decode, ErrCorrupt},
		"version 4": {policy.valid(), policy.decode, ErrRefPolicy},
	} {
		for form, field := range forms {
			b := withChecksum(slices.Concat(marshal(t, tc.m), field))
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			m, err := tc.decode(b)
			runtime.ReadMemStats(&after)
			if m != nil || !errors.Is(err, tc.want) {
				t.Errorf("%s, %s: got %v, %v, want %v", name, form, m, err, tc.want)
			}
			if got := after.TotalAlloc - before.TotalAlloc; got > 64<<10 {
				t.Errorf("%s, %s: allocated %d bytes, want at most 64 KiB", name, form, got)
			}
		}
	}
}

// The rule limit counts the rules of all policies in the stored bytes, because
// a decoder joins them.
func TestRefPolicyRuleCount(t *testing.T) {
	m := protected()
	m.RefPolicy.Rules = nil
	for i := range MaxRefPolicyRules {
		m.RefPolicy.Rules = append(m.RefPolicy.Rules, &margitv1.RefPolicyRule{Ref: []byte{'r', 'e', 'f', 's', '/', 'h', 'e', 'a', 'd', 's', '/', 'a' + byte(i/10), 'a' + byte(i%10)}})
	}
	b := marshal(t, m)
	if _, err := Decode(reviewRepo, withChecksum(b)); err != nil {
		t.Errorf("%d rules: %v", MaxRefPolicyRules, err)
	}
	last := bytesField(policyRulesField, bytesField(1, []byte("refs/heads/z")))
	if _, err := Decode(reviewRepo, withChecksum(append(b, bytesField(refPolicyField, last)...))); !errors.Is(err, ErrCorrupt) || !errors.Is(err, ErrRefPolicy) {
		t.Errorf("%d rules: got %v, want ErrCorrupt and ErrRefPolicy", MaxRefPolicyRules+1, err)
	}

	// A policy that isn't a message is refused too.
	if _, err := Decode(reviewRepo, withChecksum(append(b, bytesField(refPolicyField, []byte{0x12, 5})...))); !errors.Is(err, ErrCorrupt) {
		t.Errorf("truncated rule: got %v, want ErrCorrupt", err)
	}
}

// Each limit counts all rules in all policies, even if one rule holds them all.
func TestRefPolicyCheckCount(t *testing.T) { testPolicyCount(t, 3) }

func TestRefPolicySignerCount(t *testing.T) { testPolicyCount(t, 4) }

func testPolicyCount(t *testing.T, field protowire.Number) {
	t.Helper()
	m := protected()
	m.RefPolicy = nil
	plain := marshal(t, m)
	policy := func(rules, count int) []byte {
		rule := bytesField(policyRulesField, bytes.Repeat(bytesField(field, nil), count))
		return bytesField(refPolicyField, bytes.Repeat(rule, rules))
	}
	for name, tc := range map[string]struct {
		policies []byte
		refused  bool
	}{
		"2,000 in 100 rules":       {policy(100, 20), false},
		"2,000 in one rule":        {policy(1, 2000), false},
		"2,001 in one rule":        {policy(1, 2001), true},
		"2,001 in three rules":     {policy(3, 667), true},
		"2,000 in joined policies": {slices.Concat(policy(1, 1000), policy(1, 1000)), false},
		"2,001 in joined policies": {slices.Concat(policy(1, 1000), policy(1, 1001)), true},
	} {
		_, err := open(withChecksum(slices.Concat(plain, tc.policies)))
		if refused := errors.Is(err, ErrCorrupt) && errors.Is(err, ErrRefPolicy); refused != tc.refused || (err != nil) != tc.refused {
			t.Errorf("%s: open = %v, want refused %t", name, err, tc.refused)
		}
	}

	// A rule that isn't a message is refused too.
	bad := append(protowire.AppendTag(nil, field, protowire.BytesType), 5)
	if _, err := open(withChecksum(slices.Concat(plain, bytesField(refPolicyField, bytesField(policyRulesField, bad))))); !errors.Is(err, ErrCorrupt) {
		t.Errorf("truncated rule field: got %v, want ErrCorrupt", err)
	}
}

// The size limit counts the bytes of all policies, and the largest valid policy
// is within it.
func TestRefPolicyStoredSize(t *testing.T) {
	m := protected()
	m.RefPolicy = nil
	plain := marshal(t, m)
	half := bytesField(refPolicyField, bytesField(98, make([]byte, MaxRefPolicyJSON/2-5)))
	atLimit := slices.Concat(plain, half, half)
	if _, err := open(withChecksum(atLimit)); err != nil {
		t.Errorf("%d bytes: %v", MaxRefPolicyJSON, err)
	}
	over := slices.Concat(atLimit, bytesField(refPolicyField, []byte{0x10, 0}))
	if _, err := open(withChecksum(over)); !errors.Is(err, ErrCorrupt) || !errors.Is(err, ErrRefPolicy) {
		t.Errorf("%d bytes: got %v, want ErrCorrupt and ErrRefPolicy", MaxRefPolicyJSON+2, err)
	}

	// 61,438 bytes as JSON. A longer name needs at least 61,441.
	m = protected()
	m.RefPolicy.Rules = []*margitv1.RefPolicyRule{{Ref: append([]byte("refs/heads/"), bytes.Repeat([]byte("a"), 26299)...)}}
	b, err := Encode(reviewRepo, m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Decode(reviewRepo, b); err != nil {
		t.Errorf("largest name: %v", err)
	}
}
