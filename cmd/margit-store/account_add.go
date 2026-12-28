package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

type accountAddConfig struct {
	accountInitConfig
	mode        accounts.Mode
	subjectFile string
}

// addAccount binds a subject to a new account before its first sign-in, or finds
// the account it has. See docs/adr/0080-account-provisioning.md.
func addAccount(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	c, err := parseAccountAdd(args, stderr)
	if err != nil {
		return err
	}
	if err := c.loadPin(); err != nil {
		return err
	}
	subject, err := readSubject(c.subjectFile)
	if err != nil {
		return err
	}
	signer, err := loadAccountSigner(c.accountInitConfig)
	if err != nil {
		return err
	}
	b, err := newAccountBootstrap(ctx, c.accountInitConfig)
	if err != nil {
		return err
	}
	b.signer = signer
	return b.add(ctx, c.mode, subject, stdout, stderr)
}

// parseAccountAdd parses the flags of account add. loadPin replaces the
// generated IDs.
func parseAccountAdd(args []string, stderr io.Writer) (accountAddConfig, error) {
	now := time.Now()
	var c accountAddConfig
	c.accounts = accounts.Config{DirectoryID: ulid.New(now), Epoch: ulid.New(now), StartGeneration: 1}
	var namespace, verified bool

	fs := flag.NewFlagSet("margit-store account add", flag.ContinueOnError)
	fs.SetOutput(stderr)
	check := addAccountFlags(fs, &c.accountInitConfig)
	fs.StringVar(&c.keyDir, "signing-key-dir", "", "`directory` with the signing private keys (required)")
	fs.StringVar(&c.pinFile, "pin-file", "", "`file` with the unchanged current pin of the version 2 account directory (required)")
	fs.StringVar((*string)(&c.mode), "account-provisioning", "", "provisioning `mode` of the deployment, restricted, automatic or disabled (required)")
	fs.StringVar(&c.subjectFile, "subject-file", "", "JSON `file` with only the sub that the issuer gives the person, as a quoted string; take it from the issuer's records and never from a margit token or audit event, because the command binds exactly that string (required)")
	fs.BoolVar(&namespace, "confirm-common-namespace", false, "confirm that the issuer gives a person the same sub for every client (required)")
	fs.BoolVar(&verified, "confirm-verified-subject", false, "confirm that you checked at the issuer that the sub belongs to this person (required)")
	if err := fs.Parse(args); err != nil {
		return c, errUsage
	}
	fail := func(msg string) (accountAddConfig, error) {
		_, _ = fmt.Fprintln(stderr, msg)
		fs.Usage()
		return c, errUsage
	}

	if fs.NArg() > 0 {
		// The argument can be a subject, so the message leaves it out.
		return fail("account add takes only flags")
	}
	if msg := check(); msg != "" {
		return fail(msg)
	}
	if c.keyDir == "" || c.pinFile == "" || c.subjectFile == "" {
		return fail("-signing-key-dir, -pin-file and -subject-file are required")
	}

	// There is no default, because a forgotten flag could hide that provisioning
	// is disabled for a recovery.
	if !slices.Contains([]accounts.Mode{accounts.ModeRestricted, accounts.ModeAutomatic, accounts.ModeDisabled}, c.mode) {
		return fail("-account-provisioning must be restricted, automatic or disabled")
	}
	if !namespace || !verified {
		return fail("-confirm-common-namespace and -confirm-verified-subject are required")
	}
	return c, nil
}

// loadPin reads the directory ID, epoch and starting generation into c.accounts.
// The issuer and the clients in the pin must be those of the flags.
func (c *accountAddConfig) loadPin() error {
	pin, err := loadPin("-pin-file", c.pinFile)
	if err != nil {
		return err
	}
	c.accounts.DirectoryID, c.accounts.Epoch, c.accounts.StartGeneration = pin.DirectoryID, pin.Epoch, pin.StartGeneration
	if pin != c.accounts {
		return errors.New("the OIDC issuer and client IDs given aren't exactly those in -pin-file")
	}
	return nil
}

// maxSubjectFileSize holds the longest sub with every byte written as a \u
// escape.
const maxSubjectFileSize = 4 << 10

// readSubject reads a sub from the file at path, which holds one JSON string.
// The quotes tell a space in the sub from a newline that an editor added. It
// returns every sub that a directory can hold unchanged, because a binding is
// permanent. Its errors leave the subject out.
func readSubject(path string) (string, error) {
	const name = "-subject-file"
	b, err := readSmallFile(name, path, maxSubjectFileSize)
	if err != nil {
		return "", err
	}

	// A null leaves sub empty. The JSON error can quote the file.
	var sub string
	if err := json.Unmarshal(b, &sub); err != nil || sub == "" || len(sub) > accounts.MaxSubjectSize {
		return "", fmt.Errorf("%s must hold only the sub, as one JSON string in valid UTF-8 that decodes to 1 to %d bytes", name, accounts.MaxSubjectSize)
	}
	return sub, nil
}

// investigateAdvice is in every error after the first request for the directory,
// whatever the cause. Only the failed process knows what it found, and a timeout
// can hide that it had already found a later record.
const investigateAdvice = "don't run account add again until you have checked both buckets against evidence kept outside them, because another run can hide a lost record or a rollback"

// directory returns the version 2 directory that b.config pins, without a request.
func (b accountBootstrap) directory() (*accounts.Repository, error) {
	archive, err := accounts.NewArchiveStoreV2(accounts.ArchiveOptions{Store: b.archive, Verifier: b.verifier, Config: b.config})
	if err != nil {
		return nil, err
	}
	return accounts.NewV2(accounts.Options{
		Store: b.live, Signer: b.signer, Verifier: b.verifier, Archive: archive, Config: b.config, Now: time.Now,
	})
}

// add prints the ID of the account that subject has in the directory that
// b.config pins, and binds subject first if it has none and mode allows it. It
// also prints the evidence of the live generation, as publishRecovery does. The
// output counts only if the error is nil.
func (b accountBootstrap) add(ctx context.Context, mode accounts.Mode, subject string, stdout, stderr io.Writer) error {
	// This checks the signing keys and the archive bucket, which a new binding
	// needs as much as a recovery does.
	if err := b.preflightRecovery(ctx); err != nil {
		return fmt.Errorf("account add stopped before it accessed the account directory: %w", err)
	}
	repo, err := b.directory()
	if err != nil {
		return err
	}
	resolver, err := accounts.NewResolver(repo, mode)
	if err != nil {
		return err
	}

	// A new process replays the whole epoch, which may not fit in the time limit
	// of Preprovision. Here only the single requests have one.
	var (
		id   string
		live accounts.Snapshot
	)
	_, err = repo.Load(ctx)
	if err == nil {
		id, err = resolver.Preprovision(ctx, b.config.Issuer, subject)
	}
	if err == nil {
		live, err = repo.Load(ctx)
	}

	// The evidence can be of a later generation than the one that bound subject.
	if err == nil && !slices.ContainsFunc(live.Directory().GetBindings(), func(bound *margitv1.AccountBinding) bool {
		return bound.GetSubject() == subject && bound.GetAccountId() == id
	}) {
		err = fmt.Errorf("the live directory doesn't bind the subject to account %s", id)
	}
	if err != nil {
		return fmt.Errorf("account add did not succeed, and a binding may exist or still land; %s: %w", investigateAdvice, err)
	}

	e := live.Evidence()
	_, err = fmt.Fprintf(stdout, "account_id=%s\nepoch=%s\ngeneration=%d\nsha384=%x\n", id, e.GetEpoch(), e.GetGeneration(), e.GetSha384())
	if err == nil {
		_, err = fmt.Fprintln(stderr, "the archive holds the binding of the printed account ID; use the output only if this command exits with status 0, and save it outside both buckets")
	}
	if err != nil {
		return fmt.Errorf("the archive holds the binding, but account add couldn't report it; don't use anything it printed; %s: %w", investigateAdvice, err)
	}
	return nil
}
