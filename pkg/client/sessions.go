package client

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// Sessions can only call the forge's endpoints under /-/sessions. Its
// credential must never be attached to a repository request.
type Sessions struct {
	api *Client

	// memberships is the hint of the last successful Token call.
	memberships atomic.Bool
}

// NewSessions binds the forge credential to one HTTPS storage origin.
// An invalid origin or empty credential disables all calls.
func NewSessions(baseURL, secret string, hc *http.Client) *Sessions {
	u, err := url.Parse(baseURL)
	// url.Parse drops an empty fragment, so the raw string is checked for #. It
	// would hide the route and send the credentials to another path.
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.TrimSuffix(u.Path, "/") != "" || u.RawQuery != "" || u.ForceQuery || strings.Contains(baseURL, "#") || secret == "" {
		return &Sessions{}
	}
	c := New(baseURL, func(context.Context) (string, error) { return secret, nil }, hc)
	c.hc.Jar = nil
	return &Sessions{api: c}
}

// WithToken returns a copy for a single page request. Never fall back to
// anonymous access when the caller expects an authenticated client.
func (c *Client) WithToken(tok string) *Client {
	copyClient := *c
	copyClient.token = func(context.Context) (string, error) {
		if tok == "" {
			return "", errSession
		}
		return tok, nil
	}
	return &copyClient
}

const (
	createPath        = "/-/sessions"
	writeAccessPath   = "/-/sessions/write-access"
	sessionActivePath = "/-/sessions/active-accounts"
	idField           = "id"
	digestField       = "digest"

	// refusedMessage is what storage answers a refused person with. A wrong
	// forge secret is a 403 too, with another message (Spec 13 section 14).
	refusedMessage = "sign-in refused"

	// noRepositoryMessage is the message of the 404 for a missing repository. A
	// pod without the route that was called is a 404 too, with another message
	// (Spec 13 section 14.1).
	noRepositoryMessage = "repository not found"
)

// ErrSignInRefused reports a verified login that storage's account checks
// refused. Create and CreateWithWrite wrap it together with an *Error.
var ErrSignInRefused = errors.New("client: sign-in refused")

// ErrWriteDenied reports that storage denied a valid session write access to
// the repository. WriteAccess and Sessions.ActiveAccounts wrap it together with
// an *Error.
var ErrWriteDenied = errors.New("client: write access denied")

// ErrWriteAccessUnavailable reports a 404 from the write access route that
// doesn't say the repository is missing, as from a storage server older than
// the route. It comes without an *Error, so that no caller takes the 404 for a
// missing repository.
var ErrWriteAccessUnavailable = errors.New("client: storage doesn't serve the session write access route")

// ErrActiveAccountsUnavailable is ErrWriteAccessUnavailable for the active
// accounts route of the sessions.
var ErrActiveAccountsUnavailable = errors.New("client: storage doesn't serve the session active accounts route")

var (
	errSession  = errors.New("client: session request failed")
	ulidForm    = regexp.MustCompile("^[0-7][0-9A-HJKMNP-TV-Z]{25}$")
	accessToken = regexp.MustCompile("^mgt_[A-Za-z0-9_-]+$")
)

// Create exchanges a verified login for a session, binding it to the digest
// of the secret held by the browser. It returns ErrSignInRefused if storage
// refuses the person, and not if it refuses the forge's own secret.
func (s *Sessions) Create(ctx context.Context, idToken, nonce, digest string) (string, time.Time, error) {
	return s.start(ctx, map[string]any{"id_token": idToken, "nonce": nonce, digestField: digest})
}

// CreateWithWrite is Create for a session that WriteAccess can confirm write
// access for. Its tokens stay read-only. A storage server that doesn't know
// the write field refuses the request with 400.
func (s *Sessions) CreateWithWrite(ctx context.Context, idToken, nonce, digest string) (string, time.Time, error) {
	return s.start(ctx, map[string]any{"id_token": idToken, "nonce": nonce, digestField: digest, "write": true})
}

func (s *Sessions) start(ctx context.Context, in map[string]any) (string, time.Time, error) {
	var result struct {
		ID      string    `json:"id"`
		Expires time.Time `json:"expires_at"`
	}
	if _, err := s.post(ctx, createPath, in, &result); err != nil {
		return "", time.Time{}, err
	}
	if !ulidForm.MatchString(result.ID) || result.Expires.IsZero() {
		return "", time.Time{}, errSession
	}
	return result.ID, result.Expires, nil
}

// Token obtains a read token for this request only. A success also updates
// MembershipsAdvertised.
func (s *Sessions) Token(ctx context.Context, id, digest string) (string, error) {
	var result struct {
		Token string `json:"token"`
	}
	header, err := s.post(ctx, "/-/sessions/token", map[string]any{idField: id, digestField: digest}, &result)
	if err != nil {
		return "", err
	}
	if !validToken(result.Token) {
		return "", errSession
	}
	s.memberships.Store(slices.Equal(header.Values("Margit-Memberships"), []string{"1"}))
	return result.Token, nil
}

// MembershipsAdvertised reports whether the last successful Token call, for any
// session, found that storage serves Client.Memberships. It is false before the
// first one. It only helps to show or hide links and says nothing about what a
// person may read.
func (s *Sessions) MembershipsAdvertised() bool { return s.memberships.Load() }

// WriteAccess returns the ID of the repository org/repo if the session's person
// may write to it now. It returns ErrWriteDenied if storage denies the person,
// and ErrWriteAccessUnavailable if storage doesn't serve the route. A 404 *Error
// means that the repository doesn't exist. A 403 *Error without ErrWriteDenied
// is a fault of the forge, such as a wrong secret.
func (s *Sessions) WriteAccess(ctx context.Context, id, digest, org, repo string) (string, error) {
	var result struct {
		RepositoryID string `json:"repository_id"`
	}
	in := map[string]any{idField: id, digestField: digest, "org": org, "repo": repo}
	if _, err := s.post(ctx, writeAccessPath, in, &result); err != nil {
		return "", err
	}
	if !ulidForm.MatchString(result.RepositoryID) {
		return "", errSession
	}
	return result.RepositoryID, nil
}

// SessionActiveQuery is what Sessions.ActiveAccounts asks. It holds secrets, so
// never log it.
type SessionActiveQuery struct {
	// ID and Digest are those of the session.
	ID, Digest string

	Org, Repo string

	// Credential is the forge's reviewer secret, 32 bytes in unpadded URL-safe
	// base64.
	Credential string

	// AccountIDs are up to 100 distinct account IDs. Without any, storage checks
	// only the write access.
	AccountIDs []string
}

// ActiveAccounts makes the check of WriteAccess, and returns those of
// q.AccountIDs that are active accounts and the ID of the repository that was
// checked.
//
// It returns ErrWriteDenied if storage denies the person, and
// ErrActiveAccountsUnavailable if storage doesn't serve the route. A 404 *Error
// means that the repository doesn't exist. Any other 403 *Error is a fault of
// the forge, with the Code CodeInvalidReviewerClient if storage refused
// q.Credential.
func (s *Sessions) ActiveAccounts(ctx context.Context, q SessionActiveQuery) (*storageapiv1.ActiveAccounts, error) {
	if s.api == nil || !validReviewerSecret(q.Credential) {
		return nil, errSession
	}
	ids := q.AccountIDs
	if ids == nil {
		ids = []string{}
	}
	one := *s.api
	one.reviewerClient = q.Credential
	in := map[string]any{idField: q.ID, digestField: q.Digest, "org": q.Org, "repo": q.Repo, "account_ids": ids}
	var out storageapiv1.ActiveAccounts
	if _, err := (&Sessions{api: &one}).post(ctx, sessionActivePath, in, &out); err != nil {
		return nil, err
	}
	if !validActiveAccounts(&out, ids) {
		return nil, errSession
	}
	return &out, nil
}

// SessionRegistration is the browser session that a registration is sent for. It
// holds secrets, so never log it.
type SessionRegistration struct {
	// ID and Digest are those of the session.
	ID, Digest string

	Org, Repo string

	// Credential is the forge's own, as for Client.GetRegistration.
	Credential string
}

// RegisterPullRequest is Client.RegisterPullRequest for a person who has a browser
// session and no token that can write. The opener and author in want are the
// account and subject of the session's person, and storage refuses a session of
// another account.
//
// The outcomes are the same, so check an error for ErrOutcomeUnknown first. It
// covers an ended session, a person without write access (CodeWriteDenied) and a
// storage server without the route too, because an earlier request can have
// registered the version. The same person can send the request again with another
// session. To look the registration up, use Client.GetRegistration with a token
// from Token.
func (s *Sessions) RegisterPullRequest(ctx context.Context, by SessionRegistration, want storageapiv1.Registration) error {
	in, err := openingRequest(&want)
	if err != nil {
		return err
	}
	one, err := s.forRegistration(ctx, by)
	if err != nil {
		return err
	}
	return one.sendRegistration(ctx, "/-/sessions/register-pull-request", &want, struct {
		registrationSession
		storageapiv1.RegisterPullRequestRequest
	}{by.fields(&want), in}, registrationRefusals)
}

// RegisterVersion is Client.RegisterVersion in the way that RegisterPullRequest is
// Client.RegisterPullRequest.
func (s *Sessions) RegisterVersion(ctx context.Context, by SessionRegistration, want storageapiv1.Registration) error {
	in, err := versionRequest(&want)
	if err != nil {
		return err
	}
	one, err := s.forRegistration(ctx, by)
	if err != nil {
		return err
	}
	return one.sendRegistration(ctx, "/-/sessions/register-version", &want, struct {
		registrationSession
		PullRequestID string `json:"pull_request_id"`
		storageapiv1.RegisterVersionRequest
	}{by.fields(&want), want.PullRequestId, in}, versionRefusals)
}

// registrationSession holds the fields that only the session routes have.
type registrationSession struct {
	ID        string `json:"id"`
	Digest    string `json:"digest"`
	Org       string `json:"org"`
	Repo      string `json:"repo"`
	AccountID string `json:"account_id"`
}

func (r SessionRegistration) fields(want *storageapiv1.Registration) registrationSession {
	return registrationSession{r.ID, r.Digest, r.Org, r.Repo, want.AuthorAccountId}
}

// forRegistration returns a client that sends both secrets of the forge. It refuses
// what storage would refuse for its form, because that answer would leave the
// registration pending.
func (s *Sessions) forRegistration(ctx context.Context, by SessionRegistration) (*Client, error) {
	if s.api == nil {
		return nil, fmt.Errorf("%w: the server must be https://host[:port]", ErrRegistrationRequest)
	}
	if err := checkForgeClient(by.Credential); err != nil {
		return nil, err
	}
	if _, err := registrationPath(by.Org, by.Repo, ""); err != nil {
		return nil, err
	}
	secret, err := s.api.readToken(ctx, ErrRegistrationRequest)
	if err != nil {
		return nil, err
	}

	// The digest and the secret for the session routes have the form of the
	// reviewer secret.
	if !ulidForm.MatchString(by.ID) || !validReviewerSecret(by.Digest) || !validReviewerSecret(secret) {
		return nil, fmt.Errorf("%w: malformed session or session secret", ErrRegistrationRequest)
	}
	return s.api.withForgeClient(by.Credential, secret), nil
}

// End returns nil only after storage confirms logout.
func (s *Sessions) End(ctx context.Context, id, digest string) error {
	_, err := s.post(ctx, "/-/sessions/end", map[string]any{idField: id, digestField: digest}, nil)
	return err
}

// post decodes the body of a successful answer into out and returns its headers.
func (s *Sessions) post(ctx context.Context, path string, in map[string]any, out any) (http.Header, error) {
	if s.api == nil {
		return nil, errSession
	}
	resp, err := s.api.send(ctx, http.MethodPost, path, "application/json", in)
	if err != nil {
		// Discard response text, which could echo credentials.
		var e *Error
		if errors.As(err, &e) {
			safe := &Error{StatusCode: e.StatusCode, Message: http.StatusText(e.StatusCode)}
			switch {
			case path == createPath && e.StatusCode == http.StatusForbidden && e.Message == refusedMessage:
				return nil, fmt.Errorf("%w: %w", ErrSignInRefused, safe)
			case (path == writeAccessPath || path == sessionActivePath) && e.StatusCode == http.StatusForbidden && e.Code == CodeWriteDenied:
				return nil, fmt.Errorf("%w: %w", ErrWriteDenied, safe)
			case path == sessionActivePath && e.StatusCode == http.StatusForbidden && e.Code == CodeInvalidReviewerClient:
				safe.Code = CodeInvalidReviewerClient
			case path == writeAccessPath && e.StatusCode == http.StatusNotFound && e.Message != noRepositoryMessage:
				return nil, ErrWriteAccessUnavailable
			case path == sessionActivePath && e.StatusCode == http.StatusNotFound && e.Message != noRepositoryMessage:
				return nil, ErrActiveAccountsUnavailable
			}
			return nil, safe
		}
		return nil, errSession
	}
	defer func() { _ = resp.Body.Close() }()
	if out == nil && resp.StatusCode == http.StatusNoContent {
		return resp.Header, nil
	}
	if out == nil || resp.StatusCode != http.StatusOK {
		return nil, errSession
	}
	const limit = 8192
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(data) > limit || json.Unmarshal(data, out, json.RejectUnknownMembers(true)) != nil {
		return nil, errSession
	}
	return resp.Header, nil
}
