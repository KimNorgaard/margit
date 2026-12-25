package manifest

import (
	"testing"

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
