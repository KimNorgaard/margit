package oidc

import (
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"mime"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/ulid"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	// sessionsPath is the create route, and the parent of the others.
	sessionsPath = "/-/sessions"

	// secretLen is the size of the forge's client secret and of a SHA-256
	// digest.
	secretLen = 32

	// reviewerClientHeader carries the forge's reviewer secret.
	reviewerClientHeader = "Margit-Reviewer-Client"

	// maxAccountIDs bounds the account IDs in one request.
	maxAccountIDs = 100
)

var (
	// ErrWriteDenied means a valid session has no human account or may not write
	// to the repository.
	ErrWriteDenied = errors.New("oidc: write denied")

	// ErrNoRepository means that a session may write to a repository that
	// doesn't exist.
	ErrNoRepository = errors.New("oidc: no such repository")
)

// SessionsConfig configures the browser session endpoints. An error from
// Create, Exchange, End, WriteAccess, ActiveAccounts or Register that wraps ErrInvalid
// refuses the request, and any other error means the outcome is unknown, except
// those that WriteAccess names, which ActiveAccounts and Register return too.
type SessionsConfig struct {
	Provider *Provider
	// ClientID is the forge's OIDC client, the only audience accepted here.
	ClientID string
	// Secrets are the forge's client secrets, from ParseSessionSecret. There
	// are two while the secret rotates.
	Secrets [][]byte
	// ReviewerSecrets are the forge's reviewer secrets, which the active accounts
	// route needs besides one of Secrets. Without any, it refuses every request.
	ReviewerSecrets [][]byte
	// Create starts a session bound to the digest of its secret. It gets the
	// scopes of the scope map and must reduce them to read. With write, it
	// records which of them could write.
	Create func(ctx context.Context, subject string, scopes []string, write bool, digest []byte) (id string, expires time.Time, err error)
	// Exchange returns an access token for a live session.
	Exchange func(ctx context.Context, id string, digest []byte) (tok string, err error)
	// End ends a session. An absent or ended one is no error.
	End func(ctx context.Context, id string, digest []byte) error
	// WriteAccess returns the ID of the repository org/repo if a live session may
	// write to it. The names are valid. It refuses with ErrWriteDenied or
	// ErrNoRepository.
	WriteAccess func(ctx context.Context, id string, digest []byte, org, repo string) (repoID string, err error)
	// ActiveAccounts makes every check of WriteAccess, with the same errors, and
	// then returns those of accountIDs that are active accounts. The IDs are valid
	// and distinct, and at most 100.
	ActiveAccounts func(ctx context.Context, id string, digest []byte, org, repo string, accountIDs []string) (repoID string, active []string, err error)
	// Register makes every check of WriteAccess in each attempt, and refuses with
	// ErrWriteDenied if the session's account isn't req.AccountID. It also checks
	// the forge client credential in r. It writes the answer itself, unless it
	// returns an error.
	Register func(w http.ResponseWriter, r *http.Request, req SessionRegistration) error
	Log      *slog.Logger
}

// SessionRegistration is a request to register a pull request with its first
// version, or a later version. Its names, IDs and digest are valid, its marker
// isn't empty, and nothing has checked its refs and commits.
type SessionRegistration struct {
	ID        string // of the session
	Digest    []byte
	Org, Repo string

	// AccountID is the account that the forge recorded as the opener or author.
	AccountID string

	// Later says that this is a later version, which has no refs in Values.
	Later  bool
	Values storageapiv1.RegisterPullRequestRequest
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
	case sessionsPath + "/write-access":
		route, r.Pattern = s.writeAccess, sessionsPath+"/write-access"
	case sessionsPath + "/active-accounts":
		route, r.Pattern = s.activeAccounts, sessionsPath+"/active-accounts"
	case sessionsPath + "/register-pull-request":
		route, r.Pattern = s.registerWith(parseRegisterPullRequest), sessionsPath+"/register-pull-request"
	case sessionsPath + "/register-version":
		route, r.Pattern = s.registerWith(parseRegisterVersion), sessionsPath+"/register-version"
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
// Authorization header.
func (s *sessions) authenticated(r *http.Request) bool {
	h := r.Header.Values("Authorization")
	if len(h) != 1 {
		return false
	}
	scheme, cred, _ := strings.Cut(h[0], " ")
	return strings.EqualFold(scheme, "Bearer") && accepted(cred, s.Secrets)
}

// accepted reports whether cred encodes one of secrets. It compares against
// every secret in constant time.
func accepted(cred string, secrets [][]byte) bool {
	got, ok := decode32(cred)
	if !ok {
		return false
	}
	match := 0
	for _, want := range secrets {
		match |= subtle.ConstantTimeCompare(got, want)
	}
	return match == 1
}

func (s *sessions) create(w http.ResponseWriter, r *http.Request) {
	b, err := readRequest(w, r)
	if err != nil {
		s.malformed(w, r, err)
		return
	}
	req, err := parseCreate(b)
	if err != nil {
		s.malformed(w, r, err)
		return
	}
	id, err := s.Provider.signIn(r.Context(), req.idToken, s.ClientID, req.nonce)
	if err != nil {
		// Verifier errors can quote claims from the token.
		if errors.Is(err, ErrInvalid) {
			err = ErrInvalid
		}
		s.fail(w, r, "invalid ID token", err)
		return
	}
	session, expires, err := s.Create(r.Context(), id.Claims.Subject, id.Claims.Scopes, req.write, req.digest)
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

type createRequest struct {
	idToken, nonce string
	digest         []byte
	write          bool
}

// parseCreate parses the body of the create route.
func parseCreate(b []byte) (createRequest, error) {
	var req struct {
		IDToken string `json:"id_token"`
		Nonce   string `json:"nonce"`
		Digest  string `json:"digest"`

		// A bool would take null for false.
		Write jsontext.Value `json:"write"`
	}
	if err := decodeRequest(b, &req); err != nil {
		return createRequest{}, err
	}
	digest, ok := decode32(req.Digest)

	// Verify skips the nonce check when it gets no nonce.
	if !ok || req.IDToken == "" || req.Nonce == "" {
		return createRequest{}, errors.New("missing ID token or nonce, or invalid digest")
	}
	write := string(req.Write)
	if write != "" && write != "true" && write != "false" {
		return createRequest{}, errors.New("write isn't true or false")
	}
	return createRequest{req.IDToken, req.Nonce, digest, write == "true"}, nil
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

// writeAccess answers which repository a name leads to, for a session that may
// write to it. See docs/adr/0090-browser-review-actions.md.
func (s *sessions) writeAccess(w http.ResponseWriter, r *http.Request) {
	b, err := readRequest(w, r)
	if err != nil {
		s.malformed(w, r, err)
		return
	}
	req, err := parseWriteAccess(b)
	if err != nil {
		s.malformed(w, r, err)
		return
	}
	repoID, err := s.WriteAccess(r.Context(), req.id, req.digest, req.org, req.repo)
	if err != nil {
		s.fail(w, r, "invalid session", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"repository_id": repoID})
}

// activeAccounts answers which of the given accounts are active, for a session
// that may write to the repository. It checks the reviewer secret before it
// reads the query or the body. See docs/adr/0095-browser-reviewer-assignment.md.
func (s *sessions) activeAccounts(w http.ResponseWriter, r *http.Request) {
	if h := r.Header.Values(reviewerClientHeader); len(h) != 1 || !accepted(h[0], s.ReviewerSecrets) {
		s.refuseCode(w, r, "invalid_reviewer_client", "invalid client credentials", errors.New("reviewer secret"))
		return
	}
	b, err := readRequest(w, r)
	if err != nil {
		s.malformed(w, r, err)
		return
	}
	req, err := parseActiveAccounts(b)
	if err != nil {
		s.malformed(w, r, err)
		return
	}
	repoID, active, err := s.ActiveAccounts(r.Context(), req.id, req.digest, req.org, req.repo, slices.Clone(req.accountIDs))
	if err != nil {
		s.fail(w, r, "invalid session", err)
		return
	}
	ids := slices.DeleteFunc(req.accountIDs, func(id string) bool { return !slices.Contains(active, id) })
	writeJSON(w, http.StatusOK, map[string]any{"repository_id": repoID, "account_ids": ids})
}

type activeAccountsRequest struct {
	writeAccessRequest
	accountIDs []string
}

// parseActiveAccounts parses the body of the active accounts route.
func parseActiveAccounts(b []byte) (activeAccountsRequest, error) {
	var req struct {
		ID         string   `json:"id"`
		Digest     string   `json:"digest"`
		Org        string   `json:"org"`
		Repo       string   `json:"repo"`
		AccountIDs []string `json:"account_ids"`
	}
	if err := decodeRequest(b, &req); err != nil {
		return activeAccountsRequest{}, err
	}
	access, err := checkWriteAccess(req.ID, req.Digest, req.Org, req.Repo)
	if err != nil {
		return activeAccountsRequest{}, err
	}

	// A nil list means that the member is missing or null.
	if req.AccountIDs == nil || len(req.AccountIDs) > maxAccountIDs {
		return activeAccountsRequest{}, errors.New("account_ids isn't a list of 0 to 100 account IDs")
	}
	for i, id := range req.AccountIDs {
		if !ulid.Valid(id) || slices.Contains(req.AccountIDs[:i], id) {
			return activeAccountsRequest{}, errors.New("invalid or repeated account ID")
		}
	}
	return activeAccountsRequest{access, req.AccountIDs}, nil
}

// registerWith returns the route that registers what parse reads from the body. See
// docs/adr/0090-browser-review-actions.md.
func (s *sessions) registerWith(parse func([]byte) (SessionRegistration, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, err := readRequest(w, r)
		if err != nil {
			s.malformed(w, r, err)
			return
		}
		req, err := parse(b)
		if err != nil {
			s.malformed(w, r, err)
			return
		}
		if err := s.Register(w, r, req); err != nil {
			s.fail(w, r, "invalid session", err)
		}
	}
}

// registrationSession holds the members of a registration that only the session
// routes have.
type registrationSession struct {
	ID        string `json:"id"`
	Digest    string `json:"digest"`
	Org       string `json:"org"`
	Repo      string `json:"repo"`
	AccountID string `json:"account_id"`
}

// parseRegisterPullRequest parses the body of the route that registers a pull
// request with its first version.
func parseRegisterPullRequest(b []byte) (SessionRegistration, error) {
	var req struct {
		registrationSession
		storageapiv1.RegisterPullRequestRequest
	}
	if err := decodeRequest(b, &req); err != nil {
		return SessionRegistration{}, err
	}
	return checkRegistration(req.registrationSession, req.RegisterPullRequestRequest)
}

// parseRegisterVersion parses the body of the route that registers a later version.
func parseRegisterVersion(b []byte) (SessionRegistration, error) {
	var req struct {
		registrationSession
		PullRequestID string `json:"pull_request_id"`
		storageapiv1.RegisterVersionRequest
	}
	if err := decodeRequest(b, &req); err != nil {
		return SessionRegistration{}, err
	}
	reg, err := checkRegistration(req.registrationSession, storageapiv1.RegisterPullRequestRequest{
		RepositoryId: req.RepositoryId, Marker: req.Marker, PullRequestId: req.PullRequestID, VersionId: req.VersionId,
		SourceOid: req.SourceOid, TargetOid: req.TargetOid, MergeBase: req.MergeBase,
	})
	reg.Later = err == nil
	return reg, err
}

func checkRegistration(s registrationSession, v storageapiv1.RegisterPullRequestRequest) (SessionRegistration, error) {
	access, err := checkWriteAccess(s.ID, s.Digest, s.Org, s.Repo)
	if err != nil {
		return SessionRegistration{}, err
	}
	for _, id := range []string{s.AccountID, v.RepositoryId, v.PullRequestId, v.VersionId} {
		if !ulid.Valid(id) {
			return SessionRegistration{}, errors.New("invalid account, repository, pull request or version ID")
		}
	}
	if v.Marker == "" {
		return SessionRegistration{}, errors.New("missing marker")
	}
	return SessionRegistration{ID: access.id, Digest: access.digest, Org: access.org, Repo: access.repo, AccountID: s.AccountID, Values: v}, nil
}

type writeAccessRequest struct {
	id        string
	digest    []byte
	org, repo string
}

// parseWriteAccess parses the body of the write access route.
func parseWriteAccess(b []byte) (writeAccessRequest, error) {
	var req struct {
		ID     string `json:"id"`
		Digest string `json:"digest"`
		Org    string `json:"org"`
		Repo   string `json:"repo"`
	}
	if err := decodeRequest(b, &req); err != nil {
		return writeAccessRequest{}, err
	}
	return checkWriteAccess(req.ID, req.Digest, req.Org, req.Repo)
}

// checkWriteAccess checks the members that name a session and a repository.
func checkWriteAccess(id, digest, org, repo string) (writeAccessRequest, error) {
	d, ok := decode32(digest)
	if !ok || !ulid.Valid(id) || names.CheckOrg(org) != nil || names.CheckRepo(repo) != nil {
		return writeAccessRequest{}, errors.New("invalid session ID, digest or repository name")
	}
	return writeAccessRequest{id, d, org, repo}, nil
}

// readSession reads the body of the token and end routes. It answers the
// request and returns false when the body is malformed.
func (s *sessions) readSession(w http.ResponseWriter, r *http.Request) (id string, digest []byte, ok bool) {
	var req struct {
		ID     string `json:"id"`
		Digest string `json:"digest"`
	}
	b, err := readRequest(w, r)
	if err == nil {
		err = decodeRequest(b, &req)
	}
	if err != nil {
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

// readRequest returns the body. It refuses a query string, another content type
// and a body readBody refuses.
func readRequest(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if r.URL.RawQuery != "" {
		return nil, errors.New("query string")
	}
	if ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || ct != "application/json" {
		return nil, errors.New("content type isn't application/json")
	}
	return readBody(w, r)
}

// decodeRequest decodes the JSON body b into v. It refuses unknown and repeated
// members. Its errors never hold text from the body, which carries credentials.
func decodeRequest(b []byte, v any) error {
	if err := json.Unmarshal(b, v, json.RejectUnknownMembers(true)); err != nil {
		return errors.New("malformed JSON body")
	}
	return nil
}

func (s *sessions) malformed(w http.ResponseWriter, r *http.Request, reason error) {
	s.refuse(w, r, http.StatusBadRequest, "malformed request", reason)
}

// fail answers 403 when the account policy refused the login or the session may
// not write, 404 for ErrNoRepository, and 401 with msg when err wraps
// ErrInvalid. Any other error is no decision about the session, so it gets 503
// and the forge keeps its cookie.
func (s *sessions) fail(w http.ResponseWriter, r *http.Request, msg string, err error) {
	if errors.Is(err, ErrRefused) {
		// pkg/client tells this 403 from that of a wrong secret by the message.
		s.refuse(w, r, http.StatusForbidden, "sign-in refused", err)
		return
	}
	if errors.Is(err, ErrWriteDenied) {
		s.refuseCode(w, r, "write_denied", "write denied", err)
		return
	}
	if errors.Is(err, ErrNoRepository) {
		// The message tells this 404 from that of a pod without the route.
		s.refuse(w, r, http.StatusNotFound, "repository not found", err)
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
	s.logRefusal(r, status, reason)
	s.error(w, r, status, msg)
}

// refuseCode is refuse with 403 and a code, which tells it from the 403 of a
// wrong session secret.
func (s *sessions) refuseCode(w http.ResponseWriter, r *http.Request, code, msg string, reason error) {
	s.logRefusal(r, http.StatusForbidden, reason)
	writeJSON(w, http.StatusForbidden, map[string]string{"code": code, "message": msg, "request_id": requestid.FromContext(r.Context())})
}

func (s *sessions) logRefusal(r *http.Request, status int, reason error) {
	s.Log.InfoContext(r.Context(), "browser session request refused", "route", cmp.Or(r.Pattern, unmatched), "status", status, "reason", reason)
}

// error answers with the error body of the Storage API, which pkg/client
// decodes.
func (s *sessions) error(w http.ResponseWriter, r *http.Request, status int, msg string) {
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Bearer realm="margit"`)
	}
	writeJSON(w, status, map[string]string{"message": msg, "request_id": requestid.FromContext(r.Context())})
}
