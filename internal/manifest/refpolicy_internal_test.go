package manifest

import (
	"bytes"
	"encoding/hex"
	"errors"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func TestRulesJSONSize(t *testing.T) {
	for want, refs := range map[string][]string{
		`[]`: {},
		`[{"ref":"refs/heads/a","ref_raw":"cmVmcy9oZWFkcy9h","required_approvals":10}]`:          {"refs/heads/a"},
		`[{"ref":"refs/heads/<&>","ref_raw":"cmVmcy9oZWFkcy88Jj4=","required_approvals":10}]`:    {"refs/heads/<&>"},
		`[{"ref":"refs/heads/\"","ref_raw":"cmVmcy9oZWFkcy8i","required_approvals":10}]`:         {`refs/heads/"`},
		`[{"ref":"refs/heads/\u2028","ref_raw":"cmVmcy9oZWFkcy/igKg=","required_approvals":10}]`: {"refs/heads/\u2028"},

		// One U+FFFD replaces a run of invalid bytes.
		"[{\"ref\":\"refs/heads/\uFFFD\",\"ref_raw\":\"cmVmcy9oZWFkcy/p6Q==\",\"required_approvals\":10}]": {"refs/heads/\xe9\xe9"},

		`[{"ref":"a","ref_raw":"YQ==","required_approvals":10},{"ref":"b","ref_raw":"Yg==","required_approvals":10}]`: {"a", "b"},
	} {
		rules := make([]*margitv1.RefPolicyRule, len(refs))
		for i, ref := range refs {
			rules[i] = &margitv1.RefPolicyRule{Ref: []byte(ref), RequiredApprovals: 10}
		}
		if got, err := rulesJSONSize(rules); err != nil || got != len(want) {
			t.Errorf("%q: rulesJSONSize = %d, %v, want %d", refs, got, err, len(want))
		}
	}
}

// The stored bytes and checksums were computed outside Go from the field tables
// in docs/spec/04-formats.md, sections 3, 3.5 and 3.6.
const (
	policyHead   = "08041210070707070707070707070707070707071803223b0a0f726566732f68656164732f6d61696e1228313131313131313131313131313131313131313131313131313131313131313131313131313131313a0f726566732f68656164732f6d61696e"
	policyReview = "5aa0010a22696e697469616c2d30314152595a365334315453563452524646513639473546415610031a780a427265706f732f30314a46303030303030303030303030303030303030303030302f7265766965772f30314152595a365334315453563452524646513639473546415710081a30050505050505050505050505050505050505050505050505050505050505050505050505050505050505050505050505"
	policyField  = "62410a1a30314152595a365334315453563452524646513639473546415612130a0f726566732f68656164732f6d61696e1002120e0a0c726566732f68656164732fe9"

	// The checksums of a manifest without and with policyReview.
	policySum       = "5230820cc4e77b24409dd9f2612d8b404ff7d9689b88775c2296619056b083c54c64f3d0e14e51b43365dfe1ad97d18c3730"
	policyReviewSum = "52302ac356072e58cbf6d43d228a4f9c319ca53aa6f2cfde1f7d29244dee736ba3b97caf857ffd3bc0068eb688d6f90a12f5"
)

// protected returns a version 4 manifest without review state.
func protected() *margitv1.Manifest {
	m := reviewed()
	m.SchemaVersion, m.Review = refPolicyVersion, nil
	m.RefPolicy = &margitv1.RefPolicy{
		Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV",
		Rules: []*margitv1.RefPolicyRule{
			{Ref: []byte("refs/heads/main"), RequiredApprovals: 2},
			{Ref: []byte("refs/heads/\xe9")},
		},
	}
	return m
}

func protectedReviewed() *margitv1.Manifest {
	m := protected()
	m.Review = reviewed().GetReview()
	return m
}

func TestRefPolicyStoredBytes(t *testing.T) {
	for name, tc := range map[string]struct {
		m      *margitv1.Manifest
		stored string
	}{
		"without review": {protected(), policyHead + policyField + policySum},
		"with review":    {protectedReviewed(), policyHead + policyReview + policyField + policyReviewSum},
	} {
		b, err := encodeRefPolicy(reviewRepo, tc.m)
		if got := hex.EncodeToString(b); err != nil || got != tc.stored {
			t.Errorf("%s: encodeRefPolicy = %s, %v, want %s", name, got, err, tc.stored)
		}
		stored, err := hex.DecodeString(tc.stored)
		if err != nil {
			t.Fatal(err)
		}
		if n := Size(tc.m); n != len(stored) {
			t.Errorf("%s: Size = %d, want %d", name, n, len(stored))
		}
		got, err := decodeRefPolicy(reviewRepo, stored)
		if err != nil || !proto.Equal(got, tc.m) || got.GetSchemaVersion() != 4 || got.GetSha384() != nil {
			t.Errorf("%s: decodeRefPolicy = %v, %v, want %v", name, got, err, tc.m)
		}

		// Production code and the version 3 codec refuse what is valid here.
		if m, err := Decode(stored); m != nil || !errors.Is(err, ErrSchemaVersion) {
			t.Errorf("%s: Decode = %v, %v, want ErrSchemaVersion", name, m, err)
		}
		if b, err := Encode(tc.m); b != nil || !errors.Is(err, ErrSchemaVersion) {
			t.Errorf("%s: Encode = %x, %v, want ErrSchemaVersion", name, b, err)
		}
		if err := Validate(tc.m); !errors.Is(err, ErrSchemaVersion) {
			t.Errorf("%s: Validate = %v, want ErrSchemaVersion", name, err)
		}
		if m, err := decodeReview(reviewRepo, stored); m != nil || !errors.Is(err, ErrSchemaVersion) {
			t.Errorf("%s: decodeReview = %v, %v, want ErrSchemaVersion", name, m, err)
		}
	}
}

func TestRefPolicyAccepted(t *testing.T) {
	for name, edit := range map[string]func(m *margitv1.Manifest){
		"no rules":          func(m *margitv1.Manifest) { m.RefPolicy.Rules = nil },
		"stale through_seq": func(m *margitv1.Manifest) { m.Review.ThroughSeq = 1 },

		// Only review state and the policy refuse unknown fields.
		"unknown manifest field": func(m *margitv1.Manifest) { m.ProtoReflect().SetUnknown(unknownField()) },
	} {
		m := protectedReviewed()
		edit(m)
		b, err := encodeRefPolicy(reviewRepo, m)
		if err != nil {
			t.Fatalf("%s: encodeRefPolicy: %v", name, err)
		}
		if got, err := decodeRefPolicy(reviewRepo, b); err != nil || !proto.Equal(got, m) {
			t.Errorf("%s: decodeRefPolicy = %v, %v, want %v", name, got, err, m)
		}
	}
}

func TestRefPolicyRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(m *margitv1.Manifest)
		want error
	}{
		"version 0":               {func(m *margitv1.Manifest) { m.SchemaVersion = 0 }, ErrSchemaVersion},
		"version 2":               {func(m *margitv1.Manifest) { m.SchemaVersion = 2 }, ErrSchemaVersion},
		"version 3":               {func(m *margitv1.Manifest) { m.SchemaVersion = 3 }, ErrSchemaVersion},
		"version 5":               {func(m *margitv1.Manifest) { m.SchemaVersion = 5 }, ErrSchemaVersion},
		"no policy":               {func(m *margitv1.Manifest) { m.RefPolicy = nil }, ErrCorrupt},
		"empty policy":            {func(m *margitv1.Manifest) { m.RefPolicy = &margitv1.RefPolicy{} }, ErrRefPolicy},
		"unknown field in policy": {func(m *margitv1.Manifest) { m.GetRefPolicy().ProtoReflect().SetUnknown(unknownField()) }, ErrRefPolicy},
		"unknown field in rule":   {func(m *margitv1.Manifest) { m.GetRefPolicy().GetRules()[1].ProtoReflect().SetUnknown(unknownField()) }, ErrRefPolicy},
		"invalid last rule":       {func(m *margitv1.Manifest) { m.RefPolicy.Rules[1].RequiredApprovals = 101 }, ErrRefPolicy},
		"empty review":            {func(m *margitv1.Manifest) { m.Review = &margitv1.ReviewState{} }, ErrCorrupt},
		"future through_seq":      {func(m *margitv1.Manifest) { m.Review.ThroughSeq = 4 }, ErrCorrupt},
		"unknown field in review": {func(m *margitv1.Manifest) { m.GetReview().ProtoReflect().SetUnknown(unknownField()) }, ErrCorrupt},
		"unsorted refs":           {func(m *margitv1.Manifest) { m.Refs = append(m.Refs, m.GetRefs()...) }, ErrRefs},
		"default branch":          {func(m *margitv1.Manifest) { m.DefaultBranch = nil }, ErrDefaultBranch},
	} {
		m := protectedReviewed()
		tc.edit(m)
		before := proto.CloneOf(m)
		wants := []error{tc.want}
		if tc.want == ErrRefPolicy { //nolint:errorlint // The table holds the bare error.
			wants = append(wants, ErrCorrupt)
		}
		b, encErr := encodeRefPolicy(reviewRepo, m)
		if !proto.Equal(m, before) {
			t.Errorf("%s: encodeRefPolicy changed the manifest to %v", name, m)
		}
		got, decErr := decodeRefPolicy(reviewRepo, stored(t, m))
		for _, want := range wants {
			if b != nil || !errors.Is(encErr, want) {
				t.Errorf("%s: encodeRefPolicy = %x, %v, want %v", name, b, encErr, want)
			}
			if got != nil || !errors.Is(decErr, want) {
				t.Errorf("%s: decodeRefPolicy = %v, %v, want %v", name, got, decErr, want)
			}
		}
	}

	// Version 1 has no checksum.
	m := protected()
	m.SchemaVersion = 1
	b := stored(t, m)
	if _, err := decodeRefPolicy(reviewRepo, b[:len(b)-checksumSize]); !errors.Is(err, ErrSchemaVersion) {
		t.Errorf("version 1: decodeRefPolicy = %v, want ErrSchemaVersion", err)
	}
}

// Review state of one repository is invalid in the manifest of another. The
// policy names no repository.
func TestRefPolicyOtherRepo(t *testing.T) {
	const other = "01JF0000000000000000000009"
	if b, err := encodeRefPolicy(other, protectedReviewed()); b != nil || !errors.Is(err, ErrCorrupt) {
		t.Errorf("encodeRefPolicy = %x, %v, want ErrCorrupt", b, err)
	}
	if m, err := decodeRefPolicy(other, stored(t, protectedReviewed())); m != nil || !errors.Is(err, ErrCorrupt) {
		t.Errorf("decodeRefPolicy = %v, %v, want ErrCorrupt", m, err)
	}
}

// Releases before the ref_policy field decode it as an unknown field and keep
// it. This code knows the field, and only version 4 can hold it.
func TestRefPolicyInOlderVersion(t *testing.T) {
	policy, err := hex.DecodeString(policyField)
	if err != nil {
		t.Fatal(err)
	}
	for name, field := range map[string][]byte{
		"full":  policy,
		"empty": protowire.AppendBytes(protowire.AppendTag(nil, 12, protowire.BytesType), nil),
	} {
		for version := uint32(1); version <= 3; version++ {
			m := reviewed()
			m.SchemaVersion = version
			if version < reviewVersion {
				m.Review = nil
			}
			plain, err := proto.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			finish, decode := withChecksum, Decode
			switch version {
			case uncheckedVersion:
				finish = bytes.Clone
			case reviewVersion:
				decode = func(b []byte) (*margitv1.Manifest, error) { return decodeReview(reviewRepo, b) }
			}

			// Another unknown field stays valid, so only the policy is refused.
			plain = append(plain, unknownField()...)
			if _, err := decode(finish(plain)); err != nil {
				t.Errorf("%s, version %d without the policy: %v", name, version, err)
			}
			if m, err := decode(finish(append(plain, field...))); m != nil || !errors.Is(err, ErrCorrupt) {
				t.Errorf("%s, version %d: got %v, %v, want ErrCorrupt", name, version, m, err)
			}

			// open refuses it before it decodes the policy.
			if m, err := open(finish(append(plain, field...)), max(version, SchemaVersion)); m != nil || !errors.Is(err, ErrCorrupt) {
				t.Errorf("%s, version %d: open = %v, %v, want ErrCorrupt", name, version, m, err)
			}
		}
	}
}

// No flipped bit gives a manifest that any decoder accepts.
func TestRefPolicyFlippedBits(t *testing.T) {
	for name, m := range map[string]*margitv1.Manifest{"without review": protected(), "with review": protectedReviewed()} {
		good, err := encodeRefPolicy(reviewRepo, m)
		if err != nil {
			t.Fatal(err)
		}
		for i := range len(good) * 8 {
			b := bytes.Clone(good)
			b[i/8] ^= 1 << (i % 8)
			_, errPolicy := decodeRefPolicy(reviewRepo, b)
			_, errReview := decodeReview(reviewRepo, b)
			_, errPlain := Decode(b)
			for _, err := range []error{errPolicy, errReview, errPlain} {
				if !errors.Is(err, ErrCorrupt) && !errors.Is(err, ErrSchemaVersion) {
					t.Errorf("%s: byte %d bit %d: got %v, want ErrCorrupt or ErrSchemaVersion", name, i/8, i%8, err)
				}
			}
		}
		if _, err := decodeRefPolicy(reviewRepo, good[:len(good)-checksumSize]); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: no checksum: got %v, want ErrCorrupt", name, err)
		}
	}
}

func FuzzDecodeRefPolicy(f *testing.F) {
	for _, edit := range []func(m *margitv1.Manifest){
		func(*margitv1.Manifest) {},
		func(m *margitv1.Manifest) { m.Review = nil },
		func(m *margitv1.Manifest) { m.RefPolicy.Rules = nil },
		func(m *margitv1.Manifest) { m.ProtoReflect().SetUnknown(unknownField()) },

		// The rest are invalid.
		func(m *margitv1.Manifest) { m.SchemaVersion = 2 },
		func(m *margitv1.Manifest) { m.SchemaVersion = 3 },
		func(m *margitv1.Manifest) { m.RefPolicy = nil },
		func(m *margitv1.Manifest) { m.RefPolicy.Revision = "" },
		func(m *margitv1.Manifest) { m.GetRefPolicy().GetRules()[1].ProtoReflect().SetUnknown(unknownField()) },
		func(m *margitv1.Manifest) { m.Review.Root = nil },
		func(m *margitv1.Manifest) { m.DefaultBranch = nil },
	} {
		m := protectedReviewed()
		edit(m)
		b := stored(f, m)
		f.Add(b)
		f.Add(b[:len(b)-checksumSize])
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		checkDecodeRefPolicy(t, b)

		// As in FuzzDecodeReview, the fuzzer can't find a checksum.
		checkDecodeRefPolicy(t, withChecksum(b))
	})
}

func checkDecodeRefPolicy(t *testing.T, b []byte) {
	t.Helper()
	m, err := decodeRefPolicy(reviewRepo, b)
	if err != nil {
		known := errors.Is(err, ErrCorrupt) || errors.Is(err, ErrSchemaVersion) || errors.Is(err, ErrRefs) || errors.Is(err, ErrDefaultBranch)
		if m != nil || !known {
			t.Fatalf("decodeRefPolicy = %v, %v, want no manifest and a known error", m, err)
		}
		return
	}
	if err := CheckRefPolicy(m.GetRefPolicy()); err != nil {
		t.Fatalf("decoded an invalid policy: %v", err)
	}
	if _, err := Decode(b); !errors.Is(err, ErrSchemaVersion) {
		t.Fatalf("Decode of a version 4 manifest = %v, want ErrSchemaVersion", err)
	}
	out, err := encodeRefPolicy(reviewRepo, m)
	if err != nil {
		t.Fatalf("encodeRefPolicy of a decoded manifest: %v", err)
	}
	if m2, err := decodeRefPolicy(reviewRepo, out); err != nil || !proto.Equal(m, m2) {
		t.Fatalf("re-encoded manifest = %v, %v, want %v", m2, err, m)
	}
}
