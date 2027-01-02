package webui

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// profileTimeout bounds everything a sign-in does for the user's profile, and
// everything the profile page waits for.
const profileTimeout = 2 * time.Second

// The pages of the account settings.
const (
	profilePath       = "/-/profile"
	organizationsPath = "/-/organizations"
	sshKeysPath       = "/-/ssh-keys"
)

func isAccountPage(path string) bool {
	return path == profilePath || path == organizationsPath || path == sshKeysPath
}

var (
	errProfileDenied      = errors.New("webui: storage denied the caller request")
	errNoProfile          = errors.New("webui: no profile")
	errProfileUnavailable = errors.New("webui: profile unavailable")
)

// humanForm matches what humanSubject returns for any issuer and a non-empty
// sub, which may hold any character.
var humanForm = regexp.MustCompile(`(?s)^oidc-[0-9a-f]{32}:.`)

// profile shows a signed-in visitor their own handle.
func (h *handler) profile(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), profileTimeout)
	defer cancel()
	handle, err := h.ownHandle(ctx, r)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.render(w, r, http.StatusOK, &view{Template: "profile", Title: "Profile", Handle: handle})
}

// sshKeys explains SSH keys and links to storage, which alone knows them. It asks
// storage nothing, so it needs no session and works during an outage. A malformed
// or repeated session cookie is still refused, as on every other page.
func (h *handler) sshKeys(w http.ResponseWriter, r *http.Request) {
	if _, err := h.session(r); err != nil {
		h.fail(w, r, err)
		return
	}
	h.render(w, r, http.StatusOK, &view{Template: "ssh-keys", Title: "SSH keys"})
}

// ownHandle returns the handle of the account that storage names for the
// request's session. Nothing else in the request selects an account.
func (h *handler) ownHandle(ctx context.Context, r *http.Request) (string, error) {
	s, err := h.session(r)
	if err != nil {
		return "", err
	}
	if s == nil {
		return "", errSession
	}
	c, err := h.sessionClient(ctx, s)
	if err != nil {
		return "", err
	}

	caller, err := c.VerifiedCaller(ctx)
	switch code := statusCode(err); {
	case code == http.StatusUnauthorized:
		return "", errSession
	case code == http.StatusForbidden:
		return "", errProfileDenied
	case err != nil:
		// The error's text can quote the response, which names the subject and the
		// account, so it is left out of the log.
		return "", fmt.Errorf("%w: read caller: status %d, timeout %t", errProfileUnavailable, code, ctx.Err() != nil)
	case caller.Kind == storageapiv1.Human && !humanForm.MatchString(caller.Subject):
		return "", fmt.Errorf("%w: read caller: malformed subject of a human", errProfileUnavailable)
	case caller.Kind == storageapiv1.Service:
		name, ok := strings.CutPrefix(caller.Subject, "serviceaccount:")
		if !ok || !orgName.MatchString(name) || name == reservedOrg || caller.AccountId != nil {
			return "", fmt.Errorf("%w: read caller: malformed service account", errProfileUnavailable)
		}
		return "", errNoProfile
	case caller.Kind != storageapiv1.Human || caller.AccountId == nil:
		return "", errNoProfile
	}

	handle, err := h.auth.LookupProfile(ctx, *caller.AccountId)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errProfileUnavailable, err)
	}
	if handle == "" {
		return "", errNoProfile
	}
	return handle, nil
}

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
