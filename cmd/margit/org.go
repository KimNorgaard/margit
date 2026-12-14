package main

import (
	"github.com/spf13/cobra"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

func orgCmd(g *globals) *cobra.Command {
	cmd := group("org", "Create and view organizations")
	cmd.AddCommand(
		&cobra.Command{
			Use:   "create <org>",
			Short: "Create an organization",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				c, err := g.client(cmd.Context())
				if err != nil {
					return err
				}
				o, err := c.CreateOrg(cmd.Context(), args[0])
				if err != nil {
					return err
				}
				return g.writeOrg(o)
			},
		},
		&cobra.Command{
			Use:   "view <org>",
			Short: "View an organization",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				c, err := g.client(cmd.Context())
				if err != nil {
					return err
				}
				o, err := c.GetOrg(cmd.Context(), args[0])
				if err != nil {
					return err
				}
				return g.writeOrg(o)
			},
		},
	)
	return cmd
}

func (g *globals) writeOrg(o *storageapiv1.Organization) error {
	if g.json {
		return writeJSON(g.stdout, o)
	}
	return writeFields(g.stdout, "name", o.Name, "id", o.Id)
}
