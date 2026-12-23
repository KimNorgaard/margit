package storageapi

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// maxAccountChanges bounds the suspensions and reactivations that run at once,
// because each attempt can read an 8 MiB directory. They don't share the slots
// of maxLookups, which callers could hold while someone has to be suspended.
const maxAccountChanges = 2

// accountAdministrator suspends and reactivates accounts, with the errors that
// accounts.Administrator documents. It checks the actor's own account again.
type accountAdministrator interface {
	Suspend(ctx context.Context, actor wal.Actor, subject string) (accounts.AccountStatus, error)
	Reactivate(ctx context.Context, actor wal.Actor, subject, suspension string) (accounts.AccountStatus, error)
}

// suspendAccount suspends the account of one exact subject. See
// docs/adr/0083-account-suspension.md.
func (h *handler) suspendAccount(w http.ResponseWriter, r *http.Request, c *call) {
	var req storageapiv1.SuspendAccountRequest
	if !h.decode(w, r, &req) || !h.canAdminister(w, r, req.Subject) {
		return
	}
	s, err := h.changeAccount(r.Context(), func() (accounts.AccountStatus, error) {
		return h.AccountAdmin.Suspend(r.Context(), c.actor(r), req.Subject)
	})
	h.writeAccountStatus(w, r, c, s, err)
}

// reactivateAccount lifts the one suspension that the request names.
func (h *handler) reactivateAccount(w http.ResponseWriter, r *http.Request, c *call) {
	var req storageapiv1.ReactivateAccountRequest
	if !h.decode(w, r, &req) {
		return
	}
	if !ulid.Valid(req.SuspensionEventId) {
		h.error(w, r, http.StatusUnprocessableEntity, "suspension_event_id must be the event ID of the suspension to lift")
		return
	}
	if !h.canAdminister(w, r, req.Subject) {
		return
	}
	s, err := h.changeAccount(r.Context(), func() (accounts.AccountStatus, error) {
		return h.AccountAdmin.Reactivate(r.Context(), c.actor(r), req.Subject, req.SuspensionEventId)
	})
	h.writeAccountStatus(w, r, c, s, err)
}

// changeAccount runs change while it holds a slot of h.changes. It returns
// errBusy, without running change, if none came free within readWait.
func (h *handler) changeAccount(ctx context.Context, change func() (accounts.AccountStatus, error)) (accounts.AccountStatus, error) {
	timer := time.NewTimer(readWait)
	defer timer.Stop()
	select {
	case h.changes <- struct{}{}:
	case <-timer.C:
		return accounts.AccountStatus{}, errBusy
	case <-ctx.Done():
		return accounts.AccountStatus{}, ctx.Err()
	}
	defer func() { <-h.changes }()
	return change()
}

// canAdminister checks subject and that the server can change accounts. It
// answers the request and returns false when the request may not go on.
func (h *handler) canAdminister(w http.ResponseWriter, r *http.Request, subject string) bool {
	// The administrator's error for this also means a misconfigured directory,
	// which is no fault of the client.
	if !authn.IsHuman(subject) {
		h.error(w, r, http.StatusUnprocessableEntity, "subject must be the full subject of a human, oidc-<issuer key>:<sub>")
		return false
	}
	if h.AccountAdmin == nil {
		h.error(w, r, http.StatusNotImplemented, "accounts are not enabled on this server")
		return false
	}
	return true
}

// writeAccountStatus answers a suspension or a reactivation that returned s and
// err.
func (h *handler) writeAccountStatus(w http.ResponseWriter, r *http.Request, c *call, s accounts.AccountStatus, err error) {
	switch {
	case err == nil:
		h.write(w, r, http.StatusOK, toAccountStatus(s))
	case errors.Is(err, errBusy):
		h.Log.WarnContext(r.Context(), "storage api: account change refused, no free slot", "route", r.Pattern)
		h.busy(w, r, "too many account changes on this server, try again later")

	// An unknown outcome can wrap a refusal of the administrator, and the change
	// may still have landed. It can also follow a failed preflight, so the answer
	// doesn't say that a write was sent.
	case errors.Is(err, accounts.ErrUnknownOutcome):
		h.Log.WarnContext(r.Context(), "storage api: outcome unknown", "route", r.Pattern, "error", err)
		h.error(w, r, http.StatusServiceUnavailable, "the server could not establish the outcome, so check the account's current state and event ID")
	case errors.Is(err, accounts.ErrActorRefused):
		h.refusals.Unauthenticated(r.Context(), r.Pattern, &authn.RefusedError{
			Subject: c.principal.Subject, TokenID: c.principal.TokenID, Reason: "refused by the account directory",
		})
		h.unauthorized(w, r)
	case errors.Is(err, accounts.ErrSelfReactivation):
		h.refusals.Denied(r.Context(), r.Pattern, "", c.principal)
		h.error(w, r, http.StatusForbidden, "administrators can't reactivate their own account")
	case errors.Is(err, accounts.ErrUnbound):
		h.error(w, r, http.StatusNotFound, "the subject has no account")

	// The change may have committed before another one superseded it, so the
	// answer doesn't say that nothing changed. Without a status there is no
	// confirmed state to show.
	case errors.Is(err, accounts.ErrState) && s.AccountID != "":
		h.write(w, r, http.StatusConflict, &storageapiv1.AccountConflict{
			Message:   "the change doesn't apply or was superseded, and account holds the confirmed current state",
			RequestId: requestid.FromContext(r.Context()),
			Account:   *toAccountStatus(s),
		})
	default:
		h.fail(w, r, err)
	}
}

func toAccountStatus(s accounts.AccountStatus) *storageapiv1.AccountStatus {
	out := &storageapiv1.AccountStatus{AccountId: s.AccountID, Suspended: s.Suspended, EventId: s.EventID}
	if !s.NotBefore.IsZero() {
		out.NotBefore = utc(s.NotBefore)
	}
	return out
}
