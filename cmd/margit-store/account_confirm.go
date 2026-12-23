package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// confirmAccounts finishes an account init that stopped after its live write.
// See docs/adr/0079-storage-account-directory.md.
func confirmAccounts(ctx context.Context, args []string, stderr io.Writer) error {
	c, err := parseAccountFlags(args, stderr, true)
	if err != nil {
		return err
	}
	if c.accounts, err = readPin(c.pinFile, c.accounts); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, accountInitTimeout)
	defer cancel()
	b, err := newAccountBootstrap(ctx, c)
	if err != nil {
		return err
	}
	return b.confirm(ctx, stderr)
}

// readPin returns c with the directory ID and epoch of the pin file at path. The
// file must be byte for byte what account init prints for that result, so it
// must also agree with the issuer and clients in c.
func readPin(path string, c accounts.Config) (accounts.Config, error) {
	pin, err := loadPin("-pin-file", path)
	if err != nil {
		return accounts.Config{}, err
	}
	c.DirectoryID, c.Epoch = pin.DirectoryID, pin.Epoch
	if pin != c {
		return accounts.Config{}, errors.New("-pin-file isn't the unchanged output of account init for the issuer and client IDs given")
	}
	return pin, nil
}

// maxPinSize is more than any valid pin takes. The issuer and the client IDs
// have at most 5 KiB together, and quoting writes at most four bytes for one.
const maxPinSize = 32 << 10

// loadPin returns the pin in the file at path, which must be byte for byte what
// formatPin returns for it. name is the flag that gave path.
func loadPin(name, path string) (accounts.Config, error) {
	b, err := readSmallFile(name, path, maxPinSize)
	if err != nil {
		return accounts.Config{}, err
	}

	// Sscanf also accepts other spellings, which the comparison refuses.
	var c accounts.Config
	_, err = fmt.Sscanf(string(b), pinFormat,
		&c.DirectoryID, &c.Epoch, &c.StartGeneration, &c.Issuer, &c.BrowserClientID, &c.CLIClientID, &c.ForgeClientID)
	if err != nil || c.Validate() != nil || formatPin(c) != string(b) {
		return accounts.Config{}, fmt.Errorf("%s isn't an unchanged pin", name)
	}
	return c, nil
}

// readSmallFile reads the file at path, which can hold at most limit bytes. Its
// errors name the flag that gave path and leave out the path, which can be a
// secret given by mistake.
func readSmallFile(name, path string, limit int64) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // G304: Only local operator flags supply this path.
	if err != nil {
		var pe *os.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, errors.New("cannot read " + name)
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s has over %d bytes", name, limit)
	}
	return b, nil
}

// firstGeneration is an archive that refuses every live generation after the
// first. A new Repository checks the history of such a generation before it
// exports anything.
type firstGeneration struct{ *accounts.ArchiveStore }

// CheckHistory implements accounts.Archive.
func (firstGeneration) CheckHistory(_ context.Context, g accounts.Generation, _ uint64) error {
	return fmt.Errorf("the live directory is at generation %d, and account confirm-init accepts only generation 1", g.Directory.GetGeneration())
}

// Confirmation only needs public keys. Refuse signing if a future change
// accidentally takes the repository down a mutation path.
type refuseSigning struct{}

func (refuseSigning) Sign([]byte) ([]*margitv1.Signature, error) {
	return nil, errors.New("account confirm-init cannot sign directory changes")
}

// confirm verifies the live first generation, exports it if its archive record
// is missing, and reads the record back with its retention. It never writes to
// the live bucket, and refuses a directory of another version than
// b.schemaVersion.
func (b accountBootstrap) confirm(ctx context.Context, stderr io.Writer) error {
	if err := b.checkArchive(ctx); err != nil {
		return err
	}
	openArchive, openRepository := accounts.NewArchiveStoreV2, accounts.NewV2
	if b.schemaVersion == 1 {
		openArchive, openRepository = accounts.NewArchiveStore, accounts.New
	}
	archive, err := openArchive(accounts.ArchiveOptions{Store: b.archive, Verifier: b.verifier, Config: b.config})
	if err != nil {
		return err
	}
	repo, err := openRepository(accounts.Options{
		Store: b.live, Signer: refuseSigning{}, Verifier: b.verifier, Archive: firstGeneration{archive}, Config: b.config, Now: time.Now,
	})
	if err != nil {
		return err
	}

	record := archiveRecordKey(b.config)
	if _, err := repo.Load(ctx); err != nil {
		if errors.Is(err, accounts.ErrSchemaVersion) {
			err = fmt.Errorf("%w, and -schema-version is %d", err, b.schemaVersion)
		}

		// The export can land even if its reply is lost, and the next process can't
		// know that.
		return fmt.Errorf("account confirm-init did not succeed; keep the writers fenced, keep the pin, don't run account init again, and inspect %s and archive object %s; this run may have written that object, so if it is missing, don't run account confirm-init again unless evidence kept outside both buckets proves that no run ever wrote it, this one included, because another run can write a lost record again and hide the loss: %w", accounts.Key, record, err)
	}

	// The last archive read of Load compared the record byte for byte, so this is
	// the retention of those bytes.
	until := b.archive.RetainedUntil()
	_, err = fmt.Fprintf(stderr, "confirmed the account directory, archive object %s is under COMPLIANCE retention until %s\n", record, until.UTC().Format(time.RFC3339))
	if err == nil && b.schemaVersion == 1 {
		_, err = fmt.Fprintln(stderr, "the directory has version 1, which only account recover can use; run it with -parent-schema-version=1 to move the directory to version 2")
	}
	return err
}
