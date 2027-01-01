package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/authn/oidc"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/sshlogin"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// archiveCheckTimeout bounds the requests that check the archive bucket before a
// write.
const archiveCheckTimeout = 10 * time.Second

// accountServeConfig holds the account flags of serve. Accounts are off without
// pinFile.
type accountServeConfig struct {
	pinFile string
	mode    accounts.Mode
	archive archiveConfig

	// The active accounts routes refuse every request without reviewerSecretFile.
	reviewerSecretFile     string
	prevReviewerSecretFile string
}

func addAccountServeFlags(fs *flag.FlagSet, c *accountServeConfig) {
	fs.StringVar(&c.pinFile, "account-pin-file", "", "`file` with the unchanged pin that account recover printed; enables accounts")
	fs.StringVar((*string)(&c.mode), "account-provisioning", string(accounts.DefaultMode), "who may bind a person without an account, `mode` restricted, automatic or disabled")
	addArchiveFlags(fs, &c.archive, "required with -account-pin-file")
	fs.StringVar(&c.reviewerSecretFile, "reviewer-secret-file", "", "`file` with the secret the forge sends to the active accounts routes, 32 random bytes in unpadded URL-safe base64; needs -account-pin-file")
	fs.StringVar(&c.prevReviewerSecretFile, "previous-reviewer-secret-file", "", "`file` with a second accepted secret, for rotating -reviewer-secret-file")
}

// check returns what is wrong with the account flags in fs without reading a
// file or the network, or "".
func (c accountServeConfig) check(fs *flag.FlagSet, liveBucket, issuer string) string {
	if c.pinFile == "" {
		var set, reviewer bool
		fs.Visit(func(f *flag.Flag) {
			set = set || strings.HasPrefix(f.Name, "account-") || strings.HasPrefix(f.Name, "archive-")
			reviewer = reviewer || strings.HasSuffix(f.Name, "reviewer-secret-file")
		})

		// An empty value, as from an unset variable, must not turn the checks off.
		if set {
			return "the -account- and -archive- flags need -account-pin-file, which must not be empty"
		}
		if reviewer {
			return "the -reviewer-secret-file flags need -account-pin-file"
		}
		return ""
	}
	if issuer == "" {
		return "-account-pin-file needs -oidc-issuer"
	}

	// The resolver decides which modes exist. This one is never used.
	if _, err := accounts.NewResolver(nil, c.mode); err != nil {
		return "-account-provisioning: " + err.Error()
	}
	if c.prevReviewerSecretFile != "" && c.reviewerSecretFile == "" {
		return "-previous-reviewer-secret-file needs -reviewer-secret-file"
	}
	return c.archive.check(fs, liveBucket)
}

var errReviewerSecretReused = errors.New("the reviewer secrets must differ from the session secrets and the OIDC client secret")

// readReviewerSecrets reads the secrets that the active accounts routes accept.
// It needs the other secrets in f, because none of them may open these routes too.
func (f *authSetup) readReviewerSecrets(c accountServeConfig) error {
	secrets, err := readForgeSecrets("reviewer secret", c.reviewerSecretFile, c.prevReviewerSecretFile)
	if err != nil {
		return err
	}
	for _, s := range secrets {
		same := func(other []byte) bool { return bytes.Equal(s, other) }

		// The OIDC client secret is free text, so it can hold the bytes themselves or
		// their encoded form.
		if slices.ContainsFunc(f.sessionSecrets, same) || string(s) == f.secret || base64.RawURLEncoding.EncodeToString(s) == f.secret {
			return errReviewerSecretReused
		}
	}
	f.reviewerSecrets = secrets
	return nil
}

// errPinMismatch means that the pin and the -oidc- flags don't name the same issuer
// and exactly the same clients.
var errPinMismatch = errors.New("-account-pin-file names another issuer or other client IDs than the -oidc- flags")

// closedAccounts never decides about a person, so no one signs in, and no human
// credential is used, until the pod restarts with a matching configuration. No one
// changes an account either. Logout and the other requests of service accounts
// never ask it.
type closedAccounts struct{}

func (closedAccounts) Admit(context.Context, oidc.Login) error { return errPinMismatch }

func (closedAccounts) Confirm(context.Context, oidc.Login, time.Time) error { return errPinMismatch }

func (closedAccounts) Accepts(context.Context, string, time.Time) (string, bool, error) {
	return "", false, errPinMismatch
}

func (closedAccounts) Active(context.Context, []string) ([]string, error) {
	return nil, errPinMismatch
}

func (closedAccounts) CountApprovals(context.Context, reviewindex.MergeReview) (int, error) {
	return 0, errPinMismatch
}

func (closedAccounts) LookupHuman(context.Context, string) (string, error) {
	return "", errPinMismatch
}

func (closedAccounts) ActorAccount(context.Context, wal.Actor) (string, error) {
	return "", errPinMismatch
}

func (closedAccounts) Suspend(context.Context, wal.Actor, string) (accounts.AccountStatus, error) {
	return accounts.AccountStatus{}, errPinMismatch
}

func (closedAccounts) Reactivate(context.Context, wal.Actor, string, string) (accounts.AccountStatus, error) {
	return accounts.AccountStatus{}, errPinMismatch
}

// closeAccounts shuts every person out of the pod. It leaves f.repo nil, so
// nothing reads, binds or suspends with a stale configuration.
func (f *authSetup) closeAccounts() {
	f.accounts, f.checker, f.lookup, f.admin, f.actors = closedAccounts{}, closedAccounts{}, closedAccounts{}, closedAccounts{}, closedAccounts{}
}

// openAccounts turns accounts on in f if c has a pin. It sends no request to
// either bucket, so an outage of one can't stop the pod. Neither does a pin that
// doesn't match the -oidc- flags, because service accounts must keep working
// ([ADR 0077]).
//
// [ADR 0077]: docs/adr/0077-storage-accounts.md
func (f *authSetup) openAccounts(ctx context.Context, c config, signer *signing.Signer, log *slog.Logger) error {
	if c.accounts.pinFile == "" {
		return nil
	}
	pin, err := loadPin("-account-pin-file", c.accounts.pinFile)
	if err != nil {
		return err
	}
	o, want := c.oidc, pin
	want.Issuer, want.BrowserClientID, want.CLIClientID, want.ForgeClientID = o.issuer, o.clientID, o.cliClientID, o.forgeClientID
	if pin != want {
		log.ErrorContext(ctx, "account directory closed, nobody can sign in", "error", errPinMismatch)
		f.closeAccounts()
		return nil
	}
	creds, err := readArchiveCredentials(ctx, c.accounts.archive.credentialsFile)
	if err != nil {
		return err
	}
	live, err := newServingStore(ctx, c.storeConfig, creds.AccessKeyID)
	if err != nil {
		return err
	}
	return f.useAccounts(ctx, accountBootstrap{
		live:     live,
		archive:  newArchive(c.accounts.archive, creds, archiveHTTPClient().Do),
		signer:   signer,
		verifier: signing.NewVerifier(live, c.trusted, c.revoked),
		config:   pin,
	}, c.accounts.mode)
}

// useAccounts gives every account decision of the pod one version 2 Repository
// over the buckets and the pin in b.
func (f *authSetup) useAccounts(ctx context.Context, b accountBootstrap, mode accounts.Mode) error {
	archive, err := accounts.NewArchiveStoreV2(accounts.ArchiveOptions{Store: b.archive, Verifier: b.verifier, Config: b.config})
	if err != nil {
		return err
	}
	repo, err := accounts.NewV2(accounts.Options{
		Store: b.live, Signer: b.signer, Verifier: b.verifier, Archive: retainingArchive{archive, b.checkArchive}, Config: b.config, Now: time.Now,
	})
	if err != nil {
		return err
	}
	resolver, err := accounts.NewResolver(repo, mode)
	if err != nil {
		return err
	}
	f.repo, f.lookup, f.accounts, f.admin, f.actors = repo, repo, accountPolicy{resolver}, accounts.NewAdministrator(repo), repo
	f.signerKeys = b.signerKeys()
	if len(f.sshSignatures) != 0 {
		f.sshLogin = sshlogin.NewWriter(b.live, b.signer, b.verifier, b.config.DirectoryID)
	}

	// Requests still run after ctx ends, until the server has shut down.
	f.checker = accounts.NewCredentialChecker(context.WithoutCancel(ctx), repo)
	return nil
}

// retainingArchive checks the archive bucket before each write that needs a new
// record. Without a default retention the record would be refused after the live
// write, and the pod would then refuse every account until a restart.
type retainingArchive struct {
	*accounts.ArchiveStore
	check func(context.Context) error
}

// Preflight implements accounts.Archive. The evidence comes first, because a
// failed check must not hide that a record was lost.
func (a retainingArchive) Preflight(ctx context.Context, g accounts.Generation, next *margitv1.AccountDirectory) error {
	if err := a.ArchiveStore.Preflight(ctx, g, next); err != nil {
		return err
	}
	return a.checkBucket(ctx)
}

// Export implements accounts.Archive. A new pod also exports a generation that has
// a record already. That adds nothing, so it must not depend on the bucket's
// default.
func (a retainingArchive) Export(ctx context.Context, g accounts.Generation) error {
	return a.ExportMissing(ctx, g, a.checkBucket)
}

// checkBucket reports every failure as an outage. An operator can repair the
// bucket while the pod runs, and nothing was written.
func (a retainingArchive) checkBucket(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, archiveCheckTimeout)
	defer cancel()
	if err := a.check(ctx); err != nil {
		return fmt.Errorf("%w: %w", accounts.ErrArchiveUnavailable, err)
	}
	return nil
}

// startWarmUp loads the directory of repo, nil when accounts are off, until it is
// confirmed. Readiness doesn't wait for it, so service accounts keep working
// during an outage. WarmUp logs its own failures. stop returns once it has ended.
func startWarmUp(ctx context.Context, repo *accounts.Repository, log *slog.Logger) (stop func()) {
	if repo == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = repo.WarmUp(ctx, log)
	}()
	return func() {
		cancel()
		<-done
	}
}
