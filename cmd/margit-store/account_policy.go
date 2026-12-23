package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/authn/oidc"
)

// signInResolver is what a sign-in uses of an accounts.Resolver.
type signInResolver interface {
	SignIn(ctx context.Context, issuer, subject, requestID string) (string, error)
	Confirm(ctx context.Context, issuer, subject string, idTokenIssued, issued time.Time) error
}

// accountPolicy lets the resolver decide on every OIDC sign-in.
type accountPolicy struct{ resolver signInResolver }

var _ oidc.AccountPolicy = accountPolicy{(*accounts.Resolver)(nil)}

// Admit drops the account ID, because a credential names only the subject.
func (p accountPolicy) Admit(ctx context.Context, l oidc.Login) error {
	_, err := p.resolver.SignIn(ctx, l.Issuer, l.Subject, l.RequestID)
	return accountError(err)
}

// Confirm passes on both times, because a new credential can come from an ID
// token that is older than the account's cutoff.
func (p accountPolicy) Confirm(ctx context.Context, l oidc.Login, issued time.Time) error {
	return accountError(p.resolver.Confirm(ctx, l.Issuer, l.Subject, l.IDTokenIssued, issued))
}

// accountError marks a refusal by package accounts as one by package oidc,
// which doesn't import it. Every other error stays a missing decision.
func accountError(err error) error {
	if errors.Is(err, accounts.ErrRefused) {
		return fmt.Errorf("%w: %w", oidc.ErrRefused, err)
	}
	return err
}
