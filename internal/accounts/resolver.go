package accounts

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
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

// ErrRefused means a confirmed directory refuses the subject. It has no account
// and the caller can't create one, or its account doesn't accept the sign-in.
var ErrRefused = errors.New("accounts: refused by account policy")

// Resolver applies the provisioning policy of
// docs/adr/0080-account-provisioning.md and the sign-in check of
// docs/adr/0083-account-suspension.md. Every sign-in path and the operator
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
	a := wal.Actor{Subject: authn.HumanSubject(issuer, subject), RequestID: requestID}
	return r.repo.GetOrBind(ctx, a, issuer, subject)
}

// Confirm decides whether the credential of a sign-in may be returned. The caller
// calls it after SignIn, once the credential exists, with the same issuer and
// subject. idTokenIssued is the ID token's iat, and issued the credential's own
// issue time.
//
// It reads the live directory on every call, so it sees a suspension that
// committed before the call. It returns ErrRefused for a subject without an
// account, a suspended account, and an issue time before the account's cutoff.
// Any other error means there is no decision. It never binds a subject, whatever
// the mode.
//
// Only a version 2 directory can say who is suspended. Repository.Load refuses
// that version for now, so every call fails.
func (r *Resolver) Confirm(ctx context.Context, issuer, subject string, idTokenIssued, issued time.Time) error {
	if err := r.repo.checkIssuer(issuer); err != nil {
		return err
	}
	cur, err := r.repo.Load(ctx)
	if err != nil {
		return err
	}
	return confirmSignIn(cur.Directory(), subject, idTokenIssued, issued)
}

// confirmSignIn is the decision of Confirm from the confirmed directory d. Its
// errors can reach a log, so they don't name the subject or the account.
func confirmSignIn(d *margitv1.AccountDirectory, subject string, idTokenIssued, issued time.Time) error {
	if err := checkHoldsStates(d); err != nil {
		return err
	}
	bound, active := accountAccepts(d, subject, idTokenIssued, issued)
	if !bound {
		return fmt.Errorf("%w: subject has no account", ErrRefused)
	}
	if !active {
		return fmt.Errorf("%w: account is suspended, or the sign-in is older than its cutoff", ErrRefused)
	}
	return nil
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
