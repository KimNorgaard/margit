package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/KimNorgaard/margit/pkg/client"
)

func prVersionCmd(g *globals, command string) *cobra.Command {
	short := "Close a pull request at the specified version"
	long := "Close the pull request without merging it. It cannot be reopened."
	switch command {
	case prMerge:
		short = "Merge a pull request at the specified version"
		long = "Ask storage through the forge to fast-forward the target branch to this version's source commit. Storage enforces the target branch rules."
	case prRefresh:
		short = "Refresh a pull request at the specified version"
		long = "Record a new version from the current branch tips, even if they have not moved."
	}
	return &cobra.Command{
		Use:   command + " <org>/<repo> <pull-request-id> <version-id>",
		Short: short,
		Long:  long + prWriteUsage,
		Args:  cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			org, repo, err := splitRepo(args[0])
			if err != nil {
				return err
			}
			if !approvalID.MatchString(args[1]) || !approvalID.MatchString(args[2]) {
				return usagef("pull request and version IDs must be ULIDs")
			}
			return g.prWrite(cmd.Context(), savedPRWrite{
				Command: command, Org: org, Repo: repo, PullRequestID: args[1], VersionID: args[2],
			}, "")
		},
	}
}

func prEditCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "edit <org>/<repo> <pull-request-id>",
		Short: "Replace the description of a pull request you opened",
		Long: `Review the current description, then enter a file path at the prompt.
The replacement is read unchanged. An empty file clears the description.
A retry shows the current text but resends the original edit and revision.` + prWriteUsage,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			org, repo, err := splitRepo(args[0])
			if err != nil {
				return err
			}
			if !approvalID.MatchString(args[1]) {
				return usagef("the pull request ID must be a ULID")
			}
			return g.prWrite(cmd.Context(), savedPRWrite{
				Command: prEdit, Org: org, Repo: repo, PullRequestID: args[1],
			}, "")
		},
	}
}

// A restore can put different text at the same revision. Read only after
// the checked intent arrives, even on a retry of the original request.
func (g *globals) prepareEdit(ctx context.Context, forge *client.Forge, a *savedPRWrite, retry bool) error {
	pull, err := forge.GetPullRequest(ctx, a.Org, a.Repo, a.PullRequestID)
	if err != nil || pull.RepositoryID != a.RepositoryID {
		return errors.New("could not verify the current pull request description")
	}
	if _, err := fmt.Fprintf(g.stderr, "current description revision: %d\ncurrent description: %s\n",
		pull.DescriptionRevision, strconv.QuoteToASCII(*pull.Description)); err != nil {
		return fmt.Errorf("show current description: %w", err)
	}
	if retry {
		return nil
	}
	// The forge stores a bigint, but Spec 14 section 6.18 only accepts
	// revisions through 2147483647 as input to a new edit.
	if pull.DescriptionRevision > math.MaxInt32 {
		return errors.New("the current description revision is too high to edit")
	}
	if _, err := fmt.Fprint(g.stderr, "Replacement file path: "); err != nil {
		return fmt.Errorf("ask for replacement file: %w", err)
	}
	path, err := g.replacementPath(ctx)
	if err != nil {
		return err
	}
	a.DescriptionRevision = pull.DescriptionRevision
	a.Description, err = readPRText(path)
	if err != nil {
		return fmt.Errorf("read replacement file: %w", err)
	}
	return nil
}

func (g *globals) replacementPath(ctx context.Context) (string, error) {
	// As in confirm, an interrupt must end the prompt. Read one bounded
	// line and reject any prefilled answer buffered with the path.
	paths := make(chan string, 1)
	go func() {
		r := bufio.NewReader(g.stdin)
		line, err := r.ReadSlice('\n')
		if err != nil || r.Buffered() != 0 {
			paths <- ""
			return
		}
		paths <- strings.TrimSuffix(string(line[:len(line)-1]), "\r")
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case path := <-paths:
		if path == "" {
			return "", errors.New("enter only the replacement file path on one line")
		}
		return path, nil
	}
}
