package storageapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/usecases/register"
	"github.com/KimNorgaard/margit/internal/wal"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// SessionAccess makes every check of a browser session and its person's Write
// access to a repository. It returns the person and the ID of that repository.
type SessionAccess func(ctx context.Context) (a wal.Actor, repoID string, err error)

// SessionRegistrar registers pull requests and versions for a person who has a
// browser session and no token that can write. See
// docs/adr/0090-browser-review-actions.md.
type SessionRegistrar struct{ h *handler }

// NewSessionRegistrar returns the registrar for the Storage API that New serves
// with the same c, whose read slots it shares. It panics as New does.
func NewSessionRegistrar(c Config) *SessionRegistrar { return &SessionRegistrar{newHandler(c)} }

// Register registers a pull request with its first version, or with later only the
// version. r is a request that carries the forge's session secret. Register calls
// access first and again where register.Caller says. If access fails, Register
// writes no answer and returns its error. Otherwise it answers r and returns nil.
func (s *SessionRegistrar) Register(w http.ResponseWriter, r *http.Request, access SessionAccess, req storageapiv1.RegisterPullRequestRequest, later bool) error {
	h := s.h
	actor, repoID, err := access(r.Context())
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	c := &call{principal: authn.Principal{Subject: actor.Subject, TokenID: actor.TokenID}, accountID: actor.AccountID, repoID: repoID}
	if !h.registrant(w, r, c) {
		return nil
	}

	// The registrar wraps an error of access, which could then pass for an outcome of
	// the commit.
	var refused error
	by := register.Caller{Actor: actor, Authorize: func(ctx context.Context) (wal.Actor, error) {
		again, id, err := access(ctx)
		if err != nil {
			refused = err
			return wal.Actor{}, err
		}
		if id != repoID {
			h.errorCode(w, r, http.StatusConflict, registrationRefused, otherRepository)
			return wal.Actor{}, errAnswered
		}
		return again, nil
	}}
	id := register.ID{RepositoryID: req.RepositoryId, Marker: req.Marker, PullRequestID: req.PullRequestId, VersionID: req.VersionId}
	compared := register.Comparison{SourceOID: req.SourceOid, TargetOID: req.TargetOid, MergeBase: req.MergeBase}
	var got register.Registration
	if later {
		got, err = h.registrar.Version(r.Context(), by, repoID, id, compared)
	} else {
		got, err = h.registrar.PullRequest(r.Context(), by, repoID, id, req.SourceRefRaw, req.TargetRefRaw, compared)
	}
	switch {
	case refused != nil:
		return refused
	case errors.Is(err, register.ErrInvalid):
		// The session routes answer every malformed body with 400.
		h.error(w, r, http.StatusBadRequest, "malformed request")
	default:
		h.registered(w, r, c, id, got, err)
	}
	return nil
}
