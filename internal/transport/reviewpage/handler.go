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
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/usecases/register"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// confirmationCookie is the cookie that the callback in internal/authn/oidc sets.
const confirmationCookie = "__Host-margit-review"

// readWait bounds each wait for a read slot. A variable, so tests can lower it.
var readWait = 30 * time.Second

// errBusy means that no read slot came free in time.
var errBusy = errors.New("reviewpage: no free read slot")

// Config configures the routes. Every field is required.
type Config struct {
	// Start is oidc.StartApproval with the pod's OIDC configuration. It redirects to
	// the IdP, or returns an error and has written nothing. The names and IDs in v are
	// well formed, and nobody has looked them up.
	Start func(w http.ResponseWriter, r *http.Request, v decide.BrowserVersion) error

	// Open is token.OpenConfirmation with the pod's token keys and clock.
	Open func(cookie string) (*margitv1.ReviewConfirmation, error)

	// Access and Decider share one Guard and one WAL. NewHandler replaces Decider.Slot.
	Access  decide.BrowserAccess
	Decider decide.Decider

	// ReadSlots bounds the git processes of the page. It is the channel that fetches
	// and the Storage API use.
	ReadSlots chan struct{}

	// ForgeURL is the forge's origin without a trailing slash.
	ForgeURL string
	Log      *slog.Logger
}

type handler struct {
	Config
	refusals *authn.RefusalLog
}

// NewHandler serves the routes under /-/review/. They read no credential but the
// confirmation cookie, and ignore the Authorization header. POST answers 405 and
// approves nothing, because no code checks the submitted form yet. NewHandler panics if
// c.ReadSlots has no capacity, because no page could be shown.
func NewHandler(c Config) http.Handler {
	if cap(c.ReadSlots) < 1 {
		panic("reviewpage: ReadSlots without capacity")
	}
	h := &handler{Config: c, refusals: authn.NewRefusalLog(c.Log, time.Now)}
	h.Decider.Slot = h.slot
	mux := http.NewServeMux()
	mux.HandleFunc("GET /-/review/approve", h.approve)
	mux.HandleFunc("GET /-/review/confirm", h.confirm)
	mux.HandleFunc("POST /-/review/confirm", h.disabled)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Cache-Control", "no-store")
		hd.Set("Referrer-Policy", "no-referrer")
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("X-Frame-Options", "DENY")
		hd.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")

		// No route reads a body. Without this, net/http would wait for the rest of one
		// with no deadline.
		if r.ContentLength != 0 {
			if err := http.NewResponseController(w).SetReadDeadline(time.Now()); err != nil {
				h.Log.ErrorContext(r.Context(), "review page: set read deadline", "error", err)
			}
		}
		mux.ServeHTTP(w, r)
	})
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
		"repository_id": &v.RepositoryID, "pull_request_id": &v.PullRequestID, "version_id": &v.VersionID,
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

// confirm shows the version that the confirmation cookie names, and nothing in the
// request can select another one.
func (h *handler) confirm(w http.ResponseWriter, r *http.Request) {
	cookies := r.CookiesNamed(confirmationCookie)
	if r.URL.RawQuery != "" || r.URL.ForceQuery || len(cookies) != 1 {
		h.signInAgain(w)
		return
	}
	rc, err := h.Open(cookies[0].Value)
	if err != nil {
		h.refusals.Unauthenticated(r.Context(), r.Pattern, err)
		h.signInAgain(w)
		return
	}
	p := authn.Principal{Subject: rc.GetSubject(), TokenID: rc.GetTokenId(), Scopes: []string{rc.GetScope()}}
	data, err := h.Decider.ApprovalPage(r.Context(), h.Access, p, decide.BrowserVersion{
		Org: rc.GetOrg(), Repo: rc.GetRepo(),
		RepositoryID: rc.GetRepoId(), PullRequestID: rc.GetPullRequestId(), VersionID: rc.GetVersionId(),
	}, rc.GetLatestWithdrawalSeq())
	if err == nil {
		err = Write(w, h.ForgeURL, rc, data)
	}
	if err != nil {
		h.refuse(w, r, p, rc.GetRepoId(), err)
	}
}

// disabled answers a submitted form without looking at it.
func (h *handler) disabled(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Allow", "GET, HEAD")
	h.page(w, http.StatusMethodNotAllowed, "This page can't record approvals yet, and nothing was approved. Approve the version through the Storage API.")
}

// refuse answers a confirmation that verified but gives no page. The statuses are those
// of the callback and of the Storage API's approval route. No answer names the person or
// holds text from err.
func (h *handler) refuse(w http.ResponseWriter, r *http.Request, p authn.Principal, repoID string, err error) {
	ctx := r.Context()
	switch {
	case errors.Is(err, decide.ErrNoAccess):
		h.refusals.Denied(ctx, r.Pattern, "", p)
		h.page(w, http.StatusNotFound, "There is no such repository, or you have no access to it.")

	// It wraps authn.ErrUnauthenticated, so it comes first.
	case errors.Is(err, decide.ErrAccountRefused):
		h.refusals.Unauthenticated(ctx, r.Pattern, err)
		h.page(w, http.StatusForbidden, "Your account can't approve with this sign-in.")
	case errors.Is(err, decide.ErrNoAccount), errors.Is(err, decide.ErrOtherCaller):
		h.refusals.Denied(ctx, r.Pattern, "", p)
		h.page(w, http.StatusForbidden, "Your account can't approve with this sign-in.")
	case errors.Is(err, authn.ErrUnauthenticated):
		h.refusals.Unauthenticated(ctx, r.Pattern, err)
		h.signInAgain(w)
	case errors.Is(err, register.ErrNotRegistered):
		h.page(w, http.StatusNotFound, "This version of the pull request isn't registered for review.")
	case errors.Is(err, wal.ErrReviewUnavailable):
		h.Log.WarnContext(ctx, "review page: review unavailable", "route", r.Pattern, "repo", repoID, "error", err)
		h.page(w, http.StatusConflict, "Review isn't available in this repository.")
	case errors.Is(err, errBusy):
		h.Log.WarnContext(ctx, "review page: refused, no free read slot", "route", r.Pattern, "repo", repoID)
		w.Header().Set("Connection", "close")
		w.Header().Set("Retry-After", "10")
		h.page(w, http.StatusTooManyRequests, "The server is busy. Reload this page in a moment.")
	case errors.Is(err, context.DeadlineExceeded), ctx.Err() != nil:
		h.Log.WarnContext(ctx, "review page: timed out or interrupted", "route", r.Pattern, "repo", repoID, "error", err)
		h.page(w, http.StatusServiceUnavailable, "The version took too long to read. Reload this page.")
	default:
		h.Log.ErrorContext(ctx, "review page failed", "route", r.Pattern, "repo", repoID, "error", err)
		h.page(w, http.StatusInternalServerError, "The page can't be shown. Try again later.")
	}
}

func (h *handler) signInAgain(w http.ResponseWriter) {
	h.page(w, http.StatusBadRequest, "There is no valid sign-in for an approval. Open the link on the pull request again.")
}

var messagePage = template.Must(template.New("message").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>Approve a pull request version - margit</title></head><body>
<p>{{.}}</p>
</body></html>
`))

// page answers with msg. NewHandler has set the security headers.
func (h *handler) page(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = messagePage.Execute(w, msg)
}

// slot runs fn while it holds a read slot, and returns errBusy if none came free within
// readWait or before ctx's deadline. The caller holds the repository's cache lock.
func (h *handler) slot(ctx context.Context, fn func() error) error {
	select {
	case h.ReadSlots <- struct{}{}:
	default:
		timer := time.NewTimer(readWait)
		defer timer.Stop()
		select {
		case h.ReadSlots <- struct{}{}:
		case <-timer.C:
			return errBusy
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("%w: %w", errBusy, ctx.Err())
			}
			return ctx.Err()
		}
	}
	defer func() { <-h.ReadSlots }()
	return fn()
}
