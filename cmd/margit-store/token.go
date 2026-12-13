package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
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
	fs.Var(&scopes, "scope", "`scope` <org>/<repo|*>:read|write, repeatable")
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
	tok, id, err := issueIn(ctx, audit.NewWriter(st, signer, time.Now), k, token.Claims{Subject: "serviceaccount:" + name, Scopes: scopes}, ttl, time.Now())
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintln(stdout, tok); err != nil {
		return err
	}
	_, err = fmt.Fprintln(stderr, id)
	return err
}

// issueIn issues a token for c and records it in aw. It returns the token
// only after the event is written.
func issueIn(ctx context.Context, aw *audit.Writer, k token.Key, c token.Claims, ttl time.Duration, now time.Time) (tok, id string, err error) { //nolint:revive // argument-limit: the event needs every one.
	tok, id, err = token.Issue(k, c, now, ttl)
	if err != nil {
		return "", "", err
	}
	err = aw.Write(ctx, &margitv1.AuditEvent{
		Actor: operator,
		Body: &margitv1.AuditEvent_TokenIssued{TokenIssued: &margitv1.TokenIssued{
			// The token counts its expiry from the time in its ID.
			TokenId: id, Subject: c.Subject, Scopes: c.Scopes, Expires: timestamppb.New(ulid.Time(id).Add(ttl)),
		}},
	})
	if err != nil {
		return "", "", fmt.Errorf("record token: %w", err)
	}
	return tok, id, nil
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
	if subject != "" && !validSubject(subject) {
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
	before, err := revokeIn(ctx, st, audit.NewWriter(st, signer, time.Now), id, subject, time.Now())
	if err != nil || subject == "" {
		return err
	}
	_, err = fmt.Fprintf(stderr, "tokens of %s issued after %s are valid\n", subject, before.UTC().Format(time.RFC3339))
	return err
}

// humanSubject matches oidc-<issuer key>:<sub> with a non-empty sub, which
// may hold any character.
var humanSubject = regexp.MustCompile(`(?s)^oidc-[0-9a-f]{32}:.`)

// validSubject checks only the shape of a subject, so a revocation for a sub
// or issuer key that matches nothing still goes through. oidc:<sub> stays
// valid for tokens from pods that run a version before ADR 0025.
func validSubject(s string) bool {
	if name, ok := strings.CutPrefix(s, "serviceaccount:"); ok {
		return names.CheckOrg(name) == nil
	}
	sub, ok := strings.CutPrefix(s, "oidc:")
	return humanSubject.MatchString(s) || ok && sub != ""
}

// revokeIn records the revocation in aw, then revokes in st. For a subject,
// it returns the time before which its tokens are revoked.
func revokeIn(ctx context.Context, st store, aw *audit.Writer, id, subject string, now time.Time) (time.Time, error) { //nolint:revive // argument-limit: the event needs every one.
	ctx, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	if id != "" {
		if err := recordRevoke(ctx, aw, &margitv1.TokenRevoked{TokenId: id}); err != nil {
			return time.Time{}, err
		}
		return time.Time{}, token.RevokeID(ctx, st, id, now)
	}

	// A verifier accepts tokens issued up to MaxSkew ahead, so the
	// revocation covers tokens from an issuer whose clock runs ahead. It is
	// rounded up to the second that revoke prints.
	before := now.Add(token.MaxSkew)
	if s := before.Truncate(time.Second); !s.Equal(before) {
		before = s.Add(time.Second)
	}
	if err := recordRevoke(ctx, aw, &margitv1.TokenRevoked{Subject: subject, Before: timestamppb.New(before)}); err != nil {
		return time.Time{}, err
	}
	return before, token.RevokeSubject(ctx, st, subject, before, now)
}

func recordRevoke(ctx context.Context, aw *audit.Writer, r *margitv1.TokenRevoked) error {
	err := aw.Write(ctx, &margitv1.AuditEvent{Actor: operator, Body: &margitv1.AuditEvent_TokenRevoked{TokenRevoked: r}})
	if err != nil {
		return fmt.Errorf("record revocation: %w", err)
	}
	return nil
}
