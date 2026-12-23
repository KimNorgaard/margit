package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"slices"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/signing"
)

const capacityFlag = "check-capacity-file"

// capacityMode reports whether fs has -check-capacity-file. It then completes c,
// and returns what is wrong with the flags of that mode, or "".
func capacityMode(fs *flag.FlagSet, c *accountRecoverConfig) (on bool, msg string) {
	const trusted, revoked = "trusted-key-ids", "revoked-key-ids"
	allowed := []string{
		capacityFlag, "parent-schema-version", "parent-epoch", "parent-generation", "parent-sha384",
		"store", "bucket", "s3-endpoint", "s3-path-style", trusted, revoked,
	}
	other := ""
	fs.Visit(func(f *flag.Flag) {
		on = on || f.Name == capacityFlag
		if !slices.Contains(allowed, f.Name) {
			other = f.Name
		}
	})

	switch {
	case !on:
		return false, ""
	case c.capacityFile == "":
		return true, "-check-capacity-file needs a file"
	case other != "":
		// A flag of a real recovery must not suggest that this run does one.
		return true, "-check-capacity-file can't be used with -" + other
	case c.parent.schemaVersion != 1:
		return true, "-check-capacity-file needs -parent-schema-version=1, because every version 2 directory already has the room"
	}
	if msg := checkStoreFlags(fs, c.storeConfig); msg != "" {
		return true, msg
	}
	return true, c.setKeyIDs(fs.Lookup(trusted).Value.String(), fs.Lookup(revoked).Value.String())
}

// checkCapacity reports whether the version 1 directory in the capacity file is
// signed by trusted keys and fits in version 2. It needs no private key, pin or
// archive, and only reads the public keys in the live bucket. See
// docs/adr/0079-storage-account-directory.md and
// docs/adr/0083-account-suspension.md.
func checkCapacity(ctx context.Context, c accountRecoverConfig, stderr io.Writer) error {
	b, err := readSmallFile("-"+capacityFlag, c.capacityFile, accounts.MaxSize)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, accountInitTimeout)
	defer cancel()

	// This run has no archive credentials that the live ones could repeat.
	live, err := newLiveStore(ctx, c.storeConfig, "")
	if err != nil {
		return err
	}
	n, err := accounts.CheckRecoveryCapacity(ctx, signing.NewVerifier(live, c.trusted, c.revoked), b, c.parent.last)
	if err != nil {
		return fmt.Errorf("the capacity check failed, and it changed nothing: %w", err)
	}
	_, err = fmt.Fprintf(stderr, "capacity check only: the file matches the evidence given, trusted keys signed it, and its %d bindings fit in version 2; this run read only public keys from the live bucket, and wrote, signed and activated nothing\n", n)
	return err
}
