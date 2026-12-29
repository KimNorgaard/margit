package main

import (
	"fmt"

	"github.com/spf13/cobra"
)

func prOpenCmd(g *globals) *cobra.Command {
	var title, source, target, path string
	cmd := &cobra.Command{
		Use:   "open <org>/<repo> --title T --source-ref S --target-ref TGT [--description-file F]",
		Short: "Open a pull request between two branches",
		Long: `Name both branches in full, such as refs/heads/topic and refs/heads/main.
The optional description file is read unchanged, including trailing newlines.
The whole request must fit in 16 KiB after JSON encoding.` + prWriteUsage,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			org, repo, err := splitRepo(args[0])
			if err != nil {
				return err
			}
			if title == "" || source == "" || target == "" {
				return usagef("--title, --source-ref and --target-ref are required")
			}
			a := savedPRWrite{Command: prOpen, Org: org, Repo: repo, Title: title, SourceRef: source, TargetRef: target}
			if cmd.Flags().Changed("description-file") {
				if path == "" {
					return usagef("--description-file needs a path")
				}
				a.Description, err = readPRText(path)
				if err != nil {
					return fmt.Errorf("read description file: %w", err)
				}
			}
			return g.prWrite(cmd.Context(), a, "")
		},
	}
	f := cmd.Flags()
	f.StringVar(&title, "title", "", "pull request title (1 to 256 characters)")
	f.StringVar(&source, "source-ref", "", "full ref of the branch with the change")
	f.StringVar(&target, "target-ref", "", "full ref of the branch to merge into")
	f.StringVar(&path, "description-file", "", "file containing the description (UTF-8)")
	return cmd
}
