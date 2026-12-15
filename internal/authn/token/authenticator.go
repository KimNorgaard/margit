package token

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// maxHeader caps the Authorization header, so a huge one fails before any
// decoding.
const maxHeader = 8 << 10

// Authenticator authenticates requests by their access token.
type Authenticator struct {
	Keys        Keys
	Revocations *RevocationCache
	Now         func() time.Time
}

// Authenticate returns the anonymous principal for a request without an
// Authorization header, and the token's principal for a Bearer token or a
// Basic password that passes every check. Anything else fails with
// authn.ErrUnauthenticated. An error reading the revocations fails with
// another error.
func (a *Authenticator) Authenticate(r *http.Request) (authn.Principal, error) {
	h := r.Header.Values("Authorization")
	if len(h) == 0 {
		return authn.Principal{}, nil
	}
	if len(h) > 1 || len(h[0]) > maxHeader {
		return authn.Principal{}, fmt.Errorf("%w: several Authorization headers, or one that is too long", authn.ErrUnauthenticated)
	}
	tok, ok := bearer(h[0])
	if !ok {
		_, tok, ok = r.BasicAuth()
	}
	if !ok {
		return authn.Principal{}, fmt.Errorf("%w: Authorization is neither a Bearer token nor valid Basic credentials", authn.ErrUnauthenticated)
	}
	t, err := Verify(a.Keys, tok, a.Now())
	if err != nil {
		return authn.Principal{}, fmt.Errorf("%w: %w", authn.ErrUnauthenticated, err)
	}

	// Human subjects name their issuer now. An oidc: subject came from a pod
	// that couldn't tell two issuers apart. See ADR 0025.
	if strings.HasPrefix(t.GetSubject(), "oidc:") {
		return authn.Principal{}, fmt.Errorf("%w: %w", authn.ErrUnauthenticated, refusedToken(t, "has a legacy OIDC subject"))
	}
	revoked, err := a.Revocations.Revoked(r.Context(), t)
	if err != nil {
		return authn.Principal{}, err
	}
	if revoked {
		return authn.Principal{}, fmt.Errorf("%w: %w", authn.ErrUnauthenticated, refusedToken(t, "is revoked"))
	}
	return authn.Principal{Subject: t.GetSubject(), Groups: t.GetGroups(), Scopes: t.GetScopes(), TokenID: t.GetId()}, nil
}

func refusedToken(t *margitv1.AccessToken, reason string) error {
	return &authn.RefusedError{Subject: t.GetSubject(), TokenID: t.GetId(), Reason: reason}
}

// bearer returns the token of a Bearer header. The scheme is case-insensitive.
func bearer(h string) (string, bool) {
	scheme, tok, ok := strings.Cut(h, " ")
	return tok, ok && strings.EqualFold(scheme, "Bearer")
}
