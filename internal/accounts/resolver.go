package accounts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
)

// Mode says who may bind a new subject to an account. No mode affects an
// existing binding.
type Mode string

const (
	// ModeRestricted lets only an operator bind a subject.
	ModeRestricted Mode = "restricted"

	// ModeAutomatic also binds an unbound subject at its first sign-in.
	ModeAutomatic Mode = "automatic"

	// ModeDisabled refuses every new binding, for use during recovery.
	ModeDisabled Mode = "disabled"

	// DefaultMode applies when an operator configures no mode.
	DefaultMode = ModeRestricted
)

// ErrRefused means the subject has no account and the mode doesn't let this
// caller create one.
var ErrRefused = errors.New("accounts: provisioning refused")

// Resolver applies the provisioning policy of
// docs/adr/0080-account-provisioning.md. Every sign-in path and the operator
// command use it, and it is safe for concurrent use.
//
// An account ID grants no permissions. After any error the caller must not issue
// a credential.
type Resolver struct {
	repo *Repository
	mode Mode
}

// NewResolver returns ErrConfig for an unknown mode, including an empty one. An
// empty setting could be a lost ModeDisabled.
func NewResolver(repo *Repository, mode Mode) (*Resolver, error) {
	switch mode {
	case ModeRestricted, ModeAutomatic, ModeDisabled:
		return &Resolver{repo: repo, mode: mode}, nil
	}
	return nil, fmt.Errorf("%w: provisioning mode %q isn't %s, %s or %s", ErrConfig, mode, ModeRestricted, ModeAutomatic, ModeDisabled)
}

// SignIn returns the account ID of a login that OIDC verification just accepted.
// issuer is the configured issuer, and subject the unmodified sub. requestID is
// the ID the pod gave the HTTP request. In ModeAutomatic an unbound subject gets
// an account, and in other modes it is ErrRefused.
//
// Existing tokens and sessions prove no fresh login, so their callers use
// Repository.Lookup.
func (r *Resolver) SignIn(ctx context.Context, issuer, subject, requestID string) (string, error) {
	if !ulid.Valid(requestID) {
		return "", fmt.Errorf("%w: sign-in has no request ID", ErrIntent)
	}
	if r.mode != ModeAutomatic {
		return r.existing(ctx, issuer, subject)
	}
	a := wal.Actor{Subject: loginSubject(issuer, subject), RequestID: requestID}
	return r.repo.GetOrBind(ctx, a, issuer, subject)
}

// Preprovision returns the account ID of subject for an operator command, and
// binds subject if it has no account. In ModeDisabled an unbound subject is
// ErrRefused. The operator has checked subject at the provider, because the
// binding is permanent.
func (r *Resolver) Preprovision(ctx context.Context, issuer, subject string) (string, error) {
	if r.mode == ModeDisabled {
		return r.existing(ctx, issuer, subject)
	}
	return r.repo.GetOrBind(ctx, wal.Actor{Subject: "operator"}, issuer, subject)
}

func (r *Resolver) existing(ctx context.Context, issuer, subject string) (string, error) {
	id, err := r.repo.Lookup(ctx, issuer, subject)
	if errors.Is(err, ErrUnbound) {
		return "", fmt.Errorf("%w: subject has no account and the mode is %s", ErrRefused, r.mode)
	}
	return id, err
}

// loginSubject returns the subject of a human principal, as in
// docs/spec/09-auth.md, section 3. internal/authn/oidc puts the same one in
// tokens, but this package can't import an authn implementation.
func loginSubject(issuer, subject string) string {
	sum := sha256.Sum256([]byte(issuer))
	return "oidc-" + hex.EncodeToString(sum[:16]) + ":" + subject
}
