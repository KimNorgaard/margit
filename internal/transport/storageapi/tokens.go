package storageapi

import (
	"errors"
	"net/http"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/ulid"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/margit/storageapi/v1"
)

// hostAdminScope is never issued through the API, so a leaked admin token
// can't mint its own replacement. Only margit-store token issue issues it.
const hostAdminScope = "host:admin"

func (h *handler) issueToken(w http.ResponseWriter, r *http.Request, c *call) {
	var req storageapiv1.IssueTokenRequest
	if !h.decode(w, r, &req) {
		return
	}
	for _, s := range req.GetScopes() {
		if s == hostAdminScope {
			h.error(w, r, http.StatusUnprocessableEntity, "the API doesn't issue host:admin")
			return
		}
	}
	if err := req.GetTtl().CheckValid(); err != nil {
		h.error(w, r, http.StatusUnprocessableEntity, "ttl must be a duration")
		return
	}
	tok, id, expires, err := h.Tokens.Issue(r.Context(), c.actor(r), req.GetName(), req.GetScopes(), req.GetTtl().AsDuration())
	switch {
	case errors.Is(err, ErrNoIssueKey):
		h.error(w, r, http.StatusNotImplemented, "this server has no token issue key")
	case errors.Is(err, ErrInvalid):
		h.error(w, r, http.StatusUnprocessableEntity, err.Error())
	case err != nil:
		h.fail(w, r, err)
	default:
		h.write(w, r, http.StatusCreated, &storageapiv1.IssuedToken{Token: tok, Id: id, Expires: timestamppb.New(expires)})
	}
}

func (h *handler) revoke(w http.ResponseWriter, r *http.Request, c *call) {
	var req storageapiv1.RevokeRequest
	if !h.decode(w, r, &req) {
		return
	}
	id, subject := req.GetTokenId(), req.GetSubject()
	switch req.GetTarget().(type) {
	case *storageapiv1.RevokeRequest_TokenId:
		if !ulid.Valid(id) {
			h.error(w, r, http.StatusUnprocessableEntity, "token_id must be a token ID")
			return
		}
	case *storageapiv1.RevokeRequest_Subject:
		if subject == "" {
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
			out.Before = timestamppb.New(before)
		}
		h.write(w, r, http.StatusOK, out)
	}
}
