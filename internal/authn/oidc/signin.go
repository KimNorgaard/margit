package oidc

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/KimNorgaard/margit/internal/ulid"
)

// ErrRefused means the account policy refuses a verified login.
var ErrRefused = errors.New("oidc: account policy refused the sign-in")

// Login is a verified login, as an AccountPolicy sees it.
type Login struct {
	// Issuer is the configured issuer, which the token's iss may spell
	// differently.
	Issuer string
	// Subject is the unmodified sub.
	Subject string
	// RequestID is the ID the pod gave the HTTP request.
	RequestID string
	// IDTokenIssued is the ID token's claim named exactly iat, in whole seconds.
	IDTokenIssued time.Time
}

// AccountPolicy decides which verified logins get a credential. See
// docs/adr/0080-account-provisioning.md and docs/adr/0083-account-suspension.md.
//
// An error that wraps ErrRefused refuses the login. Any other error, even one
// that wraps ErrInvalid, means there is no decision, which also yields no
// credential. That error is logged, so it must not hold the subject or an
// account ID.
type AccountPolicy interface {
	// Admit runs before a credential exists. It may bind the subject to a new
	// account.
	Admit(ctx context.Context, l Login) error

	// Confirm runs once the credential exists and before anyone receives it.
	// issued is the credential's own issue time. Confirm reads the account state
	// without a cache, so it sees a suspension that committed after Admit.
	Confirm(ctx context.Context, l Login, issued time.Time) error
}

// signIn combines Verify and admit for flows that need no further claims.
func (p *Provider) signIn(ctx context.Context, raw, clientID, nonce string) (Identity, error) {
	id, err := p.Verify(ctx, raw, clientID, nonce)
	if err != nil {
		return Identity{}, err
	}
	if err := p.admit(ctx, id.Login); err != nil {
		return Identity{}, err
	}
	return id, nil
}

// admit runs after all ID token checks, including auth_time for SSH.
func (p *Provider) admit(ctx context.Context, login Login) error {
	if p.cfg.Accounts != nil {
		if err := p.cfg.Accounts.Admit(ctx, login); err != nil {
			return policyError(err)
		}
	}
	return nil
}

// confirm asks the account policy about a new credential of l. credentialID is
// the ULID of the token or session, whose time is the issue time that later
// checks of the credential use.
func (p *Provider) confirm(ctx context.Context, l Login, credentialID string) error {
	if p.cfg.Accounts == nil {
		return nil
	}
	if !ulid.Valid(credentialID) {
		return errors.New("oidc: the credential's ID isn't a ULID")
	}
	if err := p.cfg.Accounts.Confirm(ctx, l, ulid.Time(credentialID)); err != nil {
		return policyError(err)
	}
	return nil
}

// policyError drops the detail of a refusal, which could name the person. It
// keeps only the text of any other error, because an ErrInvalid in its chain
// would make a missing decision look like a refused ID token.
func policyError(err error) error {
	if errors.Is(err, ErrRefused) {
		return ErrRefused
	}
	return errors.New("oidc: account policy: " + err.Error())
}

// loginStatus returns the status of a failed storage login or token exchange.
func loginStatus(err error) int {
	switch {
	case errors.Is(err, ErrNoAccess):
		return http.StatusNotFound
	case errors.Is(err, ErrRefused):
		return http.StatusForbidden
	case errors.Is(err, ErrInvalid):
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}
