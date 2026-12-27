package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
)

// accountInitTimeout bounds the whole initialization, with the read-backs of
// uncertain writes.
const accountInitTimeout = 3 * time.Minute

func accountCmd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) > 0 {
		switch args[0] {
		case initCommand:
			return initAccounts(ctx, args[1:], stdout, stderr)
		case "confirm-init":
			return confirmAccounts(ctx, args[1:], stderr)
		case "recover":
			return recoverAccounts(ctx, args[1:], stdout, stderr)
		case "add":
			return addAccount(ctx, args[1:], stdout, stderr)
		}
	}
	_, _ = fmt.Fprintln(stderr, "usage: margit-store account init|confirm-init|recover|add [flags]")
	return errUsage
}

type accountInitConfig struct {
	storeConfig

	// keyDir is empty for confirm-init, and confirm-init and add set pinFile.
	// Only confirm-init sets schemaVersion.
	keyDir        string
	pinFile       string
	schemaVersion uint

	trusted  []string
	revoked  []string
	accounts accounts.Config
	archive  archiveConfig
}

// parseAccountInit parses the flags of account init and generates the IDs of
// the new directory.
func parseAccountInit(args []string, stderr io.Writer) (accountInitConfig, error) {
	return parseAccountFlags(args, stderr, false)
}

// parseAccountFlags parses the flags of account init, or of confirm-init if
// confirm is set. The caller replaces the generated IDs by those of the pin for
// confirm-init.
func parseAccountFlags(args []string, stderr io.Writer, confirm bool) (accountInitConfig, error) {
	now := time.Now()
	c := accountInitConfig{accounts: accounts.Config{DirectoryID: ulid.New(now), Epoch: ulid.New(now), StartGeneration: 1}}
	var fresh, namespace, clients, fenced bool
	name := "margit-store account init"
	if confirm {
		name = "margit-store account confirm-init"
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	check := addAccountFlags(fs, &c)
	if confirm {
		fs.StringVar(&c.pinFile, "pin-file", "", "`file` with the unchanged standard output of account init (required)")
		fs.UintVar(&c.schemaVersion, "schema-version", 2, "schema version of the directory, 1 only if an older build ran the interrupted account init")
		fs.BoolVar(&fenced, "confirm-fenced-writers", false, "confirm that nothing can write the account directory, including delayed writes of account init (required)")
	} else {
		fs.StringVar(&c.keyDir, "signing-key-dir", "", "`directory` with the signing private keys (required)")
	}
	fs.BoolVar(&fresh, "confirm-fresh-install", false, "confirm that this deployment never had an account directory before this initialization (required)")
	fs.BoolVar(&namespace, "confirm-common-namespace", false, "confirm that the issuer gives a person the same sub for every client (required)")
	fs.BoolVar(&clients, "confirm-complete-client-set", false, "confirm that the client IDs given are all the OIDC clients of this deployment (required)")
	if err := fs.Parse(args); err != nil {
		return c, errUsage
	}
	fail := func(format string, a ...any) (accountInitConfig, error) {
		_, _ = fmt.Fprintf(stderr, format+"\n", a...)
		fs.Usage()
		return c, errUsage
	}

	if fs.NArg() > 0 {
		return fail("unexpected argument %q", fs.Arg(0))
	}
	if confirm && (c.pinFile == "" || !fenced) {
		return fail("-pin-file and -confirm-fenced-writers are required")
	}
	if confirm && c.schemaVersion != 1 && c.schemaVersion != 2 {
		return fail("-schema-version must be 1 or 2")
	}
	if !confirm && c.keyDir == "" {
		return fail("-signing-key-dir is required")
	}
	if msg := check(); msg != "" {
		return fail("%s", msg)
	}
	if !fresh || !namespace || !clients {
		return fail("-confirm-fresh-install, -confirm-common-namespace and -confirm-complete-client-set are required")
	}
	return c, nil
}

// addAccountFlags adds the flags that all account commands share to fs. After
// fs.Parse, check completes c and returns what is wrong with these flags, or "".
// c.accounts needs valid IDs by then.
func addAccountFlags(fs *flag.FlagSet, c *accountInitConfig) (check func() string) {
	var trusted, revoked string
	addStoreFlags(fs, &c.storeConfig)
	fs.StringVar(&trusted, "trusted-key-ids", "", "the pods' -trusted-key-ids (required)")
	fs.StringVar(&revoked, "revoked-key-ids", "", "the pods' -revoked-key-ids")
	fs.StringVar(&c.accounts.Issuer, "oidc-issuer", "", "the pods' -oidc-issuer (required)")
	fs.StringVar(&c.accounts.BrowserClientID, "oidc-client-id", "", "the pods' -oidc-client-id (required)")
	fs.StringVar(&c.accounts.CLIClientID, "oidc-cli-client-id", "", "the pods' -oidc-cli-client-id (required)")
	fs.StringVar(&c.accounts.ForgeClientID, "oidc-forge-client-id", "", "the pods' -oidc-forge-client-id, if they set it")
	addArchiveFlags(fs, &c.archive, "required")

	return func() string {
		if msg := checkStoreFlags(fs, c.storeConfig); msg != "" {
			return msg
		}
		if msg := c.setKeyIDs(trusted, revoked); msg != "" {
			return msg
		}
		if err := c.accounts.Validate(); err != nil {
			return err.Error()
		}
		return c.archive.check(fs, c.bucket)
	}
}

// setKeyIDs sets c.trusted and c.revoked from the values of -trusted-key-ids and
// -revoked-key-ids, and returns what is wrong with them, or "".
func (c *accountInitConfig) setKeyIDs(trusted, revoked string) string {
	if trusted == "" {
		return "-trusted-key-ids is required"
	}
	var err error
	if c.trusted, err = keyIDs(trusted); err != nil {
		return "-trusted-key-ids: " + err.Error()
	}
	if c.revoked, err = keyIDs(revoked); err != nil {
		return "-revoked-key-ids: " + err.Error()
	}
	for _, id := range c.revoked {
		if slices.Contains(c.trusted, id) {
			return "key ID " + id + " is in both -trusted-key-ids and -revoked-key-ids"
		}
	}
	return ""
}

// initAccounts creates the empty version 2 account directory of a fresh
// deployment. It doesn't enable accounts. See
// docs/adr/0079-storage-account-directory.md and
// docs/adr/0083-account-suspension.md.
func initAccounts(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	c, err := parseAccountInit(args, stderr)
	if err != nil {
		return err
	}
	signer, err := loadAccountSigner(c)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, accountInitTimeout)
	defer cancel()
	b, err := newAccountBootstrap(ctx, c)
	if err != nil {
		return err
	}
	b.signer = signer
	return b.run(ctx, stdout, stderr)
}

// loadAccountSigner loads the signing keys of c, which c must trust.
func loadAccountSigner(c accountInitConfig) (*signing.Signer, error) {
	signer, err := signing.LoadSigner(c.keyDir)
	if err != nil {
		return nil, err
	}
	for _, k := range signer.PublicKeys() {
		if id := signing.KeyID(k); !slices.Contains(c.trusted, id) {
			return nil, fmt.Errorf("signing key %s in -signing-key-dir isn't in -trusted-key-ids", id)
		}
	}
	return signer, nil
}

// newAccountBootstrap opens both buckets with their separate credentials. The
// result has no signer.
func newAccountBootstrap(ctx context.Context, c accountInitConfig) (accountBootstrap, error) {
	creds, err := readArchiveCredentials(ctx, c.archive.credentialsFile)
	if err != nil {
		return accountBootstrap{}, err
	}
	live, err := newLiveStore(ctx, c.storeConfig, creds.AccessKeyID)
	if err != nil {
		return accountBootstrap{}, err
	}
	return accountBootstrap{
		live:     live,
		archive:  newArchive(c.archive, creds, archiveHTTPClient().Do),
		verifier: signing.NewVerifier(live, c.trusted, c.revoked),
		config:   c.accounts,

		schemaVersion: c.schemaVersion,
	}, nil
}

// liveStore is what the account commands use of the live bucket.
type liveStore interface {
	objectstore.Getter
	objectstore.Putter
}

// archiveStore is the backup bucket. Its Get returns an object only after confirming
// unexpired COMPLIANCE retention for the exact version read.
type archiveStore interface {
	objectstore.Getter
	objectstore.Putter

	// CheckDefaultRetention returns an error unless the bucket puts a COMPLIANCE
	// retention on new objects. The default can change before the next write.
	CheckDefaultRetention(ctx context.Context) error

	// RetainedUntil returns the end of the retention of the object that the last
	// successful Get returned. It must not run concurrently with Get.
	RetainedUntil() time.Time
}

// accountBootstrap creates or confirms the first generation of the epoch that
// config pins.
type accountBootstrap struct {
	live    liveStore
	archive archiveStore

	// signer is nil for confirm-init, which signs nothing.
	signer   *signing.Signer
	verifier *signing.Verifier
	config   accounts.Config

	// schemaVersion is the directory version that confirm accepts, 1 or 2. run
	// ignores it, because no new directory may have version 1.
	schemaVersion uint
}

// run creates a version 2 directory. It prints the pin to stdout before it writes
// anything. Only a nil error means that the directory is live and its archive
// record is under retention.
func (b accountBootstrap) run(ctx context.Context, stdout, stderr io.Writer) error {
	if err := b.preflight(ctx); err != nil {
		return err
	}
	archive, err := accounts.NewArchiveStoreV2(accounts.ArchiveOptions{Store: b.archive, Verifier: b.verifier, Config: b.config})
	if err != nil {
		return err
	}
	repo, err := accounts.NewV2(accounts.Options{
		Store: b.live, Signer: b.signer, Verifier: b.verifier, Archive: archive, Config: b.config, Now: time.Now,
	})
	if err != nil {
		return err
	}

	// A write whose reply is lost can still land, and only its pin makes that
	// directory usable.
	c := b.config
	if _, err := io.WriteString(stdout, formatPin(c)); err != nil {
		return fmt.Errorf("print the pin, nothing was written: %w", err)
	}

	// Some errors after the live write look like those before it, so none of them
	// claims that nothing was written. A pod that loads the directory finishes the
	// export but checks no retention.
	record := archiveRecordKey(c)
	if _, err := repo.Initialize(ctx, wal.Actor{Subject: operator}); err != nil {
		return fmt.Errorf("account init did not succeed, but the directory with the printed pin may exist; keep the pin and inspect %s before another attempt; if the directory exists, make sure that archive object %s gets a COMPLIANCE retention before a pod uses the pin: %w", accounts.Key, record, err)
	}

	// The last archive read of Initialize compared the record byte for byte, so
	// this is the retention of those bytes.
	until := b.archive.RetainedUntil()
	_, err = fmt.Fprintf(stderr, "created and archived the account directory, archive object %s is under COMPLIANCE retention until %s\n", record, until.UTC().Format(time.RFC3339))
	return err
}

const pinFormat = "directory_id=%s\nepoch=%s\nstart_generation=%d\nissuer=%q\nbrowser_client_id=%q\ncli_client_id=%q\nforge_client_id=%q\n"

// formatPin returns the pin that account init and account recover print and
// loadPin accepts.
func formatPin(c accounts.Config) string {
	return fmt.Sprintf(pinFormat,
		c.DirectoryID, c.Epoch, c.StartGeneration, c.Issuer, c.BrowserClientID, c.CLIClientID, c.ForgeClientID)
}

// archiveRecordKey returns the key of the first record of the epoch that c
// pins. See docs/spec/03-bucket-layout.md, section 4.5.
func archiveRecordKey(c accounts.Config) string {
	return fmt.Sprintf("accounts/%s/%s/%020d", c.DirectoryID, c.Epoch, c.StartGeneration)
}

// preflight refuses, before anything is written, what would leave a directory
// without protection or replace an installation.
func (b accountBootstrap) preflight(ctx context.Context) error {
	if err := b.checkSigner(ctx); err != nil {
		return err
	}
	if err := checkMissing(ctx, b.live, accounts.Key); err != nil {
		return fmt.Errorf("live bucket: account init never replaces a directory: %w", err)
	}
	return b.checkArchive(ctx)
}

// checkSigner refuses signing keys that a pod couldn't verify. Without it an
// unpublished key would be found only after the audit intent is written.
func (b accountBootstrap) checkSigner(ctx context.Context) error {
	msg := []byte("margit-store account preflight\x00" + b.config.DirectoryID)
	sigs, err := b.signer.Sign(msg)
	if err != nil {
		return err
	}
	if err := b.verifier.VerifyTrusted(ctx, msg, sigs); err != nil {
		return fmt.Errorf("check the signing keys against %s, where margit-store serve publishes them: %w", signing.KeySetKey, err)
	}
	return nil
}

// checkArchive refuses an archive bucket that is a margit bucket or that puts no
// retention on new objects.
func (b accountBootstrap) checkArchive(ctx context.Context) error {
	// A live bucket that serves pods has a key set. Finding one here also catches
	// an alias of the live bucket under another name.
	if err := checkMissing(ctx, b.archive, signing.KeySetKey); err != nil {
		return fmt.Errorf("-archive-bucket must not be a margit bucket, and its credentials must be able to tell that an object is missing (s3:ListBucket): %w", err)
	}
	if err := b.archive.CheckDefaultRetention(ctx); err != nil {
		return fmt.Errorf("-archive-bucket: %w", err)
	}
	return nil
}

// checkMissing returns nil only if the store says that key doesn't exist.
func checkMissing(ctx context.Context, g objectstore.Getter, key string) error {
	o, err := g.Get(ctx, key, "")
	switch {
	case err == nil:
		_ = o.Body.Close()
		return fmt.Errorf("%s exists", key)
	case errors.Is(err, objectstore.ErrNotFound):
		return nil
	}
	return err
}

const archiveEndpointFlag = "archive-endpoint"

type archiveConfig struct {
	bucket          string
	region          string
	credentialsFile string

	// endpoint is the origin of an S3-compatible store, or "" for AWS.
	endpoint string
}

// addArchiveFlags adds the archive flags to fs. required says in the usage text
// when they are.
func addArchiveFlags(fs *flag.FlagSet, c *archiveConfig, required string) {
	fs.StringVar(&c.bucket, "archive-bucket", "", "S3 `bucket` for the recovery copy, with a default Object Lock retention in COMPLIANCE mode ("+required+")")
	fs.StringVar(&c.region, "archive-region", "", "`region` of -archive-bucket, which requests are signed for ("+required+")")
	fs.StringVar(&c.endpoint, archiveEndpointFlag, "", "https `origin` of an S3-compatible store that holds -archive-bucket, addressed path-style, instead of AWS")
	fs.StringVar(&c.credentialsFile, "archive-credentials-file", "", "AWS shared credentials `file` whose default profile holds the static keys for -archive-bucket ("+required+")")
}

// check returns what is wrong with the archive flags in fs, or "".
func (c archiveConfig) check(fs *flag.FlagSet, liveBucket string) string {
	const lower = "abcdefghijklmnopqrstuvwxyz0123456789-"

	// An empty value, as from an unset variable, must not send the archive to AWS.
	endpointSet := false
	fs.Visit(func(f *flag.Flag) { endpointSet = endpointSet || f.Name == archiveEndpointFlag })

	switch {
	case endpointSet && !isHTTPSOrigin(c.endpoint):
		// The value can hold a password, so the message leaves it out.
		return "-archive-endpoint must be https://host[:port] in lower case, with no user, path, query or fragment"
	case c.bucket == "" || c.region == "" || c.credentialsFile == "":
		return "-archive-bucket, -archive-region and -archive-credentials-file are required"
	case c.bucket == liveBucket:
		return "-archive-bucket must not be -bucket"
	case strings.Trim(c.bucket, lower+".") != "":
		// An ARN can name an access point of the live bucket.
		return "-archive-bucket must be a plain bucket name"
	case strings.Trim(c.region, lower) != "":
		return "-archive-region must be a region name, such as eu-north-1"
	}
	return ""
}

// isHTTPSOrigin reports whether v is exactly https://host[:port], where host is
// a lowercase DNS name or an IP address.
func isHTTPSOrigin(v string) bool {
	u, err := url.Parse(v)

	// The comparison refuses everything else a URL can hold, and any escape that
	// url.Parse decoded.
	if err != nil || v != "https://"+u.Host || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.ParseUint(p, 10, 16); err != nil || n == 0 {
			return false
		}
	}
	host := u.Hostname()
	if strings.Contains(host, ":") {
		_, err := netip.ParseAddr(host)
		return err == nil
	}
	return host != "" && strings.Trim(host, "abcdefghijklmnopqrstuvwxyz0123456789-.") == ""
}
