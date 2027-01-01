package main

import (
	"cmp"
	"strconv"

	"github.com/spf13/cobra"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

func repoRefPolicyCmd(g *globals) *cobra.Command {
	cmd := group("ref-policy", "View and replace the rules that protect a repository's branches")
	cmd.AddCommand(refPolicyViewCmd(g), refPolicyReplaceCmd(g))
	return cmd
}

func refPolicyViewCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "view <org>/<repo>",
		Short: "View a repository's ref policy",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			org, name, err := splitRepo(args[0])
			if err != nil {
				return err
			}
			c, err := g.client(cmd.Context())
			if err != nil {
				return err
			}
			p, err := c.GetRefPolicy(cmd.Context(), org, name)
			if err != nil {
				return err
			}
			return g.writeRefPolicy(p)
		},
	}
}

// writeRefPolicy writes a policy from GetRefPolicy, which never leaves Revision or
// RequiredApprovals nil.
func (g *globals) writeRefPolicy(p *storageapiv1.RefPolicy) error {
	if g.json {
		return writeJSON(g.stdout, p)
	}
	fields := []string{"revision", revisionText(p), "rules", strconv.Itoa(len(p.Rules))}
	for i := range p.Rules {
		reqs := requirements(&p.Rules[i])
		fields = append(fields, "branch", reqs[0].branch)
		for _, r := range reqs {
			fields = append(fields, r.name, r.value)
		}
	}
	return writeFields(g.stdout, fields...)
}

func revisionText(p *storageapiv1.RefPolicy) string {
	return cmp.Or(*p.Revision, "none (never set)")
}

// requirement is one thing that a rule asks of its branch, as text.
type requirement struct{ branch, name, value string }

// requirements returns at least one requirement, because every rule has an approval count.
func requirements(r *storageapiv1.RefPolicyRule) []requirement {
	// Two branches can have the same Ref, so show the exact bytes.
	branch := strconv.QuoteToASCII(string(r.RefRaw))
	reqs := []requirement{{branch, "required approvals", strconv.FormatUint(*r.RequiredApprovals, 10)}}
	if r.RequiredChecks != nil {
		for _, c := range *r.RequiredChecks {
			reqs = append(reqs, requirement{branch, "required check", strconv.QuoteToASCII(c.Context) + " from " + c.Reporter})
		}
	}
	if r.RequiredSshSigners != nil {
		for _, s := range *r.RequiredSshSigners {
			reqs = append(reqs, requirement{branch, "required SSH signer", s.AccountId + " " + s.Fingerprint})
		}
	}
	return reqs
}
