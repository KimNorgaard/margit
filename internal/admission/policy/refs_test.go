package policy_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/manifest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// refPolicy lets refs/heads/open move by fast-forward pushes. The other two
// branches move only through a merge, refs/heads/checked with a successful check
// and no approval, and refs/heads/reviewed with one approval.
func refPolicy() *margitv1.RefPolicy {
	return &margitv1.RefPolicy{Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV", Rules: []*margitv1.RefPolicyRule{
		{Ref: []byte("refs/heads/checked"), RequiredChecks: []*margitv1.RequiredCheck{{Context: "ci/build", Reporter: "serviceaccount:ci"}}},
		{Ref: []byte("refs/heads/open")},
		{Ref: []byte("refs/heads/reviewed"), RequiredApprovals: 1},
	}}
}

// ancestry calls only "old" an ancestor of "new".
func ancestry(_ context.Context, old, next string) (bool, error) {
	return old == "old" && next == "new", nil
}

func ref(old, next, name string) *margitv1.RefUpdate {
	return &margitv1.RefUpdate{Ref: []byte(name), OldOid: old, NewOid: next}
}

// Each push row of the rules table in docs/adr/0093-ref-policy.md, and the rule
// for branches with required checks in docs/adr/0098-required-status-checks.md.
func TestCheckRefs(t *testing.T) {
	for name, tc := range map[string]struct {
		updates []*margitv1.RefUpdate
		want    string // Part of the denial, or empty if the push is allowed.
	}{
		"0 approvals, fast-forward":        {[]*margitv1.RefUpdate{ref("old", "new", "refs/heads/open")}, ""},
		"0 approvals, create":              {[]*margitv1.RefUpdate{ref("", "new", "refs/heads/open")}, ""},
		"0 approvals, not a fast-forward":  {[]*margitv1.RefUpdate{ref("new", "old", "refs/heads/open")}, `"refs/heads/open" accepts only a fast-forward`},
		"0 approvals, delete":              {[]*margitv1.RefUpdate{ref("old", "", "refs/heads/open")}, `"refs/heads/open" can't be deleted`},
		"0 approvals, delete when missing": {[]*margitv1.RefUpdate{ref("", "", "refs/heads/open")}, `"refs/heads/open" can't be deleted`},
		"1 approval, fast-forward":         {[]*margitv1.RefUpdate{ref("old", "new", "refs/heads/reviewed")}, `"refs/heads/reviewed" moves only through a merge`},
		"1 approval, create":               {[]*margitv1.RefUpdate{ref("", "new", "refs/heads/reviewed")}, "only through a merge"},
		"1 approval, not a fast-forward":   {[]*margitv1.RefUpdate{ref("new", "old", "refs/heads/reviewed")}, "only through a merge"},
		"1 approval, delete":               {[]*margitv1.RefUpdate{ref("old", "", "refs/heads/reviewed")}, "only through a merge"},
		"1 approval, delete when missing":  {[]*margitv1.RefUpdate{ref("", "", "refs/heads/reviewed")}, "only through a merge"},
		"check, fast-forward":              {[]*margitv1.RefUpdate{ref("old", "new", "refs/heads/checked")}, `"refs/heads/checked" moves only through a merge`},
		"check, create":                    {[]*margitv1.RefUpdate{ref("", "new", "refs/heads/checked")}, `"refs/heads/checked" moves only through a merge`},
		"check, not a fast-forward":        {[]*margitv1.RefUpdate{ref("new", "old", "refs/heads/checked")}, `"refs/heads/checked" moves only through a merge`},
		"check, delete":                    {[]*margitv1.RefUpdate{ref("old", "", "refs/heads/checked")}, `"refs/heads/checked" moves only through a merge`},
		"check, delete when missing":       {[]*margitv1.RefUpdate{ref("", "", "refs/heads/checked")}, `"refs/heads/checked" moves only through a merge`},
		"check, refused after allowed":     {[]*margitv1.RefUpdate{ref("old", "new", "refs/heads/open"), ref("old", "new", "refs/heads/checked")}, `"refs/heads/checked" moves only through a merge`},
		"check, refused before allowed":    {[]*margitv1.RefUpdate{ref("", "new", "refs/heads/checked"), ref("old", "new", "refs/heads/open")}, `"refs/heads/checked" moves only through a merge`},
		"check, refused after no rule":     {[]*margitv1.RefUpdate{ref("new", "old", "refs/heads/other"), ref("", "new", "refs/heads/checked")}, `"refs/heads/checked" moves only through a merge`},
		"no rule, not a fast-forward":      {[]*margitv1.RefUpdate{ref("new", "old", "refs/heads/other")}, ""},
		"no rule, delete":                  {[]*margitv1.RefUpdate{ref("old", "", "refs/heads/other")}, ""},
		"names match exactly":              {[]*margitv1.RefUpdate{ref("old", "", "refs/heads/Open"), ref("old", "", "refs/heads/open/x"), ref("old", "", "refs/tags/open")}, ""},
		"refused after allowed":            {[]*margitv1.RefUpdate{ref("old", "new", "refs/heads/open"), ref("old", "new", "refs/heads/reviewed")}, "only through a merge"},
		"refused after a create":           {[]*margitv1.RefUpdate{ref("", "new", "refs/heads/open"), ref("old", "", "refs/heads/reviewed")}, "only through a merge"},
		"refused before allowed":           {[]*margitv1.RefUpdate{ref("old", "new", "refs/heads/reviewed"), ref("old", "new", "refs/heads/open")}, "only through a merge"},
		"refused after one without a rule": {[]*margitv1.RefUpdate{ref("new", "old", "refs/heads/other"), ref("new", "old", "refs/heads/open")}, "only a fast-forward"},
	} {
		err := policy.RefChecker{}.CheckRefs(t.Context(), refPolicy(), tc.updates, ancestry)
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: CheckRefs = %v, want nil", name, err)
			}
			continue
		}
		if !errors.Is(err, admission.ErrDenied) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: CheckRefs = %v, want ErrDenied with %q", name, err, tc.want)
		}
	}
}

func TestCheckRefsNoRules(t *testing.T) {
	emptied := refPolicy()
	emptied.Rules = nil
	for name, p := range map[string]*margitv1.RefPolicy{"no policy": nil, "emptied policy": emptied} {
		if err := (policy.RefChecker{}).CheckRefs(t.Context(), p, []*margitv1.RefUpdate{ref("old", "", "refs/heads/open")}, ancestry); err != nil {
			t.Errorf("%s: CheckRefs = %v, want nil", name, err)
		}
	}
}

// An unknown ancestry refuses the push without a denial, whatever the answer
// that comes with the error.
func TestCheckRefsNoAncestry(t *testing.T) {
	boom := errors.New("git broke")
	for _, answer := range []bool{false, true} {
		err := policy.RefChecker{}.CheckRefs(t.Context(), refPolicy(), []*margitv1.RefUpdate{ref("old", "new", "refs/heads/open")},
			func(context.Context, string, string) (bool, error) { return answer, boom })
		if !errors.Is(err, boom) || errors.Is(err, admission.ErrDenied) {
			t.Errorf("answer %t: CheckRefs = %v, want only %v", answer, err, boom)
		}
	}
}

// An invalid policy refuses every push, also one to a branch without a rule.
func TestCheckRefsInvalidPolicy(t *testing.T) {
	unknown := []byte{0x20, 1} // Field 4, which a later release can define.
	for name, edit := range map[string]func(p *margitv1.RefPolicy){
		"empty":                   func(p *margitv1.RefPolicy) { p.Reset() },
		"invalid rule":            func(p *margitv1.RefPolicy) { p.Rules[1].Ref = []byte("refs/heads/*") },
		"unknown field":           func(p *margitv1.RefPolicy) { p.ProtoReflect().SetUnknown(unknown) },
		"unknown field in a rule": func(p *margitv1.RefPolicy) { p.GetRules()[0].ProtoReflect().SetUnknown(unknown) },
	} {
		p := refPolicy()
		edit(p)
		err := policy.RefChecker{}.CheckRefs(t.Context(), p, []*margitv1.RefUpdate{ref("old", "new", "refs/heads/other")}, ancestry)
		if !errors.Is(err, manifest.ErrRefPolicy) || errors.Is(err, admission.ErrDenied) {
			t.Errorf("%s: CheckRefs = %v, want only ErrRefPolicy", name, err)
		}
	}
}
