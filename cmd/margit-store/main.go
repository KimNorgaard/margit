// Command margit-store is the margit store server.
// See docs/adr/0014-server-startup.md.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"github.com/KimNorgaard/margit/internal/gitexec"
	"github.com/KimNorgaard/margit/internal/transport/hook"
)

// errUsage means the command line was invalid and the reason is already
// printed. main exits 2 for it.
var errUsage = errors.New("usage")

func main() {
	// git runs the hook and reads its exit code and stderr, not a log line.
	// The hook keeps the default signal handling, so a signal ends it.
	if len(os.Args) == 3 && os.Args[1] == "hook" && os.Args[2] == "pre-receive" {
		os.Exit(hook.Run(context.Background(), os.Stdin, os.Stderr, os.Getenv))
	}
	// git-sandbox replaces itself with git, so it returns only an error,
	// which gitexec.Run shows to the server.
	if len(os.Args) > 1 && os.Args[1] == "git-sandbox" {
		_, _ = fmt.Fprintln(os.Stderr, gitexec.Sandbox(os.Args[2:]))
		os.Exit(gitexec.SandboxFailed)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	err := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	switch {
	case errors.Is(err, errUsage):
		os.Exit(2)
	case err != nil:
		slog.New(slog.NewJSONHandler(os.Stderr, nil)).Error("margit-store failed", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	switch {
	case len(args) > 0 && args[0] == "serve":
		return serve(ctx, args[1:], stderr)
	case len(args) > 0 && args[0] == "token":
		return tokenCmd(ctx, args[1:], stdout, stderr)
	case len(args) > 0 && args[0] == "key":
		return keyCmd(ctx, args[1:], stdout, stderr)
	case len(args) > 0 && args[0] == "account":
		return accountCmd(ctx, args[1:], stdout, stderr)
	case len(args) > 0 && args[0] == "review":
		return reviewCmd(ctx, args[1:], stdout, stderr)
	case len(args) > 0 && (args[0] == "signer-keys" || args[0] == sshLoginKeys):
		return keyRegistryCmd(ctx, args[0], args[1:], stderr)
	case len(args) == 1 && args[0] == "version":
		_, err := fmt.Fprintln(stdout, "margit-store", version())
		return err
	}
	_, _ = fmt.Fprintln(stderr, "usage: margit-store serve [flags]\n       margit-store token issue|revoke [flags]\n       margit-store key revoke [flags]\n       margit-store account init [flags]\n       margit-store account confirm-init [flags]\n       margit-store account recover [flags]\n       margit-store account add [flags]\n       margit-store review enable [flags]\n       margit-store signer-keys init|sign|restore [flags]\n       margit-store ssh-login-keys init|sign|restore [flags]\n       "+sshLoginKeyChangeUsage+"\n       margit-store version\n       margit-store hook pre-receive\n       margit-store git-sandbox [flags] -- git <args>")
	return errUsage
}

func version() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "unknown"
}
