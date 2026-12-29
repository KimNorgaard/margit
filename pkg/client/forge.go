package client

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"
)

var (
	// ErrForgeRequest reports an origin, token, consent value, idempotency key,
	// ID, handle, comment or list limit that NewForge or a method of Forge refuses before sending.
	ErrForgeRequest = errors.New("client: invalid forge request")

	// ErrConsentStale reports that the forge refused a consent value, because it was
	// made for another person or repository or before the forge's key was replaced. It
	// comes together with an *Error.
	ErrConsentStale = errors.New("client: consent value is stale")

	errForgeFailed   = errors.New("client: forge request failed")
	errForgeResponse = errors.New("client: malformed forge response")
)

const (
	// The messages with which the forge refuses a change (Spec 14 section 6.11). The first
	// two come with a 409, and the last one with a 422 for a POST.
	staleMessage     = "consent value is stale"
	reusedMessage    = "the Idempotency-Key was used for another request"
	noProfileMessage = "only a person with a profile can be listed"

	// maxIdempotencyKey is the most characters that a key has (Spec 14 section 5).
	maxIdempotencyKey = 255
)

// Consent and write intent values have the same form (Spec 14 sections 6.11 and 5.1).
var forgeMACForm = regexp.MustCompile(`^[A-Za-z0-9_-]{64}$`)

// Forge reads pull requests, gets checked intents, adds comments and manages reviewer
// listings and assignments on one margit forge (Spec 14). It can't call storage, and
// Client can't call these routes, so the token of one never reaches the other
// (docs/adr/0124-cli-forge-destination.md).
type Forge struct{ api *Client }

// NewForge returns a client for the forge at baseURL, which must be https://host[:port],
// also for a loopback address. token is opaque and goes to that origin unchanged. It is
// refused only if a Bearer header can't carry it.
//
// hc is as for New, with the same rules for its transport. The Forge sends no cookies and
// follows no redirect.
func NewForge(baseURL, token string, hc *http.Client) (*Forge, error) {
	c := New(baseURL, func(context.Context) (string, error) { return token, nil }, hc)
	if !c.httpsOrigin() {
		return nil, fmt.Errorf("%w: the forge must be https://host[:port]", ErrForgeRequest)
	}
	if !visibleASCII(token) {
		return nil, fmt.Errorf("%w: missing or malformed access token", ErrForgeRequest)
	}
	c.hc.Jar = nil
	c.hc.Transport = singleSend{c.hc.Transport}
	return &Forge{api: c}, nil
}

// CheckedWriteIntent gets the forge's intent for the human account and repository IDs
// from storage (VerifiedCaller and GetRepo). The caller gets it before confirmation.
// On an ordinary retry, discard the new value and keep the saved intent (ADR 0127).
// Only reconfirmation under ADR 0099 can replace a stale intent. Never retry a
// description edit after a stale intent.
func (f *Forge) CheckedWriteIntent(ctx context.Context, org, repo, accountID, repositoryID string) (string, error) {
	path, err := forgePathFor(org, repo, "/write-intent/checked")
	if err != nil {
		return "", err
	}
	if !ulidForm.MatchString(accountID) || !ulidForm.MatchString(repositoryID) {
		return "", fmt.Errorf("%w: invalid account or repository ID", ErrForgeRequest)
	}
	one := *f.api
	one.expectedAccountID, one.expectedRepositoryID = accountID, repositoryID
	resp, err := one.roundTrip(ctx, http.MethodGet, path, "application/json", nil)
	if err != nil {
		return "", noAnswer(ctx, errForgeFailed, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		// Even a well-formed request ID could echo one of the expected IDs.
		return "", statusError(resp.StatusCode, nil)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, errorBodyLimit+1))
	if err != nil {
		return "", fmt.Errorf("%w: incomplete response", noAnswer(ctx, errForgeFailed, err))
	}
	return parseCheckedIntent(b)
}

func parseCheckedIntent(b []byte) (string, error) {
	var out struct {
		Intent string `json:"checked_intent"`
	}
	// Reject an ambiguous reply with both a checked and an unchecked intent.
	if len(b) > errorBodyLimit || json.Unmarshal(b, &out, json.RejectUnknownMembers(true)) != nil || !forgeMACForm.MatchString(out.Intent) {
		return "", errForgeResponse
	}
	return out.Intent, nil
}

// ReviewerChange is one confirmed decision of a person to be listed as a reviewer or to
// withdraw. After ErrOutcomeUnknown, the caller sends the same values again.
type ReviewerChange struct {
	// Consent is the value from ReviewerConsent. The caller gets it before it asks the
	// person, and never replaces it for a decision that the person already made
	// (docs/adr/0097-reviewer-consent-after-restore.md).
	Consent string

	// IdempotencyKey is 1 to 255 visible ASCII characters, and new for each decision.
	IdempotencyKey string
}

// ReviewerConsent returns the consent value for the caller in the repository. It changes
// nothing, and the answer doesn't say whether the caller is listed.
func (f *Forge) ReviewerConsent(ctx context.Context, org, repo string) (string, error) {
	path, err := forgePathFor(org, repo, "/reviewers/self")
	if err != nil {
		return "", err
	}
	resp, err := f.api.roundTrip(ctx, http.MethodGet, path, "application/json", nil)
	if err != nil {
		return "", noAnswer(ctx, errForgeFailed, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, errorBodyLimit+1))
	if err != nil {
		return "", fmt.Errorf("%w: %w", noAnswer(ctx, errForgeFailed, err), statusError(resp.StatusCode, nil))
	}
	if resp.StatusCode != http.StatusOK {
		return "", f.responseError(ctx, resp.StatusCode, b)
	}
	var out struct {
		Consent string `json:"consent"`
	}
	if len(b) > errorBodyLimit || json.Unmarshal(b, &out) != nil || !forgeMACForm.MatchString(out.Consent) {
		return "", errForgeResponse
	}
	return out.Consent, nil
}

// AddReviewerSelf lists the caller as a reviewer in the repository, or renews the listing,
// and returns when the listing ends. For a repeated request, that is the end that the first
// one set, and the person can have withdrawn since.
//
// Check an error for ErrOutcomeUnknown first. The change may then have taken effect or may
// still do so. That covers a lost reply and every answer but the forge's own refusals, also a
// 401, a 503, and a 409 or a 422 with a message that the client doesn't know (Spec 14
// section 6.11).
//
// Without ErrOutcomeUnknown, this request changed nothing. That says nothing about an
// earlier request with the same key, which may have taken effect, also when this one gets
// ErrConsentStale. Only the caller knows whether it sent one. An *Error has the forge's
// message, and any other error means that nothing was sent.
//
// The client sends the request once and sets no deadline of its own.
func (f *Forge) AddReviewerSelf(ctx context.Context, org, repo string, change ReviewerChange) (time.Time, error) {
	b, err := f.changeReviewer(ctx, http.MethodPost, org, repo, change)
	if err != nil {
		return time.Time{}, err
	}
	var out struct {
		ExpiresAt time.Time `json:"expires_at"`
	}
	if len(b) > errorBodyLimit || json.Unmarshal(b, &out) != nil || out.ExpiresAt.IsZero() {
		return time.Time{}, fmt.Errorf("%w: %w", ErrOutcomeUnknown, errForgeResponse)
	}
	return out.ExpiresAt, nil
}

// RemoveReviewerSelf withdraws the caller's listing in the repository, and succeeds if
// there is none. After a repeated request, the person can still be listed, because they can
// have listed themselves again since the first one. The errors are as for AddReviewerSelf.
func (f *Forge) RemoveReviewerSelf(ctx context.Context, org, repo string, change ReviewerChange) error {
	_, err := f.changeReviewer(ctx, http.MethodDelete, org, repo, change)
	return err
}

// changeReviewer sends change once and returns the body of a success, which is 200 for a
// POST and 204 for a DELETE.
func (f *Forge) changeReviewer(ctx context.Context, method, org, repo string, change ReviewerChange) ([]byte, error) {
	path, err := forgePathFor(org, repo, "/reviewers/self")
	if err != nil {
		return nil, err
	}
	if !forgeMACForm.MatchString(change.Consent) || !visibleASCII(change.IdempotencyKey) || len(change.IdempotencyKey) > maxIdempotencyKey {
		return nil, fmt.Errorf("%w: malformed consent value or idempotency key", ErrForgeRequest)
	}
	one := *f.api
	one.reviewerChange = &change

	// The forge needs no body. http.Transport sends a request without one again if it has
	// an Idempotency-Key, and singleSend prevents that only for a request with a body. A
	// hidden second send could report a refusal after the first one took effect.
	resp, err := one.roundTrip(ctx, method, path, "application/json", struct{}{})
	if err != nil {
		return nil, noAnswer(ctx, ErrOutcomeUnknown, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, errorBodyLimit+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", noAnswer(ctx, ErrOutcomeUnknown, err), statusError(resp.StatusCode, nil))
	}
	if method == http.MethodPost && resp.StatusCode == http.StatusOK || method == http.MethodDelete && resp.StatusCode == http.StatusNoContent {
		return b, nil
	}
	e := f.responseError(ctx, resp.StatusCode, b)
	switch {
	case !isRefusal(method, e):
		return nil, fmt.Errorf("%w: %w", ErrOutcomeUnknown, e)
	case e.Message == staleMessage:
		return nil, fmt.Errorf("%w: %w", ErrConsentStale, e)
	}
	return nil, e
}

// isRefusal reports whether e is an answer with which the forge refuses a change. The
// status alone doesn't show that, because a proxy can answer after it passed the request on.
func isRefusal(method string, e *Error) bool {
	switch e.Message {
	case staleMessage, reusedMessage:
		return e.StatusCode == http.StatusConflict
	case noProfileMessage:
		return e.StatusCode == http.StatusUnprocessableEntity && method == http.MethodPost
	}
	return false
}

// responseError returns the *Error for the answer b. A body that isn't an error body of the
// forge leaves the status text as Message. So does a message with the token, or with a
// control character, because the CLI strips those and could put a split token together.
func (f *Forge) responseError(ctx context.Context, status int, b []byte) *Error {
	e := statusError(status, nil)
	var body struct {
		Message string `json:"message"`
	}
	tok, err := f.api.token(ctx)
	if err != nil || len(b) > errorBodyLimit || json.Unmarshal(b, &body) != nil || body.Message == "" ||
		strings.ContainsFunc(body.Message, unicode.IsControl) || strings.Contains(body.Message, tok) {
		return e
	}
	e.Message = body.Message
	return e
}

// forgePathFor refuses a name that storage never accepts, because the forge's 404 for it
// would leave the outcome of a change unknown. No other name needs escaping.
func forgePathFor(org, repo, suffix string) (string, error) {
	if _, err := registrationPath(org, repo, ""); err != nil {
		return "", err
	}
	return "/-/forge/v1/repos/" + org + "/" + repo + suffix, nil
}

// visibleASCII reports whether s is one or more visible ASCII characters, which a header
// carries unchanged.
func visibleASCII(s string) bool {
	return s != "" && !strings.ContainsFunc(s, func(r rune) bool { return r < '!' || r > '~' })
}
