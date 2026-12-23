package main

import (
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// errProblems makes admin verify exit 1 after it printed the report.
var errProblems = errors.New("verify found problems")

// With --git, a repository counts as intact only when the check ran to its end.
var (
	errNoGitCheck = errors.New("the server doesn't support --git, so git checked nothing")
	errGitCheck   = errors.New("the git check didn't finish")
)

func adminCmd(g *globals) *cobra.Command {
	token := group("token", "Issue and revoke service-account tokens")
	token.AddCommand(adminIssueCmd(g), adminRevokeCmd(g))
	cmd := group("admin", "Host administration, with a host:admin token")
	cmd.AddCommand(token, adminAccountCmd(g), adminVerifyCmd(g), adminUsageCmd(g))
	return cmd
}

func adminIssueCmd(g *globals) *cobra.Command {
	var (
		name   string
		scopes []string
		ttl    time.Duration
	)
	cmd := &cobra.Command{
		Use:   "issue --name <name> --scope <scope>... --ttl <duration>",
		Short: "Issue a service-account token and print it once",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// Cobra checks required flags after the command counts as run,
			// so a missing one would exit 1.
			if name == "" || len(scopes) == 0 {
				return usagef("admin token issue needs --name and at least one --scope")
			}
			if ttl <= 0 || ttl%time.Second != 0 {
				return usagef("--ttl must be a positive whole number of seconds, such as 720h")
			}
			c, err := g.client(cmd.Context())
			if err != nil {
				return err
			}
			t, err := c.IssueToken(cmd.Context(), storageapiv1.IssueTokenRequest{
				Name:       name,
				Scopes:     scopes,
				TtlSeconds: int64(ttl / time.Second),
			})
			if err != nil {
				return err
			}
			if g.json {
				return writeJSON(g.stdout, t)
			}
			// The token goes alone to stdout, so a script can capture it.
			if _, err := fmt.Fprintln(g.stdout, sanitize(t.Token)); err != nil {
				return err
			}
			expires := "never"
			if t.Expires != nil {
				expires = t.Expires.UTC().Format(time.RFC3339)
			}
			_, err = fmt.Fprintf(g.stderr, "id %s, expires %s\n", sanitize(t.Id), expires)
			return err
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "the service account, whose subject is serviceaccount:<name>")
	cmd.Flags().StringArrayVar(&scopes, "scope", nil, "a scope, such as acme/*:read (repeatable)")
	cmd.Flags().DurationVar(&ttl, "ttl", 0, "the lifetime, such as 720h, at most 8784h")
	return cmd
}

func adminRevokeCmd(g *globals) *cobra.Command {
	var id, subject string
	cmd := &cobra.Command{
		Use:   "revoke --id <token id> | --subject <subject>",
		Short: "Revoke one token, or every token of a subject",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var req storageapiv1.RevokeRequest
			if cmd.Flags().Changed("id") {
				req.TokenId = &id
			}
			if cmd.Flags().Changed("subject") {
				req.Subject = &subject
			}
			if (req.TokenId == nil) == (req.Subject == nil) {
				return usagef("admin token revoke needs exactly one of --id and --subject")
			}
			c, err := g.client(cmd.Context())
			if err != nil {
				return err
			}
			r, err := c.Revoke(cmd.Context(), req)
			if err != nil {
				return err
			}
			if g.json {
				return writeJSON(g.stdout, r)
			}
			if r.Before != nil {
				_, err = fmt.Fprintf(g.stdout, "tokens of %s issued after %s are valid\n", sanitize(r.Subject), r.Before.UTC().Format(time.RFC3339))
				return err
			}
			_, err = fmt.Fprintf(g.stdout, "revoked %s\n", sanitize(r.TokenId))
			return err
		},
	}
	cmd.Flags().StringVar(&id, "id", "", "the token ID")
	cmd.Flags().StringVar(&subject, "subject", "", "the subject, such as serviceaccount:ci")
	return cmd
}

func adminVerifyCmd(g *globals) *cobra.Command {
	var git bool
	cmd := &cobra.Command{
		Use:   "verify <org>/<repo>",
		Short: "Check a repository's stored objects against its manifest",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			org, name, err := splitRepo(args[0])
			if err != nil {
				return err
			}
			cr, err := g.target(cmd.Context())
			if err != nil {
				return err
			}
			// Verify reads the whole repository before it answers, so it
			// waits for headers as long as the server needs.
			c := client.New(cr.host, staticToken(cr.token), newHTTPClient(0))
			verify := c.Verify
			if git {
				verify = c.VerifyGit
			}
			r, err := verify(cmd.Context(), org, name)
			if err != nil {
				return err
			}
			if err := g.writeReport(r); err != nil {
				return err
			}
			if len(r.Problems) > 0 {
				return errProblems
			}
			if git && (r.GitChecked == nil || !*r.GitChecked) {
				if r.GitError == nil {
					return errNoGitCheck
				}
				return errGitCheck
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&git, "git", false, "also check the packs with git, which needs disk space on the server for the whole repository")
	return cmd
}

func (g *globals) writeReport(r *storageapiv1.VerifyReport) error {
	if g.json {
		return writeJSON(g.stdout, r)
	}
	fields := []string{
		"seq", strconv.FormatUint(r.Seq, 10),
		"entries", strconv.FormatUint(r.Entries, 10),
		"checkpoints", strconv.FormatUint(r.Checkpoints, 10),
		"packs", strconv.FormatUint(r.Packs, 10),
		"bytes", strconv.FormatUint(r.Bytes, 10),
	}

	// The replay checked only the entries above this one, so the operator
	// needs to see it even when no problem was found.
	if r.ReplayStoppedAt != nil {
		fields = append(fields, "replay stopped at", strconv.FormatUint(*r.ReplayStoppedAt, 10))
	}
	if r.GitChecked != nil {
		fields = append(fields, "git checked", strconv.FormatBool(*r.GitChecked))
	}
	if r.GitError != nil {
		fields = append(fields, "git error", *r.GitError)
	}
	fields = append(fields, "problems", strconv.Itoa(len(r.Problems)))
	if err := writeFields(g.stdout, fields...); err != nil || len(r.Problems) == 0 {
		return err
	}
	rows := make([][]string, 0, len(r.Problems))
	for _, p := range r.Problems {
		rows = append(rows, []string{p.Key, p.Message})
	}
	if _, err := fmt.Fprintln(g.stdout); err != nil {
		return err
	}
	return writeTable(g.stdout, []string{"KEY", "PROBLEM"}, rows)
}

func adminUsageCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "usage <org>/<repo>",
		Short: "Show what a repository's manifest records about its size",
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
			u, err := c.Usage(cmd.Context(), org, name)
			if err != nil {
				return err
			}
			if g.json {
				return writeJSON(g.stdout, u)
			}
			return writeFields(g.stdout,
				"seq", strconv.FormatUint(u.Seq, 10),
				"refs", strconv.FormatUint(u.Refs, 10),
				"packs", strconv.FormatUint(u.Packs, 10),
				"pack bytes", strconv.FormatUint(u.PackBytes, 10),
				"index bytes", strconv.FormatUint(u.IndexBytes, 10),
				"pending entries", strconv.FormatUint(u.PendingEntries, 10),
				"checkpointed", strconv.FormatBool(u.Checkpointed),
			)
		},
	}
}
