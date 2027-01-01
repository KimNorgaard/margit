package oidc

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"time"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// TokenLifetime is how long a human's margit token lives.
const TokenLifetime = 8 * time.Hour

// readIdle bounds the time the exchange body may make no progress. A
// variable, so tests can lower it.
var readIdle = 60 * time.Second

const (
	grantTokenExchange = "urn:ietf:params:oauth:grant-type:token-exchange" // #nosec G101 -- A public grant type name from RFC 8693.
	typeIDToken        = "urn:ietf:params:oauth:token-type:id_token"       // #nosec G101 -- A public token type name from RFC 8693.
	typeAccessToken    = "urn:ietf:params:oauth:token-type:access_token"   // #nosec G101 -- A public token type name from RFC 8693.

	// maxForm caps a request body. The exchange takes bodies from
	// unauthenticated clients.
	maxForm = 16 << 10

	invalidRequest = "invalid_request"
	invalidGrant   = "invalid_grant"
	accessDenied   = "access_denied"

	// unmatched is logged for a request that matches no route, in place of its
	// path, which the client chooses.
	unmatched = "unmatched"
)

// Issuer signs a margit token for c, valid for TokenLifetime, and returns
// it and its ID. An error that wraps ErrInvalid refuses the login, and any
// other error fails it with a server error.
type Issuer func(ctx context.Context, c Claims) (tok, id string, err error)

// HandlerConfig configures the OIDC endpoints.
type HandlerConfig struct {
	Provider *Provider
	// WebClientID and ClientSecret are the confidential client of the
	// browser flow, and CLIClientID the public client of the device flow.
	WebClientID  string
	ClientSecret string
	CLIClientID  string
	// Scopes are requested from the IdP.
	Scopes []string
	// PublicURL is margit's external https URL with no trailing slash.
	PublicURL string
	Issue     Issuer
	// SealLogin and OpenLogin MAC the browser login state and check it.
	SealLogin func(*margitv1.LoginState) (string, error)
	OpenLogin func(string) (*margitv1.LoginState, error)
	// SealApprovalLogin MACs the state of a sign-in for an approval. Only
	// StartApproval calls it.
	SealApprovalLogin func(*margitv1.LoginState) (string, error)
	// SealMergeLogin MACs the state of a sign-in for a merge. Only StartMerge calls
	// it, and serve sets it only with -browser-merge.
	SealMergeLogin func(*margitv1.LoginState) (string, error)
	// Approvals lets the callback complete a sign-in for an approval, which also
	// needs Config.Accounts. If it is nil, the callback refuses every one.
	Approvals *ApprovalConfig
	// Merges is Approvals for a sign-in for a merge. A nil value disables it.
	Merges *MergeConfig
	// SSH enables sign-in to manage SSH login keys.
	SSH *SSHConfig
	Now func() time.Time
	Log *slog.Logger
}

type handler struct {
	HandlerConfig
	// purpose is set while the callback serves a sign-in for a confirmation.
	// The error page then has no link to the login that shows an access token.
	purpose purpose
}

// NewHandler serves the OIDC endpoints under /-/auth/. They ignore the
// Authorization header.
func NewHandler(cfg HandlerConfig) http.Handler {
	h := &handler{HandlerConfig: cfg}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /-/auth/config", h.config)
	mux.HandleFunc("POST /-/auth/token", h.exchange)
	mux.HandleFunc("GET /-/auth/login", h.login)
	mux.HandleFunc("GET /-/auth/callback", h.callback)
	return closeUnread(cfg.Log, mux)
}

// closeUnread stops net/http from waiting for a body that next left unread.
// net/http would read the rest, with no deadline, to reuse the connection,
// and a client that stopped sending would hold it. With the deadline passed,
// the read fails and the connection closes, unless the rest of the body had
// already arrived.
func closeUnread(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength == 0 {
			next.ServeHTTP(w, r)
			return
		}
		body := &eofBody{ReadCloser: r.Body}
		r.Body = body
		next.ServeHTTP(w, r)
		if body.eof {
			return
		}
		if err := http.NewResponseController(w).SetReadDeadline(time.Now()); err != nil {
			log.ErrorContext(r.Context(), "set read deadline", "route", cmp.Or(r.Pattern, unmatched), "error", err)
		}
	})
}

// eofBody records whether the request body was read to its end.
type eofBody struct {
	io.ReadCloser
	eof bool
}

func (b *eofBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		b.eof = true
	}
	return n, err
}

// idleReader fails a read when no body bytes arrive for readIdle.
type idleReader struct {
	r  io.Reader
	rc *http.ResponseController
}

func (i *idleReader) Read(p []byte) (int, error) {
	if err := i.rc.SetReadDeadline(time.Now().Add(readIdle)); err != nil {
		return 0, err
	}
	return i.r.Read(p)
}

// config tells the CLI which issuer and client to run the device flow with.
func (h *handler) config(w http.ResponseWriter, _ *http.Request) {
	// The CLI contacts the issuer before storage can refuse the exchange.
	if h.Provider.closed != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"issuer": h.Provider.cfg.Issuer, "client_id": h.CLIClientID, "scopes": h.Scopes})
}

// exchange is the RFC 8693 token exchange of an ID token for a margit token.
func (h *handler) exchange(w http.ResponseWriter, r *http.Request) {
	form, err := readForm(w, r)
	if err != nil {
		h.refuse(w, r, http.StatusBadRequest, invalidRequest, err)
		return
	}
	switch grant := form.Get("grant_type"); {
	case grant == "":
		h.refuse(w, r, http.StatusBadRequest, invalidRequest, errors.New("no grant_type"))
		return
	case grant != grantTokenExchange:
		h.refuse(w, r, http.StatusBadRequest, "unsupported_grant_type", errors.New("grant_type isn't token exchange"))
		return
	}
	for name := range form {
		if name != "grant_type" && name != "subject_token" && name != "subject_token_type" {
			h.refuse(w, r, http.StatusBadRequest, invalidRequest, errors.New("unknown parameter"))
			return
		}
	}
	if form.Get("subject_token") == "" || form.Get("subject_token_type") != typeIDToken {
		h.refuse(w, r, http.StatusBadRequest, invalidRequest, errors.New("no ID token as subject_token"))
		return
	}

	id, err := h.Provider.signIn(r.Context(), form.Get("subject_token"), h.CLIClientID, "")
	if err != nil {
		h.refuseLogin(w, r, err)
		return
	}
	tok, tokenID, err := h.Issue(r.Context(), id.Claims)
	if err != nil {
		h.refuseLogin(w, r, err)
		return
	}
	if err := h.Provider.confirm(r.Context(), id.Login, tokenID); err != nil {
		h.refuseLogin(w, r, err)
		return
	}
	h.Log.InfoContext(r.Context(), "issued token", "subject", id.Claims.Subject, "email", id.Email, "token_id", tokenID)
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":      tok,
		"issued_token_type": typeAccessToken,
		"token_type":        "Bearer",
		"expires_in":        int(TokenLifetime.Seconds()),
	})
}

// readForm reads the urlencoded body, at most maxForm bytes. It refuses a
// query string, another content type, a body over the limit or stalled for
// readIdle, or a repeated parameter. Its errors never hold a parameter value, which may be a token.
func readForm(w http.ResponseWriter, r *http.Request) (url.Values, error) {
	if r.URL.RawQuery != "" {
		return nil, errors.New("query string")
	}
	if ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || ct != "application/x-www-form-urlencoded" {
		return nil, errors.New("content type isn't application/x-www-form-urlencoded")
	}
	b, err := readBody(w, r)
	if err != nil {
		return nil, err
	}
	form, err := url.ParseQuery(string(b))
	if err != nil {
		return nil, errors.New("malformed body")
	}
	for _, v := range form {
		if len(v) != 1 {
			return nil, errors.New("repeated parameter")
		}
	}
	return form, nil
}

// readBody reads at most maxForm bytes, and fails when the body is longer or
// stalls for readIdle.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	rc := http.NewResponseController(w)
	b, err := io.ReadAll(http.MaxBytesReader(w, io.NopCloser(&idleReader{r.Body, rc}), maxForm))
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}

	// A deadline left set would cancel the request when net/http's background
	// read hits it while the request still runs.
	if err := rc.SetReadDeadline(time.Time{}); err != nil {
		return nil, fmt.Errorf("clear read deadline: %w", err)
	}
	return b, nil
}

// refuseLogin answers a failed verification, account check or issuance.
func (h *handler) refuseLogin(w http.ResponseWriter, r *http.Request, err error) {
	status, code := loginStatus(err), "server_error"
	switch status {
	case http.StatusForbidden:
		code = accessDenied
	case http.StatusBadRequest:
		code = invalidGrant
	}
	h.refuse(w, r, status, code, err)
}

// refuse answers with an OAuth error and no detail. The reason goes to the
// log.
func (h *handler) refuse(w http.ResponseWriter, r *http.Request, status int, code string, reason error) {
	h.Log.InfoContext(r.Context(), "token exchange refused", "error", code, "reason", reason)
	writeJSON(w, status, map[string]string{"error": code})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
