// Command margit-forge is the margit forge server. It serves the web UI and the
// pull request API with its reviewer routes, and manages the schema of the
// collaboration database.
// See docs/adr/0074-web-ui-architecture.md, docs/adr/0075-browser-sessions.md,
// docs/adr/0076-pull-request-versions.md, docs/adr/0078-forge-persistence.md,
// docs/adr/0082-forge-profiles.md, docs/adr/0084-reviewer-search-and-assignment.md,
// docs/adr/0090-browser-review-actions.md, docs/adr/0091-browser-approval.md,
// docs/adr/0092-browser-merge.md, docs/adr/0095-browser-reviewer-assignment.md,
// docs/adr/0112-automatic-pull-request-versions.md, docs/adr/0113-browser-merge-handoff.md,
// docs/adr/0129-forge-metrics-listener.md and docs/adr/0130-optional-request-tracing.md.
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

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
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
	case len(args) > 0 && args[0] == "project":
		return project(ctx, args[1:], stdout, stderr)
	case len(args) > 0 && args[0] == "database":
		return database(ctx, args[1:], stdout, stderr)
	case len(args) == 1 && args[0] == renderCommand:
		return markup.Child(os.Stdin, stdout)
	case len(args) == 1 && args[0] == "version":
		_, err := fmt.Fprintln(stdout, "margit-forge", version())
		return err
	}
	_, _ = fmt.Fprintln(stderr, "usage: margit-forge serve [flags]\n       margit-forge database bootstrap|migrate|check|bootstrap-projection [flags]\n       margit-forge project [flags] org/repo\n       margit-forge version")
	return errUsage
}

func version() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "unknown"
}

func parseServe(ctx context.Context, fs *flag.FlagSet, args []string) (context.Context, error) {
	var projected []string
	fs.Func("projected-repository", "repository `ID` enrolled in WAL projection, repeat for each repository on every forge pod", func(id string) error {
		projected = append(projected, id)
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return nil, errUsage
	}
	ctx, err := collabdb.WithEnrollment(ctx, projected)
	if err != nil {
		_, _ = fmt.Fprintln(fs.Output(), "-projected-repository needs distinct canonical ULIDs")
		return nil, errUsage
	}
	return ctx, nil
}

func serve(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("margit-forge serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	listen := fs.String("listen", ":8090", "HTTP listen `address`")
	adminListen := fs.String("admin-listen", "", "HTTP listen `address` for Prometheus metrics, without authentication, so keep it off the ingress; the default is none")
	urls := addStorageFlags(fs)
	var ac authConfig
	addAuthFlags(fs, &ac)
	var pc profileConfig
	addProfileFlags(fs, &pc)
	var prc pullConfig
	addPullFlags(fs, &prc)
	tc := addTraceFlags(fs)
	ctx, err := parseServe(ctx, fs, args)
	if err != nil {
		return err
	}
	signIn, clone, err := checkFlags(fs, &ac, pc, &prc, urls)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewJSONHandler(stderr, nil))
	traces, err := startTracing(ctx, fs, *tc, log)
	if err != nil {
		return err
	}
	defer traces.stop()
	store, err := openProfiles(pc)
	if err != nil {
		return err
	}
	if store != nil {
		defer func() { _ = store.db.Close() }()
	}

	// The nil token source makes every call without a session anonymous.
	anonymous := client.New(urls.storage, nil, traces.storage)
	var auth *webui.Auth
	var reviewerSecret, forgeCredential string
	if signIn {
		secrets, err := ac.readSecrets()
		if err != nil {
			return err
		}
		if reviewerSecret, forgeCredential, err = prc.read(secrets, store); err != nil {
			return err
		}
		ac.handleClaim = pc.claim
		if auth, err = newAuth(ctx, ac, secrets, urls.storage, traces.storage); err != nil {
			return err
		}
		auth.SSHLoginURL = urls.sshLogin
		if store != nil {
			store.show(auth)
		}
		if reviewerSecret != "" {
			prc.show(auth, store.db, reviewerSecret, forgeCredential, prc.askMoved(anonymous, forgeCredential))
		}
	}

	// This stops after the public listener and recovery, so a scrape can still read their
	// last results.
	m, err := startMetrics(ctx, *adminListen, store, traces.recorder, log)
	if err != nil {
		return err
	}
	defer m.stop()
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", *listen)
	if err != nil {
		return err
	}
	log.InfoContext(ctx, "serving", "addr", ln.Addr().String())
	handler := webui.New(anonymous, auth, formatter(markup.NewRenderer(log, renderCommand)), clone, log)
	if reviewerSecret != "" {
		pullAPI := pulls.NewHandler(store.db, anonymous, reviewerSecret, forgeCredential, auth.CSRFKey, prc.apiMerges, prc.automaticVersions, log)
		reviewerAPI := reviewers.NewHandler(store.db, anonymous, reviewerSecret, auth.CSRFKey, log)
		handler = withAPI(pullAPI, reviewerAPI, handler)
	}

	// These stop before the deferred close of the database, also when serving fails.
	ctx = m.background(ctx)
	defer prc.startRecovery(ctx, store, anonymous, forgeCredential, log)()
	defer prc.startAutomaticVersions(ctx, store, anonymous, forgeCredential, log)()
	return serveHTTP(ctx, ln, m.traceRequests(traces.recorder, handler))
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
	if u.Scheme != httpsScheme {
		return "-" + name + " must use https"
	}
	return ""
}

type storageURLs struct{ storage, clone, sshLogin string }

func addStorageFlags(fs *flag.FlagSet) *storageURLs {
	var urls storageURLs
	fs.StringVar(&urls.storage, "storage-url", "", "`URL` of the Storage API, https://host[:port] (required)")
	fs.StringVar(&urls.clone, "clone-url", "", "the store's -public-url, a `URL` https://host[:port] that git clones from, which the page of a repository's root directory shows; the default is -storage-public-url")
	fs.StringVar(&urls.sshLogin, "ssh-login-storage-url", "", "the store's public `URL` https://host[:port] for the SSH login keys link; needs sign-in, a different host from -public-url and storage pods that serve the page")
	return &urls
}

// checkFlags checks the flags and returns whether sign-in is enabled and the clone origin.
func checkFlags(fs *flag.FlagSet, ac *authConfig, pc profileConfig, prc *pullConfig, urls *storageURLs) (bool, string, error) {
	signIn, msg := ac.check()
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "ssh-login-storage-url" {
			target, problem := storageLinkOrigin(f.Name, urls.sshLogin, ac.publicURL)
			if problem != "" {
				msg = problem
			} else {
				urls.sshLogin = target + "/-/ssh/login"
			}
		}
	})
	if m := prc.check(fs, pc.dsnFile, ac.publicURL); m != "" {
		msg = m
	}
	if pc.dsnFile != "" && !signIn {
		msg = "-database-dsn-file needs sign-in, because only a sign-in assigns profiles"
	}
	if m := checkURL("storage-url", urls.storage); m != "" {
		msg = m
	}
	if fs.NArg() > 0 {
		msg = fmt.Sprintf("unexpected argument %q", fs.Arg(0))
	}
	clone, err := cloneOrigin(urls.clone, prc.storagePublicURL)
	if err != nil {
		msg = "-clone-url " + err.Error()
	}
	if msg != "" {
		_, _ = fmt.Fprintln(fs.Output(), msg)
		fs.Usage()
		return false, "", errUsage
	}
	return signIn, clone, nil
}

// cloneOrigin returns the origin of flag, or storagePublicURL if flag is empty.
func cloneOrigin(flag, storagePublicURL string) (string, error) {
	if flag == "" {
		return storagePublicURL, nil
	}
	o, err := parseOrigin(flag)
	if err != nil {
		return "", err
	}
	return o.String(), nil
}

// serveHTTP serves h on ln until ctx ends, then waits for running requests.
// The write timeout covers the longest request, a form that registers in storage. It
// has 10 seconds to be read, 95 to do its work and 10 more to record a refusal. The
// API allows 90 for the work, and a page 40, so a slow client has time to read it.
func serveHTTP(ctx context.Context, ln net.Listener, h http.Handler) error {
	srv := &http.Server{
		Handler:        h,
		ReadTimeout:    10 * time.Second,
		WriteTimeout:   2 * time.Minute,
		IdleTimeout:    2 * time.Minute,
		MaxHeaderBytes: 32 << 10,

		// Requests get the observers in ctx, and shutdown lets them finish.
		BaseContext: func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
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
