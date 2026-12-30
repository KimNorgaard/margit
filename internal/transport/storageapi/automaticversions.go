package storageapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os/exec"

	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/usecases/register"
	"github.com/KimNorgaard/margit/internal/wal"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// Error codes that only registerAutomaticVersion has. The forge ends its request after
// superseded and sends it again after sourceSeqAhead.
const (
	sourceSeqAhead = "source_seq_ahead"
	superseded     = "superseded"
)

// registerAutomaticVersion registers a version for a forge that acts for no person. No
// answer or log line may hold a ref name, an account or the client ID, and no error or
// log line a value of the request, except the repository ID. See
// docs/adr/0112-automatic-pull-request-versions.md.
func (h *handler) registerAutomaticVersion(w http.ResponseWriter, r *http.Request, c *call) {
	body, ok := h.readBody(w, r)
	if !ok {
		return
	}
	var req storageapiv1.RegisterAutomaticVersionRequest
	if unmarshal(body, &req) != nil {
		h.error(w, r, http.StatusBadRequest, malformedAutomatic)
		return
	}
	if !h.validTarget(w, r, req.RepositoryId, req.Marker) {
		return
	}

	id := register.ID{RepositoryID: req.RepositoryId, Marker: req.Marker, PullRequestID: r.PathValue("pull_request_id"), VersionID: req.VersionId}
	got, err := h.registrar.Automatic(r.Context(), requestid.FromContext(r.Context()), c.repoID, register.AutomaticRequest{
		ClientID: c.forgeClient, ID: id, PreviousVersionID: req.PreviousVersionId, SourceSeq: req.SourceSeq,
	})
	if err != nil {
		h.automaticRefused(w, r, c, id, err)
		return
	}
	h.write(w, r, http.StatusOK, &storageapiv1.AutomaticVersion{
		RepositoryId: id.RepositoryID, Marker: id.Marker, PullRequestId: id.PullRequestID, VersionId: id.VersionID,
		PreviousVersionId: req.PreviousVersionId, SourceSeq: req.SourceSeq,
		SourceOid: got.SourceOID, TargetOid: got.TargetOID, MergeBase: got.MergeBase,
	})
}

// automaticRefused answers the outcomes that differ from those of a person's
// registration, and leaves the others to registered.
func (h *handler) automaticRefused(w http.ResponseWriter, r *http.Request, c *call, id register.ID, err error) {
	switch {
	// It can wrap the error of its read-back, so it comes before every other outcome.
	case errors.Is(err, wal.ErrUnknownOutcome):
		h.Log.WarnContext(r.Context(), "storage api: outcome unknown", "route", r.Pattern, "repo", c.repoID, "error", automaticFailure("commit", c.repoID, err))
		h.errorCode(w, r, http.StatusServiceUnavailable, outcomeUnknown, "the outcome is unknown, send the same request again")
	case errors.Is(err, register.ErrInvalid):
		h.error(w, r, http.StatusUnprocessableEntity, "the pull request and version IDs must be ULIDs, the version and the previous one different, and source_seq at least 2")
	case errors.Is(err, register.ErrNotRegistered):
		h.errorCode(w, r, http.StatusConflict, registrationRefused, "the pull request or the previous version is not registered")
	case errors.Is(err, register.ErrSourceSeqAhead):
		h.errorCode(w, r, http.StatusConflict, sourceSeqAhead, "the source branch has no move as late as source_seq, try again")
	case errors.Is(err, register.ErrSuperseded):
		h.errorCode(w, r, http.StatusConflict, superseded, "source_seq is not the last move of the source branch, is not later than the previous version, or already has an automatic version")
	default:
		// Wrapped errors can include ref names. Pass only the outcome to the shared handler.
		for _, outcome := range []error{register.ErrRefused, wal.ErrReviewUnavailable, register.ErrMismatch, wal.ErrManifestTooLarge, wal.ErrConflict, errBusy, context.DeadlineExceeded, wal.ErrCommitDelay} {
			if errors.Is(err, outcome) {
				h.registered(w, r, c, id, register.Registration{}, outcome)
				return
			}
		}
		h.fail(w, r, automaticFailure("register automatic version", c.repoID, err))
	}
}

// Log only known causes. The text around them can include private refs and commits.
func automaticFailure(op, repoID string, err error) error {
	for _, cause := range []error{
		context.Canceled, context.DeadlineExceeded, objectstore.ErrNotFound, objectstore.ErrUnknownOutcome,
		manifest.ErrSchemaVersion, manifest.ErrRefs, manifest.ErrDefaultBranch, manifest.ErrCorrupt,
		wal.ErrStateRefused, wal.ErrCorrupt, wal.ErrReviewState, wal.ErrCommitDelay,
		cache.ErrPackSize, cache.ErrCorrupt, reviewindex.ErrNode, reviewindex.ErrRecord,
	} {
		if errors.Is(err, cause) {
			return fmt.Errorf("%s for %s: %w", op, repoID, cause)
		}
	}
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		return fmt.Errorf("%s for %s: git exited with status %d", op, repoID, exit.ExitCode())
	}
	return fmt.Errorf("%s for %s failed", op, repoID)
}
