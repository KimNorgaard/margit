package storageapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/usecases/register"
	"github.com/KimNorgaard/margit/internal/wal"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// maxMovedVersions bounds the index reads of one request, which share receiptTimeout. The
// measurements behind it are in docs/performance.md#round-results.
const maxMovedVersions = 100

// malformedAutomatic answers every body that the decoder refuses on the two routes for
// automatic versions. The decoder's own text can repeat what the body holds.
const malformedAutomatic = "the body must be a JSON object with the fields of this request, in their types, and no others"

// getMovedVersions answers whether the branches of registered versions have moved, for a
// forge that acts for no person. No answer or log line may hold a ref name, a commit, an
// account or the client ID, and no error or log line a value of the request, except the
// repository ID. See docs/adr/0112-automatic-pull-request-versions.md.
func (h *handler) getMovedVersions(w http.ResponseWriter, r *http.Request, c *call) {
	body, ok := h.readBody(w, r)
	if !ok {
		return
	}

	var req storageapiv1.MovedVersionsRequest
	if unmarshal(body, &req) != nil {
		h.error(w, r, http.StatusBadRequest, malformedAutomatic)
		return
	}
	if !h.validTarget(w, r, req.RepositoryId, req.Marker) {
		return
	}
	if n := len(req.Versions); n == 0 || n > maxMovedVersions {
		h.error(w, r, http.StatusUnprocessableEntity, "versions must have 1 to 100 entries")
		return
	}
	ids := make([]register.ID, len(req.Versions))
	for i, v := range req.Versions {
		if !ulid.Valid(v.PullRequestId) || !ulid.Valid(v.VersionId) {
			h.error(w, r, http.StatusUnprocessableEntity, "the pull request and version IDs must be ULIDs")
			return
		}
		ids[i] = register.ID{RepositoryID: req.RepositoryId, Marker: req.Marker, PullRequestID: v.PullRequestId, VersionID: v.VersionId}
	}

	ctx, cancel := context.WithTimeout(r.Context(), receiptTimeout)
	defer cancel()
	got, err := h.registrar.Movements(ctx, c.repoID, c.snap.Manifest, ids)
	switch {
	case errors.Is(err, register.ErrNotRegistered):
		h.errorCode(w, r, http.StatusNotFound, notRegistered, "at least one of the versions is not registered")
	case errors.Is(err, register.ErrRefused):
		h.error(w, r, http.StatusConflict, otherRepository)
	case errors.Is(err, wal.ErrReviewUnavailable):
		// The cause can be the pod's marker file, which only the operator can fix.
		h.Log.WarnContext(r.Context(), "storage api: review unavailable", "route", r.Pattern, "repo", c.repoID)
		h.error(w, r, http.StatusConflict, reviewUnavailable)
	case errors.Is(err, context.DeadlineExceeded):
		h.Log.WarnContext(r.Context(), "storage api: reading moved versions timed out", "route", r.Pattern, "repo", c.repoID)
		h.error(w, r, http.StatusServiceUnavailable, "the request took too long, try again")
	case err != nil:
		h.fail(w, r, automaticFailure("read moved versions", c.repoID, err))
	default:
		h.write(w, r, http.StatusOK, toMovedVersions(req, got))
	}
}

func toMovedVersions(req storageapiv1.MovedVersionsRequest, got []register.Movement) *storageapiv1.MovedVersions {
	res := &storageapiv1.MovedVersions{RepositoryId: req.RepositoryId, Marker: req.Marker, Versions: make([]storageapiv1.MovedVersion, len(got))}
	for i, m := range got {
		res.Versions[i] = storageapiv1.MovedVersion{
			PullRequestId: m.PullRequestID, VersionId: m.VersionID,
			SourceMoved: m.Source.Moved, SourceSeq: m.Source.Seq, TargetMoved: m.Target.Moved, TargetSeq: m.Target.Seq,
		}
	}
	return res
}
