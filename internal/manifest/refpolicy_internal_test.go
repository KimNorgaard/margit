package manifest

import (
	"bytes"
	"encoding/hex"
	"errors"
	"maps"
	"strings"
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

	// A rule without checks keeps its form next to one with checks.
	want := `[{"ref":"a","ref_raw":"YQ==","required_approvals":0,"required_checks":[{"context":"<\"\\\u2029\u00e6>","reporter":"serviceaccount:ci"},{"context":"x","reporter":"serviceaccount:b"}]},` +
		`{"ref":"b","ref_raw":"Yg==","required_approvals":10}]`
	want = strings.Replace(want, `\u00e6`, "\u00e6", 1)
	rules := []*margitv1.RefPolicyRule{
		{Ref: []byte("a"), RequiredChecks: []*margitv1.RequiredCheck{
			{Context: "<\"\\\u2029\u00e6>", Reporter: "serviceaccount:ci"}, {Context: "x", Reporter: "serviceaccount:b"},
		}},
		{Ref: []byte("b"), RequiredApprovals: 10, RequiredChecks: []*margitv1.RequiredCheck{}},
	}
	if got, err := rulesJSONSize(rules); err != nil || got != len(want) {
		t.Errorf("with checks: rulesJSONSize = %d, %v, want %d", got, err, len(want))
	}
}

// The stored bytes and checksums were computed outside Go from the field tables
// in docs/spec/04-formats.md, sections 3, 3.5 and 3.6.
const (
	policyHead   = "08041210070707070707070707070707070707071803223b0a0f726566732f68656164732f6d61696e1228313131313131313131313131313131313131313131313131313131313131313131313131313131313a0f726566732f68656164732f6d61696e"
	policyReview = "5aa0010a22696e697469616c2d30314152595a365334315453563452524646513639473546415610031a780a427265706f732f30314a46303030303030303030303030303030303030303030302f7265766965772f30314152595a365334315453563452524646513639473546415710081a30050505050505050505050505050505050505050505050505050505050505050505050505050505050505050505050505"
	policyField  = "62410a1a30314152595a365334315453563452524646513639473546415612130a0f726566732f68656164732f6d61696e1002120e0a0c726566732f68656164732fe9"

	// A policy with one rule, which has 0 approvals and one required check.
	policyChecksField = "624e0a1a30314152595a365334315453563452524646513639473546415612300a0f726566732f68656164732f6d61696e1a1d0a0863692f6275696c641211736572766963656163636f756e743a6369"
	policyChecksSum   = "5230814f05943c92d0fbbb6bb8234affd49f0589a04b6bfcb772525208ccfff8c91694ecd0c2cea7ef6b6fc7bd355fa82b9c"

	// The checksums of a manifest without and with policyReview.
	policySum       = "5230820cc4e77b24409dd9f2612d8b404ff7d9689b88775c2296619056b083c54c64f3d0e14e51b43365dfe1ad97d18c3730"
	policyReviewSum = "52302ac356072e58cbf6d43d228a4f9c319ca53aa6f2cfde1f7d29244dee736ba3b97caf857ffd3bc0068eb688d6f90a12f5"
)

// protected returns a version 4 manifest without review state.
func protected() *margitv1.Manifest {
	m := reviewed()
	m.SchemaVersion, m.Review = RefPolicySchemaVersion, nil
	m.RefPolicy = &margitv1.RefPolicy{
		Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV",
		Rules: []*margitv1.RefPolicyRule{
			{Ref: []byte("refs/heads/main"), RequiredApprovals: 2},
			{Ref: []byte("refs/heads/\xe9")},
		},
	}
	return m
}

// protectedChecked returns a version 4 manifest with a required check.
func protectedChecked() *margitv1.Manifest {
	m := protected()
	m.RefPolicy.Rules = []*margitv1.RefPolicyRule{{
		Ref:            []byte("refs/heads/main"),
		RequiredChecks: []*margitv1.RequiredCheck{{Context: "ci/build", Reporter: "serviceaccount:ci"}},
	}}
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
		"with a check":   {protectedChecked(), policyHead + policyChecksField + policyChecksSum},
	} {
		b, err := Encode(reviewRepo, tc.m)
		if got := hex.EncodeToString(b); err != nil || got != tc.stored {
			t.Errorf("%s: Encode = %s, %v, want %s", name, got, err, tc.stored)
		}
		stored, err := hex.DecodeString(tc.stored)
		if err != nil {
			t.Fatal(err)
		}
		if n := Size(tc.m); n != len(stored) {
			t.Errorf("%s: Size = %d, want %d", name, n, len(stored))
		}
		got, err := Decode(reviewRepo, stored)
		if err != nil || !proto.Equal(got, tc.m) || got.GetSchemaVersion() != 4 || got.GetSha384() != nil {
			t.Errorf("%s: Decode = %v, %v, want %v", name, got, err, tc.m)
		}
		if !Checked(got) {
			t.Errorf("%s: a version 4 manifest doesn't count as checked", name)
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
		b, err := Encode(reviewRepo, m)
		if err != nil {
			t.Fatalf("%s: Encode: %v", name, err)
		}
		if got, err := Decode(reviewRepo, b); err != nil || !proto.Equal(got, m) {
			t.Errorf("%s: Decode = %v, %v, want %v", name, got, err, m)
		}
	}
}

func TestRefPolicyRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(m *margitv1.Manifest)
		want error
	}{
		"version 0":               {func(m *margitv1.Manifest) { m.SchemaVersion = 0 }, ErrSchemaVersion},
		"version 2":               {func(m *margitv1.Manifest) { m.SchemaVersion, m.Review = 2, nil }, ErrCorrupt},
		"version 3":               {func(m *margitv1.Manifest) { m.SchemaVersion = 3 }, ErrCorrupt},
		"version 6":               {func(m *margitv1.Manifest) { m.SchemaVersion = 6 }, ErrSchemaVersion},
		"no policy":               {func(m *margitv1.Manifest) { m.RefPolicy = nil }, ErrCorrupt},
		"empty policy":            {func(m *margitv1.Manifest) { m.RefPolicy = &margitv1.RefPolicy{} }, ErrRefPolicy},
		"unknown field in policy": {func(m *margitv1.Manifest) { m.GetRefPolicy().ProtoReflect().SetUnknown(unknownField()) }, ErrRefPolicy},
		"unknown field in rule":   {func(m *margitv1.Manifest) { m.GetRefPolicy().GetRules()[1].ProtoReflect().SetUnknown(unknownField()) }, ErrRefPolicy},
		"unknown field in check": {func(m *margitv1.Manifest) {
			m.RefPolicy = protectedChecked().GetRefPolicy()
			m.GetRefPolicy().GetRules()[0].GetRequiredChecks()[0].ProtoReflect().SetUnknown(unknownField())
		}, ErrRefPolicy},
		"invalid check":           {func(m *margitv1.Manifest) { m.RefPolicy.Rules[1].RequiredChecks = []*margitv1.RequiredCheck{{}} }, ErrRefPolicy},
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
		b, encErr := Encode(reviewRepo, m)
		if !proto.Equal(m, before) {
			t.Errorf("%s: Encode changed the manifest to %v", name, m)
		}
		got, decErr := Decode(reviewRepo, stored(t, m))
		for _, want := range wants {
			if b != nil || !errors.Is(encErr, want) {
				t.Errorf("%s: Encode = %x, %v, want %v", name, b, encErr, want)
			}
			if got != nil || !errors.Is(decErr, want) {
				t.Errorf("%s: Decode = %v, %v, want %v", name, got, decErr, want)
			}
		}
	}

	// Version 1 has no checksum.
	m := protected()
	m.SchemaVersion = 1
	b := stored(t, m)
	if _, err := Decode(reviewRepo, b[:len(b)-checksumSize]); !errors.Is(err, ErrCorrupt) {
		t.Errorf("version 1: Decode = %v, want ErrCorrupt", err)
	}
}

// Review state of one repository is invalid in the manifest of another. The
// policy names no repository.
func TestRefPolicyOtherRepo(t *testing.T) {
	const other = "01JF0000000000000000000009"
	if b, err := Encode(other, protectedReviewed()); b != nil || !errors.Is(err, ErrCorrupt) {
		t.Errorf("Encode = %x, %v, want ErrCorrupt", b, err)
	}
	if m, err := Decode(other, stored(t, protectedReviewed())); m != nil || !errors.Is(err, ErrCorrupt) {
		t.Errorf("Decode = %v, %v, want ErrCorrupt", m, err)
	}
}

// Releases before the ref_policy field decode it as an unknown field and keep
// it. This code knows the field, and only versions 4 and 5 can hold it.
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
			if version < ReviewSchemaVersion {
				m.Review = nil
			}
			plain, err := proto.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			finish := withChecksum
			if version == uncheckedVersion {
				finish = bytes.Clone
			}

			// Another unknown field stays valid, so only the policy is refused.
			plain = append(plain, unknownField()...)
			if _, err := Decode(reviewRepo, finish(plain)); err != nil {
				t.Errorf("%s, version %d without the policy: %v", name, version, err)
			}
			if m, err := Decode(reviewRepo, finish(append(plain, field...))); m != nil || !errors.Is(err, ErrCorrupt) {
				t.Errorf("%s, version %d: got %v, %v, want ErrCorrupt", name, version, m, err)
			}

			// open refuses it before it decodes the policy.
			if m, err := open(finish(append(plain, field...))); m != nil || !errors.Is(err, ErrCorrupt) {
				t.Errorf("%s, version %d: open = %v, %v, want ErrCorrupt", name, version, m, err)
			}
		}
	}
}

// No flipped bit gives a manifest that Decode accepts, such as one of a version without a policy.
func TestRefPolicyFlippedBits(t *testing.T) {
	for name, m := range map[string]*margitv1.Manifest{"without review": protected(), "with review": protectedReviewed()} {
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
		if _, err := Decode(reviewRepo, good[:len(good)-checksumSize]); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: no checksum: got %v, want ErrCorrupt", name, err)
		}
	}
}

func FuzzDecodeRefPolicy(f *testing.F) {
	for _, edit := range []func(m *margitv1.Manifest){
		func(*margitv1.Manifest) {},
		func(m *margitv1.Manifest) { m.Review = nil },
		func(m *margitv1.Manifest) { m.RefPolicy.Rules = nil },
		func(m *margitv1.Manifest) { m.RefPolicy = protectedChecked().GetRefPolicy() },
		func(m *margitv1.Manifest) { m.RefPolicy.Rules[0].RequiredSshSigners = pins(1) },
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
		checkDecode(t, b)

		// As in FuzzDecodeReview, the fuzzer can't find a checksum.
		checkDecode(t, withChecksum(b))
	})
}

func pins(n int) []*margitv1.RequiredSSHSigner {
	out := make([]*margitv1.RequiredSSHSigner, n)
	for i := range out {
		out[i] = &margitv1.RequiredSSHSigner{AccountId: "01ARYZ6S41TSV4RRFFQ69G5FAV", Fingerprint: bytes.Repeat([]byte{byte(i)}, 32)}
	}
	return out
}

func TestRequiredSSHSigners(t *testing.T) {
	const other = "01ARYZ6S41TSV4RRFFQ69G5FAW"
	all := pins(100)
	owners := map[string]string{}
	for range 2 {
		if reason := checkRequiredSigners(all, owners); reason != "" {
			t.Fatalf("same 100 pins on two branches: %s", reason)
		}
	}
	for name, extra := range map[string]*margitv1.RequiredSSHSigner{
		"101 distinct": pins(101)[100],
		"other owner":  {AccountId: other, Fingerprint: all[0].GetFingerprint()},
	} {
		if checkRequiredSigners([]*margitv1.RequiredSSHSigner{extra}, maps.Clone(owners)) == "" {
			t.Errorf("accepted %s", name)
		}
	}

	// Zero sorts before 0xff in raw bytes, but after it in base64.
	valid := pins(3)
	valid[1].Fingerprint = bytes.Repeat([]byte{0xff}, 32)
	valid[2].AccountId = other
	if reason := checkRequiredSigners(valid, map[string]string{}); reason != "" {
		t.Fatal(reason)
	}
	unknown := pins(1)[0]
	unknown.ProtoReflect().SetUnknown(unknownField())
	for name, list := range map[string][]*margitv1.RequiredSSHSigner{
		"bad account":       {{AccountId: "not a ULID", Fingerprint: all[0].GetFingerprint()}},
		"short":             {{AccountId: other, Fingerprint: make([]byte, 31)}},
		"long":              {{AccountId: other, Fingerprint: make([]byte, 33)}},
		"unknown":           {unknown},
		"duplicate":         {all[1], all[1]},
		"fingerprint order": {all[2], all[1]},
		"account order":     {{AccountId: other, Fingerprint: all[0].GetFingerprint()}, all[1]},
	} {
		if checkRequiredSigners(list, map[string]string{}) == "" {
			t.Errorf("accepted %s", name)
		}
	}
	if reason := checkRequiredSigners(pins(101), map[string]string{}); reason != "more than 100 required SSH signers" {
		t.Errorf("101 pins on one branch: %q", reason)
	}
}

func TestRequiredSSHSignerSize(t *testing.T) {
	p := protectedChecked().GetRefPolicy()
	r := p.GetRules()[0]
	r.Ref = []byte("refs/heads/" + strings.Repeat("a", 26164))
	r.RequiredApprovals = 9
	r.RequiredChecks[0].Context = "cccc"
	r.RequiredSshSigners = pins(2)
	// The ref takes 26,175 bytes and ref_raw 34,900. The two pins, check,
	// JSON field names, quotes and separators take the remaining 365.
	if n, err := rulesJSONSize(p.GetRules()); err != nil || n != 61440 {
		t.Fatalf("rulesJSONSize = %d, %v", n, err)
	}
	if err := CheckRefPolicy(p); err != nil {
		t.Fatal(err)
	}
	r.RequiredApprovals = 10
	if err := CheckRefPolicy(p); err == nil || !strings.HasSuffix(err.Error(), "over 61440 bytes as JSON") {
		t.Errorf("one byte over: %v", err)
	}
}

func TestStoredSSHSigners(t *testing.T) {
	for _, m := range []*margitv1.Manifest{protected(), automaticProtected()} {
		m.RefPolicy.Rules[0].RequiredSshSigners = pins(100)
		m.RefPolicy.Rules[1].RequiredSshSigners = pins(100)
		b, err := Encode(reviewRepo, m)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := Decode(reviewRepo, b); err != nil || !proto.Equal(got, m) {
			t.Errorf("version %d: signer round trip: %v", m.GetSchemaVersion(), err)
		}
		list := m.GetRefPolicy().GetRules()[1].GetRequiredSshSigners()
		list[0], list[1] = list[1], list[0]
		checkRefused(t, "unsorted signers", m, ErrRefPolicy)
		list[0], list[1] = list[1], list[0]
		list[99].AccountId = "01ARYZ6S41TSV4RRFFQ69G5FAW"
		checkRefused(t, "conflicting owners", m, ErrRefPolicy)
		list[99].Fingerprint[0]++
		checkRefused(t, "101 distinct signers", m, ErrRefPolicy)
	}
}
