package webui

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"time"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// profileTimeout bounds everything a sign-in does for the user's profile.
const profileTimeout = 2 * time.Second

// signInProfile asks storage whose session s is and assigns the profile of that
// account. An error means that the sign-in is refused. An outage is only
// logged, because browsing works without a profile and the next sign-in tries
// again. See docs/adr/0082-forge-profiles.md.
func (h *handler) signInProfile(ctx context.Context, s *session, id Identity) error {
	if h.auth.AssignProfile == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, profileTimeout)
	defer cancel()

	// The text of a storage error can quote the response, which names the
	// subject and the account. Only its status is logged.
	skip := func(step string, err error) {
		h.log.WarnContext(ctx, "signed in without a profile", "step", step, "status", statusCode(err), "timeout", ctx.Err() != nil)
	}

	c, err := h.sessionClient(ctx, s)
	switch {
	case errors.Is(err, errSession):
		return fmt.Errorf("%w: storage refused the new session", ErrSignInRefused)
	case statusCode(err) == http.StatusForbidden:
		return err // Storage refused the forge's own secret, so no page would work.
	case err != nil:
		skip("exchange session", err)
		return nil
	}

	caller, err := c.Caller(ctx)
	switch code := statusCode(err); {
	case code == http.StatusUnauthorized, code == http.StatusForbidden:
		return fmt.Errorf("%w: storage answered the caller request with status %d", ErrSignInRefused, code)
	case err != nil:
		skip("read caller", err)
		return nil
	case caller.Subject != humanSubject(h.auth.Issuer, id.Subject):
		return fmt.Errorf("%w: storage names another subject than the ID token", ErrSignInRefused)
	case caller.Kind != storageapiv1.Human || caller.AccountId == nil:
		h.log.InfoContext(ctx, "signed in without a profile, because storage names no human account")
		return nil
	}

	if err := h.auth.AssignProfile(ctx, *caller.AccountId, id.Claims); err != nil {
		h.log.WarnContext(ctx, "signed in without a profile", "step", "assign profile", "error", err)
	}
	return nil
}

// humanSubject returns the subject that storage gives the human whom issuer
// calls sub (Spec 9 section 3). Storage has its own copy, because the forge
// links none of its packages.
func humanSubject(issuer, sub string) string {
	sum := sha256.Sum256([]byte(issuer))
	return "oidc-" + hex.EncodeToString(sum[:16]) + ":" + sub
}
