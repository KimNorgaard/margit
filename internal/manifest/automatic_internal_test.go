package manifest

import (
	"bytes"
	"errors"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// automatic returns a version 5 manifest without a ref policy.
func automatic() *margitv1.Manifest {
	m := reviewed()
	m.SchemaVersion = AutomaticSchemaVersion
	return m
}

func automaticProtected() *margitv1.Manifest {
	m := protectedReviewed()
	m.SchemaVersion = AutomaticSchemaVersion
	return m
}

// A rewrite keeps version 5, with or without a ref policy.
func TestVersion5RoundTrip(t *testing.T) {
	for name, edit := range map[string]func(m *margitv1.Manifest){
		"no policy":              func(m *margitv1.Manifest) { m.RefPolicy = nil },
		"policy":                 func(*margitv1.Manifest) {},
		"policy without rules":   func(m *margitv1.Manifest) { m.RefPolicy.Rules = nil },
		"stale through_seq":      func(m *margitv1.Manifest) { m.Review.ThroughSeq = 1 },
		"unknown manifest field": func(m *margitv1.Manifest) { m.ProtoReflect().SetUnknown(unknownField()) },
	} {
		m := automaticProtected()
		edit(m)
		want := proto.CloneOf(m)
		b, err := Encode(reviewRepo, m)
		if err != nil {
			t.Fatalf("%s: Encode: %v", name, err)
		}
		if !bytes.Equal(b, stored(t, want)) || Size(m) != len(b) {
			t.Errorf("%s: Encode = %x with Size %d, want version 5 and a trailing checksum", name, b, Size(m))
		}
		got, err := Decode(reviewRepo, b)
		if err != nil || !proto.Equal(got, want) || got.GetSchemaVersion() != 5 {
			t.Errorf("%s: Decode = %v, %v, want %v", name, got, err, want)
		}
		if !Checked(got) {
			t.Errorf("%s: a version 5 manifest doesn't count as checked", name)
		}
	}
}

func TestVersion5Refused(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(m *margitv1.Manifest)
		want error
	}{
		"no review":               {func(m *margitv1.Manifest) { m.Review = nil }, ErrCorrupt},
		"no review, no policy":    {func(m *margitv1.Manifest) { m.Review, m.RefPolicy = nil, nil }, ErrCorrupt},
		"empty review":            {func(m *margitv1.Manifest) { m.Review = &margitv1.ReviewState{} }, ErrCorrupt},
		"future through_seq":      {func(m *margitv1.Manifest) { m.Review.ThroughSeq = 4 }, ErrCorrupt},
		"unknown field in review": {func(m *margitv1.Manifest) { m.GetReview().ProtoReflect().SetUnknown(unknownField()) }, ErrCorrupt},
		"empty policy":            {func(m *margitv1.Manifest) { m.RefPolicy = &margitv1.RefPolicy{} }, ErrRefPolicy},
		"invalid rule":            {func(m *margitv1.Manifest) { m.RefPolicy.Rules[1].RequiredApprovals = 101 }, ErrRefPolicy},
		"unknown field in policy": {func(m *margitv1.Manifest) { m.GetRefPolicy().ProtoReflect().SetUnknown(unknownField()) }, ErrRefPolicy},
		"unsorted refs":           {func(m *margitv1.Manifest) { m.Refs = append(m.Refs, m.GetRefs()...) }, ErrRefs},
		"version 6":               {func(m *margitv1.Manifest) { m.SchemaVersion = 6 }, ErrSchemaVersion},
	} {
		m := automaticProtected()
		tc.edit(m)
		checkRefused(t, name, m, tc.want)
	}
}

// open refuses too many rules before it decodes them, as in version 4.
func TestVersion5PolicyLimit(t *testing.T) {
	var policy []byte
	for range MaxRefPolicyRules + 1 {
		policy = protowire.AppendBytes(protowire.AppendTag(policy, policyRulesField, protowire.BytesType), nil)
	}
	b := protowire.AppendBytes(protowire.AppendTag(marshal(t, automatic()), refPolicyField, protowire.BytesType), policy)
	if m, err := open(withChecksum(b)); m != nil || !errors.Is(err, ErrRefPolicy) {
		t.Errorf("open = %v, %v, want ErrRefPolicy", m, err)
	}
}

// No flipped bit gives a manifest that Decode accepts, such as one of version 4.
func TestVersion5FlippedBits(t *testing.T) {
	for name, m := range map[string]*margitv1.Manifest{"no policy": automatic(), "policy": automaticProtected()} {
		good, err := Encode(reviewRepo, m)
		if err != nil {
			t.Fatal(err)
		}
		for i := range len(good) * 8 {
			b := bytes.Clone(good)
			b[i/8] ^= 1 << (i % 8)
			if _, err := Decode(reviewRepo, b); !errors.Is(err, ErrCorrupt) && !errors.Is(err, ErrSchemaVersion) {
				t.Errorf("%s: byte %d bit %d: got %v, want ErrCorrupt or ErrSchemaVersion", name, i/8, i%8, err)
			}
		}
	}
}
