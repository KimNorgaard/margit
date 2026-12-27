// Command margit-forge is the margit forge server. It serves the web UI and the
// pull request API with its reviewer routes, and manages the schema of the
// collaboration database.
// See docs/adr/0074-web-ui-architecture.md, docs/adr/0075-browser-sessions.md,
// docs/adr/0076-pull-request-versions.md, docs/adr/0078-forge-persistence.md,
// docs/adr/0082-forge-profiles.md, docs/adr/0084-reviewer-search-and-assignment.md,
// docs/adr/0090-browser-review-actions.md and
// docs/adr/0095-browser-reviewer-assignment.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/forge/reviewers"
	"github.com/KimNorgaard/margit/internal/markup"
	"github.com/KimNorgaard/margit/internal/transport/webui"
	"github.com/KimNorgaard/margit/pkg/client"
)

// errUsage means the command line was invalid and the reason is already
// printed. main exits 2 for it.
var errUsage = errors.New("usage")

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	err := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	switch {
	case errors.Is(err, errUsage):
		os.Exit(2)
	case err != nil:
		slog.New(slog.NewJSONHandler(os.Stderr, nil)).Error("margit-forge failed", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	switch {
	case len(args) > 0 && args[0] == "serve":
		return serve(ctx, args[1:], stderr)
	case len(args) > 0 && args[0] == "database":
		return database(ctx, args[1:], stdout, stderr)
	case len(args) == 1 && args[0] == renderCommand:
		return markup.Child(os.Stdin, stdout)
	case len(args) == 1 && args[0] == "version":
		_, err := fmt.Fprintln(stdout, "margit-forge", version())
		return err
	}
	_, _ = fmt.Fprintln(stderr, "usage: margit-forge serve [flags]\n       margit-forge database bootstrap|migrate|check [flags]\n       margit-forge version")
	return errUsage
}

func version() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "unknown"
}

func serve(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("margit-forge serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	listen := fs.String("listen", ":8090", "HTTP listen `address`")
	storage := fs.String("storage-url", "", "`URL` of the Storage API, https://host[:port] (required)")
	var ac authConfig
	addAuthFlags(fs, &ac)
	var pc profileConfig
	addProfileFlags(fs, &pc)
	reviewerSecretFile := fs.String("reviewer-secret-file", "", "`file` with the store's reviewer secret, which turns on the pull request API and needs -database-dsn-file")
	forms := fs.Bool("browser-pull-requests", false, "let signed-in users comment on and close pull requests, list themselves as reviewers, and find, assign and remove reviewers in the web UI; needs sign-in, -reviewer-secret-file and storage pods with the session write access and active accounts routes")
	if err := fs.Parse(args); err != nil {
		return errUsage
	}
	signIn, msg := ac.check()
	if *reviewerSecretFile != "" && pc.dsnFile == "" {
		msg = "-reviewer-secret-file needs -database-dsn-file"
	}
	if *forms && *reviewerSecretFile == "" {
		msg = "-browser-pull-requests needs sign-in and -reviewer-secret-file"
	}
	if pc.dsnFile != "" && !signIn {
		msg = "-database-dsn-file needs sign-in, because only a sign-in assigns profiles"
	}
	if m := checkURL("storage-url", *storage); m != "" {
		msg = m
	}
	if fs.NArg() > 0 {
		msg = fmt.Sprintf("unexpected argument %q", fs.Arg(0))
	}
	if msg != "" {
		_, _ = fmt.Fprintln(stderr, msg)
		fs.Usage()
		return errUsage
	}

	store, err := openProfiles(pc)
	if err != nil {
		return err
	}
	if store != nil {
		defer func() { _ = store.db.Close() }()
	}
	reviewerSecret := ""
	if *reviewerSecretFile != "" {
		if reviewerSecret, err = readReviewerSecret(*reviewerSecretFile, ac); err != nil {
			return err
		}
	}
	var auth *webui.Auth
	if signIn {
		ac.handleClaim = pc.claim
		if auth, err = newAuth(ctx, ac, *storage); err != nil {
			return err
		}
		if store != nil {
			store.show(auth)
		}
		if reviewerSecret != "" {
			showPulls(auth, store.db)
			if *forms {
				allowForms(auth, store.db, reviewerSecret)
			}
		}
	}
	log := slog.New(slog.NewJSONHandler(stderr, nil))
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", *listen)
	if err != nil {
		return err
	}
	log.InfoContext(ctx, "serving", "addr", ln.Addr().String())

	// The nil token source makes every call without a session anonymous.
	anonymous := client.New(*storage, nil, nil)
	handler := webui.New(anonymous, auth, formatter(markup.NewRenderer(log, renderCommand)), log)
	if reviewerSecret != "" {
		// No flag gives the forge's own credential yet, so nothing is registered.
		pullAPI := pulls.NewHandler(store.db, anonymous, reviewerSecret, "", auth.CSRFKey, log)
		reviewerAPI := reviewers.NewHandler(store.db, anonymous, reviewerSecret, auth.CSRFKey, log)
		handler = withAPI(pullAPI, reviewerAPI, handler)
	}
	return serveHTTP(ctx, ln, handler)
}

// renderCommand is the subcommand that serve starts itself with to format text.
// It isn't for users, so the usage text doesn't name it.
const renderCommand = "render"

// formatter adapts r to the web UI, which imports no other package of margit's
// server.
func formatter(r *markup.Renderer) webui.Formatter {
	return func(ctx context.Context, route string, texts []webui.Text) []webui.Formatted {
		in := make([]markup.Text, len(texts))
		for i, t := range texts {
			in[i] = markup.Text{Kind: markup.Kind(t.Kind), Text: t.Text, Name: t.Name, Repo: t.Repo, Ref: t.Ref}
		}
		out := make([]webui.Formatted, len(texts))
		for i, res := range r.Render(ctx, route, in) {
			out[i] = webui.Formatted(res)
		}
		return out
	}
}

// checkURL returns what is wrong with the value v of the flag name, or "".
func checkURL(name, v string) string {
	if v == "" {
		return "-" + name + " is required"
	}
	u, err := url.Parse(v)
	// url.Parse drops an empty fragment, so the raw string is checked for #.
	if err != nil || u.Hostname() == "" || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery ||
		strings.Contains(v, "#") || (u.Path != "" && u.Path != "/") {
		return "-" + name + " must be https://host[:port] with no user, path, query or fragment"
	}
	if u.Scheme != "https" {
		return "-" + name + " must use https"
	}
	return ""
}

// serveHTTP serves h on ln until ctx ends, then waits for running requests.
// The write timeout covers the 40 seconds a page may wait for storage and
// leaves a slow client time to read it.
func serveHTTP(ctx context.Context, ln net.Listener, h http.Handler) error {
	srv := &http.Server{
		Handler:        h,
		ReadTimeout:    10 * time.Second,
		WriteTimeout:   2 * time.Minute,
		IdleTimeout:    2 * time.Minute,
		MaxHeaderBytes: 32 << 10,
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	if err := srv.Shutdown(context.WithoutCancel(ctx)); err != nil {
		return err
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
