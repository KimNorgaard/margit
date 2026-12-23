package storageapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/names"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// maxLookups bounds the account lookups that run at once, because each one can
// read an 8 MiB directory.
const maxLookups = 4

// errSubject means a verified token has a subject of no known form.
var errSubject = errors.New("storageapi: unknown form of caller subject")

// accountLookup finds the account of a human. It never creates one.
type accountLookup interface {
	// LookupHuman returns the ID of the account bound to principal, the
	// verified subject of a human, in the current confirmed directory. It fails
	// with accounts.ErrUnbound only when that directory has no binding for it.
	LookupHuman(ctx context.Context, principal string) (string, error)
}

// getCaller answers who the credential belongs to. Nothing else in the request
// selects the caller, so nobody can ask about another one. See
// docs/adr/0081-caller-identity.md.
func (h *handler) getCaller(w http.ResponseWriter, r *http.Request, c *call) {
	// The route has no body fields, so decode refuses any field in a body.
	if r.ContentLength != 0 && !h.decode(w, r, &struct{}{}) {
		return
	}

	subject := c.principal.Subject
	if name, ok := strings.CutPrefix(subject, "serviceaccount:"); ok && names.CheckOrg(name) == nil {
		h.write(w, r, http.StatusOK, &storageapiv1.Caller{Kind: "service", Subject: subject})
		return
	}
	if !authn.IsHuman(subject) {
		h.fail(w, r, errSubject)
		return
	}
	id, err := h.accountID(r.Context(), subject)
	switch {
	case errors.Is(err, errBusy):
		h.Log.WarnContext(r.Context(), "storage api: caller refused, no free account lookup", "path", r.URL.Path)
		h.busy(w, r, "too many account lookups on this server, try again later")
	case err != nil:
		h.fail(w, r, err)
	default:
		h.write(w, r, http.StatusOK, &storageapiv1.Caller{Kind: "human", Subject: subject, AccountId: id})
	}
}

// accountID returns the ID of the account bound to a human subject, or nil if
// it has none or accounts are disabled. It returns errBusy if no lookup slot
// came free within readWait.
func (h *handler) accountID(ctx context.Context, subject string) (*string, error) {
	if h.Accounts == nil {
		return nil, nil
	}
	timer := time.NewTimer(readWait)
	defer timer.Stop()
	select {
	case h.lookups <- struct{}{}:
	case <-timer.C:
		return nil, errBusy
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-h.lookups }()

	// Only the request bounds the lookup. A cold replay can outlast any fixed
	// limit, and one that is cut off keeps nothing, so every retry would fail too.
	id, err := h.Accounts.LookupHuman(ctx, subject)
	if errors.Is(err, accounts.ErrUnbound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &id, nil
}
