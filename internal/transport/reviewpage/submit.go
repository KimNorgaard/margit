package reviewpage

import (
	"context"
	"crypto/hmac"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// maxForm bounds the body. The form of two refs of 1000 bytes is smaller, also if every
// character of their base64 is percent-encoded.
const maxForm = 16 << 10

// formWait bounds the wait for the whole body. A variable, so tests can lower it.
var formWait = 30 * time.Second

// checkWait bounds the wait for the form and the first access check together, like an
// attempt of Decider.Approve. A variable, so tests can lower it.
var checkWait = wal.CommitTimeout

// errForm means that the submitted form isn't the one that the page of this confirmation
// has.
var errForm = errors.New("reviewpage: not the form of this confirmation")

// submission is a submitted form. Its strings come from the client.
type submission struct {
	formToken, accountID, marker, repositoryID string

	// approval has no digest and no ReviewApproval.
	approval *margitv1.Approve
}

// submit approves the version that the confirmation cookie and the form both name. The
// operation ID is in both, so sending the form again gives the first receipt.
func (h *handler) submit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if !sameOrigin(r, h.Origin) {
		h.skipBody(w, r)
		h.refusals.Unauthenticated(ctx, r.Pattern, errors.New("the form wasn't sent from storage's origin"))
		h.page(w, http.StatusForbidden, "The request didn't come from the approval page, and it approved nothing.")
		return
	}
	rc, ok := h.confirmation(r)
	if !ok {
		h.skipBody(w, r)
		h.signInAgain(w, r)
		return
	}
	p, v := signedInFor(rc)

	// Approve has limits of its own, which start only after the first check.
	checkCtx, cancel := context.WithTimeout(ctx, checkWait)
	defer cancel()
	f, err := readForm(h, w, r, parseForm)
	if err == nil && !f.matches(rc) {
		err = errForm
	}
	if err != nil {
		h.refuseSubmit(w, r, p, rc.GetRepoId(), err)
		return
	}

	// Check needs Write and more, whatever the action.
	authorize := func(ctx context.Context, _ authz.Action) (wal.Actor, error) {
		a, _, err := h.Access.Check(ctx, p, v)
		return a, err
	}
	by, err := authorize(checkCtx, authz.Write)

	// A timer ends checkCtx, and it can run late.
	if deadline, _ := checkCtx.Deadline(); err == nil && !time.Now().Before(deadline) {
		err = fmt.Errorf("reviewpage: check access: %w", context.DeadlineExceeded)
	}
	if err == nil && by.AccountID != f.accountID {
		err = errForm
	}
	var got wal.ReviewReceipt
	if err == nil {
		got, err = h.Decider.Approve(ctx, decide.Caller{Actor: by, Authorize: authorize}, rc.GetRepoId(),
			decide.Target{RepositoryID: f.repositoryID, Marker: f.marker}, f.approval)
	}
	if err != nil {
		h.refuseSubmit(w, r, p, rc.GetRepoId(), err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = approvedPage.Execute(w, struct {
		Seq     uint64
		PullURL string
	}{got.Seq, pullURL(h.ForgeURL, rc.GetOrg(), rc.GetRepo(), rc.GetPullRequestId())})
}

// The receipt of a repeated request can be of an approval that no longer counts.
var approvedPage = template.Must(template.New("approved").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width"><meta name="color-scheme" content="light dark"><title>Approval recorded - margit</title></head><body>
<h1>Approval recorded</h1>
<p>Storage recorded your approval of this version as entry {{.Seq}} of the repository's log. This page doesn't show whether the approval still counts.</p>
<p><a href="{{.PullURL}}">Back to the pull request</a></p>
</body></html>
`))

// refuseSubmit answers a form that wasn't confirmed as an approval. An earlier request
// with the same form can still have approved the version, so a message speaks only of
// this one.
func (h *handler) refuseSubmit(w http.ResponseWriter, r *http.Request, p authn.Principal, repoID string, err error) {
	ctx := r.Context()
	switch {
	// It can wrap the error of its read-back, so it comes first.
	case errors.Is(err, wal.ErrUnknownOutcome):
		h.Log.WarnContext(ctx, "review page: outcome unknown", "route", r.Pattern, "repo", repoID, "error", err)
		h.page(w, http.StatusServiceUnavailable, "It is unknown whether your approval was recorded. Reload this page to send the same approval again. It can't be recorded twice.")
	case errors.Is(err, errForm), errors.Is(err, decide.ErrInvalid), errors.Is(err, decide.ErrOtherRepository):
		h.refusals.Denied(ctx, r.Pattern, "", p)
		h.page(w, http.StatusBadRequest, "The form doesn't belong to your latest sign-in, and it approved nothing. Open the link on the pull request again.")
	case errors.Is(err, reviewindex.ErrApprovalRefused), errors.Is(err, decide.ErrPatchNotShown):
		h.page(w, http.StatusConflict, "This request approved nothing. Reason: "+err.Error()+".")
	case errors.Is(err, wal.ErrOperationReused):
		h.page(w, http.StatusConflict, "This sign-in was already used for another approval. Open the link on the pull request again.")
	case errors.Is(err, wal.ErrManifestTooLarge):
		h.Log.WarnContext(ctx, "review page: manifest too large", "route", r.Pattern, "repo", repoID, "error", err)
		h.page(w, http.StatusConflict, "This request approved nothing, because the repository has no room for another approval right now. Try again later.")
	case errors.Is(err, wal.ErrConflict):
		h.page(w, http.StatusConflict, "This request approved nothing, because the repository kept changing. Reload this page to try again.")
	case errors.Is(err, wal.ErrCommitDelay):
		h.refuse(w, r, p, repoID, fmt.Errorf("%w: %w", context.DeadlineExceeded, err))
	default:
		h.refuse(w, r, p, repoID, err)
	}
}

// sameOrigin reports whether a page of origin sent r. The page's referrer policy makes
// browsers send a null Origin with its form, which counts only together with Fetch
// Metadata. See docs/adr/0075-browser-sessions.md.
func sameOrigin(r *http.Request, origin string) bool {
	origins := r.Header.Values("Origin")
	for _, o := range origins {
		if o != "null" && o != origin {
			return false
		}
	}
	if site := r.Header.Values("Sec-Fetch-Site"); len(site) > 0 {
		return len(site) == 1 && site[0] == "same-origin"
	}
	return len(origins) == 1 && origins[0] == origin
}

// readForm reads the body of r, at most maxForm bytes within formWait, and returns what
// parse makes of it. No error holds a value of the form.
// Only interrupt unread bodies. After EOF a new deadline can cancel the next request.
func readForm[T any](h *handler, w http.ResponseWriter, r *http.Request, parse func(body string) (T, bool)) (T, error) {
	var none T
	if ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || ct != "application/x-www-form-urlencoded" {
		h.skipBody(w, r)
		return none, fmt.Errorf("%w: content type", errForm)
	}
	rc := http.NewResponseController(w)
	if err := rc.SetReadDeadline(time.Now().Add(formWait)); err != nil {
		h.skipBody(w, r)
		return none, fmt.Errorf("reviewpage: set read deadline: %w", err)
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxForm))
	if err != nil {
		h.skipBody(w, r)
		return none, fmt.Errorf("%w: read body: %w", errForm, err)
	}

	// A deadline left set would cancel the request when net/http's background read hits
	// it while the approval still runs.
	if err := rc.SetReadDeadline(time.Time{}); err != nil {
		return none, fmt.Errorf("reviewpage: clear read deadline: %w", err)
	}
	f, ok := parse(string(b))
	if !ok {
		return none, errForm
	}
	return f, nil
}

// parseForm returns the form in body. It refuses a missing, repeated or unknown field,
// and a ref or a sequence that Write would have written in another way. The other values
// are as the client sent them.
func parseForm(body string) (submission, bool) {
	a := &margitv1.Approve{}
	f := submission{approval: a}
	var sourceRef, targetRef, seq string
	fields := map[string]*string{
		formTokenName: &f.formToken, accountIDName: &f.accountID, markerName: &f.marker, repositoryIDName: &f.repositoryID,
		operationIDName: &a.OperationId, pullRequestIDName: &a.PullRequestId, versionIDName: &a.VersionId,
		sourceRefName: &sourceRef, targetRefName: &targetRef,
		sourceOIDName: &a.SourceOid, targetOIDName: &a.TargetOid, mergeBaseName: &a.MergeBase,
		"latest_withdrawal_seq": &seq,
	}
	if !parseFields(body, fields) {
		return submission{}, false
	}
	var sourceOK, targetOK bool
	var err error
	a.SourceRef, sourceOK = decodeRef(sourceRef)
	a.TargetRef, targetOK = decodeRef(targetRef)
	a.LatestWithdrawalSeq, err = strconv.ParseUint(seq, 10, 64)

	// ParseUint accepts more than one string for a value.
	if !sourceOK || !targetOK || err != nil || strconv.FormatUint(a.GetLatestWithdrawalSeq(), 10) != seq {
		return submission{}, false
	}
	return f, true
}

// parseFields sets fields from body. It returns false unless body holds each of them once,
// with a value, and nothing else.
func parseFields(body string, fields map[string]*string) bool {
	q, err := url.ParseQuery(body)
	if err != nil || len(q) != len(fields) {
		return false
	}
	for name, field := range fields {
		if len(q[name]) != 1 || q[name][0] == "" {
			return false
		}
		*field = q[name][0]
	}
	return true
}

// decodeRef returns the ref that render wrote as s. The decoder alone accepts more than
// one string for a ref.
func decodeRef(s string) ([]byte, bool) {
	ref, err := base64.StdEncoding.DecodeString(s)
	return ref, err == nil && base64.StdEncoding.EncodeToString(ref) == s
}

// matches reports whether f repeats every value of rc that Write puts in the form. The
// account, the marker, the refs and the commits aren't in rc. submit compares the
// account, and Decider.Approve the others.
func (f submission) matches(rc *margitv1.ReviewConfirmation) bool {
	a := f.approval
	return hmac.Equal([]byte(f.formToken), []byte(rc.GetFormToken())) &&
		a.GetOperationId() == rc.GetOperationId() &&
		f.repositoryID == rc.GetRepoId() &&
		a.GetPullRequestId() == rc.GetPullRequestId() &&
		a.GetVersionId() == rc.GetVersionId() &&
		a.GetLatestWithdrawalSeq() == rc.GetLatestWithdrawalSeq()
}
