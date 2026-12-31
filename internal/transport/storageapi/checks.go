package storageapi

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// Error codes of the routes for check results, besides manifestTooLarge and outcomeUnknown.
const (
	checkRefused  = "check_refused"
	checkConflict = "check_conflict"
	checkBusy     = "check_busy"

	// listChanged tells a client to start the list again, and no other 409 of the route
	// has a code.
	listChanged = "list_changed"
)

// checkStates has every state that a report can have.
var checkStates = map[storageapiv1.CheckState]margitv1.CheckState{
	storageapiv1.CheckStatePending: margitv1.CheckState_CHECK_STATE_PENDING,
	storageapiv1.CheckStateSuccess: margitv1.CheckState_CHECK_STATE_SUCCESS,
	storageapiv1.CheckStateFailure: margitv1.CheckState_CHECK_STATE_FAILURE,
	storageapiv1.CheckStateError:   margitv1.CheckState_CHECK_STATE_ERROR,
	storageapiv1.CheckStateSkipped: margitv1.CheckState_CHECK_STATE_SKIPPED,
}

// reportCheck records what the caller, a service account, found for a commit. See
// docs/adr/0098-required-status-checks.md and
// docs/adr/0119-check-and-policy-manifest-cap.md.
func (h *handler) reportCheck(w http.ResponseWriter, r *http.Request, c *call) {
	// Another authorizer than the built-in one could allow a person.
	if !reviewindex.ValidReporter(c.principal.Subject) || c.accountID != "" {
		h.forbidden(w, r, c)
		return
	}
	on, report, ok := h.readReport(w, r)
	if !ok {
		return
	}
	by := decide.Caller{Actor: c.actor(r), Authorize: func(ctx context.Context, act authz.Action) (wal.Actor, error) {
		return h.readmit(ctx, w, r, c, act, checkRefused)
	}}
	got, err := h.decider.ReportCheck(r.Context(), by, c.repoID, on, report)
	h.reported(w, r, c, got, err)
}

// readReport returns the repository and the report in the body of r. It answers the
// request and returns false when the body is refused.
func (h *handler) readReport(w http.ResponseWriter, r *http.Request) (decide.Target, wal.CheckReport, bool) {
	b, ok := h.readBody(w, r)
	if !ok {
		return decide.Target{}, wal.CheckReport{}, false
	}

	// The decoder's own text repeats unknown member names.
	var req storageapiv1.CheckReport
	if unmarshal(b, &req) != nil {
		h.error(w, r, http.StatusBadRequest, "the body must be a JSON object with the fields of a check report, in their types, and no others")
		return decide.Target{}, wal.CheckReport{}, false
	}

	// Null decodes like a missing value, and a missing after would state that there is
	// no result to replace.
	if hasNull(b) {
		h.error(w, r, http.StatusUnprocessableEntity, "no value can be null")
		return decide.Target{}, wal.CheckReport{}, false
	}
	if !h.validTarget(w, r, req.RepositoryId, req.Marker) {
		return decide.Target{}, wal.CheckReport{}, false
	}
	if req.After == nil {
		h.error(w, r, http.StatusUnprocessableEntity, "after is required, and is 0 if there is no result to replace")
		return decide.Target{}, wal.CheckReport{}, false
	}
	report := wal.CheckReport{Commit: req.Commit, Context: req.Context, State: checkStates[req.State], ID: req.Id, After: *req.After}
	if req.Description != nil {
		report.Description = *req.Description
	}
	if req.TargetUrl != nil {
		report.TargetURL = *req.TargetUrl
	}
	return decide.Target{RepositoryID: req.RepositoryId, Marker: req.Marker}, report, true
}

// reported answers the result of a report. No message or log line holds a value of the
// report, because a link can hold a secret that its check doesn't recognize.
func (h *handler) reported(w http.ResponseWriter, r *http.Request, c *call, got wal.CheckResult, err error) {
	switch {
	case err == nil:
		result, err := toCheckResult(got)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		h.write(w, r, http.StatusOK, result)
	case errors.Is(err, errAnswered):

	// It can wrap the error of its read-back, so it comes before every other outcome.
	case errors.Is(err, wal.ErrUnknownOutcome):
		h.Log.WarnContext(r.Context(), "storage api: outcome unknown", "route", r.Pattern, "repo", c.repoID, "error", err)
		h.errorCode(w, r, http.StatusServiceUnavailable, outcomeUnknown, "the outcome is unknown, send the same request again")
	case errors.Is(err, decide.ErrOtherCaller), errors.Is(err, decide.ErrNotServiceAccount), errors.Is(err, decide.ErrNoIssueTime):
		h.forbidden(w, r, c)
	case errors.Is(err, decide.ErrInvalid):
		h.error(w, r, http.StatusUnprocessableEntity, "commit must be a 40-character object ID, context 1 to 255 bytes without control characters, state one of the five states, id a ULID, description at most 255 bytes, and target_url an http or https URL of at most 1024 bytes without credentials")
	case errors.Is(err, decide.ErrNoCommit):
		h.error(w, r, http.StatusUnprocessableEntity, "the repository has no such commit")
	case errors.Is(err, decide.ErrOtherRepository):
		h.errorCode(w, r, http.StatusConflict, checkRefused, otherRepository)
	case errors.Is(err, wal.ErrReviewUnavailable):
		// The cause can be the pod's marker file, which only the operator can fix.
		h.Log.WarnContext(r.Context(), "storage api: review unavailable", "route", r.Pattern, "repo", c.repoID, "error", err)
		h.errorCode(w, r, http.StatusConflict, checkRefused, reviewUnavailable)
	case errors.Is(err, wal.ErrTooManyChecks):
		h.errorCode(w, r, http.StatusConflict, checkRefused, "the commit has 100 results of checks that no rule requires")
	case errors.Is(err, wal.ErrReportConflict):
		h.errorCode(w, r, http.StatusConflict, checkConflict, "the current result isn't the one that the report replaces, or has its id and other values")
	case errors.Is(err, wal.ErrManifestTooLarge):
		h.errorCode(w, r, http.StatusConflict, manifestTooLarge, "the report would grow the repository's manifest past 2 MiB, make room and send the same request again")
	case errors.Is(err, wal.ErrConflict):
		h.errorCode(w, r, http.StatusConflict, checkBusy, "other writes kept changing the repository during the request")
	case errors.Is(err, errBusy):
		h.Log.WarnContext(r.Context(), "storage api: check report refused, no free read slot", "route", r.Pattern, "repo", c.repoID)
		h.busy(w, r, "too many reads on this server, try again later")
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, wal.ErrCommitDelay):
		h.Log.WarnContext(r.Context(), "storage api: check report timed out", "route", r.Pattern, "repo", c.repoID, "error", err)
		h.error(w, r, http.StatusServiceUnavailable, "the request took too long, try again")
	default:
		h.fail(w, r, err)
	}
}

// listChecks answers a page of the current check results of a commit, with the marker that
// a report has to name.
func (h *handler) listChecks(w http.ResponseWriter, r *http.Request, c *call) {
	if r.ContentLength != 0 {
		b, ok := h.readBody(w, r)
		if !ok {
			return
		}

		// The decoder's own text repeats unknown member names.
		if unmarshal(b, &struct{}{}) != nil {
			h.error(w, r, http.StatusBadRequest, "the route takes no body fields")
			return
		}
	}
	q := r.URL.Query()
	ids := q["repository_id"]
	if len(ids) != 1 || !ulid.Valid(ids[0]) {
		h.error(w, r, http.StatusUnprocessableEntity, "repository_id must be given exactly once and be a ULID")
		return
	}
	limit, ok := parseLimit(q)
	if !ok {
		h.error(w, r, http.StatusUnprocessableEntity, badLimit)
		return
	}
	seq, after, ok := parseCheckCursor(q.Get("cursor"))
	if !ok {
		h.error(w, r, http.StatusUnprocessableEntity, "invalid cursor")
		return
	}

	m := c.snap.Manifest
	checks, err := h.decider.Checks(c.repoID, ids[0], m, r.PathValue("commit"))
	if err != nil {
		h.checksFailed(w, r, c, err)
		return
	}
	if err := checks.Results.Resume(after, limit); err != nil {
		h.error(w, r, http.StatusUnprocessableEntity, "invalid cursor")
		return
	}

	// Pages of two manifests could show a set of results that never existed. The same
	// marker and seq mean the same index.
	if after != nil && seq != m.GetSeq() {
		h.errorCode(w, r, http.StatusConflict, listChanged, "the repository changed since the first page, start again without a cursor")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), receiptTimeout)
	defer cancel()
	page, more, err := checks.Results.Next(ctx)
	if err != nil {
		h.checksFailed(w, r, c, err)
		return
	}
	list := &storageapiv1.CheckResultList{Marker: checks.Marker, Results: make([]storageapiv1.CheckResult, len(page))}
	for i, got := range page {
		result, err := toCheckResult(got)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		list.Results[i] = *result
	}
	if more {
		next := url.Values{}
		next.Set("repository_id", ids[0])
		setNext(w, r, limit, formatCheckCursor(m.GetSeq(), checks.Results.Last()), next)
	}
	h.write(w, r, http.StatusOK, list)
}

func (h *handler) checksFailed(w http.ResponseWriter, r *http.Request, c *call, err error) {
	switch {
	case errors.Is(err, decide.ErrInvalid):
		h.error(w, r, http.StatusUnprocessableEntity, "the commit must be a 40-character object ID")
	case errors.Is(err, decide.ErrOtherRepository):
		h.error(w, r, http.StatusConflict, otherRepository)
	case errors.Is(err, wal.ErrReviewUnavailable):
		// The cause can be the pod's marker file, which only the operator can fix.
		h.Log.WarnContext(r.Context(), "storage api: review unavailable", "route", r.Pattern, "repo", c.repoID, "error", err)
		h.error(w, r, http.StatusConflict, "review is unavailable in this repository")
	case errors.Is(err, context.DeadlineExceeded):
		h.Log.WarnContext(r.Context(), "storage api: reading check results timed out", "route", r.Pattern, "repo", c.repoID, "error", err)
		h.error(w, r, http.StatusServiceUnavailable, "the request took too long, try again")
	default:
		h.fail(w, r, err)
	}
}

// The longest seq in a cursor, and the length of every key in it, which has 89 bytes
// before the encoding.
const (
	maxCursorSeq    = 20
	cursorKeyLength = 119
)

// formatCheckCursor returns the cursor behind the result with the given key, in the list
// from the manifest at seq.
func formatCheckCursor(seq uint64, key []byte) string {
	return strconv.FormatUint(seq, 10) + "." + base64.RawURLEncoding.EncodeToString(key)
}

// parseCheckCursor returns the seq and the key in s, and a nil key if s is empty. It
// accepts only what formatCheckCursor returns, and leaves the form of the key unchecked.
func parseCheckCursor(s string) (seq uint64, key []byte, ok bool) {
	if s == "" {
		return 0, nil, true
	}
	number, encoded, _ := strings.Cut(s, ".")

	// The client chooses the length, so it is checked before anything is copied.
	if len(number) > maxCursorSeq || len(encoded) != cursorKeyLength {
		return 0, nil, false
	}
	seq, err := strconv.ParseUint(number, 10, 64)
	if err != nil {
		return 0, nil, false
	}
	key, err = base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || formatCheckCursor(seq, key) != s {
		return 0, nil, false
	}
	return seq, key, true
}

// toCheckResult leaves out the token ID, because whoever may read the repository has no
// use for it.
func toCheckResult(c wal.CheckResult) (*storageapiv1.CheckResult, error) {
	for name, state := range checkStates {
		if state == c.Result.GetState() {
			return &storageapiv1.CheckResult{
				Context: c.Result.GetContext(), Reporter: c.Result.GetReporterSubject(), State: name,
				Id: c.Result.GetId(), After: c.Result.GetAfter(), Seq: c.Seq,
				Description: c.Result.GetDescription(), TargetUrl: c.Result.GetTargetUrl(),
			}, nil
		}
	}
	return nil, errors.New("storageapi: a check result has an unknown state")
}
