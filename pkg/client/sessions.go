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

// Sessions can only call the three forge endpoints. Its credential must
// never be attached to a repository request.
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
	createPath  = "/-/sessions"
	digestField = "digest"

	// refusedMessage is what storage answers a refused person with. A wrong
	// forge secret is a 403 too, with another message (Spec 13 section 14).
	refusedMessage = "sign-in refused"
)

// ErrSignInRefused reports a verified login that storage's account checks
// refused. Create wraps it together with an *Error.
var ErrSignInRefused = errors.New("client: sign-in refused")

var (
	errSession   = errors.New("client: session request failed")
	ulidForm     = regexp.MustCompile("^[0-7][0-9A-HJKMNP-TV-Z]{25}$")
	sessionToken = regexp.MustCompile("^mgt_[A-Za-z0-9_-]+$")
)

// Create exchanges a verified login for a session, binding it to the digest
// of the secret held by the browser. It returns ErrSignInRefused if storage
// refuses the person, and not if it refuses the forge's own secret.
func (s *Sessions) Create(ctx context.Context, idToken, nonce, digest string) (string, time.Time, error) {
	var result struct {
		ID      string    `json:"id"`
		Expires time.Time `json:"expires_at"`
	}
	in := map[string]string{"id_token": idToken, "nonce": nonce, digestField: digest}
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
	if err := s.post(ctx, "/-/sessions/token", map[string]string{"id": id, digestField: digest}, &result); err != nil {
		return "", err
	}
	if len(result.Token) > 4096 || !sessionToken.MatchString(result.Token) {
		return "", errSession
	}
	return result.Token, nil
}

// End returns nil only after storage confirms logout.
func (s *Sessions) End(ctx context.Context, id, digest string) error {
	return s.post(ctx, "/-/sessions/end", map[string]string{"id": id, digestField: digest}, nil)
}

func (s *Sessions) post(ctx context.Context, path string, in map[string]string, out any) error {
	if s.api == nil {
		return errSession
	}
	resp, err := s.api.send(ctx, http.MethodPost, path, "application/json", in)
	if err != nil {
		// Discard response text, which could echo credentials.
		var e *Error
		if errors.As(err, &e) {
			safe := &Error{StatusCode: e.StatusCode, Message: http.StatusText(e.StatusCode)}
			if path == createPath && e.StatusCode == http.StatusForbidden && e.Message == refusedMessage {
				return fmt.Errorf("%w: %w", ErrSignInRefused, safe)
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
