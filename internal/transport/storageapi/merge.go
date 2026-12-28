package storageapi

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// Error codes of the routes that merge and cancel, besides those they share with the
// routes that register and approve.
const (
	mergeRefused  = "merge_refused"
	mergeConflict = "merge_conflict"
)

var (
	errAuthorization = errors.New("the route takes no Authorization header")
	errForgeAccess   = errors.New("no such repository, or not one that the forge client may act on")
)

// merge commits a fast-forward merge as the caller, for a forge. See
// docs/adr/0087-review-storage.md.
func (h *handler) merge(w http.ResponseWriter, r *http.Request, c *call) {
	var req storageapiv1.MergeBinding
	if !h.registrant(w, r, c) || !h.decode(w, r, &req) {
		return
	}
	got, err := h.merger.Merge(r.Context(), decide.MergeRequest{
		By: decide.Caller{Actor: c.actor(r), Authorize: func(ctx context.Context, act authz.Action) (wal.Actor, error) {
			return h.readmit(ctx, w, r, c, act, mergeRefused)
		}},
		Principal: c.principal,
		Forge: decide.Forge{ClientID: c.forgeClient, Authorize: func(ctx context.Context) (string, error) {
			again := &call{route: c.route, repoID: c.repoID}
			if !h.fromForge(w, r.WithContext(ctx), again) {
				return "", errAnswered
			}
			return again.forgeClient, nil
		}},
		Org: c.org, Repo: c.repo, RepoID: c.repoID,
		Binding: fromBinding(&req),
	})
	h.settled(w, r, c, got, err)
}

// cancelMerge cancels a merge for the forge alone. No answer or log line may hold the
// client ID or a value of the binding, except the repository ID and the receipt. See
// docs/adr/0101-forge-cancellation-actor.md.
func (h *handler) cancelMerge(w http.ResponseWriter, r *http.Request, c *call) {
	b, ok := h.readBody(w, r)
	if !ok {
		return
	}

	// The decoder's own text repeats unknown member names.
	var req storageapiv1.MergeBinding
	if unmarshal(b, &req) != nil {
		h.error(w, r, http.StatusBadRequest, "the body must be a JSON object with the fields of a merge binding and no others")
		return
	}
	forge := decide.Forge{ClientID: c.forgeClient, Authorize: func(ctx context.Context) (string, error) {
		again, err := h.admitAgain(ctx, w, r, c, c.route.act, mergeRefused)
		if err != nil {
			return "", err
		}
		return again.forgeClient, nil
	}}
	got, err := h.decider.CancelMerge(r.Context(), forge, requestid.FromContext(r.Context()), c.repoID, fromBinding(&req))
	h.settled(w, r, c, got, err)
}

// admitForge is admit for a route that takes only the forge credential. A name that
// doesn't exist gets the same answer as a repository that the client may not act on.
func (h *handler) admitForge(w http.ResponseWriter, r *http.Request, c *call) bool {
	refuse := func(err error) bool {
		h.refusals.Unauthenticated(r.Context(), r.Pattern, err)
		if c.route.caller == forgeOnly {
			h.unauthorized(w, r)
		} else {
			h.challenge(w, r, `Margit-Forge-Client realm="margit"`)
		}
		return false
	}
	if _, ok := r.Header["Authorization"]; ok {
		return refuse(errAuthorization)
	}

	// No client may act on the empty ID, so a valid credential gives another error.
	if _, err := h.forgeClient(r, ""); errors.Is(err, authn.ErrUnauthenticated) {
		return refuse(err)
	}
	repoID, err := h.Names.Resolve(r.Context(), c.org, c.repo)
	if errors.Is(err, objectstore.ErrNotFound) {
		repoID = ""
	} else if err != nil {
		h.fail(w, r, lookupFailure(err))
		return false
	}
	client, err := h.forgeClient(r, repoID)
	allowed := err == nil && repoID != ""
	if allowed && c.route.caller == automaticForge {
		allowed = h.AutomaticVersions != nil && h.AutomaticVersions(client, repoID)
	}
	if !allowed {
		h.refusals.Unauthenticated(r.Context(), r.Pattern, errForgeAccess)
		h.error(w, r, http.StatusForbidden, "forbidden")
		return false
	}
	c.forgeClient, c.repoID = client, repoID
	return c.route.caller == forgeOnly || h.forgeManifest(w, r, c)
}

// lookupFailure returns an error with a fixed text for a failed lookup of a name. err can
// hold the name and the key of its object, and a route that takes only the forge
// credential logs no value of the request, except the repository ID.
func lookupFailure(err error) error {
	for _, fixed := range []error{names.ErrSchemaVersion, names.ErrRepoID, context.DeadlineExceeded, context.Canceled} {
		if errors.Is(err, fixed) {
			return fmt.Errorf("look up the repository name: %w", fixed)
		}
	}
	return errors.New("look up the repository name: the name claim can't be read or decoded")
}

// forgeClient returns the client whose credential is in r, if it may act on the
// repository.
func (h *handler) forgeClient(r *http.Request, repoID string) (string, error) {
	if h.ForgeClients == nil {
		return "", errNoForgeClients
	}
	return h.ForgeClients.Authenticate(r.Header, repoID)
}

// settled answers the result of a merge or a cancellation. Only a receipt ends the
// merge for the forge, and it can be that of the other operation.
func (h *handler) settled(w http.ResponseWriter, r *http.Request, c *call, got wal.ReviewReceipt, err error) {
	switch {
	case err == nil:
		receipt, err := toMergeReceipt(got)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		h.write(w, r, http.StatusOK, receipt)
	case errors.Is(err, errAnswered):

	// It can wrap the error of its read-back, so it comes before every other outcome.
	case errors.Is(err, wal.ErrUnknownOutcome):
		h.Log.WarnContext(r.Context(), "storage api: outcome unknown", "route", r.Pattern, "repo", c.repoID, "error", err)
		h.errorCode(w, r, http.StatusServiceUnavailable, outcomeUnknown, "the outcome is unknown, send the same request again")
	case errors.Is(err, decide.ErrOtherCaller), errors.Is(err, decide.ErrNoAccount), errors.Is(err, decide.ErrOtherForge):
		h.forbidden(w, r, c)
	case errors.Is(err, decide.ErrInvalid):
		h.error(w, r, http.StatusUnprocessableEntity, "the binding is malformed, is for another person or forge client, or has the wrong request digest")
	case errors.Is(err, decide.ErrOtherRepository):
		h.errorCode(w, r, http.StatusConflict, mergeRefused, otherRepository)
	case errors.Is(err, reviewindex.ErrMergeRefused), errors.Is(err, admission.ErrDenied):
		h.errorCode(w, r, http.StatusConflict, mergeRefused, strings.TrimPrefix(err.Error(), "decide: "))
	case errors.Is(err, wal.ErrReviewUnavailable):
		// The cause can be the pod's marker file, which only the operator can fix.
		h.Log.WarnContext(r.Context(), "storage api: review unavailable", "route", r.Pattern, "repo", c.repoID, "error", err)
		h.errorCode(w, r, http.StatusConflict, mergeRefused, reviewUnavailable)
	case errors.Is(err, wal.ErrOperationReused):
		h.errorCode(w, r, http.StatusConflict, operationReused, "the operation ID was used for another merge")
	case errors.Is(err, wal.ErrManifestTooLarge):
		h.errorCode(w, r, http.StatusConflict, manifestTooLarge, "the receipt would grow the repository's manifest past 2 MiB")
	case errors.Is(err, wal.ErrConflict):
		h.errorCode(w, r, http.StatusConflict, mergeConflict, "the repository changed during the request, try again")
	case errors.Is(err, errBusy):
		h.Log.WarnContext(r.Context(), "storage api: merge refused, no free read slot", "route", r.Pattern, "repo", c.repoID)
		h.busy(w, r, "too many reads on this server, try again later")
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, wal.ErrCommitDelay):
		h.Log.WarnContext(r.Context(), "storage api: merge timed out", "route", r.Pattern, "repo", c.repoID, "error", err)
		h.error(w, r, http.StatusServiceUnavailable, "the request took too long, try again")
	default:
		h.fail(w, r, err)
	}
}

// fromBinding leaves out a digest that isn't lowercase hex, which no use case accepts.
func fromBinding(b *storageapiv1.MergeBinding) *margitv1.MergeBinding {
	digest, err := hex.DecodeString(b.RequestDigest)
	if err != nil || hex.EncodeToString(digest) != b.RequestDigest {
		digest = nil
	}
	return &margitv1.MergeBinding{
		OperationId: b.OperationId, RequestDigest: digest, Marker: b.Marker, ForgeClientId: b.ForgeClientId,
		RepoId: b.RepositoryId, PullRequestId: b.PullRequestId, VersionId: b.VersionId,
		SourceRef: b.SourceRefRaw, TargetRef: b.TargetRefRaw,
		SourceOid: b.SourceOid, TargetOid: b.TargetOid, MergeBase: b.MergeBase,
		ActorAccountId: b.ActorAccountId, ActorSubject: b.ActorSubject,
	}
}

// toMergeReceipt returns what storage recorded, and nothing from the request.
func toMergeReceipt(got wal.ReviewReceipt) (*storageapiv1.MergeReceipt, error) {
	var outcome storageapiv1.MergeReceiptOutcome
	switch o := got.Operation.GetOutcome(); o {
	case margitv1.ReviewOutcome_REVIEW_OUTCOME_COMMITTED:
		outcome = storageapiv1.Committed
	case margitv1.ReviewOutcome_REVIEW_OUTCOME_CANCELLED: //nolint:misspell // The format's spelling.
		outcome = storageapiv1.Cancelled //nolint:misspell,nolintlint // The API's spelling.
	case margitv1.ReviewOutcome_REVIEW_OUTCOME_UNSPECIFIED:
		fallthrough
	default:
		return nil, fmt.Errorf("merge receipt with outcome %d", o)
	}
	b := got.Operation.GetMerge()
	return &storageapiv1.MergeReceipt{
		Outcome: outcome, Seq: got.Seq, EntryKey: got.Operation.GetEntryKey(),
		Binding: storageapiv1.MergeBinding{
			OperationId: b.GetOperationId(), RequestDigest: hex.EncodeToString(b.GetRequestDigest()), Marker: b.GetMarker(), ForgeClientId: b.GetForgeClientId(),
			RepositoryId: b.GetRepoId(), PullRequestId: b.GetPullRequestId(), VersionId: b.GetVersionId(),
			SourceRefRaw: b.GetSourceRef(), TargetRefRaw: b.GetTargetRef(),
			SourceOid: b.GetSourceOid(), TargetOid: b.GetTargetOid(), MergeBase: b.GetMergeBase(),
			ActorAccountId: b.GetActorAccountId(), ActorSubject: b.GetActorSubject(),
		},
	}, nil
}
