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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"golang.org/x/oauth2/google"

	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn/oidc"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/eventbridge"
	"github.com/KimNorgaard/margit/internal/maintenance"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/gcs"
	"github.com/KimNorgaard/margit/internal/objectstore/s3"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/transport/hook"
	"github.com/KimNorgaard/margit/internal/transport/smarthttp"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	storeS3        = "s3"
	storeGCS       = "gcs"
	gcsEndpoint    = "https://storage.googleapis.com"
	gcsScope       = "https://www.googleapis.com/auth/devstorage.read_write"
	publishTimeout = 30 * time.Second
)

type storeConfig struct {
	store       string
	bucket      string
	s3Endpoint  string
	s3PathStyle bool
}

type config struct {
	storeConfig
	listen      string
	keyDir      string
	tokenKeyDir string
	trusted     []string
	revoked     []string
	cacheDir    string
	maxPushes   int
	oidc        oidcConfig
	webhooks    []eventbridge.Webhook
}

type store interface {
	objectstore.Getter
	objectstore.Putter
	objectstore.Lister
}

func parseFlags(args []string, stderr io.Writer) (config, error) {
	var c config
	var trusted, revoked, webhooks string
	fs := flag.NewFlagSet("margit-store serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&c.listen, "listen", ":8080", "HTTP listen `address`")
	addStoreFlags(fs, &c.storeConfig)
	fs.StringVar(&c.keyDir, "signing-key-dir", "", "`directory` with the signing private keys (required)")
	fs.StringVar(&c.tokenKeyDir, "token-key-dir", "", "`directory` with the access token keys (required)")
	fs.StringVar(&c.cacheDir, "cache-dir", "/var/lib/margit/repos", "`directory` for the repository cache, the same on every pod")
	fs.IntVar(&c.maxPushes, "max-pushes", 4, "`number` of pushes that may run at once on this pod")
	fs.StringVar(&trusted, "trusted-key-ids", "", "comma-separated trusted signing key `IDs` (required)")
	fs.StringVar(&revoked, "revoked-key-ids", "", "comma-separated revoked signing key `IDs`, trusted only for endorsed messages")
	addOIDCFlags(fs, &c.oidc)
	fs.StringVar(&webhooks, "webhooks", "", "JSON `file` with the webhooks that get push events")
	if err := fs.Parse(args); err != nil {
		return c, errUsage
	}
	fail := func(format string, a ...any) (config, error) {
		_, _ = fmt.Fprintf(stderr, format+"\n", a...)
		fs.Usage()
		return c, errUsage
	}

	if fs.NArg() > 0 {
		return fail("unexpected argument %q", fs.Arg(0))
	}
	if msg := checkStoreFlags(fs, c.storeConfig); msg != "" {
		return fail("%s", msg)
	}
	for _, f := range []struct{ name, v string }{
		{"signing-key-dir", c.keyDir}, {"token-key-dir", c.tokenKeyDir}, {"trusted-key-ids", trusted},
	} {
		if f.v == "" {
			return fail("-%s is required", f.name)
		}
	}
	if c.maxPushes < 1 {
		return fail("-max-pushes must be at least 1")
	}
	c.trusted = strings.Split(trusted, ",")
	if revoked != "" {
		c.revoked = strings.Split(revoked, ",")
	}
	for _, id := range append(slices.Clone(c.trusted), c.revoked...) {
		if len(id) != 96 || strings.Trim(id, "0123456789abcdef") != "" {
			return fail("key ID %q isn't 96 lowercase hex characters", id)
		}
	}
	for _, id := range c.revoked {
		if slices.Contains(c.trusted, id) {
			return fail("key ID %s is in both -trusted-key-ids and -revoked-key-ids", id)
		}
	}
	if msg := checkOIDCFlags(fs, &c.oidc); msg != "" {
		return fail("%s", msg)
	}
	if msg := checkPublicURL(fs, &c.oidc.publicURL, c.oidc.issuer != "" || webhooks != ""); msg != "" {
		return fail("%s", msg)
	}

	// An error in the file isn't a usage error.
	if webhooks != "" {
		var err error
		if c.webhooks, err = eventbridge.LoadConfig(webhooks); err != nil {
			return c, err
		}
	}
	return c, nil
}

func addStoreFlags(fs *flag.FlagSet, c *storeConfig) {
	fs.StringVar(&c.store, "store", "", "object store, s3 or gcs (required)")
	fs.StringVar(&c.bucket, "bucket", "", "bucket name (required)")
	fs.StringVar(&c.s3Endpoint, "s3-endpoint", "", "endpoint `URL` of an S3-compatible store")
	fs.BoolVar(&c.s3PathStyle, "s3-path-style", false, "use path-style S3 addressing")
}

// checkStoreFlags returns what is wrong with the store flags, or "".
func checkStoreFlags(fs *flag.FlagSet, c storeConfig) string {
	if c.store == "" || c.bucket == "" {
		return "-store and -bucket are required"
	}
	if c.store != storeS3 && c.store != storeGCS {
		return fmt.Sprintf("-store must be s3 or gcs, not %q", c.store)
	}
	var s3Flag string
	fs.Visit(func(f *flag.Flag) {
		if strings.HasPrefix(f.Name, "s3-") {
			s3Flag = f.Name
		}
	})
	if c.store == storeGCS && s3Flag != "" {
		return fmt.Sprintf("-%s doesn't apply to -store=gcs", s3Flag)
	}
	return ""
}

func serve(ctx context.Context, args []string, stderr io.Writer) error {
	c, err := parseFlags(args, stderr)
	if err != nil {
		return err
	}
	log := slog.New(requestid.LogHandler{Handler: slog.NewJSONHandler(stderr, nil)})

	// The signer, trust check and cache cleanup need no network, so a bad
	// Secret, trust list or cache directory fails before the pod touches the
	// bucket.
	signer, err := signing.LoadSigner(c.keyDir)
	if err != nil {
		return err
	}
	tokenKeys, err := token.LoadKeys(c.tokenKeyDir)
	if err != nil {
		return err
	}
	var setup authSetup
	if c.oidc.issuer != "" {
		if setup, err = readOIDCFiles(c.oidc, tokenKeys); err != nil {
			return err
		}
	}
	for _, k := range signer.PublicKeys() {
		if id := signing.KeyID(k); !slices.Contains(c.trusted, id) {
			return fmt.Errorf("own signing key %s isn't in -trusted-key-ids", id)
		}
	}
	cacheDir, err := prepareCacheDir(c.cacheDir)
	if err != nil {
		return err
	}

	st, err := newStore(ctx, c.storeConfig)
	if err != nil {
		return err
	}
	revs := token.NewRevocationCache(st, time.Now)
	aw := audit.NewWriter(st, signer, time.Now)
	var auth http.Handler
	if c.oidc.issuer != "" {
		if auth, err = setup.handler(ctx, revs, aw, oidc.NewHTTPClient(), log); err != nil {
			return err
		}
	}
	if err := prepareStore(ctx, st, signer, aw); err != nil {
		return err
	}

	// The listener opens only now, so a TCP readiness probe reports ready
	// after the CAS probe, key publishing and the revocations exist.
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", c.listen)
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	run := filepath.Join(cacheDir, runDir)
	hooks, err := hook.Listen(ctx, run, exe, log)
	if err != nil {
		return err
	}
	defer func() { _ = hooks.Close() }()

	log.InfoContext(ctx, "serving", "addr", ln.Addr().String())
	authorizer := builtin.New()
	nudge, stop := startBridge(ctx, st, c, log)
	defer stop()
	defer startMaintenance(ctx, st, run, log)()
	h := smarthttp.New(smarthttp.Config{
		Store:     st,
		Cache:     cache.New(cacheDir, st),
		WAL:       wal.NewWriter(st, signer, time.Now),
		Hooks:     hooks,
		SpoolDir:  run,
		Authn:     &token.Authenticator{Keys: tokenKeys, Revocations: revs, Now: time.Now},
		Authz:     authorizer,
		Admit:     policy.New(authorizer),
		Log:       log,
		Committed: nudge,
		MaxPushes: c.maxPushes,
	})
	return serveHTTP(ctx, ln, requestid.Middleware(withAuth(h, auth)))
}

// startBridge delivers push events to webhooks until ctx ends or stop is
// called. nudge, nil without webhooks, reports a committed push. stop returns
// once the bridge has released its lease.
func startBridge(ctx context.Context, st store, c config, log *slog.Logger) (nudge func(repoID, org, repo string), stop func()) {
	if len(c.webhooks) == 0 {
		return nil, func() {}
	}
	bridge := eventbridge.New(eventbridge.Config{
		Store:     st,
		Verifier:  signing.NewVerifier(st, c.trusted, c.revoked),
		Webhooks:  c.webhooks,
		Sender:    eventbridge.NewSender(version()),
		PublicURL: c.oidc.publicURL,
		Log:       log,
		Now:       time.Now,
	})
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		bridge.Run(ctx)
		close(done)
	}()
	return bridge.Nudge, func() {
		cancel()
		<-done
	}
}

// startMaintenance compacts repositories while this pod holds the
// maintenance lease. Compactions build packs under run. The returned stop
// returns once the lease is written free.
func startMaintenance(ctx context.Context, st store, run string, log *slog.Logger) (stop func()) {
	m := maintenance.New(maintenance.Config{
		Store:     st,
		Compactor: compact.New(st, run, time.Now),
		Log:       log,
		Now:       time.Now,
	})
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		m.Run(ctx)
		close(done)
	}()
	return func() {
		cancel()
		<-done
	}
}

// prepareStore probes the bucket, publishes the signing keys and creates the
// token revocations.
func prepareStore(ctx context.Context, st store, signer *signing.Signer, aw *audit.Writer) error {
	if err := objectstore.Probe(ctx, st); err != nil {
		return err
	}
	if err := publishKeys(ctx, st, signer, aw); err != nil {
		return err
	}
	pctx, cancel := context.WithTimeout(ctx, publishTimeout)
	err := token.EnsureRevocations(pctx, st, time.Now())
	cancel()
	if err != nil {
		return fmt.Errorf("create token revocations: %w", err)
	}
	return nil
}

// publishKeys adds the signer's public keys to the key set and records each
// key its write adds. The events come after the keys, because they are signed
// with them. A crash in between, or a write whose reply is lost, loses the
// events, and the next start finds the keys present ([ADR 0026]).
//
// [ADR 0026]: docs/adr/0026-audit-log.md
func publishKeys(ctx context.Context, st store, signer *signing.Signer, aw *audit.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	added, err := signing.Publish(ctx, st, signer.PublicKeys())
	if err != nil {
		return fmt.Errorf("publish signing keys: %w", err)
	}
	host, err := os.Hostname()
	if err != nil {
		return fmt.Errorf("hostname: %w", err)
	}
	for _, k := range added {
		err := aw.Write(ctx, &margitv1.AuditEvent{
			Actor: "pod:" + host,
			Body: &margitv1.AuditEvent_SigningKeyAdded{SigningKeyAdded: &margitv1.SigningKeyAdded{
				KeyId: signing.KeyID(k), Algorithm: signing.Algorithm(k),
			}},
		})
		if err != nil {
			return fmt.Errorf("record signing key: %w", err)
		}
	}
	return nil
}

// withAuth sends /-/auth/ to auth, when OIDC is on, and the rest to git. No
// organization name starts with "-", so /-/auth/ shadows no repository. A
// prefix check, unlike a ServeMux, leaves git's paths uncleaned.
func withAuth(git, auth http.Handler) http.Handler {
	if auth == nil {
		return git
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/-/auth/") {
			auth.ServeHTTP(w, r)
			return
		}
		git.ServeHTTP(w, r)
	})
}

// runDir holds the hook, its socket and spooled push bodies.
const runDir = ".run"

// prepareCacheDir empties the cache and recreates its run directory. It
// returns the directory as an absolute path with symlinks resolved, because
// git resolves a relative core.hooksPath from the repository and reports the
// quarantine path with symlinks resolved.
func prepareCacheDir(dir string) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if err := cache.Clean(dir); err != nil {
		return "", err
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return "", err
	}
	run := filepath.Join(dir, runDir)
	if err := os.RemoveAll(run); err != nil {
		return "", err
	}
	if err := os.Mkdir(run, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

func newStore(ctx context.Context, c storeConfig) (store, error) {
	if c.store == storeGCS {
		// The token source keeps this context, and requests still running
		// after SIGTERM need token refreshes.
		client, err := google.DefaultClient(context.WithoutCancel(ctx), gcsScope)
		if err != nil {
			return nil, fmt.Errorf("gcs credentials: %w", err)
		}
		return gcs.New(client, gcsEndpoint, c.bucket), nil
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("aws config: %w", err)
	}
	return s3.New(cfg, c.bucket, func(o *awss3.Options) {
		if c.s3Endpoint != "" {
			o.BaseEndpoint = &c.s3Endpoint
		}
		o.UsePathStyle = c.s3PathStyle
	}), nil
}

// serveHTTP serves h on ln until ctx ends, then waits for running requests.
// Kubernetes bounds the wait with the termination grace period.
func serveHTTP(ctx context.Context, ln net.Listener, h http.Handler) error {
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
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
