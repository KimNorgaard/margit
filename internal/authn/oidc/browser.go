package oidc

import (
	"context"
	"crypto/subtle"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"time"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// loginCookie has the __Host- prefix, so a sibling subdomain can't set it.
const loginCookie = "__Host-margit-login"

const (
	// loginLifetime matches token.LoginLifetime, which OpenLogin enforces.
	loginLifetime       = 10 * time.Minute
	loginSchema         = 1
	approvalLoginSchema = 2
	mergeLoginSchema    = 3
)

var page = template.Must(template.New("page").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>margit login</title></head><body>
{{if .Token}}<p>Your margit token, valid for 8 hours. It is shown once.</p>
<pre>{{.Token}}</pre>
<p>Use it as the password for git over HTTPS.</p>
{{else if .Purpose}}<p>The sign-in for the {{.Purpose}} failed. Open the link to the {{.Purpose}} again.</p>
{{else}}<p>The login failed. Start again at <a href="/-/auth/login">/-/auth/login</a>.</p>
{{end}}</body></html>
`))

func (h *handler) oauth2() *oauth2.Config {
	return &oauth2.Config{
		ClientID:     h.WebClientID,
		ClientSecret: h.ClientSecret,
		Endpoint:     h.Provider.Endpoint(),
		RedirectURL:  h.PublicURL + "/-/auth/callback",
		Scopes:       h.Scopes,
	}
}

// login starts a browser login that ends in an access token.
func (h *handler) login(w http.ResponseWriter, r *http.Request) {
	if err := h.Provider.closed; err != nil {
		h.refusePage(w, r, http.StatusInternalServerError, err)
		return
	}
	if err := h.start(w, r, &margitv1.LoginState{SchemaVersion: loginSchema}, h.SealLogin); err != nil {
		h.Log.ErrorContext(r.Context(), "seal login state", "error", err)
		h.page(w, http.StatusInternalServerError, "")
	}
}

// Approval names the pull request version that a person signs in to approve.
type Approval struct {
	Org, Repo string
	// RepoID, PullRequestID and VersionID are ULIDs.
	RepoID, PullRequestID, VersionID string
}

// StartApproval starts a sign-in that can end only in the approval of a, and
// redirects to the IdP. It looks nothing up, because nobody has signed in yet.
// On an error, which can be that of cfg.SealApprovalLogin for a malformed name
// or ID, it has written nothing. See docs/adr/0091-browser-approval.md.
func StartApproval(cfg HandlerConfig, w http.ResponseWriter, r *http.Request, a Approval) error {
	if err := cfg.Provider.closed; err != nil {
		return err
	}
	h := &handler{HandlerConfig: cfg}
	return h.start(w, r, &margitv1.LoginState{
		SchemaVersion: approvalLoginSchema,
		Org:           a.Org,
		Repo:          a.Repo,
		RepoId:        a.RepoID,
		PullRequestId: a.PullRequestID,
		VersionId:     a.VersionID,
	}, cfg.SealApprovalLogin)
}

// StartMerge starts a sign-in for the merge that mt asks for, and redirects to the
// IdP. The caller has opened mt with token.OpenMergeTicket, so its MAC and deadline
// are checked. The login state holds its values without that MAC, because it has its
// own. Nothing is looked up, because nobody has signed in yet. On an error, which can
// be that of cfg.SealMergeLogin, it has written nothing. The callback completes this
// sign-in only with HandlerConfig.Merges. See docs/adr/0092-browser-merge.md.
func StartMerge(cfg HandlerConfig, w http.ResponseWriter, r *http.Request, mt *margitv1.MergeTicket) error {
	if err := cfg.Provider.closed; err != nil {
		return err
	}
	h := &handler{HandlerConfig: cfg}
	return h.start(w, r, &margitv1.LoginState{SchemaVersion: mergeLoginSchema, MergeTicket: mt}, cfg.SealMergeLogin)
}

// start starts the authorization code flow with PKCE. The state, nonce and
// verifier live in ls, which becomes a MACed cookie, so any pod can serve the
// callback. It writes nothing if seal fails.
func (h *handler) start(w http.ResponseWriter, r *http.Request, ls *margitv1.LoginState, seal func(*margitv1.LoginState) (string, error)) error {
	state, nonce, verifier := oauth2.GenerateVerifier(), oauth2.GenerateVerifier(), oauth2.GenerateVerifier()
	ls.State, ls.Nonce, ls.CodeVerifier = state, nonce, verifier
	ls.ExpiresAt = timestamppb.New(h.Now().Add(loginLifetime))
	v, err := seal(ls)
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	setLoginCookie(w, v, int(loginLifetime.Seconds()))
	opts := []oauth2.AuthCodeOption{oauth2.S256ChallengeOption(verifier), gooidc.Nonce(nonce)}
	if ls.GetSchemaVersion() == sshLoginSchema {
		opts = append(opts, oauth2.SetAuthURLParam("max_age", "0"))
	}
	u := h.oauth2().AuthCodeURL(state, opts...)
	http.Redirect(w, r, u, http.StatusFound)
	return nil
}

func setLoginCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: loginCookie, Value: value, Path: "/", MaxAge: maxAge,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
}

// callback ends the browser flow. An ordinary login shows the token once, and a
// sign-in for an approval, merge or SSH login keys gets only its confirmation.
func (h *handler) callback(w http.ResponseWriter, r *http.Request) {
	arrival := h.Now()
	c, err := r.Cookie(loginCookie)
	if err != nil {
		h.page(w, http.StatusBadRequest, "")
		return
	}
	ls, purpose, err := h.openLogin(c.Value)
	if err != nil {
		h.Log.InfoContext(r.Context(), "browser login refused", "reason", err)
		h.page(w, http.StatusBadRequest, "")
		return
	}

	h = &handler{HandlerConfig: h.HandlerConfig, purpose: purpose}

	// A mismatch leaves the cookie, so a stray request can't cancel a login.
	// url.ParseQuery keeps the valid pairs of a malformed query.
	q, queryErr := url.ParseQuery(r.URL.RawQuery)
	if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(ls.GetState())) != 1 {
		h.page(w, http.StatusBadRequest, "")
		return
	}
	setLoginCookie(w, "", -1)
	if queryErr != nil || q.Has("error") || q.Get("code") == "" {
		h.page(w, http.StatusBadRequest, "")
		return
	}
	// A login begun on another pod still consumes its matching cookie.
	if err := h.Provider.closed; err != nil {
		h.refusePage(w, r, http.StatusInternalServerError, err)
		return
	}
	// Without a policy, confirm would pass every sign-in.
	if purpose != "" && h.Provider.cfg.Accounts == nil {
		h.refusePage(w, r, http.StatusInternalServerError, errors.New("oidc: a sign-in for a confirmation needs accounts"))
		return
	}

	// Admission may create an account. A pod without the login's epoch
	// must stop before exchanging the code, even if another pod began it.
	if purpose == purposeSSH && h.SSH.Epoch() != ls.GetSshEpoch() {
		h.refusePage(w, r, http.StatusBadRequest, errors.New("oidc: SSH login epoch unavailable or changed"))
		return
	}

	ctx := context.WithValue(r.Context(), oauth2.HTTPClient, h.Provider.cfg.HTTPClient)
	t, err := h.oauth2().Exchange(ctx, q.Get("code"), oauth2.VerifierOption(ls.GetCodeVerifier()))
	if err != nil {
		h.refusePage(w, r, http.StatusBadRequest, exchangeError(err))
		return
	}
	raw, ok := t.Extra("id_token").(string)
	if !ok {
		h.refusePage(w, r, http.StatusBadRequest, errors.New("oidc: no id_token in the token response"))
		return
	}
	h.finishLogin(w, r, ls, raw, arrival)
}

// finishLogin checks every claim for this purpose before admission, which
// can create an account even if the login later fails.
func (h *handler) finishLogin(w http.ResponseWriter, r *http.Request, ls *margitv1.LoginState, raw string, arrival time.Time) {
	id, err := h.Provider.Verify(r.Context(), raw, h.WebClientID, ls.GetNonce())
	if err != nil {
		h.refusePage(w, r, loginStatus(err), err)
		return
	}
	var at time.Time
	if h.purpose == purposeSSH {
		at, err = signedInAt(id.authTime, ls.GetExpiresAt().AsTime().Add(-loginLifetime), arrival)
		if err != nil {
			h.refusePage(w, r, http.StatusBadRequest, err)
			return
		}
	}
	if err := h.Provider.admit(r.Context(), id.Login); err != nil {
		h.refusePage(w, r, loginStatus(err), err)
		return
	}
	switch h.purpose {
	case purposeSSH:
		// A slow exchange must not move the credential past a revocation cutoff.
		h.sshLogin(w, r, id.Login, &margitv1.SSHLoginConfirmation{
			SchemaVersion: 1, Epoch: ls.GetSshEpoch(), Subject: id.Claims.Subject,
			TokenId: ulid.New(arrival), SignedInAt: timestamppb.New(at), Scopes: id.Claims.Scopes,
		})
		return
	case purposeApproval:
		h.approve(w, r, ls, id)
		return
	case purposeMerge:
		h.merge(w, r, ls.GetMergeTicket(), id)
		return
	}
	tok, tokenID, err := h.Issue(r.Context(), id.Claims)
	if err != nil {
		h.refusePage(w, r, loginStatus(err), err)
		return
	}
	if err := h.Provider.confirm(r.Context(), id.Login, tokenID); err != nil {
		h.refusePage(w, r, loginStatus(err), err)
		return
	}
	h.Log.InfoContext(r.Context(), "issued token", "subject", id.Claims.Subject, "email", id.Email, "token_id", tokenID)
	h.page(w, http.StatusOK, tok)
}

// exchangeError returns a fixed reason for a failed code exchange. An oauth2
// error can hold the token endpoint's response, so err is not wrapped.
func exchangeError(err error) error {
	// http.Client drops ErrUnavailable when its Timeout ends the wait for headers.
	if errors.Is(err, ErrUnavailable) || errors.Is(err, context.DeadlineExceeded) {
		return ErrUnavailable
	}
	return errors.New("oidc: code exchange failed")
}

// refusePage logs why a login failed and shows the error page. Only a
// revocations, JWKS, audit or account policy error, or a closed Provider, gives 500.
func (h *handler) refusePage(w http.ResponseWriter, r *http.Request, status int, err error) {
	h.Log.InfoContext(r.Context(), "browser login refused", "reason", err)
	h.page(w, status, "")
}

// page writes a callback reply. No page shows text from the IdP.
func (h *handler) page(w http.ResponseWriter, status int, tok string) {
	hd := w.Header()
	hd.Set("Content-Type", "text/html; charset=utf-8")
	hd.Set("Cache-Control", "no-store")
	hd.Set("Referrer-Policy", "no-referrer")
	hd.Set("X-Content-Type-Options", "nosniff")
	hd.Set("X-Frame-Options", "DENY")
	hd.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
	w.WriteHeader(status)
	_ = page.Execute(w, struct {
		Token   string
		Purpose purpose
	}{tok, h.purpose})
}
