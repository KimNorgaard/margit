// Package sshpage serves storage's SSH login key page. See ADR 0135.
package sshpage

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/origin"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/sshlogin"
	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	loginPath = "/-/ssh/login"
	keysPath  = "/-/ssh/keys"
)

// Config supplies the same login, account and registry checks as the callback.
// Start uses the cached epoch. Open, Seal and Check include expiry.
type Config struct {
	Start func(http.ResponseWriter, *http.Request) error
	Open  func(cookie string) (*margitv1.SSHLoginConfirmation, error)
	Seal  func(cookie, action string, key sshsig.Key, eventID string) (string, error)
	Check func(cookie, action string, key sshsig.Key, eventID, formToken string) error

	// Account returns the active account, or an empty ID for a refusal.
	Account    func(ctx context.Context, subject, tokenID string) (string, error)
	Revoked    func(context.Context, *margitv1.AccessToken) (bool, error)
	Authz      authz.Authorizer
	Writer     *sshlogin.Writer
	Origin     string
	Signatures []string
	Log        *slog.Logger
}

type handler struct {
	Config
	reader *sshlogin.Reader
}

// NewHandler handles only login and keys. No route accepts a bearer token.
func NewHandler(c Config) http.Handler {
	o, err := origin.Parse(c.Origin)
	if err != nil || c.Origin != o.String() {
		panic("sshpage: need canonical storage origin")
	}
	return &handler{c, c.Writer.Reader()}
}

var (
	errDenied = errors.New("sshpage: access denied")
	errForm   = errors.New("sshpage: invalid form")
)

// Only fixed operation names can reach the log, even after the writer
// wraps an access check failure.
type unavailable string

func (u unavailable) Error() string { return string(u) }

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	hd := w.Header()
	hd.Set("Cache-Control", "no-store")
	hd.Set("Referrer-Policy", "no-referrer")
	hd.Set("X-Content-Type-Options", "nosniff")
	hd.Set("X-Frame-Options", "DENY")
	hd.Set("Content-Security-Policy", policy)
	path := r.URL.EscapedPath()
	post := path == keysPath && r.Method == http.MethodPost
	if !post || r.URL.ForceQuery || r.URL.RawQuery != "" {
		skipBody(w, r)
	}
	switch {
	case path != loginPath && path != keysPath:
		http.NotFound(w, r)
	case !post && r.Method != http.MethodGet:
		allow := "GET"
		if path == keysPath {
			allow = "GET, POST"
		}
		hd.Set("Allow", allow)
		http.Error(w, "Method not allowed.", http.StatusMethodNotAllowed)
	case r.URL.ForceQuery || r.URL.RawQuery != "":
		h.refuse(w, r, errForm)
	case path == loginPath:
		if err := h.Start(w, r); err != nil {
			h.refuse(w, r, unavailable("sign-in"))
		}
	default:
		if err := h.keys(w, r); err != nil {
			h.refuse(w, r, err)
		}
	}
}

// A stale form must never turn into a fresh sign-in and a different action.
func (h *handler) keys(w http.ResponseWriter, r *http.Request) error {
	post := r.Method == http.MethodPost
	if post && !sameOrigin(r, h.Origin) {
		skipBody(w, r)
		return errDenied
	}
	cookies := r.CookiesNamed("__Host-margit-ssh")
	if len(cookies) == 0 && !post {
		http.Redirect(w, r, loginPath, http.StatusSeeOther)
		return nil
	}
	if len(cookies) != 1 {
		skipBody(w, r)
		return errForm
	}
	cookie := cookies[0].Value
	c, err := h.Open(cookie)
	if err != nil {
		skipBody(w, r)
		return errForm
	}
	var change submission
	if post {
		change, err = readForm(w, r)
		if err != nil {
			return err
		}
	}
	owner := sshlogin.Owner{
		Actor:   wal.Actor{Subject: c.GetSubject(), AccountID: c.GetAccountId(), TokenID: c.GetTokenId(), RequestID: requestid.FromContext(r.Context())},
		Epoch:   c.GetEpoch(),
		Recheck: func(ctx context.Context) error { return h.checkAccess(ctx, c, cookie) },
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := owner.Recheck(ctx); err != nil {
		return err
	}
	if change.token != "" {
		if err := h.commit(ctx, owner, cookie, c, change); err != nil {
			return err
		}
		http.Redirect(w, r, keysPath, http.StatusSeeOther)
		return nil
	}
	slot := sshlogin.Browser
	if change.action == revoke {
		slot = sshlogin.Revocation
	}
	registry, _, err := h.reader.Read(ctx, slot)
	if err != nil {
		return unavailable("registry read")
	}
	if registry.GetEpoch() != owner.Epoch {
		return errDenied
	}
	page, err := h.prepare(cookie, c, registry, change)
	if err != nil {
		return err
	}
	if err := owner.Recheck(ctx); err != nil {
		return err
	}
	return render(w, http.StatusOK, page)
}

func (h *handler) checkAccess(ctx context.Context, c *margitv1.SSHLoginConfirmation, cookie string) error {
	p := authn.Principal{Subject: c.GetSubject(), TokenID: c.GetTokenId(), Scopes: c.GetScopes()}
	revoked, err := h.Revoked(ctx, &margitv1.AccessToken{Subject: p.Subject, Id: p.TokenID})
	if err != nil {
		return unavailable("revocations")
	}
	if revoked {
		return errDenied
	}
	id, err := h.Account(ctx, p.Subject, p.TokenID)
	if err != nil {
		return unavailable("account")
	}
	if id == "" || id != c.GetAccountId() {
		return errDenied
	}
	allowed, err := h.Authz.Check(ctx, p, id, authz.ManageSSHKeys, authz.Resource{})
	if err != nil {
		return unavailable("authorization")
	}
	epoch := h.reader.Epoch()
	if epoch == "" {
		return unavailable("registry epoch")
	}
	if !allowed || epoch != c.GetEpoch() {
		return errDenied
	}
	if _, err := h.Open(cookie); err != nil {
		return errDenied
	}
	return ctx.Err()
}

// The client needs to know when to inspect the list before trying again.
// Neither the request body nor an underlying error belongs in the response or log.
func (h *handler) refuse(w http.ResponseWriter, r *http.Request, err error) {
	status, msg := http.StatusServiceUnavailable, "SSH login keys are unavailable. Try again later."
	reason := "key change"
	switch {
	case errors.Is(err, sshlogin.ErrUnknownOutcome):
		reason = "unknown outcome"
		msg = "The result is unknown. Check your keys before trying again."
	case errors.Is(err, errForm), errors.Is(err, sshlogin.ErrProof):
		status, msg = http.StatusBadRequest, "The sign-in, form or key proof is invalid. Sign in again and check the values."
	case errors.Is(err, errDenied):
		status, msg = http.StatusForbidden, "This sign-in cannot manage SSH login keys."
		if r.Method == http.MethodGet {
			msg += " If your account was just created, wait 10 seconds and reload this page."
		}
	case errors.Is(err, sshlogin.ErrRefused):
		status, msg = http.StatusConflict, "The key or grant cannot be changed. Check the current list and sign in again."
	default:
		if u, ok := errors.AsType[unavailable](err); ok {
			reason = u.Error()
		}
	}
	if status == http.StatusServiceUnavailable {
		h.Log.WarnContext(r.Context(), "SSH login keys", "reason", reason)
	}
	_ = render(w, status, view{Message: msg})
}
