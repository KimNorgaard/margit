package main

import (
	"strings"

	"github.com/spf13/cobra"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// splitRepo splits <org>/<repo>. The client refuses names that would change
// the request path.
func splitRepo(arg string) (org, repo string, err error) {
	org, repo, ok := strings.Cut(arg, "/")
	if !ok || org == "" || repo == "" || strings.Contains(repo, "/") {
		return "", "", usagef("%q is not <org>/<repo>", arg)
	}
	return org, repo, nil
}

func repoCmd(g *globals) *cobra.Command {
	cmd := group("repo", "Create, list, view and edit repositories")
	cmd.AddCommand(repoCreateCmd(g), repoListCmd(g), repoViewCmd(g), repoEditCmd(g), repoRefPolicyCmd(g))
	return cmd
}

func repoCreateCmd(g *globals) *cobra.Command {
	var branch string
	cmd := &cobra.Command{
		Use:   "create <org>/<repo>",
		Short: "Create a repository",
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
			req := storageapiv1.CreateRepositoryRequest{Name: name}
			if cmd.Flags().Changed("default-branch") {
				req.DefaultBranch = &branch
			}
			r, err := c.CreateRepo(cmd.Context(), org, req)
			if err != nil {
				return err
			}
			return g.writeRepo(r)
		},
	}
	cmd.Flags().StringVar(&branch, "default-branch", "", "the full ref name of the default branch (default refs/heads/main)")
	return cmd
}

func repoListCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "list <org>",
		Short: "List an organization's repositories",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := g.client(cmd.Context())
			if err != nil {
				return err
			}
			repos, err := c.ListRepos(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if g.json {
				return writeJSON(g.stdout, repos)
			}
			rows := make([][]string, 0, len(repos))
			for _, r := range repos {
				rows = append(rows, []string{r.Org + "/" + r.Name, string(r.Visibility), r.DefaultBranch})
			}
			return writeTable(g.stdout, []string{"NAME", "VISIBILITY", "DEFAULT BRANCH"}, rows)
		},
	}
}

func repoViewCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "view <org>/<repo>",
		Short: "View a repository",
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
			r, err := c.GetRepo(cmd.Context(), org, name)
			if err != nil {
				return err
			}
			return g.writeRepo(r)
		},
	}
}

func repoEditCmd(g *globals) *cobra.Command {
	var branch, visibility string
	cmd := &cobra.Command{
		Use:   "edit <org>/<repo>",
		Short: "Change a repository's visibility or default branch",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			org, name, err := splitRepo(args[0])
			if err != nil {
				return err
			}
			var req storageapiv1.UpdateRepositoryRequest
			if cmd.Flags().Changed("default-branch") {
				req.DefaultBranch = &branch
			}
			if cmd.Flags().Changed("visibility") {
				req.Visibility = &visibility
			}
			if req.DefaultBranch == nil && req.Visibility == nil {
				return usagef("repo edit needs --visibility or --default-branch")
			}
			c, err := g.client(cmd.Context())
			if err != nil {
				return err
			}
			r, err := c.UpdateRepo(cmd.Context(), org, name, req)
			if err != nil {
				return err
			}
			return g.writeRepo(r)
		},
	}
	cmd.Flags().StringVar(&branch, "default-branch", "", "the full ref name of a branch that exists")
	cmd.Flags().StringVar(&visibility, "visibility", "", "public or private")
	return cmd
}

func (g *globals) writeRepo(r *storageapiv1.Repository) error {
	if g.json {
		return writeJSON(g.stdout, r)
	}
	return writeFields(g.stdout,
		"name", r.Org+"/"+r.Name,
		"id", r.Id,
		"visibility", string(r.Visibility),
		"default branch", r.DefaultBranch,
	)
}
