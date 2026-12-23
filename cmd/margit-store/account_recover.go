package main

import (
	"context"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// parentEpoch is the epoch that a recovery ends, as the operator describes it.
// Nothing in it comes from a bucket.
type parentEpoch struct {
	schemaVersion uint

	// pin has the clients of the first generation, and changes the later ones.
	pin     accounts.Config
	changes []accounts.ClientChange

	// unlisted means that the OIDC flags have other clients than pin and changes
	// end with. Only a last generation that changed the clients explains that.
	unlisted bool

	// last is the independent evidence of the last generation.
	last *margitv1.AccountEpochParent
}

type accountRecoverConfig struct {
	accountInitConfig
	parent parentEpoch

	parentPinFile string
	changesFile   string

	// newPinFile is empty in the step that only prints a new pin.
	newPinFile string

	// capacityFile is set only for the capacity check, which otherwise uses only
	// parent, the live bucket and the key IDs.
	capacityFile string
}

// recoverAccounts continues the account directory in a new epoch, or prints the
// pin for that if there is no -new-pin-file. With -check-capacity-file it only
// runs checkCapacity. See docs/adr/0079-storage-account-directory.md and
// docs/adr/0083-account-suspension.md.
func recoverAccounts(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	c, err := parseAccountRecover(args, stderr)
	if err != nil {
		return err
	}
	if c.capacityFile != "" {
		return checkCapacity(ctx, c, stderr)
	}
	if err := c.loadParent(); err != nil {
		return err
	}
	if c.newPinFile == "" {
		if _, err := io.WriteString(stdout, formatPin(c.accounts)); err != nil {
			return fmt.Errorf("print the new pin: %w", err)
		}
		if c.parent.unlisted {
			_, err := fmt.Fprintln(stderr, "warning: the OIDC client IDs given aren't the last ones in -parent-pin-file and -client-changes-file; discard this pin unless the last generation changed the client IDs and evidence kept outside both buckets proves that its archive record was never exported")
			if err != nil {
				return err
			}
		}
		_, err = fmt.Fprintln(stderr, "printed a new pin and contacted no bucket; save the pin outside both buckets, then run account recover with -new-pin-file")
		return err
	}
	if err := c.loadNewPin(); err != nil {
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
	return b.publishRecovery(ctx, c.parent, stdout, stderr)
}

// parseAccountRecover parses the flags of account recover and generates the ID
// of the new epoch, which loadNewPin replaces.
func parseAccountRecover(args []string, stderr io.Writer) (accountRecoverConfig, error) {
	now := time.Now()
	var c accountRecoverConfig
	c.accounts = accounts.Config{DirectoryID: ulid.New(now), Epoch: ulid.New(now), StartGeneration: 1}
	c.parent.last = &margitv1.AccountEpochParent{}
	var digest string
	var fenced, independent, saved bool

	fs := flag.NewFlagSet("margit-store account recover", flag.ContinueOnError)
	fs.SetOutput(stderr)
	check := addAccountFlags(fs, &c.accountInitConfig)
	fs.StringVar(&c.keyDir, "signing-key-dir", "", "`directory` with the signing private keys (required)")
	fs.StringVar(&c.parentPinFile, "parent-pin-file", "", "`file` with the unchanged pin of the epoch to continue, saved outside both buckets (required)")
	fs.UintVar(&c.parent.schemaVersion, "parent-schema-version", 0, "schema version of the epoch to continue, 1 if account init of an older build started it, 2 if account recover or account init of this build did (required)")
	fs.StringVar(&c.parent.last.Epoch, "parent-epoch", "", "epoch of the last generation, from evidence saved outside both buckets (required)")
	fs.Uint64Var(&c.parent.last.Generation, "parent-generation", 0, "number of the last generation, from the same evidence (required)")
	fs.StringVar(&digest, "parent-sha384", "", "lowercase hex SHA-384 of the whole last auth/accounts object, from the same evidence (required)")
	fs.StringVar(&c.changesFile, "client-changes-file", "", "JSON `file` with every change of the client IDs within the epoch to continue, if there was one; leave out a change by the last generation only if evidence kept outside both buckets proves that its archive record was never exported, because the command can write a lost record again and hide the loss if the change isn't listed")
	fs.StringVar(&c.newPinFile, "new-pin-file", "", "`file` with the unchanged new pin; without this flag the command only prints a new pin")
	fs.StringVar(&c.capacityFile, capacityFlag, "", "only check whether trusted keys signed this downloaded version 1 auth/accounts `file` and whether it fits in version 2; reads the public keys at auth/signing-keys in -bucket, and writes and signs nothing; needs -store, -bucket, -trusted-key-ids, -parent-schema-version=1, -parent-epoch, -parent-generation and -parent-sha384, takes -revoked-key-ids, -s3-endpoint and -s3-path-style too, and allows no other flag")
	fs.BoolVar(&fenced, "confirm-fenced-writers", false, "confirm that provisioning is off and that nothing else can write the account directory, its audit evidence under audit/ or its archive, including delayed writes and old archive credentials (required with -new-pin-file)")
	fs.BoolVar(&independent, "confirm-independent-evidence", false, "confirm that the -parent values were recorded outside both buckets before this recovery (required with -new-pin-file)")
	fs.BoolVar(&saved, "confirm-new-pin-saved", false, "confirm that the new pin is saved outside both buckets (required with -new-pin-file)")
	if err := fs.Parse(args); err != nil {
		return c, errUsage
	}
	fail := func(msg string) (accountRecoverConfig, error) {
		_, _ = fmt.Fprintln(stderr, msg)
		fs.Usage()
		return c, errUsage
	}

	if fs.NArg() > 0 {
		return fail("account recover takes only flags")
	}
	sum, err := hex.DecodeString(digest)
	if err != nil || len(sum) != sha512.Size384 || hex.EncodeToString(sum) != digest {
		return fail("-parent-sha384 must be 96 lowercase hex digits")
	}
	c.parent.last.Sha384 = sum
	capacityOnly, msg := capacityMode(fs, &c)
	if msg != "" {
		return fail(msg)
	}
	if capacityOnly {
		return c, nil
	}

	if msg := check(); msg != "" {
		return fail(msg)
	}
	if c.keyDir == "" || c.parentPinFile == "" {
		return fail("-signing-key-dir and -parent-pin-file are required")
	}
	if v := c.parent.schemaVersion; v != 1 && v != 2 {
		return fail("-parent-schema-version must be 1 or 2")
	}

	// A forgotten or empty -new-pin-file must not look like a finished recovery.
	if c.newPinFile == "" && (fenced || independent || saved) {
		return fail("-confirm-fenced-writers, -confirm-independent-evidence and -confirm-new-pin-saved need -new-pin-file")
	}
	if c.newPinFile != "" && (!fenced || !independent || !saved) {
		return fail("-new-pin-file needs -confirm-fenced-writers, -confirm-independent-evidence and -confirm-new-pin-saved")
	}
	return c, nil
}

// loadParent reads the parent pin and the client changes, and checks them
// against the other flags. It then makes c.accounts the pin of the generation
// after the parent.
func (c *accountRecoverConfig) loadParent() error {
	p := &c.parent
	var err error
	if p.pin, err = loadPin("-parent-pin-file", c.parentPinFile); err != nil {
		return err
	}
	if c.changesFile != "" {
		if p.changes, err = loadClientChanges(c.changesFile); err != nil {
			return err
		}
	}

	gen := p.last.GetGeneration()
	switch {
	case p.last.GetEpoch() != p.pin.Epoch:
		return errors.New("-parent-epoch isn't the epoch in -parent-pin-file")
	case gen < p.pin.StartGeneration:
		return fmt.Errorf("-parent-generation is before generation %d, where -parent-pin-file starts", p.pin.StartGeneration)
	case gen == math.MaxUint64:
		return errors.New("-parent-generation leaves no number for the next generation")
	case p.pin.Issuer != c.accounts.Issuer:
		return errors.New("-oidc-issuer isn't the issuer in -parent-pin-file, and account recover can't change it")
	}

	// The constructor checks the order and the client IDs. This archive is never
	// used, so it needs no store.
	if _, err := accounts.NewArchiveStore(accounts.ArchiveOptions{Config: p.pin, ClientChanges: p.changes}); err != nil {
		return fmt.Errorf("-client-changes-file: %w", err)
	}
	last := p.pin

	// known means that the pin or the list names the clients of the parent itself.
	known := gen == p.pin.StartGeneration
	if n := len(p.changes); n > 0 {
		ch := p.changes[n-1]
		if ch.Generation > gen {
			return fmt.Errorf("-client-changes-file has a change at generation %d, after -parent-generation", ch.Generation)
		}
		last.BrowserClientID, last.CLIClientID, last.ForgeClientID = ch.Clients.GetBrowser(), ch.Clients.GetCli(), ch.Clients.GetForge()

		// A listed parent stays in the list, which shows that its record existed.
		// Publish then never exports it again.
		known = known || ch.Generation == gen
	}
	c.accounts.DirectoryID, c.accounts.StartGeneration = p.pin.DirectoryID, gen+1
	last.Epoch, last.StartGeneration = c.accounts.Epoch, c.accounts.StartGeneration
	if last == c.accounts {
		return nil
	}
	if known {
		return errors.New("the OIDC client IDs given aren't those of the last generation in -parent-pin-file and -client-changes-file, and account recover can't change them")
	}

	// An unexported client change can't be in the list. Publish requires that the
	// verified live directory has exactly these clients, and that no generation
	// but a client change introduced them.
	p.unlisted = true
	return nil
}

// loadNewPin reads the epoch of the new pin into c.accounts. The rest of the pin
// must already be there.
func (c *accountRecoverConfig) loadNewPin() error {
	pin, err := loadPin("-new-pin-file", c.newPinFile)
	if err != nil {
		return err
	}
	c.accounts.Epoch = pin.Epoch
	if pin != c.accounts || pin.Epoch == c.parent.pin.Epoch {
		return errors.New("-new-pin-file isn't a pin that account recover printed for these flags")
	}
	return nil
}

// maxClientChangesSize holds hundreds of changes with the longest client IDs.
const maxClientChangesSize = 1 << 20

func loadClientChanges(path string) ([]accounts.ClientChange, error) {
	const name = "-client-changes-file"
	b, err := readSmallFile(name, path, maxClientChangesSize)
	if err != nil {
		return nil, err
	}
	var list []struct {
		Generation uint64 `json:"generation"`
		Browser    string `json:"browser"`
		CLI        string `json:"cli"`
		Forge      string `json:"forge"`
	}
	if err := json.Unmarshal(b, &list, json.RejectUnknownMembers(true)); err != nil {
		// The JSON error can quote the file, which can be a secret given by mistake.
		return nil, errors.New(name + ` isn't a JSON array of objects with only "generation", "browser", "cli" and "forge"`)
	}
	changes := make([]accounts.ClientChange, 0, len(list))
	for _, ch := range list {
		changes = append(changes, accounts.ClientChange{
			Generation: ch.Generation,
			Clients:    &margitv1.AccountClients{Browser: ch.Browser, Cli: ch.CLI, Forge: ch.Forge},
		})
	}
	return changes, nil
}

// publishRecovery replaces the last generation of p by the first one of the
// epoch that b.config pins, or finishes an earlier attempt with the same pin. It
// prints the evidence for the next recovery to stdout. Only a nil error means
// that the directory is live and its archive record is under retention.
func (b accountBootstrap) publishRecovery(ctx context.Context, p parentEpoch, stdout, stderr io.Writer) error {
	if err := b.preflightRecovery(ctx); err != nil {
		return fmt.Errorf("this attempt wrote nothing: %w", err)
	}
	openParent := accounts.NewArchiveStore
	if p.schemaVersion == 2 {
		openParent = accounts.NewArchiveStoreV2
	}
	from, err := openParent(accounts.ArchiveOptions{Store: b.archive, Verifier: b.verifier, Config: p.pin, ClientChanges: p.changes})
	if err != nil {
		return err
	}
	to, err := accounts.NewArchiveStoreV2(accounts.ArchiveOptions{Store: b.archive, Verifier: b.verifier, Config: b.config})
	if err != nil {
		return err
	}
	parent := b.config
	parent.Epoch, parent.StartGeneration = p.pin.Epoch, p.pin.StartGeneration
	repo, err := accounts.New(accounts.Options{
		Store: b.live, Signer: b.signer, Verifier: b.verifier, Archive: from, Config: parent, Now: time.Now,
	})
	if err != nil {
		return err
	}

	// The replay reads every record of the parent epoch, so only its single
	// requests have a time limit.
	record := archiveRecordKey(b.config)
	g, err := accounts.Recovery{Repo: repo, From: from, To: to, Parent: p.last}.Publish(ctx, wal.Actor{Subject: operator})
	if err != nil {
		last := p.pin
		last.StartGeneration = p.last.GetGeneration()
		const keep = "the directory with the new pin may be live; keep the writers fenced, keep both pins and don't create another new pin"
		if errors.Is(err, accounts.ErrRecordLost) {
			return fmt.Errorf("account recover did not succeed, because an archive record existed and is now missing; "+keep+"; don't run the command again, because another attempt can write the lost record again and hide the loss; investigate %s and the archive objects %s and %s: %w",
				accounts.Key, archiveRecordKey(last), record, err)
		}

		// No other error rules out that a record existed. If the archive refuses a
		// record with a 412 and the read after it times out, err has only the timeout.
		return fmt.Errorf("account recover did not succeed, but "+keep+"; don't run the command again unless you have checked %s and the archive objects %s and %s, and evidence kept outside both buckets proves that any missing record never existed; a log without an entry for the record doesn't prove that, and another attempt can write a lost record again and hide the loss: %w",
			accounts.Key, archiveRecordKey(last), record, err)
	}

	// The last archive read of Publish that found an object returned this record.
	until := b.archive.RetainedUntil()
	epoch, gen, sum := g.Directory.GetEpoch(), g.Directory.GetGeneration(), sha512.Sum384(g.Envelope)
	if _, err := fmt.Fprintf(stdout, "epoch=%s\ngeneration=%d\nsha384=%x\n", epoch, gen, sum); err != nil {
		// The error has the evidence, so nobody needs another run to get it.
		return fmt.Errorf("the recovery succeeded, but its evidence wasn't printed to stdout; don't run the command again, because another attempt can write archive object %s again if it was lost since, and hide the loss; save this evidence outside both buckets instead: epoch=%s generation=%d sha384=%x: %w",
			record, epoch, gen, sum, err)
	}
	_, err = fmt.Fprintf(stderr, "recovered and archived the account directory at generation %d, archive object %s is under COMPLIANCE retention until %s; save the printed evidence outside both buckets\n",
		gen, record, until.UTC().Format(time.RFC3339))
	return err
}

// preflightRecovery refuses, before anything is written, signing keys and an
// archive bucket that would leave the new epoch unusable or unprotected.
func (b accountBootstrap) preflightRecovery(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, accountInitTimeout)
	defer cancel()
	if err := b.checkSigner(ctx); err != nil {
		return err
	}
	return b.checkArchive(ctx)
}
