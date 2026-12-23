package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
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
	f, err := os.Open(path)
	if err != nil {
		var pe *os.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		return accounts.Config{}, fmt.Errorf("read -pin-file: %w", err)
	}
	defer func() { _ = f.Close() }()

	// Both IDs are fixed-width ULIDs. One extra byte detects trailing data
	// without consuming an arbitrarily large file.
	c.DirectoryID, c.Epoch = "", ""
	const ulidWidth = 26
	b, err := io.ReadAll(io.LimitReader(f, int64(len(formatPin(c)))+2*ulidWidth+1))
	if err != nil {
		return accounts.Config{}, errors.New("cannot read -pin-file")
	}
	pin := string(b)
	id, rest, _ := strings.Cut(pin, "\n")
	epoch, _, _ := strings.Cut(rest, "\n")
	c.DirectoryID = strings.TrimPrefix(id, "directory_id=")
	c.Epoch = strings.TrimPrefix(epoch, "epoch=")
	if c.Validate() != nil || formatPin(c) != pin {
		return accounts.Config{}, errors.New("-pin-file isn't the unchanged output of account init for the issuer and client IDs given")
	}
	return c, nil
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
// the live bucket.
func (b accountBootstrap) confirm(ctx context.Context, stderr io.Writer) error {
	if err := b.checkArchive(ctx); err != nil {
		return err
	}
	archive, err := accounts.NewArchiveStore(accounts.ArchiveOptions{Store: b.archive, Verifier: b.verifier, Config: b.config})
	if err != nil {
		return err
	}
	repo, err := accounts.New(accounts.Options{
		Store: b.live, Signer: refuseSigning{}, Verifier: b.verifier, Archive: firstGeneration{archive}, Config: b.config, Now: time.Now,
	})
	if err != nil {
		return err
	}

	record := archiveRecordKey(b.config)
	if _, err := repo.Load(ctx); err != nil {
		return fmt.Errorf("account confirm-init did not succeed; keep the pin, don't run account init again, and inspect %s and archive object %s: %w", accounts.Key, record, err)
	}

	// The last archive read of Load compared the record byte for byte, so this is
	// the retention of those bytes.
	until := b.archive.RetainedUntil()
	_, err = fmt.Fprintf(stderr, "confirmed the account directory, archive object %s is under COMPLIANCE retention until %s\n", record, until.UTC().Format(time.RFC3339))
	return err
}
