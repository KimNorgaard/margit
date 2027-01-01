package client

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

func TestNormalizeRefPolicy(t *testing.T) {
	check := func(context string) storageapiv1.RequiredCheck {
		return storageapiv1.RequiredCheck{Context: context, Reporter: "serviceaccount:ci"}
	}
	rule := func(ref string, checks ...storageapiv1.RequiredCheck) storageapiv1.RefPolicyRule {
		r := storageapiv1.RefPolicyRule{RefRaw: []byte(ref), RequiredApprovals: new(uint64(1))}
		if checks != nil {
			r.RequiredChecks = &checks
		}
		return r
	}
	in := storageapiv1.RefPolicy{Revision: new(""), Rules: []storageapiv1.RefPolicyRule{
		rule("refs/heads/main", check("test"), check("build")), rule("refs/heads/dev"),
	}}
	got, err := NormalizeRefPolicy(in)
	if err != nil {
		t.Fatal(err)
	}
	first, second := rule("refs/heads/dev"), rule("refs/heads/main", check("build"), check("test"))
	first.Ref, second.Ref = new("refs/heads/dev"), new("refs/heads/main")
	want := &storageapiv1.RefPolicy{Revision: new(""), Rules: []storageapiv1.RefPolicyRule{first, second}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if in.Rules[0].Ref != nil || (*in.Rules[0].RequiredChecks)[0].Context != "test" {
		t.Error("changed its argument")
	}

	// The names fit in 60 KiB, but the rules as JSON don't.
	large := storageapiv1.RefPolicy{Revision: new("")}
	for i := range maxPolicyRules {
		large.Rules = append(large.Rules, rule(fmt.Sprintf("refs/heads/%03d%s", i, strings.Repeat("a", 400))))
	}
	for name, tc := range map[string]struct {
		policy storageapiv1.RefPolicy
		want   string
	}{
		"no revision": {storageapiv1.RefPolicy{Rules: []storageapiv1.RefPolicyRule{}}, "revision and rules are required"},
		"too large":   {large, "rules are over"},
	} {
		got, err := NormalizeRefPolicy(tc.policy)
		if got != nil || !errors.Is(err, ErrRefPolicyRequest) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, %v", name, got, err)
		}
	}
}
