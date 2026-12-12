// Package oidc verifies OIDC ID tokens from one issuer and maps them to the
// claims of a margit access token. See docs/adr/0023-oidc-login.md.
package oidc

import (
	"errors"
	"fmt"
	"net/http"
	"time"
)

// ErrUnavailable means the IdP couldn't be reached or answered with a
// server error, so a request fails with 500 and not as a refused login.
var ErrUnavailable = errors.New("oidc: identity provider unavailable")

const timeout = 10 * time.Second

// NewHTTPClient returns the client for every request to the IdP. It follows
// no redirect, so a redirect can't carry a code, verifier or secret to
// another host.
func NewHTTPClient() *http.Client {
	return clientFor(http.DefaultTransport)
}

func clientFor(rt http.RoundTripper) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: markUnavailable{rt},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("oidc: the identity provider redirected")
		},
	}
}

// markUnavailable wraps network errors and 5xx replies in ErrUnavailable.
// go-oidc wraps transport errors with %w, so the mark survives to Verify.
type markUnavailable struct{ next http.RoundTripper }

func (m markUnavailable) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := m.next.RoundTrip(r)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if resp.StatusCode >= http.StatusInternalServerError {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("%w: %s %s", ErrUnavailable, r.URL.Redacted(), resp.Status)
	}
	return resp, nil
}
