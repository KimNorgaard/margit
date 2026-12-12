// Package authn resolves a request to the principal that sent it. See
// docs/adr/0020-authn-authz-admission.md.
package authn

import (
	"errors"
	"net/http"
)

// Principal is who sent a request.
type Principal struct {
	// Subject is empty for an anonymous client.
	Subject string
	Groups  []string
	Scopes  []string
	TokenID string
}

// Anonymous reports whether p is an anonymous client.
func (p Principal) Anonymous() bool {
	return p.Subject == ""
}

// Authenticator is the authentication seam for HTTP requests.
type Authenticator interface {
	// Authenticate resolves r to its principal. A request without
	// credentials is anonymous, and one whose credentials don't verify gets
	// ErrUnauthenticated, never the anonymous principal.
	Authenticate(r *http.Request) (Principal, error)
}

// ErrUnauthenticated means the request's credentials didn't verify.
var ErrUnauthenticated = errors.New("authn: unauthenticated")

// Anonymous accepts only requests without an Authorization header, as
// anonymous clients.
var Anonymous Authenticator = anonymous{}

type anonymous struct{}

func (anonymous) Authenticate(r *http.Request) (Principal, error) {
	if len(r.Header.Values("Authorization")) > 0 {
		return Principal{}, ErrUnauthenticated
	}
	return Principal{}, nil
}
