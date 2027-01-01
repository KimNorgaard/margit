package webui

import (
	"bytes"
	"encoding/json/v2"
	"slices"
	"strings"
	"testing"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// showProtection returns the page of the policy in body, as storage would send it.
func showProtection(t *testing.T, body string) string {
	t.Helper()
	var p storageapiv1.RefPolicy
	if err := json.Unmarshal([]byte(body), &p); err != nil {
		t.Fatal(err)
	}
	v := &view{Template: "protection", Org: "acme", Repo: "app"}
	v.setProtection(&p)
	var b bytes.Buffer
	if err := templates.ExecuteTemplate(&b, v.Template, v); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestProtectionRules(t *testing.T) {
	const (
		never   = "has ever been set"
		cleared = "The stored policy has no rules"
		create  = "so is a push that creates the branch"
		merge   = "Only a merge that meets these requirements"
		signed  = "A fast-forward push or merge is allowed only if every new commit has a signature"
		both    = "Every new commit also needs a signature"

		branch = `"ref_raw":"cmVmcy9oZWFkcy9tYWlu"`
		pins   = `"required_ssh_signers":[{"account_id":"01JACCOUNT","fingerprint":"SHA256:abc"}]`
	)
	for name, tt := range map[string]struct {
		body   string
		states []string // Every other state must be missing.
		want   []string
	}{
		"never set": {`{"revision":"","rules":[]}`, []string{never}, nil},
		"cleared":   {`{"revision":"01JREV","rules":[]}`, []string{cleared}, []string{"01JREV"}},
		"no requirements": {
			`{"revision":"01JREV","rules":[{` + branch + `,"required_approvals":0}]}`,
			[]string{create},
			[]string{"refs/heads/main", "<dd>0</dd>", "01JREV"},
		},
		"approvals": {
			`{"revision":"01JREV","rules":[{` + branch + `,"required_approvals":2}]}`,
			[]string{merge},
			[]string{"<dd>2</dd>"},
		},
		"checks": {
			`{"revision":"01JREV","rules":[{` + branch + `,"required_approvals":0,"required_checks":[{"context":"ci/test","reporter":"serviceaccount:ci"},{"context":"lint","reporter":"serviceaccount:lint"}]}]}`,
			[]string{merge},
			[]string{"ci/test", "serviceaccount:ci<", "lint<", "serviceaccount:lint<"},
		},
		"signers": {
			`{"revision":"01JREV","ssh_signers_version":1,"rules":[{` + branch + `,"required_approvals":0,` + pins + `}]}`,
			[]string{signed},
			[]string{"SHA256:abc", "01JACCOUNT"},
		},
		"signers and approvals": {
			`{"revision":"01JREV","ssh_signers_version":1,"rules":[{` + branch + `,"required_approvals":1,` + pins + `}]}`,
			[]string{merge, both},
			[]string{"SHA256:abc"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			page := showProtection(t, tt.body)
			for _, s := range tt.want {
				if !strings.Contains(page, s) {
					t.Errorf("no %q in:\n%s", s, page)
				}
			}
			for _, s := range []string{never, cleared, create, merge, signed, both} {
				if want := slices.Contains(tt.states, s); strings.Contains(page, s) != want {
					t.Errorf("%q shown is %t, want %t, in:\n%s", s, !want, want, page)
				}
			}
		})
	}
}

func TestExactText(t *testing.T) {
	for in, want := range map[string]exactText{
		"refs/heads/main":     {"refs/heads/main", ""},
		"refs/heads/\xff":     {"refs/heads/\uFFFD", `"refs/heads/\xff"`},
		"refs/heads/\uFFFD":   {"refs/heads/\uFFFD", ""},
		"refs/heads/a\u202Eb": {"refs/heads/a\uFFFDb", `"refs/heads/a\u202eb"`},
		"refs/heads/a\u200Bb": {"refs/heads/a\u200Bb", `"refs/heads/a\u200bb"`},
		"unit tests":          {"unit tests", ""},
		"unit  tests":         {"unit  tests", `"unit  tests"`},
		"tests ":              {"tests ", `"tests "`},
	} {
		if got := new(view).exact(in); got != want {
			t.Errorf("%q: %+v, want %+v", in, got, want)
		}
	}
}
