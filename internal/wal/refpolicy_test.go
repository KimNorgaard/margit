package wal_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// The encodings and hashes were computed outside Go from the fields and the byte
// layout in docs/spec/04-formats.md, section 3.6.
const (
	noRulesStored = "0a1a30314152595a3653343154535634525246465136394735464156"
	noRulesHash   = "ad659cd06ad375dc77baf15af8a5e860857e3d9a8e6e0fbdb182349dd068d88ca1f557cbe68e11735bca6d2748d14eb0"

	threeRulesStored = "0a1a30314152595a365334315453563452524646513639473546415612100a0e726566732f68656164732f612d3112120a0e726566732f68656164732f612f62100112100a0c726566732f68656164732fe91064"
	threeRulesHash   = "6ff595f89c2f227cfb3699d04439681d7bf2c69f5a463a0dd0f65d572926094c99aba32be0fcdd28ab409ad703a8d574"
)

// The encoding and hash of checkedRules, computed in the same way.
const (
	checkedRulesStored = "0a1a30314152595a3653343154535634525246465136394735464156126b0a0e726566732f68656164732f612d311a1d0a0863692f6275696c641211736572766963656163636f756e743a63691a1e0a0863692f6275696c641212736572766963656163636f756e743a6369321a1a0a0563692fc3a91211736572766963656163636f756e743a636912120a0e726566732f68656164732f612f621001122b0a0c726566732f68656164732fe910641a190a046c696e741211736572766963656163636f756e743a6369"
	checkedRulesHash   = "d814abab66bfa30810af7d0081b259d52b071c4ef28da3fc16b63651407b34240838e1575ba9ed6dbcdb83f081fb0ac7"
)

// checkedRules returns threeRules with checks in the first and the last rule.
func checkedRules() *margitv1.RefPolicy {
	p := threeRules()
	p.Rules[0].RequiredChecks = []*margitv1.RequiredCheck{
		{Context: "ci/build", Reporter: "serviceaccount:ci"},
		{Context: "ci/build", Reporter: "serviceaccount:ci2"},
		{Context: "ci/\u00e9", Reporter: "serviceaccount:ci"},
	}
	p.Rules[2].RequiredChecks = []*margitv1.RequiredCheck{{Context: "lint", Reporter: "serviceaccount:ci"}}
	return p
}

func threeRules() *margitv1.RefPolicy {
	return &margitv1.RefPolicy{Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV", Rules: []*margitv1.RefPolicyRule{
		{Ref: []byte("refs/heads/a-1")},
		{Ref: []byte("refs/heads/a/b"), RequiredApprovals: 1},
		{Ref: []byte("refs/heads/\xe9"), RequiredApprovals: 100},
	}}
}

func TestRefPolicyHash(t *testing.T) {
	noRules := threeRules()
	noRules.Rules = nil
	for name, tc := range map[string]struct {
		p            *margitv1.RefPolicy
		stored, hash string
	}{
		"no rules":    {noRules, noRulesStored, noRulesHash},
		"three rules": {threeRules(), threeRulesStored, threeRulesHash},
		"with checks": {checkedRules(), checkedRulesStored, checkedRulesHash},
	} {
		p := &margitv1.RefPolicy{}
		if err := proto.Unmarshal(unhex(t, tc.stored), p); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !proto.Equal(p, tc.p) {
			t.Errorf("%s: stored policy = %v, want %v", name, p, tc.p)
		}
		if got, err := wal.RefPolicyHash(p); err != nil || hex.EncodeToString(got) != tc.hash {
			t.Errorf("%s: RefPolicyHash = %x, %v, want %s", name, got, err, tc.hash)
		}
	}
}

// Every field and every rule changes the hash.
func TestRefPolicyHashDiffers(t *testing.T) {
	for name, edit := range map[string]func(p *margitv1.RefPolicy){
		"revision":     func(p *margitv1.RefPolicy) { p.Revision = "01ARYZ6S41TSV4RRFFQ69G5FAW" },
		"ref":          func(p *margitv1.RefPolicy) { p.Rules[1].Ref = []byte("refs/heads/a/c") },
		"approvals":    func(p *margitv1.RefPolicy) { p.Rules[1].RequiredApprovals = 0 },
		"removed rule": func(p *margitv1.RefPolicy) { p.Rules = p.GetRules()[:2] },
	} {
		p := threeRules()
		edit(p)
		if got, err := wal.RefPolicyHash(p); err != nil || hex.EncodeToString(got) == threeRulesHash {
			t.Errorf("%s: RefPolicyHash = %x, %v, want another hash", name, got, err)
		}
	}
}

// Every part of a required check changes the hash, and so does the rule it is in.
func TestRefPolicyHashChecksDiffer(t *testing.T) {
	seen := map[string]string{checkedRulesHash: "unchanged", threeRulesHash: "no checks"}
	for name, edit := range map[string]func(rules []*margitv1.RefPolicyRule){
		"context":        func(rules []*margitv1.RefPolicyRule) { rules[2].RequiredChecks[0].Context = "lins" },
		"reporter":       func(rules []*margitv1.RefPolicyRule) { rules[2].RequiredChecks[0].Reporter = "serviceaccount:cj" },
		"removed check":  func(rules []*margitv1.RefPolicyRule) { rules[0].RequiredChecks = rules[0].GetRequiredChecks()[:2] },
		"removed checks": func(rules []*margitv1.RefPolicyRule) { rules[2].RequiredChecks = nil },
		"other rule": func(rules []*margitv1.RefPolicyRule) {
			rules[1].RequiredChecks, rules[2].RequiredChecks = rules[2].GetRequiredChecks(), nil
		},
	} {
		p := checkedRules()
		edit(p.GetRules())
		hash, err := wal.RefPolicyHash(p)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if other, ok := seen[hex.EncodeToString(hash)]; ok {
			t.Errorf("%s: same hash as %s", name, other)
		}
		seen[hex.EncodeToString(hash)] = name
	}
}

func pinnedRules() *margitv1.RefPolicy {
	p := threeRules()
	p.Rules[0].RequiredSshSigners = []*margitv1.RequiredSSHSigner{{AccountId: p.GetRevision(), Fingerprint: make([]byte, 32)}}
	return p
}

func TestRefPolicyHashInvalid(t *testing.T) {
	unknown := protowire.AppendVarint(protowire.AppendTag(nil, 99, protowire.VarintType), 1)
	inPolicy, inRule, unsorted := threeRules(), threeRules(), threeRules()
	inPolicy.ProtoReflect().SetUnknown(unknown)
	inRule.GetRules()[2].ProtoReflect().SetUnknown(unknown)
	slices.Reverse(unsorted.GetRules())
	unsortedChecks := checkedRules()
	slices.Reverse(unsortedChecks.GetRules()[0].GetRequiredChecks())
	badPin := pinnedRules()
	badPin.Rules[0].RequiredSshSigners[0].Fingerprint = nil
	large := threeRules()
	large.Rules[0].Ref = append(large.GetRules()[0].GetRef(), bytes.Repeat([]byte("a"), 60<<10)...)
	for name, p := range map[string]*margitv1.RefPolicy{
		"nil":                   nil,
		"empty message":         {},
		"unknown field":         inPolicy,
		"unknown field in rule": inRule,
		"unsorted":              unsorted,
		"unsorted checks":       unsortedChecks,
		"bad signer pin":        badPin,
		"over 60 KiB":           large,
	} {
		if got, err := wal.RefPolicyHash(p); got != nil || !errors.Is(err, manifest.ErrRefPolicy) {
			t.Errorf("%s: RefPolicyHash = %x, %v, want ErrRefPolicy", name, got, err)
		}
	}
}

func FuzzRefPolicy(f *testing.F) {
	three, err := hex.DecodeString(threeRulesStored)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(three)
	f.Add(three[:28])
	checked, err := hex.DecodeString(checkedRulesStored)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(checked)
	f.Add(marshal(f, pinnedRules()))

	// The rest are invalid.
	f.Add([]byte{})
	f.Add([]byte{0xff})
	f.Add(append(bytes.Clone(three), three[28:]...))
	f.Add(protowire.AppendVarint(protowire.AppendTag(bytes.Clone(three), 99, protowire.VarintType), 1))
	f.Fuzz(func(t *testing.T, b []byte) {
		p := &margitv1.RefPolicy{}
		if proto.Unmarshal(b, p) != nil {
			return
		}
		hash, err := wal.RefPolicyHash(p)
		if err != nil {
			if hash != nil || !errors.Is(err, manifest.ErrRefPolicy) {
				t.Fatalf("RefPolicyHash = %x, %v, want no hash and ErrRefPolicy", hash, err)
			}
			return
		}
		if len(p.GetRules()) > 100 {
			t.Fatalf("accepted %d rules", len(p.GetRules()))
		}
		seen, pairs := map[string]bool{}, map[[2]string]bool{}
		for _, r := range p.GetRules() {
			ref := string(r.GetRef())
			if seen[ref] || r.GetRequiredApprovals() > 100 || !bytes.HasPrefix(r.GetRef(), []byte("refs/heads/")) {
				t.Fatalf("accepted rule %v of %v", r, p)
			}
			seen[ref] = true

			inRule := map[[2]string]bool{}
			for _, c := range r.GetRequiredChecks() {
				pair := [2]string{c.GetContext(), c.GetReporter()}
				if inRule[pair] || pair[0] == "" || !strings.HasPrefix(pair[1], "serviceaccount:") {
					t.Fatalf("accepted check %v of %v", c, r)
				}
				inRule[pair], pairs[pair] = true, true
			}
			if len(inRule) > 20 || len(pairs) > 100 {
				t.Fatalf("accepted %d checks in a rule and %d pairs", len(inRule), len(pairs))
			}
		}

		// The hash depends only on the decoded policy, so a rewrite keeps it.
		out, err := proto.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		p2 := &margitv1.RefPolicy{}
		if err := proto.Unmarshal(out, p2); err != nil {
			t.Fatal(err)
		}
		if again, err := wal.RefPolicyHash(p2); err != nil || !bytes.Equal(again, hash) {
			t.Fatalf("RefPolicyHash of a re-encoded policy = %x, %v, want %x", again, err, hash)
		}
	})
}

func TestCheckRefPolicyHash(t *testing.T) {
	none := &margitv1.Manifest{}
	with := func(edit func(p *margitv1.RefPolicy)) *margitv1.Manifest {
		p := threeRules()
		edit(p)
		return &margitv1.Manifest{RefPolicy: p}
	}
	same := func(*margitv1.RefPolicy) {}
	noRules := func(p *margitv1.RefPolicy) { p.Rules = nil }
	for name, tc := range map[string]struct {
		m      *margitv1.Manifest
		signed string
		want   string
	}{
		"none":             {none, "", ""},
		"match":            {with(same), threeRulesHash, ""},
		"no rules match":   {with(noRules), noRulesHash, ""},
		"policy removed":   {none, threeRulesHash, "signs a ref policy, and the manifest has none"},
		"no rules removed": {none, noRulesHash, "signs a ref policy, and the manifest has none"},
		"policy added":     {with(same), "", "signs no ref policy, and the manifest has one"},
		"no rules added":   {with(noRules), "", "signs no ref policy, and the manifest has one"},
		"rules removed":    {with(noRules), threeRulesHash, "signs another ref policy"},
		"other revision":   {with(func(p *margitv1.RefPolicy) { p.Revision = "01ARYZ6S41TSV4RRFFQ69G5FAW" }), threeRulesHash, "signs another ref policy"},
		"checks match":     {&margitv1.Manifest{RefPolicy: checkedRules()}, checkedRulesHash, ""},
		"checks removed":   {with(same), checkedRulesHash, "signs another ref policy"},
		"checks added":     {&margitv1.Manifest{RefPolicy: checkedRules()}, threeRulesHash, "signs another ref policy"},
		"lower approvals":  {with(func(p *margitv1.RefPolicy) { p.Rules[1].RequiredApprovals = 0 }), threeRulesHash, "signs another ref policy"},
		"truncated hash":   {with(same), threeRulesHash[:94], "signs another ref policy"},
		"hash with a tail": {with(same), threeRulesHash + "00", "signs another ref policy"},
	} {
		var got string
		if err := wal.CheckRefPolicyHash(tc.m, &margitv1.Entry{RefPolicySha384: unhex(t, tc.signed)}); err != nil {
			got = err.Error()
		}
		if got != tc.want {
			t.Errorf("%s: CheckRefPolicyHash = %q, want %q", name, got, tc.want)
		}
	}

	// No signed hash makes an invalid policy pass.
	invalid := with(func(p *margitv1.RefPolicy) { p.Revision = "" })
	if err := wal.CheckRefPolicyHash(invalid, &margitv1.Entry{RefPolicySha384: unhex(t, threeRulesHash)}); !errors.Is(err, manifest.ErrRefPolicy) {
		t.Errorf("invalid policy: CheckRefPolicyHash = %v, want ErrRefPolicy", err)
	}
}

const nextRevision = "01ARYZ6S41TSV4RRFFQ69G5FAW"

// setPolicy returns an entry that replaces threeRules with the same rules under
// a new revision.
func setPolicy(tb testing.TB) *margitv1.Entry {
	tb.Helper()
	next := threeRules()
	next.Revision = nextRevision
	hash, err := wal.RefPolicyHash(next)
	if err != nil {
		tb.Fatal(err)
	}
	return &margitv1.Entry{
		Seq: 4, RepoId: "01JF0000000000000000000000", RefPolicySha384: hash,
		Body: &margitv1.Entry_SetRefPolicy{SetRefPolicy: &margitv1.SetRefPolicy{Old: threeRules(), New: next}},
	}
}

// signedBytes returns a stored entry with the given encoded Entry. Decode checks
// no signature.
func signedBytes(tb testing.TB, entry []byte) []byte {
	tb.Helper()
	b, err := proto.Marshal(&margitv1.SignedEntry{Entry: entry})
	if err != nil {
		tb.Fatal(err)
	}
	return b
}

func bytesField(n protowire.Number, value []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(nil, n, protowire.BytesType), value)
}

func varintField(n protowire.Number) []byte {
	return protowire.AppendVarint(protowire.AppendTag(nil, n, protowire.VarintType), 1)
}

// The field numbers are part of the format, so the bytes are built from them.
func TestSetRefPolicyFormat(t *testing.T) {
	first := setPolicy(t)
	first.GetSetRefPolicy().Old = nil
	first.GetSetRefPolicy().New = threeRules()
	first.RefPolicySha384 = unhex(t, threeRulesHash)
	hash := bytesField(10, unhex(t, threeRulesHash))
	stored := bytesField(2, unhex(t, threeRulesStored))

	replaced := proto.CloneOf(first)
	replaced.GetSetRefPolicy().Old = &margitv1.RefPolicy{Revision: nextRevision}
	old := bytesField(1, bytesField(1, []byte(nextRevision)))
	for name, tc := range map[string]struct {
		body []byte
		want *margitv1.Entry
	}{
		"first policy":    {stored, first},
		"replaced policy": {slices.Concat(old, stored), replaced},
	} {
		tc.want.Seq, tc.want.RepoId = 2, ""
		seq := []byte{1 << 3, 2} // Field 1 as a varint.
		_, got, err := wal.Decode(signedBytes(t, slices.Concat(seq, hash, bytesField(26, tc.body))))
		if err != nil || !proto.Equal(got, tc.want) {
			t.Errorf("%s: Decode = %v, %v, want %v", name, got, err, tc.want)
		}
	}
}

func TestSetRefPolicy(t *testing.T) {
	verifier := signingtest.Verifier(t, fake.New(time.Now))
	for name, edit := range map[string]func(set *margitv1.SetRefPolicy){
		"equal rules":  func(*margitv1.SetRefPolicy) {},
		"first policy": func(set *margitv1.SetRefPolicy) { set.Old = nil },
		"checks set": func(set *margitv1.SetRefPolicy) {
			set.New.Rules = checkedRules().GetRules()
		},
		"pins set":       func(set *margitv1.SetRefPolicy) { set.New.Rules = pinnedRules().GetRules() },
		"pins removed":   func(set *margitv1.SetRefPolicy) { set.Old = pinnedRules() },
		"checks removed": func(set *margitv1.SetRefPolicy) { set.Old = checkedRules() },
		"emptied":        func(set *margitv1.SetRefPolicy) { set.New.Rules = nil },
		"after emptied":  func(set *margitv1.SetRefPolicy) { set.Old.Rules = nil },
	} {
		e := setPolicy(t)
		edit(e.GetSetRefPolicy())
		var err error
		if e.RefPolicySha384, err = wal.RefPolicyHash(e.GetSetRefPolicy().GetNew()); err != nil {
			t.Fatal(err)
		}
		b, err := wal.Encode(e, signingtest.Signer())
		if err != nil {
			t.Fatalf("%s: Encode: %v", name, err)
		}
		se, got, err := wal.Decode(b)
		if err != nil || !proto.Equal(got, e) {
			t.Fatalf("%s: Decode = %v, %v, want %v", name, got, err, e)
		}
		if err := verifier.Verify(t.Context(), "scope", wal.Message(se.GetEntry()), se.GetSignatures()); err != nil {
			t.Errorf("%s: signatures: %v", name, err)
		}
	}
}

// noSigner fails the test if anything reaches the signer.
type noSigner struct{ t *testing.T }

func (s noSigner) Sign([]byte) ([]*margitv1.Signature, error) {
	s.t.Error("signed an invalid entry")
	return nil, errors.New("not signed")
}

// A writer signs none of these, and a reader refuses each as corrupt.
func TestSetRefPolicyInvalid(t *testing.T) {
	for name, edit := range map[string]func(e *margitv1.Entry, set *margitv1.SetRefPolicy){
		"no policies":        func(_ *margitv1.Entry, set *margitv1.SetRefPolicy) { set.Reset() },
		"no new policy":      func(_ *margitv1.Entry, set *margitv1.SetRefPolicy) { set.New = nil },
		"invalid new policy": func(_ *margitv1.Entry, set *margitv1.SetRefPolicy) { set.New.Rules[0].Ref = []byte("refs/heads/*") },
		"empty old policy":   func(_ *margitv1.Entry, set *margitv1.SetRefPolicy) { set.GetOld().Reset() },
		"invalid old policy": func(_ *margitv1.Entry, set *margitv1.SetRefPolicy) { slices.Reverse(set.GetOld().GetRules()) },
		"unknown field":      func(_ *margitv1.Entry, set *margitv1.SetRefPolicy) { set.ProtoReflect().SetUnknown(varintField(99)) },
		"unknown field in old": func(_ *margitv1.Entry, set *margitv1.SetRefPolicy) {
			set.GetOld().ProtoReflect().SetUnknown(varintField(99))
		},
		"unknown field in rule": func(_ *margitv1.Entry, set *margitv1.SetRefPolicy) {
			set.GetNew().GetRules()[1].ProtoReflect().SetUnknown(varintField(99))
		},
		"unknown field in check": func(_ *margitv1.Entry, set *margitv1.SetRefPolicy) {
			set.Old = checkedRules()
			set.GetOld().GetRules()[0].GetRequiredChecks()[0].ProtoReflect().SetUnknown(varintField(99))
		},
		"unknown field in old pin": func(_ *margitv1.Entry, set *margitv1.SetRefPolicy) {
			set.Old = pinnedRules()
			set.GetOld().GetRules()[0].GetRequiredSshSigners()[0].ProtoReflect().SetUnknown(varintField(99))
		},
		"unsigned pin in new": func(_ *margitv1.Entry, set *margitv1.SetRefPolicy) {
			set.New.Rules[0].RequiredSshSigners = pinnedRules().GetRules()[0].GetRequiredSshSigners()
		},
		"invalid check": func(_ *margitv1.Entry, set *margitv1.SetRefPolicy) {
			set.New.Rules[0].RequiredChecks = []*margitv1.RequiredCheck{{Context: "ci", Reporter: "ci"}}
		},
		"kept revision": func(_ *margitv1.Entry, set *margitv1.SetRefPolicy) { set.Old.Revision = nextRevision },
		"no hash":       func(e *margitv1.Entry, _ *margitv1.SetRefPolicy) { e.RefPolicySha384 = nil },
		"hash of the old policy": func(e *margitv1.Entry, _ *margitv1.SetRefPolicy) {
			e.RefPolicySha384 = unhex(t, threeRulesHash)
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := setPolicy(t)
			edit(e, e.GetSetRefPolicy())
			if b, err := wal.Encode(e, noSigner{t}); b != nil || !errors.Is(err, manifest.ErrRefPolicy) {
				t.Errorf("Encode = %x, %v, want ErrRefPolicy", b, err)
			}
			eb, err := proto.Marshal(e)
			if err != nil {
				t.Fatal(err)
			}
			if _, got, err := wal.Decode(signedBytes(t, eb)); got != nil || !errors.Is(err, wal.ErrCorrupt) || !errors.Is(err, manifest.ErrRefPolicy) {
				t.Errorf("Decode = %v, %v, want ErrCorrupt and ErrRefPolicy", got, err)
			}
		})
	}
}

// Encoding writes the entry's unknown fields too, so they can hold fields that
// Decode refuses or that replace the checked ones.
func TestEncodeUnknownEntryFields(t *testing.T) {
	invalid := bytesField(26, bytesField(2, bytesField(1, []byte("not a ULID"))))
	for name, tc := range map[string]struct {
		e       *margitv1.Entry
		unknown []byte
	}{
		"body with another wire type":        {setPolicy(t), varintField(26)},
		"body with another wire type, push":  {push(), varintField(26)},
		"invalid second body":                {setPolicy(t), invalid},
		"invalid body after a push":          {push(), invalid},
		"second hash":                        {setPolicy(t), bytesField(10, unhex(t, threeRulesHash))},
		"101 rules, which a push replaces":   {push(), slices.Concat(bytesField(26, bytesField(2, bytes.Repeat(bytesField(2, nil), 101))), bytesField(16, nil))},
		"not a field, so nothing can decode": {push(), []byte{0xff}},
	} {
		t.Run(name, func(t *testing.T) {
			tc.e.ProtoReflect().SetUnknown(tc.unknown)
			if b, err := wal.Encode(tc.e, noSigner{t}); b != nil || err == nil {
				t.Errorf("Encode = %x, %v, want an error", b, err)
			}
			eb, err := proto.Marshal(tc.e)
			if err != nil {
				t.Fatal(err)
			}
			if _, got, err := wal.Decode(signedBytes(t, eb)); got != nil || !errors.Is(err, wal.ErrCorrupt) {
				t.Errorf("Decode = %v, %v, want ErrCorrupt", got, err)
			}
		})
	}
}

// Decode accepts each of these entries, so only the check of the unknown fields
// keeps the writer from signing a value that nobody checked.
func TestEncodeKnownFieldAmongUnknown(t *testing.T) {
	valid := func(e *margitv1.Entry) []byte {
		b, err := proto.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	other := setPolicy(t)
	other.GetSetRefPolicy().Old = nil
	other.GetSetRefPolicy().New = threeRules()
	other.RefPolicySha384 = unhex(t, threeRulesHash)

	for name, tc := range map[string]struct {
		e       *margitv1.Entry
		in      func(e *margitv1.Entry) proto.Message
		unknown []byte
	}{
		// Decoders join two changes, unless another body stands between them.
		"other valid policy change":  {setPolicy(t), nil, slices.Concat(bytesField(16, nil), valid(other))},
		"push after a policy change": {setPolicy(t), nil, bytesField(16, nil)},
		"policy change after a push": {push(), nil, valid(other)},
		"second push":                {push(), nil, valid(&margitv1.Entry{Body: push().GetBody()})},
		"second seq":                 {push(), nil, varintField(1)},
		"seq with another wire type": {push(), nil, bytesField(1, nil)},
		"after an unknown field":     {push(), nil, slices.Concat(field(99), varintField(1))},
		"in a ref update": {push(), func(e *margitv1.Entry) proto.Message {
			return e.GetPush().GetUpdates()[0]
		}, bytesField(3, []byte("2222222222222222222222222222222222222222"))},
	} {
		t.Run(name, func(t *testing.T) {
			var m proto.Message = tc.e
			if tc.in != nil {
				m = tc.in(tc.e)
			}
			m.ProtoReflect().SetUnknown(tc.unknown)
			if _, _, err := wal.Decode(signedBytes(t, valid(tc.e))); err != nil {
				t.Fatalf("Decode = %v, want nil", err)
			}
			if b, err := wal.Encode(tc.e, noSigner{t}); b != nil || err == nil {
				t.Errorf("Encode = %x, %v, want an error", b, err)
			}
		})
	}
}

// A writer signs no malformed unknown field, at any depth.
func TestEncodeMalformedUnknown(t *testing.T) {
	for name, unknown := range map[string][]byte{
		"truncated":              {0x9a, 0x06, 0x05},
		"end of no group":        protowire.AppendTag(nil, 99, protowire.EndGroupType),
		"field number too large": varintField(protowire.MaxValidNumber + 1),
	} {
		for in, message := range map[string]func(e *margitv1.Entry) proto.Message{
			"entry":      func(e *margitv1.Entry) proto.Message { return e },
			"push":       func(e *margitv1.Entry) proto.Message { return e.GetPush() },
			"ref update": func(e *margitv1.Entry) proto.Message { return e.GetPush().GetUpdates()[0] },
		} {
			t.Run(name+"/"+in, func(t *testing.T) {
				e := push()
				message(e).ProtoReflect().SetUnknown(unknown)
				if b, err := wal.Encode(e, noSigner{t}); b != nil || err == nil {
					t.Errorf("Encode = %x, %v, want an error", b, err)
				}
			})
		}
	}
}

// Protobuf encodes a nil body as no body, so signing one would lose the change.
func TestEncodeNilSetRefPolicy(t *testing.T) {
	for name, body := range map[string]*margitv1.Entry_SetRefPolicy{
		"nil body":   nil,
		"nil change": {},
	} {
		t.Run(name, func(t *testing.T) {
			e := setPolicy(t)
			e.Body = body
			if b, err := wal.Encode(e, noSigner{t}); b != nil || !errors.Is(err, manifest.ErrRefPolicy) {
				t.Errorf("Encode = %x, %v, want ErrRefPolicy", b, err)
			}
		})
	}
}

// A field on the way to the rules with another wire type would be an unknown
// one, and the entry would read as one without a body or an old policy.
func TestSetRefPolicyWireType(t *testing.T) {
	eb, err := proto.Marshal(setPolicy(t))
	if err != nil {
		t.Fatal(err)
	}
	for name, extra := range map[string][]byte{
		"body":       varintField(26),
		"old policy": bytesField(26, varintField(1)),
		"new policy": bytesField(26, varintField(2)),
		"rules":      bytesField(26, bytesField(2, varintField(2))),
		"checks":     bytesField(26, bytesField(2, bytesField(2, varintField(3)))),
		"signers":    bytesField(26, bytesField(2, bytesField(2, varintField(4)))),
	} {
		if _, got, err := wal.Decode(signedBytes(t, slices.Concat(eb, extra))); got != nil || !errors.Is(err, wal.ErrCorrupt) {
			t.Errorf("%s: Decode = %v, %v, want ErrCorrupt", name, got, err)
		}
	}
}

// The rule limit applies to the stored bytes, before anything decodes them. A
// push follows in most cases and replaces the body, so the check of the decoded
// policy can't be what refuses them.
func TestSetRefPolicyRuleLimit(t *testing.T) {
	rules := func(n int) []byte { return bytes.Repeat(bytesField(2, nil), n) }
	set := func(policy protowire.Number, n int) []byte { return bytesField(26, bytesField(policy, rules(n))) }
	pushed, err := proto.Marshal(push())
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		entry   []byte
		refused bool
	}{
		"100 in each":          {slices.Concat(set(1, 100), set(2, 100), pushed), false},
		"101 in old":           {slices.Concat(set(1, 101), pushed), true},
		"101 in new":           {slices.Concat(set(2, 101), pushed), true},
		"101 in joined old":    {slices.Concat(bytesField(26, slices.Concat(bytesField(1, rules(60)), bytesField(1, rules(41)))), pushed), true},
		"101 in joined bodies": {slices.Concat(set(2, 60), set(2, 41), pushed), true},
	} {
		_, _, err := wal.Decode(signedBytes(t, tc.entry))
		if refused := errors.Is(err, wal.ErrCorrupt) && errors.Is(err, manifest.ErrRefPolicy); refused != tc.refused || (err != nil) != tc.refused {
			t.Errorf("%s: Decode = %v, want refused %t", name, err, tc.refused)
		}
	}

	// Decoding this many rules takes at least one allocation each.
	many := signedBytes(t, set(2, 100_000))
	if n := testing.AllocsPerRun(1, func() { _, _, err = wal.Decode(many) }); n > 1000 || !errors.Is(err, manifest.ErrRefPolicy) {
		t.Errorf("Decode of 100,000 rules = %v after %v allocations, want ErrRefPolicy after few", err, n)
	}
}

// The limit on required checks applies to the stored bytes too.
func TestSetRefPolicyCheckLimit(t *testing.T) { testStoredRuleLimit(t, 3) }

func TestSetRefPolicySignerLimit(t *testing.T) { testStoredRuleLimit(t, 4) }

func testStoredRuleLimit(t *testing.T, field protowire.Number) {
	t.Helper()
	set := func(policy protowire.Number, rules, count int) []byte {
		rule := bytesField(2, bytes.Repeat(bytesField(field, nil), count))
		return bytesField(26, bytesField(policy, bytes.Repeat(rule, rules)))
	}
	pushed, err := proto.Marshal(push())
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		entry   []byte
		refused bool
	}{
		"2,000 in each":          {slices.Concat(set(1, 100, 20), set(2, 100, 20), pushed), false},
		"2,001 in old":           {slices.Concat(set(1, 1, 2001), pushed), true},
		"2,001 in new":           {slices.Concat(set(2, 3, 667), pushed), true},
		"2,001 in joined bodies": {slices.Concat(set(2, 1, 1000), set(2, 1, 1001), pushed), true},
	} {
		_, _, err := wal.Decode(signedBytes(t, tc.entry))
		if refused := errors.Is(err, wal.ErrCorrupt) && errors.Is(err, manifest.ErrRefPolicy); refused != tc.refused || (err != nil) != tc.refused {
			t.Errorf("%s: Decode = %v, want refused %t", name, err, tc.refused)
		}
	}

	// These fit within the size limit, and decoding them takes an allocation each.
	many := signedBytes(t, set(2, 1, 30_000))
	if n := testing.AllocsPerRun(1, func() { _, _, err = wal.Decode(many) }); n > 1000 || !errors.Is(err, manifest.ErrRefPolicy) {
		t.Errorf("Decode of 30,000 repeated fields = %v after %v allocations, want ErrRefPolicy after few", err, n)
	}
}

// The size limit applies to the stored bytes too. Unknown field 98 makes up the
// size, and a push replaces the body, so only the stored bytes can refuse it.
func TestSetRefPolicyStoredSize(t *testing.T) {
	const limit = 61440
	set := func(policy protowire.Number, size int) []byte {
		b := bytesField(98, make([]byte, size-5)) // A tag of 2 bytes and a length of 3.
		if len(b) != size {
			t.Fatalf("policy of %d bytes, want %d", len(b), size)
		}
		return bytesField(26, bytesField(policy, b))
	}
	pushed, err := proto.Marshal(push())
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		entry   []byte
		refused bool
	}{
		"limit in each":         {slices.Concat(set(1, limit), set(2, limit), pushed), false},
		"over in old":           {slices.Concat(set(1, limit+1), pushed), true},
		"over in new":           {slices.Concat(set(2, limit+1), pushed), true},
		"limit in joined new":   {slices.Concat(set(2, limit/2), set(2, limit/2), pushed), false},
		"over in joined new":    {slices.Concat(set(2, limit/2), set(2, limit/2+1), pushed), true},
		"over in joined old":    {slices.Concat(set(1, limit/2), set(1, limit/2+1), pushed), true},
		"over in one long name": {slices.Concat(bytesField(26, bytesField(2, bytesField(2, bytesField(1, make([]byte, limit))))), pushed), true},
	} {
		_, _, err := wal.Decode(signedBytes(t, tc.entry))
		if refused := errors.Is(err, wal.ErrCorrupt) && errors.Is(err, manifest.ErrRefPolicy); refused != tc.refused || (err != nil) != tc.refused {
			t.Errorf("%s: Decode = %v, want refused %t", name, err, tc.refused)
		}
	}
}

// The limit on the rules as JSON applies to both policies, to the byte.
func TestSetRefPolicyJSONSize(t *testing.T) {
	const limit = 61440

	// A quote takes two bytes in ref, and base64 takes 4 bytes for every 3.
	sized := func(quotes, letters, size int) []*margitv1.RefPolicyRule {
		ref := "refs/heads/" + strings.Repeat(`"`, quotes) + strings.Repeat("a", letters)
		if n := len(`[{"ref":"","ref_raw":"","required_approvals":100}]`) + len(ref) + quotes + (len(ref)+2)/3*4; n != size {
			t.Fatalf("rules take %d bytes as JSON, want %d", n, size)
		}
		return []*margitv1.RefPolicyRule{{Ref: []byte(ref), RequiredApprovals: 100}}
	}
	largest, over := sized(0, 26299, limit), sized(1, 26298, limit+1)

	e := setPolicy(t)
	e.GetSetRefPolicy().Old.Rules, e.GetSetRefPolicy().New.Rules = largest, largest
	var err error
	if e.RefPolicySha384, err = wal.RefPolicyHash(e.GetSetRefPolicy().GetNew()); err != nil {
		t.Fatal(err)
	}
	b, err := wal.Encode(e, signingtest.Signer())
	if err != nil {
		t.Fatal(err)
	}
	if _, got, err := wal.Decode(b); err != nil || !proto.Equal(got, e) {
		t.Errorf("largest policies: Decode = %v", err)
	}

	// The hash no longer matches a changed new policy, which is ErrRefPolicy too,
	// so the message has to show that the size is what refuses it.
	const tooLarge = "rules are over 61440 bytes as JSON"
	for name, edit := range map[string]func(set *margitv1.SetRefPolicy){
		"old": func(set *margitv1.SetRefPolicy) { set.Old.Rules = over },
		"new": func(set *margitv1.SetRefPolicy) { set.New.Rules = over },
	} {
		bad := proto.CloneOf(e)
		edit(bad.GetSetRefPolicy())
		if b, err := wal.Encode(bad, noSigner{t}); b != nil || err == nil || !strings.Contains(err.Error(), tooLarge) {
			t.Errorf("one byte over in %s: Encode = %d bytes, %v, want %q", name, len(b), err, tooLarge)
		}
		eb, err := proto.Marshal(bad)
		if err != nil {
			t.Fatal(err)
		}
		if _, got, err := wal.Decode(signedBytes(t, eb)); got != nil || !errors.Is(err, wal.ErrCorrupt) || !strings.Contains(err.Error(), tooLarge) {
			t.Errorf("one byte over in %s: Decode = %v, want ErrCorrupt and %q", name, err, tooLarge)
		}
	}
}

// Every commit on a stored version 4 manifest keeps the version and the policy,
// also one without rules and also when the reply to the CAS is lost. A pod that
// starts afterwards accepts the result.
func TestWriterKeepsRefPolicy(t *testing.T) {
	const marker = "initial-01ARYZ6S41TSV4RRFFQ69G5FAV"
	noRules := threeRules()
	noRules.Rules = nil
	none := wal.Review{Introduced: func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]wal.IntroducedCommit, error) {
		return nil, nil
	}}
	commits := map[string]func(ctx context.Context, w *wal.Writer, snap manifest.Snapshot) (manifest.Snapshot, error){
		"push": func(ctx context.Context, w *wal.Writer, snap manifest.Snapshot) (manifest.Snapshot, error) {
			return w.PushReview(ctx, wal.Actor{}, repo, snap, move(oidA, oidB), nil, nil, none)
		},
		"visibility": func(ctx context.Context, w *wal.Writer, snap manifest.Snapshot) (manifest.Snapshot, error) {
			return w.SetVisibility(ctx, wal.Actor{}, repo, snap, margitv1.Visibility_VISIBILITY_PUBLIC)
		},
		"default branch": func(ctx context.Context, w *wal.Writer, snap manifest.Snapshot) (manifest.Snapshot, error) {
			return w.SetDefaultBranch(ctx, wal.Actor{}, repo, snap, []byte("refs/heads/dev"))
		},
	}
	for rules, p := range map[string]*margitv1.RefPolicy{"rules": threeRules(), "no rules": noRules} {
		for with, review := range map[string]bool{"without review": false, "with review": true} {
			for name, commit := range commits {
				for reply, lost := range map[string]bool{"reply": false, "lost reply": true} {
					t.Run(rules+"/"+with+"/"+name+"/"+reply, func(t *testing.T) {
						s := fake.New(nil)
						setupDev(t, s)
						if review {
							waltest.EnableReview(t, s, signingtest.Signer(), repo, marker)
						}
						snap := waltest.SetRefPolicy(t, s, signingtest.Signer(), repo, p)
						if lost {
							s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(repo), Times: 1, Fault: fake.FailAfter(objectstore.ErrUnknownOutcome)})
						}
						w := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).WithReviewMarkers(map[string]string{repo: marker})
						want, err := commit(t.Context(), w, snap)
						if err != nil {
							t.Fatal(err)
						}
						got, err := guard(t, s).Read(t.Context(), repo)
						if err != nil {
							t.Fatal(err)
						}
						m := got.Manifest
						if got.Version != want.Version || m.GetSeq() != snap.Manifest.GetSeq()+1 {
							t.Errorf("stored manifest %v, want the returned %v", m, want.Manifest)
						}
						if m.GetSchemaVersion() != manifest.RefPolicySchemaVersion || !proto.Equal(m.GetRefPolicy(), p) {
							t.Errorf("version %d with policy %v, want 4 with %v", m.GetSchemaVersion(), m.GetRefPolicy(), p)
						}
						if (m.GetReview() != nil) != review || review && m.GetReview().GetThroughSeq() != m.GetSeq() {
							t.Errorf("review state %v at seq %d, want a complete index: %t", m.GetReview(), m.GetSeq(), review)
						}
					})
				}
			}
		}
	}
}
