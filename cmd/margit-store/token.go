package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
)

func tokenCmd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) > 0 {
		switch args[0] {
		case "issue":
			return issue(ctx, args[1:], stdout, stderr)
		case "revoke":
			return revoke(ctx, args[1:], stderr)
		}
	}
	_, _ = fmt.Fprintln(stderr, "usage: margit-store token issue [flags]\n       margit-store token revoke [flags]")
	return errUsage
}

type stringList []string

func (l *stringList) String() string     { return fmt.Sprint(*l) }
func (l *stringList) Set(s string) error { *l = append(*l, s); return nil }

// operator is the actor of audit events that margit-store commands write. The
// store credentials authorize them, not a principal.
const operator = "operator"

// issue prints a service-account token to stdout and its ID to stderr, after
// it records the token in the audit log.
func issue(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	var c storeConfig
	var dir, keyID, name, signingDir string
	var scopes stringList
	var ttl time.Duration
	fs := flag.NewFlagSet("margit-store token issue", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addStoreFlags(fs, &c)
	fs.StringVar(&signingDir, "signing-key-dir", "", "`directory` with the signing private keys (required)")
	fs.StringVar(&dir, "token-key-dir", "", "`directory` with the access token keys (required)")
	fs.StringVar(&keyID, "key-id", "", "`ID` of the key that signs the token (required)")
	fs.StringVar(&name, "name", "", "service account `name` (required)")
	fs.Var(&scopes, "scope", "`scope` <org>/<repo|*>:read|write|admin|check, <org>/<repo>:status or host:admin, repeatable")
	fs.DurationVar(&ttl, "ttl", 0, "lifetime, at most 8784h (required)")
	if err := fs.Parse(args); err != nil {
		return errUsage
	}
	fail := func(format string, a ...any) error {
		_, _ = fmt.Fprintf(stderr, format+"\n", a...)
		fs.Usage()
		return errUsage
	}
	switch {
	case fs.NArg() > 0:
		return fail("unexpected argument %q", fs.Arg(0))
	case dir == "" || keyID == "" || name == "" || ttl == 0 || signingDir == "":
		return fail("-signing-key-dir, -token-key-dir, -key-id, -name and -ttl are required")
	case ttl < 0 || ttl > token.MaxLifetime:
		return fail("-ttl must be positive and at most %v", token.MaxLifetime)
	}
	if err := names.CheckOrg(name); err != nil {
		return fail("-name: %v", err)
	}
	for _, s := range scopes {
		if err := builtin.CheckScope(s); err != nil {
			return fail("-scope: %v", err)
		}
	}
	if msg := checkStoreFlags(fs, c); msg != "" {
		return fail("%s", msg)
	}

	keys, err := token.LoadKeys(dir)
	if err != nil {
		return err
	}
	k, ok := keys[keyID]
	if !ok {
		return fmt.Errorf("no key with ID %s in %s", keyID, dir)
	}
	signer, err := signing.LoadSigner(signingDir)
	if err != nil {
		return err
	}
	st, err := newStore(ctx, c, nil)
	if err != nil {
		return err
	}
	tok, id, _, err := token.IssueAudited(ctx, audit.NewWriter(st, signer, time.Now), wal.Actor{Subject: operator}, k, token.Claims{Subject: "serviceaccount:" + name, Scopes: scopes}, ttl, time.Now())
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintln(stdout, tok); err != nil {
		return err
	}
	_, err = fmt.Fprintln(stderr, id)
	return err
}

// revoke revokes one token by ID, or every token of a subject.
func revoke(ctx context.Context, args []string, stderr io.Writer) error {
	var c storeConfig
	var id, subject, signingDir string
	fs := flag.NewFlagSet("margit-store token revoke", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addStoreFlags(fs, &c)
	fs.StringVar(&signingDir, "signing-key-dir", "", "`directory` with the signing private keys (required)")
	fs.StringVar(&id, "id", "", "`ID` of the token to revoke")
	fs.StringVar(&subject, "subject", "", "`subject` whose tokens to revoke")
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
	if signingDir == "" {
		return fail("-signing-key-dir is required")
	}
	if (id == "") == (subject == "") {
		return fail("give exactly one of -id and -subject")
	}
	if id != "" && !ulid.Valid(id) {
		return fail("-id %q isn't a token ID", id)
	}
	if subject != "" && !token.ValidSubject(subject) {
		return fail("-subject %q isn't serviceaccount:<name>, oidc-<issuer key>:<sub> or oidc:<sub>", subject)
	}

	signer, err := signing.LoadSigner(signingDir)
	if err != nil {
		return err
	}
	st, err := newStore(ctx, c, nil)
	if err != nil {
		return err
	}
	before, err := token.RevokeAudited(ctx, st, audit.NewWriter(st, signer, time.Now), wal.Actor{Subject: operator}, id, subject, time.Now())
	if err != nil || subject == "" {
		return err
	}
	_, err = fmt.Fprintf(stderr, "tokens of %s issued after %s are valid\n", subject, before.UTC().Format(time.RFC3339))
	return err
}

// apiTokens issues and revokes tokens for the Storage API, with the checks of
// token issue and token revoke. It holds the issue key so the API doesn't
// import an authn implementation.
type apiTokens struct {
	st    store
	aw    *audit.Writer
	keys  token.Keys
	keyID string
}

func (t apiTokens) Issue(ctx context.Context, a wal.Actor, name string, scopes []string, ttl time.Duration) (tok, id string, expires time.Time, err error) {
	k, ok := t.keys[t.keyID]
	if t.keyID == "" || !ok {
		return "", "", time.Time{}, storageapi.ErrNoIssueKey
	}
	if err := names.CheckOrg(name); err != nil {
		return "", "", time.Time{}, fmt.Errorf("%w: name: %w", storageapi.ErrInvalid, err)
	}
	for _, s := range scopes {
		if err := builtin.CheckScope(s); err != nil {
			return "", "", time.Time{}, fmt.Errorf("%w: %w", storageapi.ErrInvalid, err)
		}

		// A leaked admin token must not mint its own replacement. Only token
		// issue, which doesn't go through apiTokens, issues host:admin.
		if s == "host:admin" {
			return "", "", time.Time{}, fmt.Errorf("%w: the API doesn't issue host:admin", storageapi.ErrInvalid)
		}
	}
	// IssueAudited checks the lifetime and the token's size.
	tok, id, expires, err = token.IssueAudited(ctx, t.aw, a, k, token.Claims{Subject: "serviceaccount:" + name, Scopes: scopes}, ttl, time.Now())
	if errors.Is(err, token.ErrInvalid) {
		err = fmt.Errorf("%w: %w", storageapi.ErrInvalid, err)
	}
	return tok, id, expires, err
}

func (t apiTokens) Revoke(ctx context.Context, a wal.Actor, id, subject string) (time.Time, error) {
	if subject != "" && !token.ValidSubject(subject) {
		return time.Time{}, fmt.Errorf("%w: subject %q isn't serviceaccount:<name>, oidc-<issuer key>:<sub> or oidc:<sub>", storageapi.ErrInvalid, subject)
	}
	return token.RevokeAudited(ctx, t.st, t.aw, a, id, subject, time.Now())
}
