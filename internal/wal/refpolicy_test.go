package wal_test

import (
	"bytes"
	"encoding/hex"
	"errors"
	"slices"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/wal"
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

func TestRefPolicyHashInvalid(t *testing.T) {
	unknown := protowire.AppendVarint(protowire.AppendTag(nil, 99, protowire.VarintType), 1)
	inPolicy, inRule, unsorted := threeRules(), threeRules(), threeRules()
	inPolicy.ProtoReflect().SetUnknown(unknown)
	inRule.GetRules()[2].ProtoReflect().SetUnknown(unknown)
	slices.Reverse(unsorted.GetRules())
	large := threeRules()
	large.Rules[0].Ref = append(large.GetRules()[0].GetRef(), bytes.Repeat([]byte("a"), 60<<10)...)
	for name, p := range map[string]*margitv1.RefPolicy{
		"nil":                   nil,
		"empty message":         {},
		"unknown field":         inPolicy,
		"unknown field in rule": inRule,
		"unsorted":              unsorted,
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
		seen := map[string]bool{}
		for _, r := range p.GetRules() {
			ref := string(r.GetRef())
			if seen[ref] || r.GetRequiredApprovals() > 100 || !bytes.HasPrefix(r.GetRef(), []byte("refs/heads/")) {
				t.Fatalf("accepted rule %v of %v", r, p)
			}
			seen[ref] = true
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
