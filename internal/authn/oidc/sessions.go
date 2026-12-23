package oidc

import (
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/ulid"
)

const (
	// sessionsPath is the create route, and the parent of the other two.
	sessionsPath = "/-/sessions"

	// secretLen is the size of the forge's client secret and of a SHA-256
	// digest.
	secretLen = 32
)

// SessionsConfig configures the browser session endpoints. An error from
// Create, Exchange or End that wraps ErrInvalid refuses the request, and any
// other error means the outcome is unknown.
type SessionsConfig struct {
	Provider *Provider
	// ClientID is the forge's OIDC client, the only audience accepted here.
	ClientID string
	// Secrets are the forge's client secrets, from ParseSessionSecret. There
	// are two while the secret rotates.
	Secrets [][]byte
	// Create starts a session bound to the digest of its secret. It gets the
	// scopes of the scope map and must reduce them to read.
	Create func(ctx context.Context, subject string, scopes []string, digest []byte) (id string, expires time.Time, err error)
	// Exchange returns an access token for a live session.
	Exchange func(ctx context.Context, id string, digest []byte) (tok string, err error)
	// End ends a session. An absent or ended one is no error.
	End func(ctx context.Context, id string, digest []byte) error
	Log *slog.Logger
}

type sessions struct{ SessionsConfig }

// NewSessionsHandler serves the endpoints under /-/sessions for the forge.
// See docs/adr/0075-browser-sessions.md. It matches paths exactly, because a
// ServeMux would redirect an unclean path and invite the client to send its
// credentials again.
func NewSessionsHandler(cfg SessionsConfig) http.Handler {
	s := &sessions{cfg}
	return closeUnread(cfg.Log, http.HandlerFunc(s.serve))
}

// ParseSessionSecret decodes the forge's client secret, 32 random bytes in
// unpadded URL-safe base64. The forge's reviewer secret has the same form. Its
// error doesn't hold the secret.
func ParseSessionSecret(s string) ([]byte, error) {
	b, ok := decode32(s)
	if !ok {
		return nil, errors.New("oidc: the secret must be 32 bytes in unpadded URL-safe base64")
	}
	return b, nil
}

func decode32(s string) ([]byte, bool) {
	if len(s) != base64.RawURLEncoding.EncodedLen(secretLen) {
		return nil, false
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(s)
	return b, err == nil && len(b) == secretLen
}

// serve authenticates the forge before it reads the query or the body, so
// every route is behind the one check. It sets r.Pattern as a ServeMux would,
// for the log.
func (s *sessions) serve(w http.ResponseWriter, r *http.Request) {
	var route func(http.ResponseWriter, *http.Request)
	switch r.URL.Path {
	case sessionsPath:
		route, r.Pattern = s.create, sessionsPath
	case sessionsPath + "/token":
		route, r.Pattern = s.token, sessionsPath+"/token"
	case sessionsPath + "/end":
		route, r.Pattern = s.end, sessionsPath+"/end"
	default:
		s.refuse(w, r, http.StatusNotFound, "not found", errors.New("unknown path"))
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		s.refuse(w, r, http.StatusMethodNotAllowed, "method not allowed", errors.New("method isn't POST"))
		return
	}
	if !s.authenticated(r) {
		s.refuse(w, r, http.StatusForbidden, "invalid client credentials", errors.New("client secret"))
		return
	}
	route(w, r)
}

// authenticated reports whether r carries one of the forge's secrets, in one
// Authorization header. It compares against every secret in constant time.
func (s *sessions) authenticated(r *http.Request) bool {
	h := r.Header.Values("Authorization")
	if len(h) != 1 {
		return false
	}
	scheme, cred, _ := strings.Cut(h[0], " ")
	got, ok := decode32(cred)
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	match := 0
	for _, want := range s.Secrets {
		match |= subtle.ConstantTimeCompare(got, want)
	}
	return match == 1
}

func (s *sessions) create(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDToken string `json:"id_token"`
		Nonce   string `json:"nonce"`
		Digest  string `json:"digest"`
	}
	if err := readRequest(w, r, &req); err != nil {
		s.malformed(w, r, err)
		return
	}
	digest, ok := decode32(req.Digest)

	// Verify skips the nonce check when it gets no nonce.
	if !ok || req.IDToken == "" || req.Nonce == "" {
		s.malformed(w, r, errors.New("missing ID token or nonce, or invalid digest"))
		return
	}
	id, err := s.Provider.signIn(r.Context(), req.IDToken, s.ClientID, req.Nonce)
	if err != nil {
		// Verifier errors can quote claims from the token.
		if errors.Is(err, ErrInvalid) {
			err = ErrInvalid
		}
		s.fail(w, r, "invalid ID token", err)
		return
	}
	session, expires, err := s.Create(r.Context(), id.Claims.Subject, id.Claims.Scopes, digest)
	if err != nil {
		s.fail(w, r, "login refused", err)
		return
	}
	if err := s.Provider.confirm(r.Context(), id.Login, session); err != nil {
		s.fail(w, r, "login refused", err)
		return
	}
	s.Log.InfoContext(r.Context(), "created browser session", "subject", id.Claims.Subject, "session_id", session)
	writeJSON(w, http.StatusOK, map[string]string{"id": session, "expires_at": expires.UTC().Format(time.RFC3339)})
}

func (s *sessions) token(w http.ResponseWriter, r *http.Request) {
	id, digest, ok := s.readSession(w, r)
	if !ok {
		return
	}
	tok, err := s.Exchange(r.Context(), id, digest)
	if err != nil {
		s.fail(w, r, "invalid session", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"token": tok})
}

func (s *sessions) end(w http.ResponseWriter, r *http.Request) {
	id, digest, ok := s.readSession(w, r)
	if !ok {
		return
	}
	if err := s.End(r.Context(), id, digest); err != nil {
		s.fail(w, r, "invalid session", err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

// readSession reads the body of the token and end routes. It answers the
// request and returns false when the body is malformed.
func (s *sessions) readSession(w http.ResponseWriter, r *http.Request) (id string, digest []byte, ok bool) {
	var req struct {
		ID     string `json:"id"`
		Digest string `json:"digest"`
	}
	if err := readRequest(w, r, &req); err != nil {
		s.malformed(w, r, err)
		return "", nil, false
	}
	digest, ok = decode32(req.Digest)
	if !ok || !ulid.Valid(req.ID) {
		s.malformed(w, r, errors.New("invalid session ID or digest"))
		return "", nil, false
	}
	return req.ID, digest, true
}

// readRequest decodes the JSON body into v. It refuses a query string, another
// content type, a body readBody refuses, and unknown or repeated members. Its
// errors never hold text from the body, which carries credentials.
func readRequest(w http.ResponseWriter, r *http.Request, v any) error {
	if r.URL.RawQuery != "" {
		return errors.New("query string")
	}
	if ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || ct != "application/json" {
		return errors.New("content type isn't application/json")
	}
	b, err := readBody(w, r)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v, json.RejectUnknownMembers(true)); err != nil {
		return errors.New("malformed JSON body")
	}
	return nil
}

func (s *sessions) malformed(w http.ResponseWriter, r *http.Request, reason error) {
	s.refuse(w, r, http.StatusBadRequest, "malformed request", reason)
}

// fail answers 403 when the account policy refused the login, and 401 with msg
// when err wraps ErrInvalid. Any other error is no decision about the session,
// so it gets 503 and the forge keeps its cookie.
func (s *sessions) fail(w http.ResponseWriter, r *http.Request, msg string, err error) {
	if errors.Is(err, ErrRefused) {
		// pkg/client tells this 403 from that of a wrong secret by the message.
		s.refuse(w, r, http.StatusForbidden, "sign-in refused", err)
		return
	}
	if errors.Is(err, ErrInvalid) {
		s.refuse(w, r, http.StatusUnauthorized, msg, err)
		return
	}
	s.Log.ErrorContext(r.Context(), "browser session request failed", "route", r.Pattern, "error", err)
	s.error(w, r, http.StatusServiceUnavailable, "temporarily unavailable")
}

// refuse logs the reason and answers without it.
func (s *sessions) refuse(w http.ResponseWriter, r *http.Request, status int, msg string, reason error) {
	s.Log.InfoContext(r.Context(), "browser session request refused", "route", cmp.Or(r.Pattern, unmatched), "status", status, "reason", reason)
	s.error(w, r, status, msg)
}

// error answers with the error body of the Storage API, which pkg/client
// decodes.
func (s *sessions) error(w http.ResponseWriter, r *http.Request, status int, msg string) {
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Bearer realm="margit"`)
	}
	writeJSON(w, status, map[string]string{"message": msg, "request_id": requestid.FromContext(r.Context())})
}
