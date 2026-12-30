package storageapi

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"net/http"
	"time"

	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/status"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

func (h *handler) createStatus(w http.ResponseWriter, r *http.Request, c *call) {
	// Even a custom authorizer cannot admit a user or a session.
	p := c.principal
	if !reviewindex.ValidReporter(p.Subject) || !ulid.Valid(p.TokenID) || c.accountID != "" {
		h.forbidden(w, r, c)
		return
	}
	if len(r.URL.Query()) != 0 {
		h.error(w, r, http.StatusUnprocessableEntity, "unsupported query")
		return
	}
	row := h.readStatus(w, r)
	if row == nil {
		return
	}
	row.RequestId, row.ReporterSubject, row.TokenId = requestid.FromContext(r.Context()), p.Subject, p.TokenID
	sha := r.PathValue("sha")
	if !h.statusCommit(w, r, c, sha) {
		return
	}

	refusal := statusRefusal{header: make(http.Header)}
	err := status.Publish(r.Context(), h.Store, status.Report{
		RepoID: c.repoID, Commit: sha, Row: row,
		Recheck: func(ctx context.Context) bool {
			return h.recheckStatus(&refusal, r.WithContext(ctx), c)
		},
	})
	log := h.Log.With("repo", c.repoID, "token_id", p.TokenID)
	switch {
	case err == nil:
		log.InfoContext(r.Context(), "storage api: Gitea status recorded")
		h.write(w, r, http.StatusCreated, giteaStatus(row))
	case errors.Is(err, status.ErrUnknownOutcome):
		log.WarnContext(r.Context(), "storage api: Gitea status outcome unknown", "error", err)
		h.errorCode(w, r, http.StatusServiceUnavailable, outcomeUnknown, "the outcome is unknown, another report can create a duplicate")
	case errors.Is(err, status.ErrContention):
		log.WarnContext(r.Context(), "storage api: Gitea status contention")
		h.error(w, r, http.StatusServiceUnavailable, "other reports kept changing the list")
	case errors.Is(err, status.ErrDenied):
		maps.Copy(w.Header(), refusal.header)
		h.send(w, r, refusal.code, "application/json", refusal.Bytes())
	default:
		h.fail(w, r, err)
	}
}

// A refusal can prevent a resend after a lost reply. Hold it until Publish
// tells us whether an earlier write could still have landed.
type statusRefusal struct {
	bytes.Buffer
	header http.Header
	code   int
}

func (s *statusRefusal) Header() http.Header  { return s.header }
func (s *statusRefusal) WriteHeader(code int) { s.code = code }

func (h *handler) readStatus(w http.ResponseWriter, r *http.Request) *margitv1.CommitStatus {
	b, ok := h.readBody(w, r)
	if !ok {
		return nil
	}
	var req storageapiv1.GiteaStatusReport
	if unmarshal(b, &req) != nil {
		// Decoder errors repeat untrusted field names.
		h.error(w, r, http.StatusBadRequest, "expected a JSON object with only the fields of a Gitea status report")
		return nil
	}
	row := &margitv1.CommitStatus{Context: req.Context, State: string(req.State)}
	if req.Description != nil {
		row.Description = *req.Description
	}
	if req.TargetUrl != nil {
		row.TargetUrl = *req.TargetUrl
	}
	if hasNull(b) || !req.State.Valid() || !reviewindex.ValidCheckContext(req.Context) ||
		len(row.GetDescription()) > 255 || !reviewindex.ValidTargetURL(row.GetTargetUrl()) {
		h.error(w, r, http.StatusUnprocessableEntity, "invalid Gitea status, check state, context, description and target_url")
		return nil
	}
	return row
}

func (h *handler) statusCommit(w http.ResponseWriter, r *http.Request, c *call, sha string) bool {
	if !reviewindex.ValidCommit(sha) {
		h.error(w, r, http.StatusUnprocessableEntity, "the commit must be a full lowercase commit ID")
		return false
	}
	ctx, cancel := context.WithTimeout(r.Context(), wal.CommitTimeout)
	defer cancel()
	err := h.decider.CheckCommit(ctx, c.repoID, c.snap, sha)
	deadline, _ := ctx.Deadline()
	switch {
	case errors.Is(err, errBusy):
		h.Log.WarnContext(r.Context(), "storage api: Gitea status refused, no free read slot", "route", r.Pattern, "repo", c.repoID)
		h.busy(w, r, "too many reads on this server, try again later")
	case errors.Is(err, context.DeadlineExceeded), ctx.Err() != nil, !time.Now().Before(deadline):
		h.Log.WarnContext(r.Context(), "storage api: Gitea status commit lookup interrupted", "route", r.Pattern, "repo", c.repoID)
		h.error(w, r, http.StatusServiceUnavailable, "the commit lookup was interrupted")
	case errors.Is(err, decide.ErrNoCommit):
		h.error(w, r, http.StatusUnprocessableEntity, "the repository has no such commit")
	case err != nil:
		h.fail(w, r, errors.New("commit lookup failed for Gitea status"))
	default:
		return true
	}
	return false
}
