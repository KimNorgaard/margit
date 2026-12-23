package token

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// maxHeader caps the Authorization header, so a huge one fails before any
// decoding.
const maxHeader = 8 << 10

// AccountChecker decides whether the account behind a human credential still
// accepts it. See docs/adr/0083-account-suspension.md.
type AccountChecker interface {
	// Accepts reports whether a credential of subject, issued at issued, is
	// still good. subject names its issuer, as in the token. False refuses the
	// credential, and an error means there is no decision. accountID is the
	// account the decision is about, and empty if subject has none or the
	// credential isn't accepted.
	Accepts(ctx context.Context, subject string, issued time.Time) (accountID string, accepted bool, err error)
}

// Authenticator authenticates requests by their access token.
type Authenticator struct {
	Keys        Keys
	Revocations *RevocationCache

	// Accounts checks human tokens after Revocations. Nil turns the check off.
	Accounts AccountChecker

	Now func() time.Time
}

// Authenticate returns the anonymous principal for a request without an
// Authorization header, and the token's principal for a Bearer token or a
// Basic password that passes every check. Anything else fails with
// authn.ErrUnauthenticated. An error reading the revocations or checking the
// account fails with another error. The account ID is the one that Accounts
// returned with its decision.
func (a *Authenticator) Authenticate(r *http.Request) (p authn.Principal, accountID string, err error) {
	h := r.Header.Values("Authorization")
	if len(h) == 0 {
		return authn.Principal{}, "", nil
	}
	if len(h) > 1 || len(h[0]) > maxHeader {
		return authn.Principal{}, "", fmt.Errorf("%w: several Authorization headers, or one that is too long", authn.ErrUnauthenticated)
	}
	tok, ok := bearer(h[0])
	if !ok {
		_, tok, ok = r.BasicAuth()
	}
	if !ok {
		return authn.Principal{}, "", fmt.Errorf("%w: Authorization is neither a Bearer token nor valid Basic credentials", authn.ErrUnauthenticated)
	}
	t, err := Verify(a.Keys, tok, a.Now())
	if err != nil {
		return authn.Principal{}, "", fmt.Errorf("%w: %w", authn.ErrUnauthenticated, err)
	}

	// Human subjects name their issuer now. An oidc: subject came from a pod
	// that couldn't tell two issuers apart. See ADR 0025.
	if strings.HasPrefix(t.GetSubject(), "oidc:") {
		return authn.Principal{}, "", fmt.Errorf("%w: %w", authn.ErrUnauthenticated, refusedToken(t, "has a legacy OIDC subject"))
	}
	revoked, err := a.Revocations.Revoked(r.Context(), t)
	if err != nil {
		return authn.Principal{}, "", err
	}
	if revoked {
		return authn.Principal{}, "", fmt.Errorf("%w: %w", authn.ErrUnauthenticated, refusedToken(t, "is revoked"))
	}
	accountID, accepted, err := accountAccepts(r.Context(), a.Accounts, t)
	if err != nil {
		return authn.Principal{}, "", err
	}
	if !accepted {
		return authn.Principal{}, "", fmt.Errorf("%w: %w", authn.ErrUnauthenticated, refusedToken(t, "is refused by its account"))
	}
	return authn.Principal{Subject: t.GetSubject(), Groups: t.GetGroups(), Scopes: t.GetScopes(), TokenID: t.GetId()}, accountID, nil
}

// accountAccepts asks c about t. Without c, and for a subject that isn't
// human, it accepts t without an account.
func accountAccepts(ctx context.Context, c AccountChecker, t *margitv1.AccessToken) (accountID string, accepted bool, err error) {
	if c == nil || !authn.IsHuman(t.GetSubject()) {
		return "", true, nil
	}
	accountID, accepted, err = c.Accepts(ctx, t.GetSubject(), ulid.Time(t.GetId()))
	if err != nil {
		return "", false, fmt.Errorf("token: check account: %w", err)
	}
	return accountID, accepted, nil
}

func refusedToken(t *margitv1.AccessToken, reason string) error {
	return &authn.RefusedError{Subject: t.GetSubject(), TokenID: t.GetId(), Reason: reason}
}

// bearer returns the token of a Bearer header. The scheme is case-insensitive.
func bearer(h string) (string, bool) {
	scheme, tok, ok := strings.Cut(h, " ")
	return tok, ok && strings.EqualFold(scheme, "Bearer")
}
