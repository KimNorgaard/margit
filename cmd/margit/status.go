package main

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

func statusCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "status <org>/<repo> <commit>",
		Short: "List CI checks for a commit",
		Long: `List the current CI check results for a full commit ID. Requires login.

Exit 0 means the list was read, even if a check failed or the list is empty.
An unknown commit also gives an empty list. This command doesn't evaluate merge rules.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			org, repo, err := splitRepo(args[0])
			if err != nil {
				return err
			}
			oid := args[1]
			if len(oid) != 40 || strings.Trim(oid, "0123456789abcdef") != "" || strings.Trim(oid, "0") == "" {
				return usagef("commit must be a nonzero ID of 40 lowercase hex digits")
			}
			ctx := cmd.Context()
			c, err := g.client(ctx)
			if err != nil {
				return err
			}
			r, err := c.GetRepo(ctx, org, repo)
			if err != nil {
				return err
			}
			q := client.CheckQuery{RepositoryID: r.Id, Commit: oid}
			var list *storageapiv1.CheckResultList
			// A write invalidates every page. Bound retries on a busy repository.
			for range 3 {
				list, err = readChecks(ctx, c, org, repo, q)
				if e, ok := errors.AsType[*client.Error](err); !ok || e.Code != client.CodeListChanged {
					break
				}
			}
			if err != nil {
				return err
			}
			if g.json {
				return writeJSON(g.stdout, list)
			}
			rows := make([][]string, 0, len(list.Results))
			for _, r := range list.Results {
				rows = append(rows, []string{strconv.Quote(r.Context), r.Reporter, string(r.State)})
			}
			return writeTable(g.stdout, []string{"CHECK", "REPORTER", "STATE"}, rows)
		},
	}
}

// readChecks buffers one snapshot so a failed page can't leave a partial list on stdout.
// ListChecks validates each page separately.
func readChecks(ctx context.Context, c *client.Client, org, repo string, q client.CheckQuery) (*storageapiv1.CheckResultList, error) {
	var list storageapiv1.CheckResultList
	type key struct{ context, reporter string }
	seen := make(map[key]bool)
	for range 100 {
		page, err := c.ListChecks(ctx, org, repo, q)
		if err != nil {
			return nil, err
		}
		if list.Marker != "" && list.Marker != page.Marker {
			return nil, errors.New("review marker changed between check pages")
		}
		list.Marker = page.Marker
		for _, r := range page.Results {
			k := key{r.Context, r.Reporter}
			if seen[k] {
				return nil, errors.New("duplicate result across check pages")
			}
			seen[k] = true
		}
		list.Results = append(list.Results, page.Results...)
		if page.Next == "" {
			return &list, nil
		}
		q.Cursor = page.Next
	}
	return nil, errors.New("check list exceeds 100 pages")
}
