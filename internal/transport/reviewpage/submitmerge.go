package reviewpage

import (
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"net/http"

	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// mergeSubmission is a submitted merge form. Its values come from the client.
type mergeSubmission struct {
	formToken string

	// binding has no subject, because the form has none.
	binding *margitv1.MergeBinding
}

// submitMerge commits the merge that the merge confirmation cookie and the form both name.
// The operation ID is in the ticket, so sending the form again gives the first receipt.
func (h *handler) submitMerge(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if !sameOrigin(r, h.Origin) {
		h.skipBody(w, r)
		h.refusals.Unauthenticated(ctx, r.Pattern, errors.New("the form wasn't sent from storage's origin"))
		h.mergePage(w, http.StatusForbidden, "The request didn't come from the merge page, and it merged nothing.")
		return
	}
	mc, ok := h.mergeConfirmation(r)
	if !ok {
		h.skipBody(w, r)
		h.signInAgain(w, r)
		return
	}
	m, bm := h.browserMerge(mc)
	repoID := mc.GetMergeTicket().GetRepoId()
	f, err := readForm(h, w, r, parseMergeForm)
	if err == nil && !f.matches(mc) {
		err = errForm
	}
	if err != nil {
		h.refuseMerge(w, r, bm.Principal, repoID, err)
		return
	}

	// It takes nothing from the form. The digest that matches compared covers the account
	// too, and ConfirmMerge compares that digest with the account it finds.
	got, err := m.ConfirmMerge(ctx, h.Access, bm)
	if err == nil {
		err = h.writeMerged(w, mc, got)
	}
	if err != nil {
		h.refuseMerge(w, r, bm.Principal, repoID, err)
	}
}

// mergedPage says only what the receipt does, because it can be that of an earlier request.
var mergedPage = template.Must(template.New("merged").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width"><meta name="color-scheme" content="light dark"><title>{{if .Canceled}}Merge canceled{{else}}Merge committed{{end}} - margit</title></head><body>
{{if .Canceled}}<h1>Merge canceled</h1>
<p>This merge was canceled before it could commit, and it moved no branch. Storage recorded the cancellation as entry {{.Seq}} of the repository's log. To merge the version, start a new merge on the pull request.</p>
{{else}}<h1>Merge committed</h1>
<p>Storage merged this version as entry {{.Seq}} of the repository's log. This page doesn't show whether the target branch has moved since. The pull request can show the merge as pending until the forge has read the result.</p>
{{end}}<p><a href="{{.PullURL}}">Back to the pull request</a></p>
</body></html>
`))

// writeMerged replies with the outcome in got. After an error it has written nothing.
func (h *handler) writeMerged(w http.ResponseWriter, mc *margitv1.MergeConfirmation, got wal.ReviewReceipt) error {
	var canceled bool
	switch o := got.Operation.GetOutcome(); o {
	case margitv1.ReviewOutcome_REVIEW_OUTCOME_COMMITTED:
	case margitv1.ReviewOutcome_REVIEW_OUTCOME_CANCELLED: //nolint:misspell // The format's spelling.
		canceled = true
	case margitv1.ReviewOutcome_REVIEW_OUTCOME_UNSPECIFIED:
		fallthrough
	default:
		return fmt.Errorf("reviewpage: merge receipt with outcome %d", o)
	}
	t := mc.GetMergeTicket()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = mergedPage.Execute(w, struct {
		Canceled bool
		Seq      uint64
		PullURL  string
	}{canceled, got.Seq, pullURL(h.ForgeURL, t.GetOrg(), t.GetRepo(), t.GetPullRequestId())})
	return nil
}

// refuseMerge answers a form that gave no receipt. The merge stays pending for the forge,
// and another request with the same form can have committed it or still commit it, so a
// message speaks only of this request.
func (h *handler) refuseMerge(w http.ResponseWriter, r *http.Request, p authn.Principal, repoID string, err error) {
	ctx := r.Context()
	switch {
	// It can wrap the error of its read-back, so it comes first.
	case errors.Is(err, wal.ErrUnknownOutcome):
		h.Log.WarnContext(ctx, "review page: outcome unknown", "route", r.Pattern, "repo", repoID, "error", err)
		h.mergePage(w, http.StatusServiceUnavailable, "It is unknown whether this version was merged, so the merge is still pending. Reload this page to send the same merge again. It can't be committed twice.")
	case errors.Is(err, errForm):
		h.refusals.Denied(ctx, r.Pattern, "", p)
		h.mergePage(w, http.StatusBadRequest, "The form doesn't belong to your latest sign-in for a merge, and it merged nothing. Open the link to the merge again.")

	// It wraps admission.ErrDenied and names the repository, so it comes before that.
	case errors.Is(err, admission.ErrNoAccess):
		h.refuse(w, r, p, repoID, decide.ErrNoAccess)
	case errors.Is(err, decide.ErrOtherMerge), errors.Is(err, wal.ErrOperationReused), errors.Is(err, reviewindex.ErrMergeRefused),
		errors.Is(err, admission.ErrDenied), errors.Is(err, decide.ErrPatchNotShown):
		writeMessage(w, http.StatusConflict, mergeAction.Title, "This request merged nothing.", err)
	case errors.Is(err, wal.ErrManifestTooLarge):
		h.Log.WarnContext(ctx, "review page: manifest too large", "route", r.Pattern, "repo", repoID, "error", err)
		h.mergePage(w, http.StatusConflict, "This request merged nothing, because the repository has no room for another merge right now. Try again later.")
	case errors.Is(err, wal.ErrConflict):
		h.mergePage(w, http.StatusConflict, "This request merged nothing, because the repository kept changing. Reload this page to try again.")
	case errors.Is(err, wal.ErrCommitDelay):
		h.refuse(w, r, p, repoID, fmt.Errorf("%w: %w", context.DeadlineExceeded, err))
	default:
		h.refuse(w, r, p, repoID, err)
	}
}

// parseMergeForm returns the form in body. It refuses a missing, repeated or unknown
// field, and a ref or a digest that WriteMerge would have written in another way. The
// other values are as the client sent them.
func parseMergeForm(body string) (mergeSubmission, bool) {
	b := &margitv1.MergeBinding{}
	f := mergeSubmission{binding: b}
	var sourceRef, targetRef, digest string
	if !parseFields(body, map[string]*string{
		formTokenName: &f.formToken, accountIDName: &b.ActorAccountId, markerName: &b.Marker,
		operationIDName: &b.OperationId, "forge_client_id": &b.ForgeClientId, "request_digest": &digest,
		repositoryIDName: &b.RepoId, pullRequestIDName: &b.PullRequestId, versionIDName: &b.VersionId,
		sourceRefName: &sourceRef, targetRefName: &targetRef,
		sourceOIDName: &b.SourceOid, targetOIDName: &b.TargetOid, mergeBaseName: &b.MergeBase,
	}) {
		return mergeSubmission{}, false
	}
	var sourceOK, targetOK bool
	var err error
	b.SourceRef, sourceOK = decodeRef(sourceRef)
	b.TargetRef, targetOK = decodeRef(targetRef)
	b.RequestDigest, err = hex.DecodeString(digest)

	// DecodeString accepts upper case too.
	if !sourceOK || !targetOK || err != nil || hex.EncodeToString(b.GetRequestDigest()) != digest {
		return mergeSubmission{}, false
	}
	return f, true
}

// matches reports whether f is the form that WriteMerge makes for mc. The digest in the
// ticket covers the account, the marker, the refs and the commits, which mc doesn't hold.
func (f mergeSubmission) matches(mc *margitv1.MergeConfirmation) bool {
	b, t := f.binding, mc.GetMergeTicket()
	b.ActorSubject = mc.GetSubject()
	return hmac.Equal([]byte(f.formToken), []byte(mc.GetFormToken())) &&
		b.GetOperationId() == t.GetOperationId() &&
		b.GetPullRequestId() == t.GetPullRequestId() &&
		b.GetVersionId() == t.GetVersionId() &&
		bytes.Equal(b.GetRequestDigest(), t.GetRequestDigest()) &&
		decide.CheckBinding(b, t.GetForgeClientId(), t.GetRepoId()) == nil
}
