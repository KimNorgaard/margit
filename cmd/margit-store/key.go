package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/usecases/revokekey"
)

func keyCmd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) > 0 && args[0] == "revoke" {
		return revokeKey(ctx, args[1:], stdout, stderr)
	}
	_, _ = fmt.Fprintln(stderr, "usage: margit-store key revoke [flags]")
	return errUsage
}

// keyIDs splits a comma-separated list of key IDs and checks their format.
func keyIDs(s string) ([]string, error) {
	if s == "" {
		return nil, nil
	}
	ids := strings.Split(s, ",")
	for _, id := range ids {
		if len(id) != 96 || strings.Trim(id, "0123456789abcdef") != "" {
			return nil, fmt.Errorf("key ID %q isn't 96 lowercase hex characters", id)
		}
	}
	return ids, nil
}

// revokeKey reports the messages a key pair signed, and with -write endorses
// those signed before -before. Run it after the rotation and before the pods
// list the pair in -revoked-key-ids.
func revokeKey(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	var c storeConfig
	var signingDir, revoke, trusted, revoked, before string
	var write bool
	fs := flag.NewFlagSet("margit-store key revoke", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addStoreFlags(fs, &c)
	fs.StringVar(&signingDir, "signing-key-dir", "", "`directory` with the current signing private keys (required)")
	fs.StringVar(&revoke, "key-ids", "", "comma-separated signing key `IDs` to revoke, still trusted (required)")
	fs.StringVar(&before, "before", "", "RFC 3339 `time`: messages stored before it are endorsed (required)")
	fs.StringVar(&trusted, "trusted-key-ids", "", "the pods' -trusted-key-ids (required)")
	fs.StringVar(&revoked, "revoked-key-ids", "", "the pods' -revoked-key-ids")
	fs.BoolVar(&write, "write", false, "write the audit event and the endorsements, instead of only reporting")
	if err := fs.Parse(args); err != nil {
		return errUsage
	}
	fail := func(format string, a ...any) error {
		_, _ = fmt.Fprintf(stderr, format+"\n", a...)
		fs.Usage()
		return errUsage
	}
	if fs.NArg() > 0 {
		return fail("unexpected argument %q", fs.Arg(0))
	}
	if msg := checkStoreFlags(fs, c); msg != "" {
		return fail("%s", msg)
	}
	if signingDir == "" || revoke == "" || before == "" || trusted == "" {
		return fail("-signing-key-dir, -key-ids, -before and -trusted-key-ids are required")
	}
	cfg := revokekey.Config{}
	var err error
	if cfg.Before, err = time.Parse(time.RFC3339, before); err != nil {
		return fail("-before: %v", err)
	}
	for _, f := range []struct {
		name string
		s    string
		ids  *[]string
	}{{"key-ids", revoke, &cfg.KeyIDs}, {"trusted-key-ids", trusted, &cfg.Trusted}, {"revoked-key-ids", revoked, &cfg.Revoked}} {
		if *f.ids, err = keyIDs(f.s); err != nil {
			return fail("-%s: %v", f.name, err)
		}
	}
	for _, id := range cfg.KeyIDs {
		if !slices.Contains(cfg.Trusted, id) {
			return fail("key ID %s isn't in -trusted-key-ids", id)
		}
	}
	for _, id := range cfg.Revoked {
		if slices.Contains(cfg.Trusted, id) {
			return fail("key ID %s is in both -trusted-key-ids and -revoked-key-ids", id)
		}
	}

	signer, err := endorser(signingDir, cfg)
	if err != nil {
		return err
	}
	st, err := newStore(ctx, c, nil)
	if err != nil {
		return err
	}
	p, err := revokekey.Find(ctx, st, cfg)
	if err != nil {
		return err
	}
	if err := report(stdout, p); err != nil {
		return err
	}
	if !write {
		return nil
	}
	return p.Write(ctx, signer, audit.NewWriter(st, signer, time.Now), operator)
}

// endorser loads the keys that sign the endorsements. Readers trust an
// endorsement only from trusted keys that aren't revoked.
func endorser(dir string, cfg revokekey.Config) (*signing.Signer, error) {
	signer, err := signing.LoadSigner(dir)
	if err != nil {
		return nil, err
	}
	for _, k := range signer.PublicKeys() {
		id := signing.KeyID(k)
		if slices.Contains(cfg.KeyIDs, id) {
			return nil, fmt.Errorf("signing key %s in -signing-key-dir is one of the keys to revoke", id)
		}
		if !slices.Contains(cfg.Trusted, id) {
			return nil, fmt.Errorf("signing key %s in -signing-key-dir isn't in -trusted-key-ids", id)
		}
	}
	return signer, nil
}

// report prints what Find found, one line per scope, per later message and
// per error.
func report(w io.Writer, p *revokekey.Plan) error {
	var b strings.Builder
	for _, scope := range slices.Sorted(maps.Keys(p.Endorse)) {
		fmt.Fprintf(&b, "endorse %s: %d messages\n", scope, len(p.Endorse[scope]))
	}
	for _, m := range p.Later {
		lm := "not listed"
		if !m.LastModified.IsZero() {
			lm = m.LastModified.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(&b, "not endorsed %s: %s, stored %s", m.Scope, m.Key, lm)
		if m.Newest {
			b.WriteString(", newest entry: pods will refuse the repository")
		}
		b.WriteString("\n")
	}
	for _, key := range slices.Sorted(maps.Keys(p.Done)) {
		fmt.Fprintf(&b, "done %s\n", key)
	}
	for _, err := range p.Errors {
		fmt.Fprintf(&b, "error: %v\n", err)
	}
	_, err := io.WriteString(w, b.String())
	return err
}
