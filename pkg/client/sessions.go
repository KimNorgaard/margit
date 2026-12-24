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
	"strings"
	"time"
)

// Sessions can only call the forge's endpoints under /-/sessions. Its
// credential must never be attached to a repository request.
type Sessions struct{ api *Client }

// NewSessions binds the forge credential to one HTTPS storage origin.
// An invalid origin or empty credential disables all calls.
func NewSessions(baseURL, secret string, hc *http.Client) *Sessions {
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.TrimSuffix(u.Path, "/") != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || secret == "" {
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
	createPath      = "/-/sessions"
	writeAccessPath = "/-/sessions/write-access"
	idField         = "id"
	digestField     = "digest"

	// refusedMessage is what storage answers a refused person with. A wrong
	// forge secret is a 403 too, with another message (Spec 13 section 14).
	refusedMessage = "sign-in refused"

	// writeDeniedCode is the code of the 403 for a person without write access.
	// A wrong forge secret is a 403 without it (ADR 0090).
	writeDeniedCode = "write_denied"

	// noRepositoryMessage is the message of the 404 for a missing repository. A
	// pod without the write access route is a 404 too, with another message
	// (Spec 13 section 14.1).
	noRepositoryMessage = "repository not found"
)

// ErrSignInRefused reports a verified login that storage's account checks
// refused. Create and CreateWithWrite wrap it together with an *Error.
var ErrSignInRefused = errors.New("client: sign-in refused")

// ErrWriteDenied reports that storage denied a valid session write access to
// the repository. WriteAccess wraps it together with an *Error.
var ErrWriteDenied = errors.New("client: write access denied")

// ErrWriteAccessUnavailable reports a 404 from the write access route that
// doesn't say the repository is missing, as from a storage server older than
// the route. It comes without an *Error, so that no caller takes the 404 for a
// missing repository.
var ErrWriteAccessUnavailable = errors.New("client: storage doesn't serve the session write access route")

var (
	errSession   = errors.New("client: session request failed")
	ulidForm     = regexp.MustCompile("^[0-7][0-9A-HJKMNP-TV-Z]{25}$")
	sessionToken = regexp.MustCompile("^mgt_[A-Za-z0-9_-]+$")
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
	if err := s.post(ctx, createPath, in, &result); err != nil {
		return "", time.Time{}, err
	}
	if !ulidForm.MatchString(result.ID) || result.Expires.IsZero() {
		return "", time.Time{}, errSession
	}
	return result.ID, result.Expires, nil
}

// Token obtains a read token for this request only.
func (s *Sessions) Token(ctx context.Context, id, digest string) (string, error) {
	var result struct {
		Token string `json:"token"`
	}
	if err := s.post(ctx, "/-/sessions/token", map[string]any{idField: id, digestField: digest}, &result); err != nil {
		return "", err
	}
	if len(result.Token) > 4096 || !sessionToken.MatchString(result.Token) {
		return "", errSession
	}
	return result.Token, nil
}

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
	if err := s.post(ctx, writeAccessPath, in, &result); err != nil {
		return "", err
	}
	if !ulidForm.MatchString(result.RepositoryID) {
		return "", errSession
	}
	return result.RepositoryID, nil
}

// End returns nil only after storage confirms logout.
func (s *Sessions) End(ctx context.Context, id, digest string) error {
	return s.post(ctx, "/-/sessions/end", map[string]any{idField: id, digestField: digest}, nil)
}

func (s *Sessions) post(ctx context.Context, path string, in map[string]any, out any) error {
	if s.api == nil {
		return errSession
	}
	resp, err := s.api.send(ctx, http.MethodPost, path, "application/json", in)
	if err != nil {
		// Discard response text, which could echo credentials.
		var e *Error
		if errors.As(err, &e) {
			safe := &Error{StatusCode: e.StatusCode, Message: http.StatusText(e.StatusCode)}
			switch {
			case path == createPath && e.StatusCode == http.StatusForbidden && e.Message == refusedMessage:
				return fmt.Errorf("%w: %w", ErrSignInRefused, safe)
			case path == writeAccessPath && e.StatusCode == http.StatusForbidden && e.Code == writeDeniedCode:
				return fmt.Errorf("%w: %w", ErrWriteDenied, safe)
			case path == writeAccessPath && e.StatusCode == http.StatusNotFound && e.Message != noRepositoryMessage:
				return ErrWriteAccessUnavailable
			}
			return safe
		}
		return errSession
	}
	defer func() { _ = resp.Body.Close() }()
	if out == nil && resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if out == nil || resp.StatusCode != http.StatusOK {
		return errSession
	}
	const limit = 8192
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(data) > limit || json.Unmarshal(data, out, json.RejectUnknownMembers(true)) != nil {
		return errSession
	}
	return nil
}
