package manifest_test

import (
	"errors"
	"fmt"
	"math"
	"runtime"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func policy(rules ...*margitv1.RefPolicyRule) *margitv1.RefPolicy {
	return &margitv1.RefPolicy{Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV", Rules: rules}
}

func rule(ref string, approvals uint64) *margitv1.RefPolicyRule {
	return &margitv1.RefPolicyRule{Ref: []byte(ref), RequiredApprovals: approvals}
}

// rules returns n valid rules in order.
func rules(n int) []*margitv1.RefPolicyRule {
	out := make([]*margitv1.RefPolicyRule, n)
	for i := range out {
		out[i] = rule(fmt.Sprintf("refs/heads/b%03d", i), 1)
	}
	return out
}

func TestCheckRefPolicy(t *testing.T) {
	for name, p := range map[string]*margitv1.RefPolicy{
		"no rules":            policy(),
		"approval bounds":     policy(rule("refs/heads/a", 0), rule("refs/heads/b", 1), rule("refs/heads/c", 100)),
		"100 rules":           policy(rules(100)...),
		"not UTF-8":           policy(rule("refs/heads/\xe9", 1)),
		"byte order":          policy(rule("refs/heads/a-1", 1), rule("refs/heads/a/b", 1)),
		"differ only in case": policy(rule("refs/heads/Main", 1), rule("refs/heads/main", 1)),

		// The branches can't exist together, but the policy names them only.
		"branch under a branch": policy(rule("refs/heads/a", 1), rule("refs/heads/a/b", 1)),

		// git refuses these as arguments of git branch, but a push can create them.
		"leading dash": policy(rule("refs/heads/-x", 1)),
		"HEAD":         policy(rule("refs/heads/HEAD", 1)),
	} {
		if err := manifest.CheckRefPolicy(p); err != nil {
			t.Errorf("%s: CheckRefPolicy = %v, want nil", name, err)
		}
	}
}

func TestCheckRefPolicyInvalid(t *testing.T) {
	const (
		badRef       = "rule 0: ref isn't a valid name under refs/heads/"
		badApprovals = "rule 0: required_approvals isn't 0 to 100"
		badOrder     = "rule 1: ref isn't after the one before it"
		badRevision  = "revision isn't a ULID"
	)
	revision := func(s string) *margitv1.RefPolicy {
		p := policy(rule("refs/heads/main", 1))
		p.Revision = s
		return p
	}
	unknown := policy(rule("refs/heads/main", 1))
	unknown.ProtoReflect().SetUnknown(unknownField())
	unknownInRule := policy(rule("refs/heads/a", 1), rule("refs/heads/b", 1))
	unknownInRule.GetRules()[1].ProtoReflect().SetUnknown(unknownField())

	for name, tc := range map[string]struct {
		p    *margitv1.RefPolicy
		want string
	}{
		"nil":                    {nil, "missing"},
		"empty message":          {&margitv1.RefPolicy{}, badRevision},
		"lowercase revision":     {revision("01aryz6s41tsv4rrffq69g5fav"), badRevision},
		"longer revision":        {revision("01ARYZ6S41TSV4RRFFQ69G5FAV0"), badRevision},
		"revision over 128 bits": {revision("81ARYZ6S41TSV4RRFFQ69G5FAV"), badRevision},
		"unknown field":          {unknown, "unknown field"},
		"unknown field in rule":  {unknownInRule, "rule 1: unknown field"},
		"101 rules":              {policy(rules(101)...), "more than 100 rules"},
		"nil rule":               {policy(nil), badRef},
		"101 approvals":          {policy(rule("refs/heads/a", 101)), badApprovals},
		"2^32 approvals":         {policy(rule("refs/heads/a", 1<<32)), badApprovals},
		"most approvals":         {policy(rule("refs/heads/a", math.MaxUint64)), badApprovals},
		"duplicate":              {policy(rule("refs/heads/a", 0), rule("refs/heads/a", 1)), badOrder},
		"unsorted":               {policy(rule("refs/heads/b", 1), rule("refs/heads/a", 1)), badOrder},
		"invalid after valid":    {policy(rule("refs/heads/a", 1), rule("refs/heads/b*", 1)), "rule 1: ref isn't a valid name under refs/heads/"},
	} {
		checkRefPolicyRefused(t, name, tc.p, tc.want)
	}

	for _, ref := range []string{
		"", "main", "HEAD", "refs/heads", "refs/heads/", "refs/headsx/a", "refs/tags/v1", "Refs/heads/a", " refs/heads/a",
		"refs/heads/*", "refs/heads/a?", "refs/heads/[a]", "refs/heads/a..b", "refs/heads/a.lock", "refs/heads/.a", "refs/heads/a.",
		"refs/heads//a", "refs/heads/a/", "refs/heads/a@{1}", "refs/heads/a b", "refs/heads/a\\b", "refs/heads/a\n", "refs/heads/a\x00", "refs/heads/a\x7f",
	} {
		checkRefPolicyRefused(t, fmt.Sprintf("%q", ref), policy(rule(ref, 1)), badRef)
	}
}

// The size counts as docs/spec/04-formats.md, section 3.6, defines it.
func TestCheckRefPolicySize(t *testing.T) {
	const limit = 61440

	// A quote takes two bytes in ref, and base64 takes 4 bytes for every 3.
	sized := func(quotes, letters int) (p *margitv1.RefPolicy, size int) {
		ref := "refs/heads/" + strings.Repeat(`"`, quotes) + strings.Repeat("a", letters)
		size = len(`[{"ref":"","ref_raw":"","required_approvals":100}]`) + len(ref) + quotes + (len(ref)+2)/3*4
		return policy(rule(ref, 100)), size
	}

	p, size := sized(0, 26299)
	if size != limit {
		t.Fatalf("largest policy has %d bytes, want %d", size, limit)
	}
	if err := manifest.CheckRefPolicy(p); err != nil {
		t.Errorf("%d bytes: CheckRefPolicy = %v, want nil", size, err)
	}

	p, size = sized(1, 26298)
	if size != limit+1 {
		t.Fatalf("smallest refused policy has %d bytes, want %d", size, limit+1)
	}
	checkRefPolicyRefused(t, "one byte over", p, "rules are over 61440 bytes as JSON")

	// Each rule fits alone.
	many := rules(100)
	for _, r := range many {
		r.Ref = append(r.GetRef(), strings.Repeat("a", 300)...)
	}
	checkRefPolicyRefused(t, "100 long rules", policy(many...), "rules are over 61440 bytes as JSON")

	// The names are bounded as they are added up, before the next rule is read.
	p = policy(rule("refs/heads/"+strings.Repeat("a", limit), 1), rule("invalid", 1))
	checkRefPolicyRefused(t, "invalid after oversized", p, "rules are over 61440 bytes as JSON")
}

// An oversized policy must be refused before its names are copied or encoded.
func TestCheckRefPolicySizeAllocation(t *testing.T) {
	long := strings.Repeat("a", 50<<10)
	many := rules(100)
	for _, r := range many {
		r.Ref = append(r.GetRef(), long...)
	}

	// The lengths add up to more than a 32-bit int holds.
	shared := []byte("refs/heads/" + strings.Repeat("a", 22<<20))
	prefixes := rules(100)
	for i, r := range prefixes {
		r.Ref = shared[:len(shared)-len(prefixes)+i]
	}

	for name, p := range map[string]*margitv1.RefPolicy{
		"one long name":   policy(rule("refs/heads/"+strings.Repeat("a", 8<<20), 1)),
		"many long names": policy(many...),
		"shared prefixes": policy(prefixes...),
	} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		err := manifest.CheckRefPolicy(p)
		runtime.ReadMemStats(&after)
		if !errors.Is(err, manifest.ErrRefPolicy) || !strings.HasSuffix(err.Error(), ": rules are over 61440 bytes as JSON") {
			t.Errorf("%s: CheckRefPolicy = %v, want ErrRefPolicy for the size", name, err)
		}
		if got := after.TotalAlloc - before.TotalAlloc; got > 1<<20 {
			t.Errorf("%s: CheckRefPolicy allocated %d bytes, want at most 1 MiB", name, got)
		}
	}
}

func checkRefPolicyRefused(t *testing.T, name string, p *margitv1.RefPolicy, want string) {
	t.Helper()
	err := manifest.CheckRefPolicy(p)
	if !errors.Is(err, manifest.ErrRefPolicy) || !strings.HasSuffix(err.Error(), ": "+want) {
		t.Errorf("%s: CheckRefPolicy = %v, want ErrRefPolicy with %q", name, err, want)
	}
}

// A stored value must never decode as a weaker rule.
func TestCheckRefPolicyStored(t *testing.T) {
	ref := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), []byte("refs/heads/main"))
	for name, field := range map[string][]byte{
		// The low 32 bits are 0.
		"2^32 approvals": protowire.AppendVarint(protowire.AppendTag(nil, 2, protowire.VarintType), 1<<32),

		// A field with the wrong wire type decodes as an unknown one.
		"approvals as bytes": protowire.AppendBytes(protowire.AppendTag(nil, 2, protowire.BytesType), []byte{1}),
		"later field":        protowire.AppendVarint(protowire.AppendTag(nil, 3, protowire.VarintType), 1),
	} {
		b, err := proto.Marshal(policy())
		if err != nil {
			t.Fatal(err)
		}
		b = protowire.AppendBytes(protowire.AppendTag(b, 2, protowire.BytesType), append(ref[:len(ref):len(ref)], field...))
		p := &margitv1.RefPolicy{}
		if err := proto.Unmarshal(b, p); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := manifest.CheckRefPolicy(p); !errors.Is(err, manifest.ErrRefPolicy) {
			t.Errorf("%s: CheckRefPolicy = %v, want ErrRefPolicy", name, err)
		}
	}
}
