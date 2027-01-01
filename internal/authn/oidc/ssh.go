package oidc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	sshLoginSchema         = 4
	purposeSSH     purpose = "SSH login keys"
	sshCookie              = "__Host-margit-ssh"
)

// SSHConfig completes a fresh sign-in to manage SSH login keys. All fields are
// required. Errors reach the log and must not identify a refused login.
type SSHConfig struct {
	SealLogin func(*margitv1.LoginState) (string, error)
	OpenLogin func(string) (*margitv1.LoginState, error)
	// Epoch reads the cached epoch without I/O. ReadEpoch verifies the
	// registry again after admission, using the browser slot.
	Epoch     func() string
	ReadEpoch func(context.Context) (string, error)
	// Account returns the active account or ErrRefused, and any other
	// error if there was no decision. Revoked checks token and subject.
	Account func(ctx context.Context, subject, tokenID string) (string, error)
	Revoked func(context.Context, *margitv1.AccessToken) (bool, error)
	// Issue reduces the mapped scopes, seals the confirmation and records
	// SSHLoginIssued. Its errors are like those of an Issuer.
	Issue func(context.Context, *margitv1.SSHLoginConfirmation) (string, error)
}

// StartSSHLogin starts a sign-in without a registry read. A restore changes
// the epoch and invalidates outstanding logins. See ADR 0135.
func StartSSHLogin(cfg HandlerConfig, w http.ResponseWriter, r *http.Request) error {
	if err := cfg.Provider.closed; err != nil {
		return err
	}
	if cfg.SSH == nil || cfg.Provider.cfg.Accounts == nil {
		return errors.New("oidc: SSH login unavailable")
	}
	epoch := cfg.SSH.Epoch()
	if epoch == "" {
		return errors.New("oidc: SSH registry unavailable")
	}
	h := &handler{HandlerConfig: cfg}
	return h.start(w, r, &margitv1.LoginState{SchemaVersion: sshLoginSchema, SshEpoch: epoch}, cfg.SSH.SealLogin)
}

// signedInAt requires the exact auth_time claim, a JSON number. Keep the
// fraction for both limits and never round the grant expiry up.
func signedInAt(raw json.RawMessage, start, arrival time.Time) (time.Time, error) {
	var n json.Number
	if len(raw) == 0 || raw[0] == '"' || json.Unmarshal(raw, &n) != nil || n == "" {
		return time.Time{}, fmt.Errorf("%w: missing or invalid auth_time", ErrInvalid)
	}
	at, ceil := parseSeconds(n.String())
	if at.Before(start.Add(-skew)) || ceil.After(arrival.Add(skew)) {
		return time.Time{}, fmt.Errorf("%w: auth_time outside sign-in", ErrInvalid)
	}
	if at.After(arrival) {
		return arrival, nil
	}
	return at, nil
}

func (h *handler) sshLogin(w http.ResponseWriter, r *http.Request, login Login, c *margitv1.SSHLoginConfirmation) {
	cookie, err := h.issueSSH(r.Context(), login, c)
	if err != nil {
		h.refusePage(w, r, loginStatus(err), err)
		return
	}
	// The audit and final account check can outlast the confirmation.
	left, err := h.sshRemaining(c)
	if err != nil {
		h.refusePage(w, r, http.StatusBadRequest, err)
		return
	}
	redirectWithConfirmation(w, r, sshCookie, cookie, left, "/-/ssh/keys")
}

func (h *handler) issueSSH(ctx context.Context, login Login, c *margitv1.SSHLoginConfirmation) (string, error) {
	epoch, err := h.SSH.ReadEpoch(ctx)
	if err != nil {
		return "", err
	}
	if epoch != c.GetEpoch() {
		return "", fmt.Errorf("%w: SSH login epoch changed", ErrInvalid)
	}
	c.AccountId, err = h.SSH.Account(ctx, c.GetSubject(), c.GetTokenId())
	if err != nil {
		return "", err
	}
	if c.GetAccountId() == "" {
		return "", ErrRefused
	}
	t := &margitv1.AccessToken{Id: c.GetTokenId(), Subject: c.GetSubject()}
	revoked, err := h.SSH.Revoked(ctx, t)
	if err != nil {
		return "", err
	}
	if revoked {
		return "", fmt.Errorf("%w: SSH login revoked", ErrInvalid)
	}
	if _, err := h.sshRemaining(c); err != nil {
		return "", err
	}
	cookie, err := h.SSH.Issue(ctx, c)
	if err != nil {
		return "", err
	}
	if err := h.Provider.confirm(ctx, login, c.GetTokenId()); err != nil {
		return "", err
	}
	return cookie, nil
}

func (h *handler) sshRemaining(c *margitv1.SSHLoginConfirmation) (time.Duration, error) {
	if h.SSH.Epoch() != c.GetEpoch() {
		return 0, fmt.Errorf("%w: SSH login epoch unavailable", ErrInvalid)
	}
	left := ulid.Time(c.GetTokenId()).Add(loginLifetime).Sub(h.Now())
	if left <= 0 {
		return 0, fmt.Errorf("%w: SSH login confirmation expired", ErrInvalid)
	}
	return left, nil
}
