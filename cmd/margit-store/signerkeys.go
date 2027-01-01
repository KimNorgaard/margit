package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/signerkeys"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/sshlogin"
	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
)

const (
	sshLoginKeys           = "ssh-login-keys"
	sshLoginKeyChangeUsage = "margit-store ssh-login-keys revoke|exempt [flags] <fingerprint>"
	revokeCommand          = "revoke"
	exemptCommand          = "exempt"

	// initCommand creates an object that a deployment has once.
	initCommand = "init"

	// signCommand re-signs a registry before signing key retirement.
	signCommand = "sign"

	// restoreCommand replaces a registry from a backup.
	restoreCommand = "restore"

	// Offline login restore applies this timeout to each event separately.
	signerKeysTimeout = time.Minute

	// maxSignerKeysCopy is the largest object that a pod accepts.
	maxSignerKeysCopy = 8 << 20
)

// signerKeys returns the pod's signer keys, which belong to the account directory
// that b pins.
func (b accountBootstrap) signerKeys() *signerkeys.Repository {
	return signerkeys.New(signerkeys.Options{
		Store: b.live, Signer: b.signer, Verifier: b.verifier, Audit: audit.NewWriter(b.live, b.signer, time.Now),
		DirectoryID: b.config.DirectoryID, Now: time.Now,
	})
}

func keyRegistryCmd(ctx context.Context, registry string, args []string, stderr io.Writer) error {
	commands := []string{initCommand, signCommand, restoreCommand}
	if registry == sshLoginKeys {
		commands = append(commands, revokeCommand, exemptCommand)
	}
	if len(args) == 0 || !slices.Contains(commands, args[0]) {
		if registry == sshLoginKeys {
			_, _ = fmt.Fprintln(stderr, "usage: margit-store ssh-login-keys init|sign|restore [flags]\n       "+sshLoginKeyChangeUsage)
		} else {
			_, _ = fmt.Fprintf(stderr, "usage: margit-store %s %s [flags]\n", registry, strings.Join(commands, "|"))
		}
		return errUsage
	}
	return changeKeyRegistry(ctx, registry, args[0], args[1:], stderr)
}

// The two registries use the same store, signing keys and account directory
// pin. They need different evidence for restore.
type signerKeysConfig struct {
	accountInitConfig
	login, fresh bool
	fingerprint  sshsig.Fingerprint
	copyFile     string
	auditDir     string
	staleEpoch   string
	sum          [sha256.Size]byte
	removed      []sshsig.Fingerprint
}

func parseSignerKeys(registry, command string, args []string, stderr io.Writer) (signerKeysConfig, error) {
	var (
		c                                 signerKeysConfig
		trusted, revoked, sum, removed    string
		stopped, noneOK, complete, latest bool
	)
	c.login = registry == sshLoginKeys
	fs := flag.NewFlagSet("margit-store "+registry+" "+command, flag.ContinueOnError)
	fs.SetOutput(stderr)
	addStoreFlags(fs, &c.storeConfig)
	fs.StringVar(&c.keyDir, "signing-key-dir", "", "`directory` with the current signing private keys (required)")
	fs.StringVar(&trusted, "trusted-key-ids", "", "the pods' -trusted-key-ids (required)")
	fs.StringVar(&c.pinFile, "pin-file", "", "`file` with the unchanged current pin of the account directory (required)")
	switch command {
	case initCommand:
		what := "signer keys"
		if c.login {
			what = "an SSH login key registry"
		}
		fs.BoolVar(&c.fresh, "confirm-fresh-install", false, "confirm that this deployment never had "+what+" (required)")
	case revokeCommand, exemptCommand:
		fs.Usage = func() {
			_, _ = fmt.Fprintln(stderr, "usage: "+sshLoginKeyChangeUsage)
			fs.PrintDefaults()
		}
	case restoreCommand:
		fs.StringVar(&c.copyFile, "copy-file", "", "`file` with the backed-up registry (required)")
		fs.StringVar(&sum, "copy-sha256", "", "the SHA-256 `digest` of the copy in hex, from a record kept outside the bucket (required)")
		if c.login {
			fs.StringVar(&revoked, "revoked-key-ids", "", "the pods' -revoked-key-ids for audit endorsements")
			fs.StringVar(&c.auditDir, "audit-dir", "", "`directory` of independently retained signed audit events named by ULID (required)")
			fs.BoolVar(&latest, "confirm-latest-epoch", false, "confirm the backup is from the last epoch that went live (required)")
			fs.Func("confirm-stale-epoch", "confirm independent proof of rollback to this earlier `ULID`", c.confirmStaleEpoch)
			fs.BoolVar(&complete, "confirm-complete-audit", false, "confirm complete evidence from backup through shutdown, including attempts in flight at backup (required)")
		} else {
			fs.StringVar(&removed, "removed-fingerprints", "", "comma-separated `fingerprints` of the keys that the audit log says were removed since the copy")
			fs.BoolVar(&noneOK, "confirm-none-removed", false, "confirm that no key was removed since the copy (required without -removed-fingerprints)")
		}
		fs.BoolVar(&stopped, "confirm-stopped-pods", false, "confirm that no storage pod is running (required)")
	}
	if err := fs.Parse(args); err != nil {
		return c, errUsage
	}
	fail := func(msg string) (signerKeysConfig, error) {
		_, _ = fmt.Fprintln(stderr, msg)
		fs.Usage()
		return c, errUsage
	}
	if command == revokeCommand || command == exemptCommand {
		fps, err := fingerprints(fs.Arg(0))
		if !c.login || fs.NArg() != 1 || err != nil || len(fps) != 1 || fps[0].String() != fs.Arg(0) {
			return fail("expected one SHA256: fingerprint with 43 unpadded base64 characters after the flags")
		}
		c.fingerprint = fps[0]
	} else if fs.NArg() > 0 {
		return fail(fmt.Sprintf("unexpected argument %q", fs.Arg(0)))
	}
	if msg := checkStoreFlags(fs, c.storeConfig); msg != "" {
		return fail(msg)
	}
	if msg := c.setKeyIDs(trusted, revoked); msg != "" {
		return fail(msg)
	}
	if c.keyDir == "" || c.pinFile == "" {
		return fail("-signing-key-dir and -pin-file are required")
	}
	switch {
	case command == initCommand && !c.fresh:
		return fail("-confirm-fresh-install is required")
	case command == restoreCommand:
		if c.copyFile == "" || !stopped {
			return fail("-copy-file and -confirm-stopped-pods are required")
		}
		if c.login && (!complete || !latest || c.auditDir == "") {
			return fail("-audit-dir, -confirm-latest-epoch and -confirm-complete-audit are required")
		}
		if msg := c.restoreInputs(sum, removed, noneOK); msg != "" {
			return fail(msg)
		}
	}
	return c, nil
}

func (c *signerKeysConfig) confirmStaleEpoch(id string) error {
	if !ulid.Valid(id) || c.staleEpoch != "" {
		return errors.New("expected a single stale epoch ULID")
	}
	c.staleEpoch = id
	return nil
}

func (c *signerKeysConfig) restoreInputs(sum, removed string, noneOK bool) string {
	if len(sum) != 2*sha256.Size {
		return "-copy-sha256 must be 64 hex characters"
	}
	if _, err := hex.Decode(c.sum[:], []byte(sum)); err != nil {
		return "-copy-sha256 must be 64 hex characters"
	}
	if c.login {
		return ""
	}
	if (removed == "") != noneOK {
		return "exactly one of -removed-fingerprints and -confirm-none-removed is required"
	}
	var err error
	if c.removed, err = fingerprints(removed); err != nil {
		return "-removed-fingerprints: " + err.Error()
	}
	return ""
}

// fingerprints splits a comma-separated list of fingerprints.
func fingerprints(s string) ([]sshsig.Fingerprint, error) {
	if s == "" {
		return nil, nil
	}
	var out []sshsig.Fingerprint
	for v := range strings.SplitSeq(s, ",") {
		digest, ok := strings.CutPrefix(v, "SHA256:")
		b, err := base64.RawStdEncoding.Strict().DecodeString(digest)
		if !ok || err != nil || len(b) != sha256.Size {
			return nil, fmt.Errorf("%q isn't SHA256: and 43 base64 characters", v)
		}
		out = append(out, sshsig.Fingerprint(b))
	}
	return out, nil
}

func changeKeyRegistry(ctx context.Context, registry, command string, args []string, stderr io.Writer) error {
	c, err := parseSignerKeys(registry, command, args, stderr)
	if err != nil {
		return err
	}
	pin, err := loadPin("-pin-file", c.pinFile)
	if err != nil {
		return err
	}
	var backup []byte
	if command == restoreCommand {
		limit := int64(maxSignerKeysCopy)
		if c.login {
			limit = sshlogin.MaxSize
		}
		if backup, err = readSmallFile("-copy-file", c.copyFile, limit); err != nil {
			return err
		}
	}
	signer, err := loadAccountSigner(c.accountInitConfig)
	if err != nil {
		return err
	}
	st, err := newStore(ctx, c.storeConfig, nil)
	if err != nil {
		return err
	}
	b := accountBootstrap{live: st, signer: signer, verifier: signing.NewVerifier(st, c.trusted, c.revoked), config: pin}
	return b.changeSignerKeys(ctx, command, c, backup, stderr)
}

func (b accountBootstrap) changeSignerKeys(ctx context.Context, command string, c signerKeysConfig, backup []byte, stderr io.Writer) error {
	if !c.login || command != restoreCommand {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, signerKeysTimeout)
		defer cancel()
	}
	if c.login {
		w := sshlogin.NewWriter(b.live, b.signer, b.verifier, b.config.DirectoryID)
		switch command {
		case initCommand:
			return w.Initialize(ctx, c.fresh)
		case signCommand:
			return w.Sign(ctx)
		case restoreCommand:
			return restoreLogins(ctx, w, b.verifier, c, backup)
		case revokeCommand:
			return w.RevokeAsOperator(ctx, c.fingerprint)
		case exemptCommand:
			return w.Exempt(ctx, c.fingerprint)
		default:
			return errUsage
		}
	}
	r, actor := b.signerKeys(), wal.Actor{Subject: operator}
	switch command {
	case initCommand:
		err := r.Initialize(ctx, actor)
		if errors.Is(err, signerkeys.ErrExists) {
			return fmt.Errorf("signer-keys init never replaces the signer keys: %w", err)
		}
		return err
	case signCommand:
		return r.Sign(ctx, actor)
	}
	missing, err := r.Restore(ctx, actor, backup, c.sum, c.removed)
	if err != nil {
		return err
	}
	for _, f := range missing {
		if _, err := fmt.Fprintf(stderr, "the copy doesn't have %s, so anyone who holds that key can register it\n", f); err != nil {
			return err
		}
	}
	return nil
}
