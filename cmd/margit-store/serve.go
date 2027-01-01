package main

import (
	"cmp"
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
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn/forgeclient"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/eventbridge"
	"github.com/KimNorgaard/margit/internal/gc"
	"github.com/KimNorgaard/margit/internal/gitexec"
	"github.com/KimNorgaard/margit/internal/maintenance"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/gcs"
	"github.com/KimNorgaard/margit/internal/objectstore/s3"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/tracing"
	"github.com/KimNorgaard/margit/internal/transport/hook"
	"github.com/KimNorgaard/margit/internal/transport/smarthttp"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/writedeadline"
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
	listen       string
	adminListen  string
	tracing      tracing.Config
	ssh          sshConfig
	keyDir       string
	tokenKeyDir  string
	trusted      []string
	revoked      []string
	cacheDir     string
	cacheMax     int64
	git          gitLimits
	maxPushes    int
	maxReads     int
	sweepWorkers int
	compactions  int
	oidc         oidcConfig
	accounts     accountServeConfig
	webhooks     []eventbridge.Webhook
	giteaStatus  bool
	requiredSSH  []string
	pushCert     pushCertConfig

	// reviewForgeURL is the forge's origin. Empty turns the approval page off.
	reviewForgeURL string

	// browserMerge lets a person merge on a page of the pod, for forgeClients.
	browserMerge bool

	// reviewMarkers maps repository IDs to markers, nil without the flag.
	reviewMarkers map[string]string

	// forgeClients is nil without the flag, which refuses every credential.
	forgeClients *forgeclient.Clients
}

type store interface {
	objectstore.Getter
	objectstore.Putter
	objectstore.Lister
	objectstore.Deleter
}

func parseFlags(args []string, stderr io.Writer) (config, error) {
	var c config
	var trusted, revoked, webhooks, reviewMarkers, forgeClients string
	fs := flag.NewFlagSet("margit-store serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&c.listen, "listen", ":8080", "HTTP listen `address`")
	fs.StringVar(&c.adminListen, "admin-listen", ":8081", "HTTP listen `address` for the probes and metrics")
	addStoreFlags(fs, &c.storeConfig)
	addTraceFlags(fs, &c.tracing)
	addSSHFlags(fs, &c.ssh)
	c.pushCert.addFlags(fs)
	fs.StringVar(&c.keyDir, "signing-key-dir", "", "`directory` with the signing private keys (required)")
	fs.StringVar(&c.tokenKeyDir, "token-key-dir", "", "`directory` with the access token keys (required)")
	fs.StringVar(&c.cacheDir, "cache-dir", "/var/lib/margit/repos", "`directory` for the repository cache, the same on every pod")
	fs.Int64Var(&c.cacheMax, "cache-max-bytes", 0, "`bytes` of cached repositories above which the least recently used are evicted, 0 for no limit")
	addGitFlags(fs, &c.git)
	fs.IntVar(&c.maxPushes, "max-pushes", 4, "`number` of pushes that may run at once on this pod")
	fs.IntVar(&c.maxReads, "max-reads", 16, "`number` of git processes that fetches and Storage API reads may run at once on this pod")
	fs.IntVar(&c.sweepWorkers, "sweep-workers", 16, "`number` of repositories each sweep handles, and each webhook gets events of, at once")
	fs.IntVar(&c.compactions, "max-compactions", 2, "`number` of compactions that may run at once on the maintenance lease holder")
	fs.StringVar(&trusted, "trusted-key-ids", "", "comma-separated trusted signing key `IDs` (required)")
	fs.StringVar(&revoked, "revoked-key-ids", "", "comma-separated revoked signing key `IDs`, trusted only for endorsed messages")
	fs.Func("required-ssh-algorithms", "comma-separated SSH signature `formats` allowed for branch rules (default none)", c.setRequiredSSHAlgorithms)
	addOIDCFlags(fs, &c.oidc)
	addAccountServeFlags(fs, &c.accounts)
	fs.BoolVar(&c.giteaStatus, "gitea-status", false, "serve the Gitea version probe and accept and list commit statuses for display")
	fs.StringVar(&webhooks, "webhooks", "", "JSON `file` with the webhooks that get push events")
	fs.StringVar(&reviewMarkers, "review-markers-file", "", "JSON `file` that maps repository IDs to review markers; doesn't enable review")
	fs.StringVar(&forgeClients, "forge-clients-file", "", "JSON `file` with the ID, secret digests and repository IDs of each forge client")
	fs.StringVar(&c.reviewForgeURL, "review-forge-url", "", "the forge's external `URL`, https://host[:port]; turns on the page where a person approves in the browser, needs -oidc-issuer and -account-pin-file, and doesn't enable review")
	fs.BoolVar(&c.browserMerge, "browser-merge", false, "issue merge tickets and serve the page where a person confirms a merge in the browser; needs -review-forge-url and -forge-clients-file, and doesn't enable review")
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
	if msg := cmp.Or(checkStoreFlags(fs, c.storeConfig), c.git.check(), c.checkLimits(), checkTraceFlags(fs, c.tracing)); msg != "" {
		return fail("%s", msg)
	}
	for _, f := range []struct{ name, v string }{
		{"signing-key-dir", c.keyDir}, {"token-key-dir", c.tokenKeyDir}, {"trusted-key-ids", trusted},
	} {
		if f.v == "" {
			return fail("-%s is required", f.name)
		}
	}
	var err error
	if c.trusted, err = keyIDs(trusted); err != nil {
		return fail("-trusted-key-ids: %v", err)
	}
	if c.revoked, err = keyIDs(revoked); err != nil {
		return fail("-revoked-key-ids: %v", err)
	}
	for _, id := range c.revoked {
		if slices.Contains(c.trusted, id) {
			return fail("key ID %s is in both -trusted-key-ids and -revoked-key-ids", id)
		}
	}
	needsURL := c.oidc.issuer != "" || webhooks != ""
	if msg := cmp.Or(checkOIDCFlags(fs, &c.oidc), checkPublicURL(fs, &c.oidc.publicURL, needsURL), c.accounts.check(fs, c.bucket, c.oidc.issuer), checkFileFlag(fs, "review-markers-file", reviewMarkers), checkFileFlag(fs, "forge-clients-file", forgeClients), checkReviewForgeURL(fs, &c), checkBrowserMerge(&c, forgeClients)); msg != "" {
		return fail("%s", msg)
	}

	if msg := cmp.Or(checkSSHFlags(fs, &c, forgeClients), c.pushCert.check()); msg != "" {
		return fail("%s", msg)
	}

	// An error in a file isn't a usage error.
	err = c.loadFiles(webhooks, reviewMarkers, forgeClients)
	return c, err
}

func (c *config) checkLimits() string {
	for _, f := range []struct {
		name string
		v    int
	}{{"max-pushes", c.maxPushes}, {"max-reads", c.maxReads}, {"sweep-workers", c.sweepWorkers}, {"max-compactions", c.compactions}} {
		if f.v < 1 {
			return "-" + f.name + " must be at least 1"
		}
	}
	if c.cacheMax < 0 {
		return "-cache-max-bytes must not be negative"
	}
	return ""
}

func (c *config) setRequiredSSHAlgorithms(value string) error {
	return setSSHFormats(&c.requiredSSH, value)
}

func setSSHFormats(dst *[]string, value string) error {
	if *dst != nil {
		return errors.New("specify the flag only once")
	}
	for format := range strings.SplitSeq(value, ",") {
		if !sshsig.SupportsFormat(format) {
			return fmt.Errorf("unsupported SSH signature format %q", format)
		}
		if slices.Contains(*dst, format) {
			return fmt.Errorf("duplicate SSH signature format %q", format)
		}
		*dst = append(*dst, format)
	}
	return nil
}

// Pushes and merges share the checker's four slots for live trust reads.
func (c *config) refChecker(setup *authSetup) policy.RefChecker {
	return policy.RefChecker{Signers: policy.NewSignerChecker(setup.signerKeys, setup.repo, c.requiredSSH)}
}

// loadFiles reads the optional files at the given paths into c and skips empty
// paths.
func (c *config) loadFiles(webhooks, reviewMarkers, forgeClients string) (err error) {
	if webhooks != "" {
		if c.webhooks, err = eventbridge.LoadConfig(webhooks); err != nil {
			return err
		}
	}
	if c.reviewMarkers, err = loadReviewMarkers(reviewMarkers); err != nil {
		return err
	}
	c.forgeClients, err = loadForgeClients(forgeClients)
	return err
}

// checkFileFlag returns what is wrong with the optional flag name, or "". An
// empty value, as from an unset variable, must not drop what the file holds.
func checkFileFlag(fs *flag.FlagSet, name, path string) string {
	var set bool
	fs.Visit(func(f *flag.Flag) { set = set || f.Name == name })
	if set && path == "" {
		return "-" + name + " must not be empty"
	}
	return ""
}

// loadReviewMarkers returns the markers in the file at path, or nil without a
// path.
func loadReviewMarkers(path string) (map[string]string, error) {
	if path == "" {
		return nil, nil
	}
	b, err := readSmallFile("-review-markers-file", path, maxReviewMarkers)
	if err != nil {
		return nil, err
	}
	m, err := parseReviewMarkers(b)
	if err != nil {
		return nil, fmt.Errorf("-review-markers-file: %w", err)
	}
	return m, nil
}

// gitLimits are the rlimits of each git process.
type gitLimits struct {
	maxCPU    time.Duration
	maxMemory uint64
}

func addGitFlags(fs *flag.FlagSet, g *gitLimits) {
	fs.DurationVar(&g.maxCPU, "git-max-cpu", time.Hour, "CPU `time` each git process may use")
	fs.Uint64Var(&g.maxMemory, "git-max-memory", 4<<30, "`bytes` of private writable memory (RLIMIT_DATA) each git process may use")
}

// check returns what is wrong with the git limits, or "".
func (g gitLimits) check() string {
	switch {
	case g.maxCPU < time.Second:
		return "-git-max-cpu must be at least 1s"
	case g.maxMemory == 0:
		return "-git-max-memory must be at least 1"
	}
	return ""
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

	// The admin listener opens before startup, so /livez passes while startup
	// waits on the store, and closes after the Git listener has shut down.
	reg := metrics.NewRegistry()
	var ready atomic.Bool
	stopAdmin, err := startAdmin(ctx, c.adminListen, adminHandler(&ready, reg), log)
	if err != nil {
		return err
	}
	defer stopAdmin()
	if c.ssh.hostKey, err = loadSSHHostKey(c.ssh.hostFile); err != nil {
		return err
	}
	if err := c.pushCert.load(); err != nil {
		return err
	}
	return servePod(ctx, c, reg, &ready, log)
}

func servePod(ctx context.Context, c config, reg *metrics.Registry, ready *atomic.Bool, log *slog.Logger) error {
	traces, stopTracing, err := startTracing(ctx, c.tracing, reg, log)
	if err != nil {
		return err
	}
	defer stopTracing()

	signer, tokenKeys, setup, cacheDir, err := loadLocal(c)
	if err != nil {
		return err
	}

	bucket, err := newStore(ctx, c.storeConfig, reg.Histogram("margit_store_request_duration_seconds", "Duration of object store HTTP requests up to the response headers, by method and status code.", metrics.DefBuckets, "method", "code"))
	if err != nil {
		return err
	}
	m := newServeMetrics(reg)
	st := newCountingStore(bucket, m.storeOps)
	setup.sshSignatures = c.ssh.signatures
	if err := setup.openAccounts(ctx, c, signer, log); err != nil {
		return err
	}
	refs := c.refChecker(&setup)
	revs := token.NewRevocationCache(st, time.Now)
	aw := audit.NewWriter(st, signer, time.Now)
	guard, walWriter := newWAL(st, signer, c, reg, log)
	walWriter = walWriter.WithMetrics(m.publish, m.cas)
	setup.useRepos(repoAccess{names.NewCache(st), guard, builtin.New()}, c.reviewForgeURL, revs, walWriter)
	auth, provider, err := setup.handlers(ctx, revs, aw, log)
	if err != nil {
		return err
	}
	if err := prepareStore(ctx, st, signer, aw); err != nil {
		return err
	}
	defer startWarmUp(ctx, setup.repo, log)()

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", c.listen)
	if err != nil {
		return err
	}
	defer func() { _ = ln.Close() }()
	run := filepath.Join(cacheDir, runDir)
	hooks, git, err := startGit(ctx, run, c.git, m.git, log)
	if err != nil {
		return err
	}
	defer func() { _ = hooks.Close() }()

	log.InfoContext(ctx, "serving", "addr", ln.Addr().String())
	authenticator := &token.Authenticator{Keys: tokenKeys, Revocations: revs, Accounts: setup.checker, Now: time.Now}
	reg.GaugeFunc("margit_cache_size_bytes", "Bytes in files under -cache-dir, spooled push bodies included.",
		func() float64 { return float64(dirSize(cacheDir)) })
	nudge, stop := startBridge(ctx, st, c, reg, log)
	defer stop()
	defer startMaintenance(ctx, newMaintainer(st, compact.New(st, git, run, time.Now).WithMetrics(m.cas), c, guard, reg, log, tokenKeys))()
	repos := cache.New(cacheDir, st, guard, cacheOptions(c.cacheMax, reg, log))
	defer startCacheChecks(ctx, repos, log)()
	reads := make(chan struct{}, c.maxReads)
	gitConfig := m.gitHTTP(smarthttp.Config{
		Guard: guard, Names: setup.repos.names, Refs: refs, Cache: repos,
		WAL: walWriter, Hooks: hooks, Git: git, SpoolDir: run, Committed: nudge,
		Authn: authenticator, Authz: setup.repos.authz, Admit: policy.New(setup.repos.authz),
		MaxPushes: c.maxPushes, ReadSlots: reads, Tracing: traces, Log: log,
	})
	c.pushCert.configure(&gitConfig, &setup, refs.Signers)
	apiConfig := storageapi.Config{GiteaStatus: c.giteaStatus, Store: st, Guard: guard, Names: setup.repos.names, Cache: repos, Git: git, Verifier: signing.NewVerifier(st, c.trusted, c.revoked), Tokens: apiTokens{st, aw, tokenKeys, c.oidc.issueKeyID}, Accounts: setup.lookup, AccountStates: setup.checker, ReviewerSecrets: setup.reviewerSecrets, Admit: policy.New(setup.repos.authz), Refs: refs, AccountAdmin: setup.admin, ActorAccounts: setup.actors, SignerKeys: setup.signerKeys, PublicURL: c.oidc.publicURL, WAL: walWriter, Audit: aw, Authn: authenticator, Authz: setup.repos.authz, Log: log, ReadSlots: reads, ReadQueue: m.reads, DecisionSeconds: m.decisions, Tracing: traces, RunDir: run}
	setForgeClients(&apiConfig, c.forgeClients)
	api, sessions, review, err := setup.apiHandlers(provider, st, revs, apiConfig)
	if err != nil {
		return err
	}
	gitHTTP, stopSSH, err := setup.startSSH(ctx, c.ssh, st, revs, gitConfig)
	if err != nil {
		return err
	}
	defer stopSSH()
	h := withAPI(withReview(withSessions(withAuth(gitHTTP, auth), sessions), review), api)
	h = setup.withSSHPage(h, provider, aw, revs, log)
	return serveGitHTTP(ctx, ln, writedeadline.Handler(requestid.Middleware(h), writeIdle), ready)
}

// ADR 0032 keeps readiness unchanged on SIGTERM. A failed listener must
// stop receiving traffic even while SSH commands are draining.
func serveGitHTTP(ctx context.Context, ln net.Listener, h http.Handler, ready *atomic.Bool) error {
	ready.Store(true)
	err := serveHTTP(ctx, ln, h)
	if err != nil && ctx.Err() == nil {
		ready.Store(false)
	}
	return err
}

// newWAL returns the pod's one manifest guard and the WAL writer that reads
// back through it.
func newWAL(st store, signer *signing.Signer, c config, reg *metrics.Registry, log *slog.Logger) (*wal.Guard, *wal.Writer) {
	g := wal.NewGuard(st, signing.NewVerifier(st, c.trusted, c.revoked))
	g.Log = log
	g.Refused = reg.Counter("margit_manifest_refused_total", "Manifests refused because they are corrupt, their seq is below one the pod accepted or committed, or their state differs from the one the entry at their seq signs.")
	g.Refused.Add(0)
	return g, wal.NewWriter(st, g, signer, time.Now).WithReviewMarkers(c.reviewMarkers)
}

// loadLocal loads the keys and OIDC files and prepares the cache. None of it
// needs the network, so a bad Secret, trust list or cache directory fails
// before the pod touches the bucket.
func loadLocal(c config) (signer *signing.Signer, tokenKeys token.Keys, setup authSetup, cacheDir string, err error) {
	if signer, err = signing.LoadSigner(c.keyDir); err != nil {
		return
	}
	if tokenKeys, err = token.LoadKeys(c.tokenKeyDir); err != nil {
		return
	}
	if _, ok := tokenKeys[c.oidc.issueKeyID]; c.oidc.issueKeyID != "" && !ok {
		err = fmt.Errorf("-token-issue-key-id %s isn't in -token-key-dir", c.oidc.issueKeyID)
		return
	}
	if c.oidc.issuer != "" {
		if setup, err = readOIDCFiles(c.oidc, tokenKeys); err != nil {
			return
		}
		if err = setup.readReviewerSecrets(c.accounts); err != nil {
			return
		}
		if err = setup.checkForgeClients(c.forgeClients); err != nil {
			return
		}
		if c.browserMerge {
			setup.mergeClients = c.forgeClients
		}
	}
	for _, k := range signer.PublicKeys() {
		if id := signing.KeyID(k); !slices.Contains(c.trusted, id) {
			err = fmt.Errorf("own signing key %s isn't in -trusted-key-ids", id)
			return
		}
	}
	cacheDir, err = prepareCacheDir(c.cacheDir)
	return
}

// startAdmin serves h on addr until stop is called. It keeps serving after ctx
// ends, so probes and scrapes still answer while running requests finish.
func startAdmin(ctx context.Context, addr string, h http.Handler, log *slog.Logger) (stop func(), err error) {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	actx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan error, 1)
	go func() { done <- serveHTTP(actx, ln, h) }()
	return func() {
		cancel()
		if err := <-done; err != nil {
			log.ErrorContext(ctx, "admin listener", "error", err)
		}
	}, nil
}

// startBridge delivers push events to webhooks until ctx ends or stop is
// called. nudge, nil without webhooks, reports a committed push. stop returns
// once the bridge has released its lease.
func startBridge(ctx context.Context, st store, c config, reg *metrics.Registry, log *slog.Logger) (nudge func(repoID, org, repo string), stop func()) {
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
		Backlog: reg.Gauge("margit_webhook_backlog_entries",
			"WAL entries above each webhook's cursor, summed over its repositories, as the last full sweep read them.", "webhook"),
		SweepSeconds: reg.Histogram("margit_eventbridge_sweep_duration_seconds",
			"Duration of each full event bridge sweep.", []float64{0.1, 0.25, 0.5, 1, 2.5, 5, 10, 25, 60}),
		Workers: c.sweepWorkers,
	})
	ctx, cancel := context.WithCancel(metrics.WithWorkload(ctx, metrics.WorkloadWebhooks))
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

// newMaintainer returns the Maintainer that compacts repositories with cp and
// runs GC.
func newMaintainer(st store, cp *compact.Compactor, c config, guard *wal.Guard, reg *metrics.Registry, log *slog.Logger, keys token.Keys) *maintenance.Maintainer { //nolint:revive // argument-limit: wire the token checks without giving GC the keys.
	return maintenance.New(maintenance.Config{
		Store:     st,
		Compactor: cp,
		GC: gc.New(st, time.Now, log).WithSessionExpiry(func(id string, record []byte) (time.Time, error) {
			return token.SessionExpiry(keys, id, record)
		}).WithObservations(reviewObservations(c, guard, keys)),
		Log: log,
		Now: time.Now,
		CompactSeconds: reg.Histogram("margit_compaction_duration_seconds",
			"Duration of each repository compaction that committed.",
			[]float64{1, 2.5, 5, 10, 25, 60, 120, 300, 600}),
		Workers:        c.sweepWorkers,
		MaxCompactions: c.compactions,
	})
}

// reviewObservations returns what GC needs to collect review nodes. Without an
// issue key, GC records no review state and collects only the nodes of an
// abandoned enable. See docs/adr/0094-review-node-retention.md.
func reviewObservations(c config, guard *wal.Guard, keys token.Keys) gc.Observations {
	o := gc.Observations{
		Markers: c.reviewMarkers,
		Read:    guard.Read,
		Open: func(repoID, id, marker string, record []byte) (*margitv1.ReviewState, error) {
			return token.OpenObservation(keys, repoID, id, marker, record)
		},
	}
	if k, ok := keys[c.oidc.issueKeyID]; ok {
		o.Seal = func(repoID, id, marker string, review *margitv1.ReviewState) ([]byte, error) {
			return token.SealObservation(k, repoID, id, marker, review)
		}
	}
	return o
}

// startMaintenance runs m while this pod holds the maintenance lease. The
// returned stop returns once the lease is written free.
func startMaintenance(ctx context.Context, m *maintenance.Maintainer) (stop func()) {
	ctx, cancel := context.WithCancel(metrics.WithWorkload(ctx, metrics.WorkloadMaintenance))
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

// withSessions sends /-/sessions and the paths below it to sessions, when
// browser sessions are on, and the rest to next.
func withSessions(next, sessions http.Handler) http.Handler {
	if sessions == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/-/sessions" || strings.HasPrefix(r.URL.Path, "/-/sessions/") {
			sessions.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// The Gitea paths live outside /-/api/. Keep the dispatch narrow so
// api/v1/info/refs and api/v1.git/info/refs still go through Smart HTTP.
func withAPI(next, api http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p := r.URL.Path; strings.HasPrefix(p, "/-/api/") || p == "/api/v1/version" || strings.HasPrefix(p, "/api/v1/repos/") {
			api.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// cacheCheckEvery is the pause between two checks of the cache, see
// docs/adr/0061-cache-checks.md. It is a variable so tests can lower it.
var cacheCheckEvery = time.Hour

// startCacheChecks checks c again and again until the returned func stops it.
func startCacheChecks(ctx context.Context, c *cache.Cache, log *slog.Logger) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if err := c.Check(ctx); err != nil {
				log.WarnContext(ctx, "cache check stopped", "error", err)
			}
			select {
			case <-time.After(cacheCheckEvery):
			case <-ctx.Done():
				return
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// cacheOptions returns the options of the repository cache, with its counters
// and durations in reg.
func cacheOptions(maxBytes int64, reg *metrics.Registry, log *slog.Logger) cache.Options {
	evictions := reg.Counter("margit_cache_evictions_total", "Repositories evicted from the cache to stay under -cache-max-bytes.")
	evicted := reg.Counter("margit_cache_evicted_bytes_total", "Bytes of the repositories evicted from the cache.")
	corrupt := reg.Counter("margit_cache_corrupt_total", "Cached files that no longer matched the manifest and were dropped.")
	evictions.Add(0)
	evicted.Add(0)
	corrupt.Add(0)
	return cache.Options{
		MaxBytes: maxBytes,
		OnEvict: func(n int64) {
			evictions.Inc()
			evicted.Add(float64(n))
		},
		OnCorrupt: func(repoID, file string) {
			log.Error("cached file changed on disk, fetching it again", "repo", repoID, "file", file)
			corrupt.Inc()
		},
		LockWait:         reg.Histogram("margit_cache_lock_wait_seconds", "Time requests waited for the lock of a cached repository, by mode and by how the wait ended.", workBuckets, "mode", "result"),
		LockHold:         reg.Histogram("margit_cache_lock_hold_seconds", "Time the lock of a cached repository was held, by mode.", workBuckets, "mode"),
		ReconcileSeconds: reg.Histogram("margit_cache_reconcile_duration_seconds", "Time to check a cached repository against the bucket and download what it lacks, by result.", workBuckets, "result"),
	}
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

// newStore builds the store. h, if set, times each HTTP request.
func newStore(ctx context.Context, c storeConfig, h *metrics.Histogram) (store, error) {
	if c.store == storeGCS {
		// The token source keeps this context, and requests still running
		// after SIGTERM need token refreshes.
		tctx := context.WithValue(context.WithoutCancel(ctx), oauth2.HTTPClient, &http.Client{Timeout: credentialTimeout})
		client, err := google.DefaultClient(tctx, gcsScope)
		if err != nil {
			return nil, fmt.Errorf("gcs credentials: %w", err)
		}

		// DefaultClient copies the timeout, which is for token requests only.
		client.Timeout = 0
		client.Transport = storeTimer{h: h, next: stallGuard{client.Transport.RoundTrip, storeIdle}.Do}
		return gcs.New(client, gcsEndpoint, c.bucket), nil
	}
	cfg, err := loadS3Config(ctx)
	if err != nil {
		return nil, fmt.Errorf("aws config: %w", err)
	}
	return newS3Store(cfg, c, h), nil
}

// loadS3Config reads the AWS configuration of the live bucket. An error can
// quote the environment and the configuration files.
func loadS3Config(ctx context.Context, opts ...func(*awsconfig.LoadOptions) error) (aws.Config, error) {
	opts = append(opts, awsconfig.WithHTTPClient(awshttp.NewBuildableClient().WithTimeout(credentialTimeout)))
	return awsconfig.LoadDefaultConfig(ctx, opts...)
}

// newS3Store builds the live store from cfg, which comes from loadS3Config. h,
// if set, times each HTTP request.
func newS3Store(cfg aws.Config, c storeConfig, h *metrics.Histogram) *s3.Store {
	// The credential providers keep the client with the timeout. The store
	// client drops it and keeps the rest, such as the roots of AWS_CA_BUNDLE.
	if c, ok := cfg.HTTPClient.(*awshttp.BuildableClient); ok {
		cfg.HTTPClient = c.WithTimeout(0)
	}
	return s3.New(cfg, c.bucket, func(o *awss3.Options) {
		if c.s3Endpoint != "" {
			o.BaseEndpoint = &c.s3Endpoint
		}
		o.UsePathStyle = c.s3PathStyle

		// Options run after the SDK has resolved its default client.
		o.HTTPClient = storeTimer{h: h, next: stallGuard{o.HTTPClient.Do, storeIdle}.Do}
	})
}

// writeIdle bounds the time a client of the main listener may accept no
// response bytes. See docs/adr/0050-read-and-request-limits.md.
const writeIdle = 60 * time.Second

// idleTimeout closes keep-alive connections that send no request. There is no
// ReadTimeout or WriteTimeout, because they bound the whole request and would
// cut long clones and pushes.
var idleTimeout = 120 * time.Second

// newHTTPServer returns the server for h. ConnContext lets writedeadline read
// each connection's send buffer.
func newHTTPServer(h http.Handler) *http.Server {
	return &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: idleTimeout, ConnContext: writedeadline.ConnContext}
}

// serveHTTP serves h on ln until ctx ends, then waits for running requests.
// Kubernetes bounds the wait with the termination grace period.
func serveHTTP(ctx context.Context, ln net.Listener, h http.Handler) error {
	srv := newHTTPServer(h)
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

// startGit serves the pre-receive hook under run and returns the Runner that
// starts git with it. It fails when the sandbox can't run git.
func startGit(ctx context.Context, run string, limits gitLimits, seconds *metrics.Histogram, log *slog.Logger) (*hook.Server, *gitexec.Runner, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, nil, err
	}
	hooks, err := hook.Listen(ctx, run, exe, log)
	if err != nil {
		return nil, nil, err
	}
	git := &gitexec.Runner{Exe: exe, Hooks: hooks.HooksDir(), MaxCPU: limits.maxCPU, MaxMemory: limits.maxMemory, Seconds: seconds}
	if err := probeSandbox(ctx, git); err != nil {
		_ = hooks.Close()
		return nil, nil, err
	}
	return hooks, git, nil
}

// probeSandbox runs git --version through the sandbox, so a node that can't
// apply every layer refuses to start and names the step that failed.
func probeSandbox(ctx context.Context, git *gitexec.Runner) error {
	if err := gitexec.Run(git.Command(ctx, "", gitexec.NoAccess, nil, "--version")); err != nil {
		return fmt.Errorf("git sandbox probe: %w", err)
	}
	return nil
}
