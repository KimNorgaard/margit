// Command margit is the margit CLI.
// See docs/adr/0040-cli-commands-and-client.md.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"

	"github.com/spf13/cobra"
)

// errUsage marks an invalid command line. main exits 2 for it.
var errUsage = errors.New("usage")

// errReported means the command printed its failure while holding a lock.
var errReported = errors.New("failure already reported")

// usagef returns an error that run reports with exit code 2. Its format may
// wrap another error with %w.
func usagef(format string, a ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{errUsage}, a...)...)
}

// env is what a command reads from outside its arguments.
type env struct {
	stdin          io.Reader
	stdout, stderr io.Writer
	getenv         func(string) string
	configDir      func() (string, error)
	// idpTransport replaces the IdP client's transport in tests.
	idpTransport http.RoundTripper
	// forgeTransport replaces the forge client's transport in tests.
	forgeTransport http.RoundTripper
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := run(ctx, os.Args[1:], env{os.Stdin, os.Stdout, os.Stderr, os.Getenv, os.UserConfigDir, nil, nil})
	stop()
	os.Exit(code)
}

// run executes one command line and returns the exit code.
func run(ctx context.Context, args []string, e env) int {
	ran := false
	root := newRoot(e, &ran)
	root.SetArgs(args)
	root.SetOut(e.stdout)
	root.SetErr(e.stderr)
	err := root.ExecuteContext(ctx)
	if err == nil {
		return 0
	}
	if errors.Is(err, errReported) {
		return 1
	}
	_, _ = fmt.Fprintln(e.stderr, "margit:", sanitize(err.Error()))
	// Cobra reports unknown commands and flags and wrong argument counts
	// before a command runs, so an error from before that is a usage error.
	if !ran || errors.Is(err, errUsage) {
		return 2
	}
	return 1
}

func newRoot(e env, ran *bool) *cobra.Command {
	g := &globals{env: e}
	root := &cobra.Command{
		Use:              "margit",
		Short:            "Work with a margit server",
		Version:          version(),
		SilenceErrors:    true,
		SilenceUsage:     true,
		PersistentPreRun: func(*cobra.Command, []string) { *ran = true },
	}
	root.PersistentFlags().Var((*hostFlag)(&g.host), "host", "the server, such as git.example.com (default $MARGIT_HOST)")
	root.PersistentFlags().BoolVar(&g.json, "json", false, "write the response as JSON")
	root.AddCommand(
		&cobra.Command{
			Use:   "version",
			Short: "Print the version",
			Args:  cobra.NoArgs,
			RunE: func(*cobra.Command, []string) error {
				_, err := fmt.Fprintln(e.stdout, "margit", version())
				return err
			},
		},
		orgCmd(g),
		repoCmd(g),
		statusCmd(g),
		approveCmd(g),
		adminCmd(g),
		authCmd(g),
		signerKeyCmd(g),
		prCmd(g),
	)
	return root
}

// group returns a command that only holds subcommands. Cobra would print
// help for an unknown subcommand and exit 0.
func group(use, short string) *cobra.Command {
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return usagef("unknown command %q for %q", args[0], cmd.CommandPath())
			}
			return cmd.Help()
		},
	}
}

func version() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "unknown"
}
