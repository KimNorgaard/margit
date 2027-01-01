package sshlogin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Authenticator checks SSH login grants. It shares the pod's revocation and
// account checks with HTTP, but SSH always requires a bound account.
type Authenticator struct {
	Registry       *Reader
	Refusals       *authn.RefusalLog
	Revoked        func(context.Context, *margitv1.AccessToken) (bool, error)
	AccountAccepts func(ctx context.Context, subject string, issued time.Time) (accountID string, accepted bool, err error)
	Now            func() time.Time
}

// AuthenticateSSH takes the canonical key type and SHA-256 fingerprint only
// after the SSH transport has verified the session signature.
func (a *Authenticator) AuthenticateSSH(ctx context.Context, algorithm string, fingerprint [32]byte) (authn.Principal, string, error) {
	return a.check(ctx, Authentication, algorithm, fingerprint)
}

// SSHCommand checks the same key before each command. A renewal can replace
// the grant, including its scopes, while the connection stays open.
func (a *Authenticator) SSHCommand(ctx context.Context, algorithm string, fingerprint [32]byte) (authn.Principal, string, error) {
	return a.check(ctx, Command, algorithm, fingerprint)
}

func (a *Authenticator) check(ctx context.Context, purpose Purpose, algorithm string, fingerprint [32]byte) (authn.Principal, string, error) {
	if a.Registry == nil || a.AccountAccepts == nil || a.Revoked == nil || a.Now == nil {
		return authn.Principal{}, "", errors.New("sshlogin: incomplete authentication settings")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	keys, _, err := a.Registry.Read(ctx, purpose)
	if err != nil {
		return authn.Principal{}, "", a.failure(ctx, "read keys", err)
	}
	k := loginKey(keys, algorithm, fingerprint)
	g := k.GetGrant()
	if g == nil {
		return authn.Principal{}, "", a.refused(ctx, nil, "")
	}
	if !a.Now().Before(g.GetExpiresAt().AsTime()) {
		return authn.Principal{}, "", a.refused(ctx, g, "has expired")
	}
	revoked, err := a.Revoked(ctx, &margitv1.AccessToken{Id: g.GetTokenId(), Subject: g.GetSubject()})
	if err != nil {
		return authn.Principal{}, "", a.failure(ctx, "check revocations", err)
	}
	if revoked {
		return authn.Principal{}, "", a.refused(ctx, g, "is revoked")
	}
	id, accepted, err := a.AccountAccepts(ctx, g.GetSubject(), ulid.Time(g.GetTokenId()))
	if err != nil {
		return authn.Principal{}, "", a.failure(ctx, "check account", err)
	}
	if !accepted || id != k.GetAccountId() {
		return authn.Principal{}, "", a.refused(ctx, g, "is refused by its account")
	}
	// Expiry or a permanent registry failure can overtake either check.
	if a.Registry.Epoch() == "" {
		return authn.Principal{}, "", a.failure(ctx, "check registry", ErrDisabled)
	}
	if err := ctx.Err(); err != nil {
		return authn.Principal{}, "", a.failure(ctx, "check credentials", err)
	}
	if !a.Now().Before(g.GetExpiresAt().AsTime()) {
		return authn.Principal{}, "", a.refused(ctx, g, "has expired")
	}
	return authn.Principal{Subject: g.GetSubject(), TokenID: g.GetTokenId(), Scopes: g.GetScopes()}, id, nil
}

// A backend error may include sensitive data. Log only the local step.
func (a *Authenticator) failure(ctx context.Context, step string, err error) error {
	if a.Refusals != nil {
		a.Refusals.Unauthenticated(ctx, "SSH", errors.New(step+" failed"))
	}
	return fmt.Errorf("sshlogin: %s: %w", step, err)
}

// Only a verified registry can supply the subject and token ID for refusal logging.
func (a *Authenticator) refused(ctx context.Context, g *margitv1.SSHGrant, reason string) error {
	err := authn.ErrUnauthenticated
	if g != nil {
		err = fmt.Errorf("%w: %w", err, &authn.RefusedError{
			Subject: g.GetSubject(), TokenID: g.GetTokenId(), Reason: reason,
		})
	}
	if a.Refusals != nil {
		a.Refusals.Unauthenticated(ctx, "SSH", err)
	}
	return err
}

func loginKey(keys *margitv1.SSHLoginKeys, algorithm string, fingerprint [32]byte) *margitv1.SSHLoginKey {
	for _, k := range keys.GetKeys() {
		if !k.GetRevoked() && k.GetAlgorithm() == algorithm && bytes.Equal(k.GetFingerprint(), fingerprint[:]) {
			return k
		}
	}
	return nil
}
