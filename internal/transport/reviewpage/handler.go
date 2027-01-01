package reviewpage

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/usecases/register"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// The cookies that the callback in internal/authn/oidc sets, one for each kind of
// confirmation.
const (
	confirmationCookie      = "__Host-margit-review"
	mergeConfirmationCookie = "__Host-margit-review-merge"
)

// mergeConfirmRoute is the pattern of the page for a merge and of its form. It has no
// method, because a pattern with GET would also match HEAD.
const mergeConfirmRoute = "/-/review/merge/confirm"

// The names of the IDs in the link and in both forms.
const (
	repositoryIDName  = "repository_id"
	pullRequestIDName = "pull_request_id"
	versionIDName     = "version_id"
)

// The names of the other fields that both forms have.
const (
	formTokenName   = "form_token"
	accountIDName   = "account_id"
	operationIDName = "operation_id"
	markerName      = "marker"
	sourceRefName   = "source_ref_raw"
	targetRefName   = "target_ref_raw"
	sourceOIDName   = "source_oid"
	targetOIDName   = "target_oid"
	mergeBaseName   = "merge_base"
)

// readWait bounds each wait for a read slot. A variable, so tests can lower it.
var readWait = 30 * time.Second

// errTicket is what the log says about every refused merge ticket. The error of
// MergeConfig.Open can quote the ticket.
var errTicket = errors.New("reviewpage: invalid or expired merge ticket")

// errMergeConfirmation is what the log says about every refused merge confirmation, for
// the reason of errTicket.
var errMergeConfirmation = errors.New("reviewpage: invalid or expired merge confirmation")

// errBusy means that no read slot came free in time.
var errBusy = errors.New("reviewpage: no free read slot")

// Config configures the routes. Every field except Merge and ReadQueue is required.
type Config struct {
	// Start is oidc.StartApproval with the pod's OIDC configuration. It redirects to
	// the IdP, or returns an error and has written nothing. The names and IDs in v are
	// well formed, and nobody has looked them up.
	Start func(w http.ResponseWriter, r *http.Request, v decide.BrowserVersion) error

	// Open is token.OpenConfirmation with the pod's token keys and clock.
	Open func(cookie string) (*margitv1.ReviewConfirmation, error)

	// Access and Decider share one Guard and one WAL. NewHandler replaces Decider.Slot
	// and sets Decider.RequirePatch.
	Access  decide.BrowserAccess
	Decider decide.Decider

	// ReadSlots bounds the git processes of the page. It is the channel that fetches
	// and the Storage API use.
	ReadSlots chan struct{}

	// ReadQueue records the waits for ReadSlots. It is optional.
	ReadQueue *metrics.Queue

	// Origin is the origin of storage's -public-url, as a browser sends it.
	Origin string

	// ForgeURL is the forge's origin without a trailing slash.
	ForgeURL string
	Log      *slog.Logger

	// Merge turns on GET /-/review/merge, and GET and POST /-/review/merge/confirm. While
	// it is nil, none of them exists.
	Merge *MergeConfig
}

// MergeConfig starts the sign-in for a merge in the browser, shows the page after it and
// commits the merge. Every field is required. serve sets it only with
// -browser-merge. See docs/adr/0092-browser-merge.md.
type MergeConfig struct {
	// Open is token.OpenMergeTicket with the pod's token keys and clock.
	Open func(ticket string) (*margitv1.MergeTicket, error)

	// Start is oidc.StartMerge with the pod's OIDC configuration. It redirects to the
	// IdP, or returns an error and has written nothing. The error is logged, so it must
	// not hold a value of the ticket.
	Start func(w http.ResponseWriter, r *http.Request, mt *margitv1.MergeTicket) error

	// OpenConfirmation is token.OpenMergeConfirmation with the pod's token keys and clock.
	OpenConfirmation func(cookie string) (*margitv1.MergeConfirmation, error)

	// Covers is forgeclient.Clients.Covers.
	Covers func(clientID, repoID string) bool

	// Merger decides whether the page has a form, and commits the merge. The handler
	// replaces its Decider with that of Config.
	Merger decide.Merger
}

type handler struct {
	Config
	refusals *authn.RefusalLog
}

// NewHandler serves the routes under /-/review/. They read no credential but the
// confirmation cookie, and ignore the Authorization header. NewHandler panics if
// c.ReadSlots has no capacity, because no page could be shown, and if c.Origin is empty,
// because an empty Origin header would then pass for it.
func NewHandler(c Config) http.Handler {
	if cap(c.ReadSlots) < 1 {
		panic("reviewpage: ReadSlots without capacity")
	}
	if c.Origin == "" {
		panic("reviewpage: no Origin")
	}
	h := &handler{Config: c, refusals: authn.NewRefusalLog(c.Log, time.Now)}
	h.Decider.Slot, h.Decider.RequirePatch = h.slot, true
	mux := http.NewServeMux()
	mux.HandleFunc("GET /-/review/approve", h.approve)
	mux.HandleFunc("GET /-/review/confirm", h.confirm)
	mux.HandleFunc("POST /-/review/confirm", h.submit)
	if c.Merge != nil {
		// A pattern with GET would also match HEAD, so merge checks the method itself.
		mux.HandleFunc("/-/review/merge", h.merge)
		mux.HandleFunc(mergeConfirmRoute, h.confirmMerge)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Cache-Control", "no-store")
		hd.Set("Referrer-Policy", "no-referrer")
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("X-Frame-Options", "DENY")
		hd.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")

		// Only submit and submitMerge read a body, and they call skipBody themselves.
		// ServeMux matches the escaped path, so the decoded one can name a route that it
		// doesn't pick.
		path := r.URL.EscapedPath()
		if r.Method != http.MethodPost || path != "/-/review/confirm" && (h.Merge == nil || path != mergeConfirmRoute) {
			h.skipBody(w, r)
		}
		mux.ServeHTTP(w, r)
	})
}

// skipBody keeps net/http from waiting for the rest of r's body, which it would do with
// no deadline. It must come before the answer.
func (h *handler) skipBody(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength == 0 {
		return
	}
	if err := http.NewResponseController(w).SetReadDeadline(time.Now()); err != nil {
		h.Log.ErrorContext(r.Context(), "review page: set read deadline", "error", err)
	}
}

// approve starts the sign-in for the version in the query. Nobody has signed in yet, so
// the answer doesn't depend on whether the version exists.
func (h *handler) approve(w http.ResponseWriter, r *http.Request) {
	v, ok := parseVersion(r.URL.RawQuery)
	if !ok {
		h.page(w, http.StatusBadRequest, "This link doesn't name one version of a pull request. Open the link on the pull request again.")
		return
	}
	if err := h.Start(w, r, v); err != nil {
		h.Log.ErrorContext(r.Context(), "review page: start the sign-in", "route", r.Pattern, "error", err)
		h.page(w, http.StatusInternalServerError, "The sign-in can't start. Try again later.")
	}
}

// parseVersion returns the version that query names. It refuses a missing, repeated,
// malformed or unknown parameter.
func parseVersion(query string) (decide.BrowserVersion, bool) {
	var v decide.BrowserVersion
	q, err := url.ParseQuery(query)
	fields := map[string]*string{
		"org": &v.Org, "repo": &v.Repo,
		repositoryIDName: &v.RepositoryID, pullRequestIDName: &v.PullRequestID, versionIDName: &v.VersionID,
	}
	if err != nil || len(q) != len(fields) {
		return decide.BrowserVersion{}, false
	}
	for name, field := range fields {
		if len(q[name]) != 1 {
			return decide.BrowserVersion{}, false
		}
		*field = q[name][0]
	}
	if names.CheckOrg(v.Org) != nil || names.CheckRepo(v.Repo) != nil ||
		!ulid.Valid(v.RepositoryID) || !ulid.Valid(v.PullRequestID) || !ulid.Valid(v.VersionID) {
		return decide.BrowserVersion{}, false
	}
	return v, true
}

// merge starts the sign-in for the merge that the ticket in the query asks for. Nobody
// has signed in yet, so the answer depends only on the ticket and the clock. No log line
// or page holds the ticket or a value of it.
func (h *handler) merge(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		h.mergePage(w, http.StatusMethodNotAllowed, "This request can't start a sign-in. Open the link to the merge again.")
		return
	}
	ticket, ok := parseTicket(r.URL.RawQuery)
	if !ok {
		h.mergePage(w, http.StatusBadRequest, "This link doesn't hold one merge ticket. Start the merge on the pull request again.")
		return
	}
	mt, err := h.Merge.Open(ticket)
	if err != nil {
		h.refusals.Unauthenticated(r.Context(), r.Pattern, errTicket)
		h.mergePage(w, http.StatusBadRequest, "This link to a merge isn't valid or has expired. Start the merge on the pull request again.")
		return
	}
	if err := h.Merge.Start(w, r, mt); err != nil {
		h.Log.ErrorContext(r.Context(), "review page: start the sign-in", "route", r.Pattern, "error", err)
		h.mergePage(w, http.StatusInternalServerError, "The sign-in can't start. Try again later.")
	}
}

// parseTicket returns the ticket in query. It refuses a missing, repeated, empty or
// unknown parameter, and doesn't check the ticket.
func parseTicket(query string) (string, bool) {
	q, err := url.ParseQuery(query)
	if err != nil || len(q) != 1 || len(q["ticket"]) != 1 || q["ticket"][0] == "" {
		return "", false
	}
	return q["ticket"][0], true
}

// confirm shows the version that the confirmation cookie names, and nothing in the
// request can select another one.
func (h *handler) confirm(w http.ResponseWriter, r *http.Request) {
	rc, ok := h.confirmation(r)
	if !ok {
		h.signInAgain(w, r)
		return
	}
	p, v := signedInFor(rc)
	data, err := h.Decider.ApprovalPage(r.Context(), h.Access, p, v, rc.GetLatestWithdrawalSeq())
	if err == nil {
		err = Write(w, h.ForgeURL, rc, data)
	}
	if err != nil {
		h.refuse(w, r, p, rc.GetRepoId(), err)
	}
}

// confirmation opens the one confirmation cookie of r. It returns false if r has none
// that verifies, more than one, or a query.
func (h *handler) confirmation(r *http.Request) (*margitv1.ReviewConfirmation, bool) {
	value, ok := onlyCookie(r, confirmationCookie)
	if !ok {
		return nil, false
	}
	rc, err := h.Open(value)
	if err != nil {
		h.refusals.Unauthenticated(r.Context(), r.Pattern, err)
		return nil, false
	}
	return rc, true
}

// onlyCookie returns the value of r's one cookie name. It returns false if r has none,
// more than one, or a query.
func onlyCookie(r *http.Request, name string) (string, bool) {
	cookies := r.CookiesNamed(name)
	if r.URL.RawQuery != "" || r.URL.ForceQuery || len(cookies) != 1 {
		return "", false
	}
	return cookies[0].Value, true
}

// confirmMerge shows the merge that the merge confirmation cookie names, and nothing in
// the request can select another one. A POST commits it.
func (h *handler) confirmMerge(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
	case http.MethodPost:
		h.submitMerge(w, r)
		return
	default:
		w.Header().Set("Allow", "GET, POST")
		h.mergePage(w, http.StatusMethodNotAllowed, "This request can't show or confirm the merge, and it merged nothing. Open the link to the merge again.")
		return
	}
	mc, ok := h.mergeConfirmation(r)
	if !ok {
		h.signInAgain(w, r)
		return
	}
	m, bm := h.browserMerge(mc)
	data, err := m.MergePage(r.Context(), h.Access, bm)
	if err == nil {
		err = WriteMerge(w, h.ForgeURL, mc, data)
	}
	if err != nil {
		h.refuse(w, r, bm.Principal, mc.GetMergeTicket().GetRepoId(), err)
	}
}

// mergeConfirmation is confirmation for the cookie of a merge.
func (h *handler) mergeConfirmation(r *http.Request) (*margitv1.MergeConfirmation, bool) {
	value, ok := onlyCookie(r, mergeConfirmationCookie)
	if !ok {
		return nil, false
	}
	mc, err := h.Merge.OpenConfirmation(value)
	if err != nil {
		h.refusals.Unauthenticated(r.Context(), r.Pattern, errMergeConfirmation)
		return nil, false
	}
	return mc, true
}

// browserMerge returns the merge of mc and what decides on it.
func (h *handler) browserMerge(mc *margitv1.MergeConfirmation) (decide.Merger, decide.BrowserMerge) {
	m := h.Merge.Merger
	m.Decider = h.Decider
	return m, decide.BrowserMerge{
		Principal: authn.Principal{Subject: mc.GetSubject(), TokenID: mc.GetTokenId(), Scopes: []string{mc.GetScope()}},
		Ticket:    mc.GetMergeTicket(), Covers: h.Merge.Covers,
	}
}

// signedInFor returns the person and the version of rc.
func signedInFor(rc *margitv1.ReviewConfirmation) (authn.Principal, decide.BrowserVersion) {
	return authn.Principal{Subject: rc.GetSubject(), TokenID: rc.GetTokenId(), Scopes: []string{rc.GetScope()}},
		decide.BrowserVersion{
			Org: rc.GetOrg(), Repo: rc.GetRepo(),
			RepositoryID: rc.GetRepoId(), PullRequestID: rc.GetPullRequestId(), VersionID: rc.GetVersionId(),
		}
}

// refuse answers a confirmation that verified but gives no page. The statuses are those
// of the callback and of the Storage API's approval route. No answer names the person or
// holds text from err.
func (h *handler) refuse(w http.ResponseWriter, r *http.Request, p authn.Principal, repoID string, err error) {
	ctx, answer := r.Context(), h.page
	if r.Pattern == mergeConfirmRoute {
		answer = h.mergePage
	}
	switch {
	case errors.Is(err, decide.ErrNoAccess):
		h.refusals.Denied(ctx, r.Pattern, "", p)
		answer(w, http.StatusNotFound, "There is no such repository, or you have no access to it.")

	// It wraps authn.ErrUnauthenticated, so it comes first.
	case errors.Is(err, decide.ErrAccountRefused):
		h.refusals.Unauthenticated(ctx, r.Pattern, err)
		h.accountRefused(w, r)
	case errors.Is(err, decide.ErrNoAccount), errors.Is(err, decide.ErrOtherCaller):
		h.refusals.Denied(ctx, r.Pattern, "", p)
		h.accountRefused(w, r)
	case errors.Is(err, authn.ErrUnauthenticated):
		h.refusals.Unauthenticated(ctx, r.Pattern, err)
		h.signInAgain(w, r)
	case errors.Is(err, register.ErrNotRegistered):
		answer(w, http.StatusNotFound, "This version of the pull request isn't registered for review.")
	case errors.Is(err, wal.ErrReviewUnavailable):
		h.Log.WarnContext(ctx, "review page: review unavailable", "route", r.Pattern, "repo", repoID, "error", err)
		answer(w, http.StatusConflict, "Review isn't available in this repository.")
	case errors.Is(err, errBusy):
		h.Log.WarnContext(ctx, "review page: refused, no free read slot", "route", r.Pattern, "repo", repoID)
		w.Header().Set("Connection", "close")
		w.Header().Set("Retry-After", "10")
		answer(w, http.StatusTooManyRequests, "The server is busy. Reload this page in a moment.")
	case errors.Is(err, context.DeadlineExceeded), ctx.Err() != nil:
		h.Log.WarnContext(ctx, "review page: timed out or interrupted", "route", r.Pattern, "repo", repoID, "error", err)
		answer(w, http.StatusServiceUnavailable, "The request took too long. Reload this page.")
	default:
		h.Log.ErrorContext(ctx, "review page failed", "route", r.Pattern, "repo", repoID, "error", err)
		answer(w, http.StatusInternalServerError, "The server couldn't complete the request. Try again later.")
	}
}

// accountRefused gives the same answer for every reason. After a first sign-in, this pod's
// copy of the account directory can lack the new account for up to 10 seconds, so the
// page, but not the form, suggests a reload.
func (h *handler) accountRefused(w http.ResponseWriter, r *http.Request) {
	answer, msg := h.page, "Your account can't approve with this sign-in."
	if r.Pattern == mergeConfirmRoute {
		answer, msg = h.mergePage, "Your account can't merge with this sign-in."
	}
	if r.Method != http.MethodPost {
		msg += " If you signed in for the first time just now, wait 10 seconds and reload this page."
	}
	answer(w, http.StatusForbidden, msg)
}

func (h *handler) signInAgain(w http.ResponseWriter, r *http.Request) {
	if r.Pattern == mergeConfirmRoute {
		h.mergePage(w, http.StatusBadRequest, "There is no valid sign-in for a merge. Start the merge on the pull request again.")
		return
	}
	h.page(w, http.StatusBadRequest, "There is no valid sign-in for an approval. Open the link on the pull request again.")
}

// messagePage is in the template set of page, for its escapes of the refs in a reason.
var messagePage = template.Must(page.New("message").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width"><meta name="color-scheme" content="light dark"><title>{{.Title}} - margit</title></head><body>
<p>{{.Text}}{{with .Refusal}} Reason: {{template "text" escape (reason .)}}.{{end}}</p>
</body></html>
`))

// page answers a request about an approval with msg.
func (h *handler) page(w http.ResponseWriter, status int, msg string) {
	writeMessage(w, status, approveAction.Title, msg, nil)
}

// mergePage answers a request about a merge with msg.
func (h *handler) mergePage(w http.ResponseWriter, status int, msg string) {
	writeMessage(w, status, mergeAction.Title, msg, nil)
}

// writeMessage answers with a page that holds text and, unless it is nil, the reason of
// refusal. NewHandler has set the security headers.
func writeMessage(w http.ResponseWriter, status int, title, text string, refusal error) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = messagePage.Execute(w, struct {
		Title, Text string
		Refusal     error
	}{title, text, refusal})
}

// slot runs fn while it holds a read slot, and returns errBusy if none came free within
// readWait or before ctx's deadline. The caller holds the repository's cache lock.
func (h *handler) slot(ctx context.Context, fn func() error) error {
	waited := h.ReadQueue.Wait()
	select {
	case h.ReadSlots <- struct{}{}:
		waited(metrics.Acquired)
	default:
		timer := time.NewTimer(readWait)
		defer timer.Stop()
		select {
		case h.ReadSlots <- struct{}{}:
			waited(metrics.Acquired)
		case <-timer.C:
			waited(metrics.TimedOut)
			return errBusy
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				waited(metrics.TimedOut)
				return fmt.Errorf("%w: %w", errBusy, ctx.Err())
			}
			waited(metrics.Canceled)
			return ctx.Err()
		}
	}
	defer func() { <-h.ReadSlots }()
	return fn()
}
