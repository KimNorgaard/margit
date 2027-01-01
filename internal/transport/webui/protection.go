package webui

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// errPinnedPolicy means that the repository is public but its policy has SSH signer
// pins, which storage shows only to signed-in callers.
var errPinnedPolicy = errors.New("webui: the ref policy needs sign-in")

// branchProtection shows the whole ref policy of a repository. See
// docs/adr/0093-ref-policy.md and docs/adr/0134-required-ssh-signatures.md.
func (h *handler) branchProtection(ctx context.Context, r *http.Request) (*view, error) {
	org, repo := r.PathValue("org"), r.PathValue("repo")
	policy, err := h.client.GetRefPolicy(ctx, org, repo)
	if !h.signedIn && statusCode(err) == http.StatusUnauthorized {
		// Storage answers the same for a repository that the visitor can't read.
		if _, err := h.client.GetRepo(ctx, org, repo); err != nil {
			return nil, err
		}
		return nil, errPinnedPolicy
	}
	if err != nil {
		return nil, err
	}
	v := &view{Template: "protection", Title: "Branch protection · " + org + "/" + repo, Org: org, Repo: repo}
	v.setProtection(policy)
	return v, nil
}

// protection is a repository's whole ref policy. Revision is empty if no policy was ever
// set, and a policy without rules still has one.
type protection struct {
	Revision string
	Rules    []protectionRule
}

// protectionRule is the rule of one branch. MergeOnly is set if it refuses every push.
type protectionRule struct {
	Ref       exactText
	Approvals uint64
	Checks    []protectionCheck
	Signers   []protectionSigner
	MergeOnly bool
}

type protectionCheck struct{ Context, Reporter exactText }

type protectionSigner struct{ Account, Fingerprint exactText }

// exactText is a value that storage compares byte for byte. Quoted is the value as a Go
// string, and is empty when Text shows it exactly.
type exactText struct{ Text, Quoted string }

func (v *view) exact(s string) exactText {
	quoted := quotedRef(s)
	// Spaces at either end or in a row are easy to miss.
	if quoted == "" && s != strings.Join(strings.Fields(s), " ") {
		quoted = strconv.Quote(s)
	}
	return exactText{Text: v.plain(display(s)), Quoted: quoted}
}

// setProtection adds p to the page. GetRefPolicy refuses an incomplete policy, so none is
// shown as weaker than it is.
func (v *view) setProtection(p *storageapiv1.RefPolicy) {
	page := &protection{Revision: *p.Revision, Rules: make([]protectionRule, 0, len(p.Rules))}
	for _, r := range p.Rules {
		rule := protectionRule{Ref: v.exact(string(r.RefRaw)), Approvals: *r.RequiredApprovals}
		if r.RequiredChecks != nil {
			for _, c := range *r.RequiredChecks {
				rule.Checks = append(rule.Checks, protectionCheck{v.exact(c.Context), v.exact(c.Reporter)})
			}
		}
		if r.RequiredSshSigners != nil {
			for _, s := range *r.RequiredSshSigners {
				rule.Signers = append(rule.Signers, protectionSigner{v.exact(s.AccountId), v.exact(s.Fingerprint)})
			}
		}
		rule.MergeOnly = rule.Approvals > 0 || len(rule.Checks) > 0
		page.Rules = append(page.Rules, rule)
	}
	v.Protection = page
}
