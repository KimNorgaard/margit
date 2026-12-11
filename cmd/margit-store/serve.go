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
	"slices"
	"strings"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"golang.org/x/oauth2/google"

	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/gcs"
	"github.com/KimNorgaard/margit/internal/objectstore/s3"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/transport/smarthttp"
)

const (
	storeS3        = "s3"
	storeGCS       = "gcs"
	gcsEndpoint    = "https://storage.googleapis.com"
	gcsScope       = "https://www.googleapis.com/auth/devstorage.read_write"
	publishTimeout = 30 * time.Second
)

type config struct {
	listen      string
	store       string
	bucket      string
	s3Endpoint  string
	s3PathStyle bool
	keyDir      string
	trusted     []string
	cacheDir    string
}

type store interface {
	objectstore.Getter
	objectstore.Putter
}

func parseFlags(args []string, stderr io.Writer) (config, error) {
	var c config
	var trusted string
	fs := flag.NewFlagSet("margit-store serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&c.listen, "listen", ":8080", "HTTP listen `address`")
	fs.StringVar(&c.store, "store", "", "object store, s3 or gcs (required)")
	fs.StringVar(&c.bucket, "bucket", "", "bucket name (required)")
	fs.StringVar(&c.s3Endpoint, "s3-endpoint", "", "endpoint `URL` of an S3-compatible store")
	fs.BoolVar(&c.s3PathStyle, "s3-path-style", false, "use path-style S3 addressing")
	fs.StringVar(&c.keyDir, "signing-key-dir", "", "`directory` with the signing private keys (required)")
	fs.StringVar(&c.cacheDir, "cache-dir", "/var/lib/margit/repos", "`directory` for the repository cache, the same on every pod")
	fs.StringVar(&trusted, "trusted-key-ids", "", "comma-separated trusted signing key `IDs` (required)")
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
	for _, f := range []struct{ name, v string }{
		{"store", c.store}, {"bucket", c.bucket}, {"signing-key-dir", c.keyDir}, {"trusted-key-ids", trusted},
	} {
		if f.v == "" {
			return fail("-%s is required", f.name)
		}
	}
	if c.store != storeS3 && c.store != storeGCS {
		return fail("-store must be s3 or gcs, not %q", c.store)
	}
	var s3Flag string
	fs.Visit(func(f *flag.Flag) {
		if strings.HasPrefix(f.Name, "s3-") {
			s3Flag = f.Name
		}
	})
	if c.store == storeGCS && s3Flag != "" {
		return fail("-%s doesn't apply to -store=gcs", s3Flag)
	}
	c.trusted = strings.Split(trusted, ",")
	for _, id := range c.trusted {
		if len(id) != 96 || strings.Trim(id, "0123456789abcdef") != "" {
			return fail("key ID %q isn't 96 lowercase hex characters", id)
		}
	}
	return c, nil
}

func serve(ctx context.Context, args []string, stderr io.Writer) error {
	c, err := parseFlags(args, stderr)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewJSONHandler(stderr, nil))

	// The signer, trust check and cache cleanup need no network, so a bad
	// Secret, trust list or cache directory fails before the pod touches the
	// bucket.
	signer, err := signing.LoadSigner(c.keyDir)
	if err != nil {
		return err
	}
	for _, k := range signer.PublicKeys() {
		if id := signing.KeyID(k); !slices.Contains(c.trusted, id) {
			return fmt.Errorf("own signing key %s isn't in -trusted-key-ids", id)
		}
	}
	if err := cache.Clean(c.cacheDir); err != nil {
		return err
	}

	st, err := newStore(ctx, c)
	if err != nil {
		return err
	}
	if err := objectstore.Probe(ctx, st); err != nil {
		return err
	}
	pctx, cancel := context.WithTimeout(ctx, publishTimeout)
	err = signing.Publish(pctx, st, signer.PublicKeys())
	cancel()
	if err != nil {
		return fmt.Errorf("publish signing keys: %w", err)
	}

	// The listener opens only now, so a TCP readiness probe reports ready
	// after the CAS probe and key publishing.
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", c.listen)
	if err != nil {
		return err
	}
	log.InfoContext(ctx, "serving", "addr", ln.Addr().String())
	// DenyAll answers 401 to every git request until authorization (#18)
	// exists.
	h := smarthttp.New(st, cache.New(c.cacheDir, st), smarthttp.DenyAll, log)
	return serveHTTP(ctx, ln, h)
}

func newStore(ctx context.Context, c config) (store, error) {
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
