package main

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/KimNorgaard/margit/pkg/client"
)

func prListCmd(g *globals) *cobra.Command {
	var n string
	cmd := &cobra.Command{
		Use:   "list <org>/<repo>",
		Short: "List the newest pull requests in all states",
		Long:  "List the newest pull requests in all states. Use pr view to check whether the branches have moved." + forgeUsage,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			org, repo, err := splitRepo(args[0])
			if err != nil {
				return err
			}
			limit, err := strconv.Atoi(n)
			if err != nil || limit < 1 || limit > 10000 {
				return usagef("--limit must be an integer from 1 to 10000")
			}
			f, _, err := g.forge(cmd)
			if err != nil {
				return err
			}
			pulls, more, err := f.ListPullRequests(cmd.Context(), org, repo, limit)
			if err != nil {
				return prReadError(err)
			}
			if more {
				if _, err := fmt.Fprintf(g.stderr, "More pull requests are available. Showing only the newest %d.\n", limit); err != nil {
					return fmt.Errorf("write truncation notice: %w", err)
				}
			}
			if g.json {
				return writeJSON(g.stdout, pulls)
			}
			rows := make([][]string, 0, len(pulls))
			for _, pr := range pulls {
				rows = append(rows, []string{pr.ID, pr.State, strconv.Quote(pr.Title)})
			}
			return writeTable(g.stdout, []string{"ID", "STATE", "TITLE"}, rows)
		},
	}
	cmd.Flags().StringVar(&n, "limit", "30", "show at most `N` pull requests (1 to 10000)")
	return cmd
}

func prViewCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "view <org>/<repo> <pull-request-id>",
		Short: "Show a pull request and its current version",
		Long:  "Show a pull request and its current version. A possible fast-forward does not guarantee a merge." + forgeUsage,
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			org, repo, err := splitRepo(args[0])
			if err != nil {
				return err
			}
			f, _, err := g.forge(cmd)
			if err != nil {
				return err
			}
			pr, err := f.GetPullRequest(cmd.Context(), org, repo, args[1])
			if err != nil {
				return prReadError(err)
			}
			if g.json {
				return writeJSON(g.stdout, pr)
			}
			return g.writePullRequest(pr)
		},
	}
}

func prReadError(err error) error {
	if errors.Is(err, client.ErrName) || errors.Is(err, client.ErrForgeRequest) {
		return usagef("%w", err)
	}
	if e, ok := errors.AsType[*client.Error](err); ok && e.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%w (the Forge API may be disabled on this host)", err)
	}
	return err
}

func (g *globals) writePullRequest(pr *client.PullRequest) error {
	v := pr.Version
	fields := []string{
		"id", pr.ID, "state", pr.State, "title", strconv.Quote(pr.Title),
		"description", strconv.Quote(*pr.Description),
		"description revision", strconv.FormatInt(pr.DescriptionRevision, 10),
	}
	if pr.DescriptionEditedAt != nil {
		fields = append(fields, "description edited at", *pr.DescriptionEditedAt)
	}
	eligible := "false (approvals of this version cannot count as independent review)"
	if pr.IndependentReviewEligible {
		eligible = "true (storage decides whether an approval counts)"
	}
	fields = append(fields,
		"repository id", pr.RepositoryID, "version id", v.ID,
		"source ref", strconv.Quote(v.SourceRef), "source tip", v.SourceOID,
		"target ref", strconv.Quote(v.TargetRef), "target tip", v.TargetOID,
		"merge base", v.MergeBaseOID, "independent review eligible", eligible,
		"outdated", strconv.FormatBool(*v.Outdated),
	)

	// A forge from before ADR 0112 sends only outdated. Equal tips also
	// can't rule out a branch moving away and back.
	const unknown = "unknown"
	source, target, forward := unknown, unknown, unknown
	if c := v.PullComparison; c != nil {
		if c.SourceMoved != nil {
			source = strconv.FormatBool(*c.SourceMoved)
		}
		if c.TargetMoved != nil {
			target = strconv.FormatBool(*c.TargetMoved)
		}
		if c.FastForward != nil {
			forward = *c.FastForward
		} else {
			forward += " (" + strconv.Quote(*c.FastForwardReason) + ")"
		}
	}
	return writeFields(g.stdout, append(fields, "source moved", source, "target moved", target, "fast-forward", forward)...)
}
