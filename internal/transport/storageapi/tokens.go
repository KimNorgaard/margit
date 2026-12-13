package storageapi

import (
	"errors"
	"math"
	"net/http"
	"time"

	"github.com/KimNorgaard/margit/internal/ulid"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// hostAdminScope is never issued through the API, so a leaked admin token
// can't mint its own replacement. Only margit-store token issue issues it.
const hostAdminScope = "host:admin"

func (h *handler) issueToken(w http.ResponseWriter, r *http.Request, c *call) {
	var req storageapiv1.IssueTokenRequest
	if !h.decode(w, r, &req) {
		return
	}
	for _, s := range req.Scopes {
		if s == hostAdminScope {
			h.error(w, r, http.StatusUnprocessableEntity, "the API doesn't issue host:admin")
			return
		}
	}
	// A larger value would overflow time.Duration. The issuer checks the
	// range.
	if req.TtlSeconds < 1 || req.TtlSeconds > int64(math.MaxInt64/time.Second) {
		h.error(w, r, http.StatusUnprocessableEntity, "ttl_seconds must be positive and at most 366 days")
		return
	}
	ttl := time.Duration(req.TtlSeconds) * time.Second
	tok, id, expires, err := h.Tokens.Issue(r.Context(), c.actor(r), req.Name, req.Scopes, ttl)
	switch {
	case errors.Is(err, ErrNoIssueKey):
		h.error(w, r, http.StatusNotImplemented, "this server has no token issue key")
	case errors.Is(err, ErrInvalid):
		h.error(w, r, http.StatusUnprocessableEntity, err.Error())
	case err != nil:
		h.fail(w, r, err)
	default:
		h.write(w, r, http.StatusCreated, &storageapiv1.IssuedToken{Token: tok, Id: id, Expires: utc(expires)})
	}
}

func (h *handler) revoke(w http.ResponseWriter, r *http.Request, c *call) {
	var req storageapiv1.RevokeRequest
	if !h.decode(w, r, &req) {
		return
	}
	var id, subject string
	switch {
	case req.TokenId != nil && req.Subject != nil:
		// protojson refused both members of a oneof as malformed JSON.
		h.error(w, r, http.StatusBadRequest, "invalid JSON: give token_id or subject, not both")
		return
	case req.TokenId != nil:
		if id = *req.TokenId; !ulid.Valid(id) {
			h.error(w, r, http.StatusUnprocessableEntity, "token_id must be a token ID")
			return
		}
	case req.Subject != nil:
		if subject = *req.Subject; subject == "" {
			h.error(w, r, http.StatusUnprocessableEntity, "subject must not be empty")
			return
		}
	default:
		h.error(w, r, http.StatusUnprocessableEntity, "give token_id or subject")
		return
	}
	before, err := h.Tokens.Revoke(r.Context(), c.actor(r), id, subject)
	switch {
	case errors.Is(err, ErrInvalid):
		h.error(w, r, http.StatusUnprocessableEntity, err.Error())
	case err != nil:
		h.fail(w, r, err)
	default:
		out := &storageapiv1.Revocation{TokenId: id, Subject: subject}
		if subject != "" {
			out.Before = utc(before)
		}
		h.write(w, r, http.StatusOK, out)
	}
}
