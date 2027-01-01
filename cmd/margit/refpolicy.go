package main

import (
	"strconv"

	"github.com/spf13/cobra"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

func repoRefPolicyCmd(g *globals) *cobra.Command {
	cmd := group("ref-policy", "View the rules that protect a repository's branches")
	cmd.AddCommand(refPolicyViewCmd(g))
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
	revision := *p.Revision
	if revision == "" {
		revision = "none (never set)"
	}
	fields := []string{"revision", revision, "rules", strconv.Itoa(len(p.Rules))}
	for _, r := range p.Rules {
		// Two branches can have the same Ref, so show the exact bytes.
		fields = append(fields,
			"branch", strconv.QuoteToASCII(string(r.RefRaw)),
			"required approvals", strconv.FormatUint(*r.RequiredApprovals, 10))
		if r.RequiredChecks != nil {
			for _, c := range *r.RequiredChecks {
				fields = append(fields, "required check", strconv.QuoteToASCII(c.Context)+" from "+c.Reporter)
			}
		}
		if r.RequiredSshSigners != nil {
			for _, s := range *r.RequiredSshSigners {
				fields = append(fields, "required SSH signer", s.AccountId+" "+s.Fingerprint)
			}
		}
	}
	return writeFields(g.stdout, fields...)
}
