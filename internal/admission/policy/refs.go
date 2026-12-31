package policy

import (
	"bytes"
	"context"
	"fmt"
	"slices"

	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/manifest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// RefChecker is the admission.RefChecker that main wires in.
type RefChecker struct {
	Signers *SignerChecker
}

// CheckRefs refuses the whole push if a rule of p refuses one of updates, or if
// p is invalid. It takes no principal, because no role bypasses a rule.
func (checker RefChecker) CheckRefs(ctx context.Context, p *margitv1.RefPolicy, updates []*margitv1.RefUpdate, git admission.GitChecks) error {
	if p == nil {
		return nil
	}
	if err := manifest.CheckRefPolicyRules(p); err != nil {
		return fmt.Errorf("policy: %w", err)
	}
	rules := make(map[string]*margitv1.RefPolicyRule, len(p.GetRules()))
	for _, r := range p.GetRules() {
		rules[string(r.GetRef())] = r
	}

	var signed signedUpdates
	for _, u := range updates {
		rule, ok := rules[string(u.GetRef())]
		switch {
		case !ok:
			continue
		case rule.GetRequiredApprovals() > 0 || len(rule.GetRequiredChecks()) > 0:
			return denied("%q moves only through a merge", u.GetRef())
		case u.GetNewOid() == "":
			return denied("%q can't be deleted", u.GetRef())
		case u.GetOldOid() == "":
			if len(rule.GetRequiredSshSigners()) != 0 {
				return errSignatures
			}
			continue
		}
		ok, err := git.IsAncestor(ctx, u.GetOldOid(), u.GetNewOid())
		if err != nil {
			return fmt.Errorf("policy: ancestry of %q: %w", u.GetRef(), err)
		}
		if !ok {
			return denied("%q accepts only a fast-forward", u.GetRef())
		}
		signed.add(u, rule)
	}
	return signed.check(ctx, checker.Signers, git)
}

// CheckMerge refuses the merge if the rule of p for its target refuses it, or if p is
// invalid. As in CheckRefs, no role bypasses a rule.
func (checker RefChecker) CheckMerge(ctx context.Context, p *margitv1.RefPolicy, u *margitv1.RefUpdate, git admission.GitChecks, succeeded admission.Succeeded, approvals admission.Approvals) error { //nolint:revive // argument-limit: the arguments of admission.RefChecker.
	if p == nil {
		return nil
	}
	if err := manifest.CheckRefPolicyRules(p); err != nil {
		return fmt.Errorf("policy: %w", err)
	}
	i := slices.IndexFunc(p.GetRules(), func(r *margitv1.RefPolicyRule) bool { return bytes.Equal(r.GetRef(), u.GetRef()) })
	if i < 0 {
		return nil
	}
	rule := p.GetRules()[i]

	if u.GetOldOid() == "" || u.GetNewOid() == "" {
		return mergeDenied("%q can only be moved", u.GetRef())
	}
	ok, err := git.IsAncestor(ctx, u.GetOldOid(), u.GetNewOid())
	if err != nil {
		return fmt.Errorf("policy: ancestry of %q: %w", u.GetRef(), err)
	}
	if !ok {
		return mergeDenied("%q accepts only a fast-forward", u.GetRef())
	}
	for _, c := range rule.GetRequiredChecks() {
		ok, err := succeeded(ctx, u.GetNewOid(), c)
		if err != nil {
			return fmt.Errorf("policy: required check for %q: %w", u.GetRef(), err)
		}
		if !ok {
			return mergeDenied("%q requires the check %q, and %q has reported no success for the source commit", u.GetRef(), c.GetContext(), c.GetReporter())
		}
	}
	if rule.GetRequiredApprovals() != 0 {
		n, err := approvals(ctx)
		if err != nil {
			return fmt.Errorf("policy: approvals for %q: %w", u.GetRef(), err)
		}
		if n < 0 || uint64(n) < rule.GetRequiredApprovals() {
			return mergeDenied("%q requires %d approvals, and %d count", u.GetRef(), rule.GetRequiredApprovals(), n)
		}
	}
	var signed signedUpdates
	signed.add(u, rule)
	return signed.check(ctx, checker.Signers, git)
}

func mergeDenied(format string, a ...any) error {
	return fmt.Errorf("%w: the ref policy refuses the merge, because "+format, append([]any{admission.ErrDenied}, a...)...)
}

func denied(format string, ref []byte) error {
	return fmt.Errorf("%w: the ref policy refuses the push, because "+format, admission.ErrDenied, ref)
}
