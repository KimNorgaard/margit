package webui

import (
	"context"
	"errors"
	"fmt"
	"net/http"
)

var (
	errOrganizationsSignIn      = errors.New("webui: the organizations page needs sign-in")
	errOrganizationsDenied      = errors.New("webui: storage denied the memberships request")
	errOrganizationsUnavailable = errors.New("webui: memberships unavailable")
)

// organizations shows a signed-in visitor their own organizations and teams. Nothing in
// the request but the session selects an account. See
// docs/adr/0148-inspecting-organization-access.md.
func (h *handler) organizations(ctx context.Context, _ *http.Request) (*view, error) {
	if !h.signedIn {
		return nil, errOrganizationsSignIn
	}
	orgs, err := h.client.Memberships(ctx)
	switch code := statusCode(err); {
	case code == http.StatusUnauthorized:
		return nil, err // visit ends the session.
	case code == http.StatusForbidden:
		return nil, errOrganizationsDenied
	case code == http.StatusNotFound:
		return nil, errNotFound // Storage has no membership route.
	case err != nil:
		// The error's text can quote the response, so it is left out of the log.
		return nil, fmt.Errorf("%w: status %d, timeout %t", errOrganizationsUnavailable, code, ctx.Err() != nil)
	}
	return &view{Template: "organizations", Title: "Organizations", Organizations: orgs}, nil
}
