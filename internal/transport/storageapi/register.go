package storageapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/usecases/register"
	"github.com/KimNorgaard/margit/internal/wal"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// Error codes of the routes that register. The forge ends a pending registration
// after some of them and keeps it after others. See
// docs/adr/0102-registration-manifest-cap.md.
const (
	registrationRefused  = "registration_refused"
	registrationMismatch = "registration_mismatch"
	registrationConflict = "registration_conflict"
	manifestTooLarge     = "manifest_too_large"
	outcomeUnknown       = "outcome_unknown"
)

// errAnswered means that the request already has its answer.
var errAnswered = errors.New("storageapi: request answered")

// errDenied is the errAnswered of a request that was refused, so that its decision
// counts as denied. A check that couldn't decide gives errAnswered alone.
var errDenied = fmt.Errorf("%w: %w", errAnswered, decide.ErrNoAccess)

// statusWriter keeps the status of the answer.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

// registerPullRequest registers a pull request with its first version, for a forge
// on behalf of the person who opens it. See docs/adr/0087-review-storage.md.
func (h *handler) registerPullRequest(w http.ResponseWriter, r *http.Request, c *call) {
	var req storageapiv1.RegisterPullRequestRequest
	if !h.registrant(w, r, c) || !h.decode(w, r, &req) {
		return
	}
	id := register.ID{RepositoryID: req.RepositoryId, Marker: req.Marker, PullRequestID: req.PullRequestId, VersionID: req.VersionId}
	if !h.validTarget(w, r, id.RepositoryID, id.Marker) {
		return
	}
	got, err := h.registrar.PullRequest(r.Context(), h.caller(w, r, c), c.repoID, id, req.SourceRefRaw, req.TargetRefRaw,
		register.Comparison{SourceOID: req.SourceOid, TargetOID: req.TargetOid, MergeBase: req.MergeBase})
	h.registered(w, r, c, id, got, err)
}

// registerVersion registers a later version of a registered pull request, for a
// forge on behalf of the person who refreshes it.
func (h *handler) registerVersion(w http.ResponseWriter, r *http.Request, c *call) {
	var req storageapiv1.RegisterVersionRequest
	if !h.registrant(w, r, c) || !h.decode(w, r, &req) {
		return
	}
	id := register.ID{RepositoryID: req.RepositoryId, Marker: req.Marker, PullRequestID: r.PathValue("pull_request_id"), VersionID: req.VersionId}
	if !h.validTarget(w, r, id.RepositoryID, id.Marker) {
		return
	}
	got, err := h.registrar.Version(r.Context(), h.caller(w, r, c), c.repoID, id,
		register.Comparison{SourceOID: req.SourceOid, TargetOID: req.TargetOid, MergeBase: req.MergeBase})
	h.registered(w, r, c, id, got, err)
}

// registrant checks the forge credential, and that authentication found a human
// account for the caller. It answers the request and returns false when the request
// may not go on.
func (h *handler) registrant(w http.ResponseWriter, r *http.Request, c *call) bool {
	if !h.fromForge(w, r, c) {
		return false
	}
	if c.accountID == "" {
		h.forbidden(w, r, c)
		return false
	}
	return true
}

func (h *handler) forbidden(w http.ResponseWriter, r *http.Request, c *call) {
	h.refusals.Denied(r.Context(), r.Pattern, c.repoID, c.principal)
	h.error(w, r, http.StatusForbidden, "forbidden")
}

// validTarget checks the two values that the use cases only compare. It answers the
// request and returns false when one is malformed.
func (h *handler) validTarget(w http.ResponseWriter, r *http.Request, repositoryID, marker string) bool {
	if !ulid.Valid(repositoryID) || marker == "" {
		h.error(w, r, http.StatusUnprocessableEntity, "repository_id must be a ULID, and marker must not be empty")
		return false
	}
	return true
}

// caller returns who registers, with the checks of readmit.
func (h *handler) caller(w http.ResponseWriter, r *http.Request, c *call) register.Caller {
	return register.Caller{Actor: c.actor(r), Authorize: func(ctx context.Context) (wal.Actor, error) {
		return h.readmit(ctx, w, r, c, c.route.act, registrationRefused)
	}}
}

// readmit repeats the checks that let r in, with act as the only action, on the credential
// and the repository as they are now, and returns who the credential belongs to. If a
// check fails, it answers r itself, so no error of a check can pass for an outcome of
// the commit. refused is the error code for a name that leads to another repository.
//
// The manifest it reads is never older than the one that the attempt has read. If it
// is newer, the attempt loses its CAS, or returns what the caller may still see.
func (h *handler) readmit(ctx context.Context, w http.ResponseWriter, r *http.Request, c *call, act authz.Action, refused string) (wal.Actor, error) { //nolint:revive // argument-limit: the request, and what differs between the routes.
	again, err := h.admitAgain(ctx, w, r, c, act, refused)
	if err != nil {
		return wal.Actor{}, err
	}
	return again.actor(r), nil
}

// admitAgain is readmit for a route whose caller need not be a person.
func (h *handler) admitAgain(ctx context.Context, w http.ResponseWriter, r *http.Request, c *call, act authz.Action, refused string) (*call, error) { //nolint:revive // argument-limit: as for readmit.
	r = r.WithContext(ctx)
	again := &call{route: c.route, org: c.org, repo: c.repo}
	again.route.act, again.route.kind = act, repository
	answer := &statusWriter{ResponseWriter: w}
	if !h.admit(answer, r, again) {
		if answer.status >= http.StatusInternalServerError {
			return nil, errAnswered
		}
		return nil, errDenied
	}
	if again.repoID != c.repoID {
		h.errorCode(w, r, http.StatusConflict, refused, otherRepository)
		return nil, errDenied
	}
	return again, nil
}

// registered answers the result of a registration.
func (h *handler) registered(w http.ResponseWriter, r *http.Request, c *call, id register.ID, got register.Registration, err error) { //nolint:revive // argument-limit: the request and the registrar's result.
	switch {
	case err == nil:
		h.write(w, r, http.StatusOK, toRegistration(id, got))
	case errors.Is(err, errAnswered):

	// It can wrap the error of its read-back, so it comes before every other outcome.
	case errors.Is(err, wal.ErrUnknownOutcome):
		h.Log.WarnContext(r.Context(), "storage api: outcome unknown", "route", r.Pattern, "repo", c.repoID, "error", err)
		h.errorCode(w, r, http.StatusServiceUnavailable, outcomeUnknown, "the outcome is unknown, get the registration or send the same request again")
	case errors.Is(err, register.ErrOtherCaller), errors.Is(err, register.ErrNoAccount):
		h.forbidden(w, r, c)
	case errors.Is(err, register.ErrInvalid):
		h.error(w, r, http.StatusUnprocessableEntity, "the IDs must be ULIDs, the refs two different full branch names of at most 1000 bytes, and the commits 40-character object IDs")
	case errors.Is(err, register.ErrNotRegistered):
		h.errorCode(w, r, http.StatusNotFound, notRegistered, "the pull request is not registered")
	case errors.Is(err, register.ErrRefused):
		h.errorCode(w, r, http.StatusConflict, registrationRefused, err.Error())
	case errors.Is(err, wal.ErrReviewUnavailable):
		// The cause can be the pod's marker file, which only the operator can fix.
		h.Log.WarnContext(r.Context(), "storage api: review unavailable", "route", r.Pattern, "repo", c.repoID, "error", err)
		h.errorCode(w, r, http.StatusConflict, registrationRefused, reviewUnavailable)
	case errors.Is(err, register.ErrMismatch):
		h.errorCode(w, r, http.StatusConflict, registrationMismatch, "the pull request or version ID is registered with other values")
	case errors.Is(err, wal.ErrManifestTooLarge):
		h.errorCode(w, r, http.StatusConflict, manifestTooLarge, "the registration would grow the repository's manifest past 2 MiB")
	case errors.Is(err, wal.ErrConflict):
		h.errorCode(w, r, http.StatusConflict, registrationConflict, "the repository changed during the request, try again")
	case errors.Is(err, errBusy):
		h.Log.WarnContext(r.Context(), "storage api: registration refused, no free read slot", "route", r.Pattern, "repo", c.repoID)
		h.busy(w, r, "too many reads on this server, try again later")
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, wal.ErrCommitDelay):
		h.Log.WarnContext(r.Context(), "storage api: registration timed out", "route", r.Pattern, "repo", c.repoID, "error", err)
		h.error(w, r, http.StatusServiceUnavailable, "the registration took too long, try again")
	default:
		h.fail(w, r, err)
	}
}
