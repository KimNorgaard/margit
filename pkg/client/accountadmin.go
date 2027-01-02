package client

import (
	"context"
	"crypto/tls"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

var (
	// ErrAccountRequest reports a subject, an event ID or an access token that
	// SuspendAccount or ReactivateAccount refuses before it sends anything, or an
	// account ID that ExplainAccess refuses.
	ErrAccountRequest = errors.New("client: invalid account request")

	// ErrOutcomeUnknown reports a suspension, a reactivation, a registration, a
	// merge, an approval, a check report, a ref policy or a Forge write that may
	// have taken effect or may still do so.
	ErrOutcomeUnknown = errors.New("client: the outcome is unknown, the change may have taken effect or may still do so")
)

// humanSubject is the form of an issuer-qualified subject. The part after the
// colon can hold any character.
var humanSubject = regexp.MustCompile(`(?s)^oidc-[0-9a-f]{32}:.`)

// accountRefusals lists the errors for which storage made no change. A 409
// confirms only the current state. Treat every 500 as unknown because a proxy
// can turn storage's 503 into a 500.
var accountRefusals = []int{
	http.StatusBadRequest,
	http.StatusUnauthorized,
	http.StatusForbidden,
	http.StatusNotFound,
	http.StatusRequestTimeout,
	http.StatusRequestEntityTooLarge,
	http.StatusUnsupportedMediaType,
	http.StatusUnprocessableEntity,
	http.StatusTooManyRequests,
	http.StatusNotImplemented,
}

// maxNotBefore is the last second an account's cutoff can have (Spec 4, section
// 5.9.4).
const maxNotBefore = 1<<35 - 1

// SuspendAccount suspends the account of subject, which is the exact subject of
// the person's access tokens, oidc-<issuer key>:<sub>. An account that is
// already suspended keeps its suspension, and the result has its event ID.
//
// Check an error for ErrOutcomeUnknown first. It covers every failure after the
// request may have been sent, and every answer that doesn't prove an outcome,
// a 500 included. The client doesn't try again, because a second suspension
// could undo another administrator's reactivation.
//
// Every response that isn't a success is an *Error, also when the outcome is
// unknown. That includes a 200 whose body was lost or malformed. The RequestID
// is the one in the body, or else the one in the X-Request-Id header.
//
// For an *Error without ErrOutcomeUnknown, a 409 gives the confirmed current
// state in Account. The change may have committed before another change
// superseded it. A suspension gets a 409 if another administrator reactivated
// the account meanwhile. Other such errors mean this request changed nothing.
// In particular, a 429 means no slot came free in time.
//
// The Message of an *Error falls back to the HTTP status text if the error
// body is malformed or the message echoes a credential.
func (c *Client) SuspendAccount(ctx context.Context, subject string) (*storageapiv1.AccountStatus, error) {
	return c.changeAccount(ctx, "suspend", subject, storageapiv1.SuspendAccountRequest{Subject: subject}, "")
}

// ReactivateAccount lifts the suspension with the event ID suspensionEventID
// from the account of subject. It takes the same subjects and returns the same
// errors as SuspendAccount. After ErrOutcomeUnknown the caller can send the
// same request again, because it never lifts a newer suspension. A 409 can
// report an active account or a different suspension. Check Account.Suspended
// and Account.EventId before deciding whether to lift that suspension.
func (c *Client) ReactivateAccount(ctx context.Context, subject, suspensionEventID string) (*storageapiv1.AccountStatus, error) {
	if !ulidForm.MatchString(suspensionEventID) {
		return nil, fmt.Errorf("%w: the event ID must be the ULID of the suspension to lift", ErrAccountRequest)
	}
	in := storageapiv1.ReactivateAccountRequest{Subject: subject, SuspensionEventId: suspensionEventID}
	return c.changeAccount(ctx, "reactivate", subject, in, suspensionEventID)
}

// changeAccount sends one change. lifted is the event ID of the suspension that
// a reactivation lifts, and "" for a suspension.
func (c *Client) changeAccount(ctx context.Context, action, subject string, in any, lifted string) (*storageapiv1.AccountStatus, error) {
	// JSON encoding replaces invalid UTF-8, which would name another subject.
	if !humanSubject.MatchString(subject) || !utf8.ValidString(subject) {
		return nil, fmt.Errorf("%w: the subject must be the full subject of a human, oidc-<issuer key>:<sub>", ErrAccountRequest)
	}

	// The token is read here, because a failure of its source sends nothing and
	// so has a known outcome.
	tok, err := c.readToken(ctx, ErrAccountRequest)
	if err != nil {
		return nil, err
	}
	one := *c
	one.token = func(context.Context) (string, error) { return tok, nil }
	hc := *c.hc
	hc.Transport = singleSend{hc.Transport}
	one.hc = &hc
	resp, err := one.roundTrip(ctx, http.MethodPost, "/-/api/v1/accounts/"+action, "application/json", in)
	if err != nil {
		return nil, unknownOutcome(ctx, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, errorBodyLimit+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", unknownOutcome(ctx, err), statusError(resp.StatusCode, resp.Header))
	}
	if len(b) > errorBodyLimit {
		b = nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, accountError(resp.StatusCode, resp.Header, b, lifted, tok)
	}
	s := parseAccountStatus(b)
	if s == nil || !isSuccess(s, lifted) {
		return nil, fmt.Errorf("%w: malformed answer: %w", ErrOutcomeUnknown, statusError(resp.StatusCode, resp.Header))
	}
	return s, nil
}

// isSuccess reports whether a change can leave an account in the state s. lifted
// is as in changeAccount. Every reactivation has an event ID of its own.
func isSuccess(s *storageapiv1.AccountStatus, lifted string) bool {
	if lifted == "" {
		return s.Suspended
	}
	return isReactivated(s) && s.EventId != lifted
}

// isConflict reports whether a change can fail on an account in the state s.
// lifted is as in changeAccount.
func isConflict(s *storageapiv1.AccountStatus, lifted string) bool {
	// Storage answers 200 for an account that is already suspended, so only a
	// reactivation can get in the way of a suspension.
	if lifted == "" {
		return isReactivated(s)
	}

	// A reactivation applies while the suspension it names is in effect. An active
	// account can have the named event, if the caller named a reactivation.
	return !s.Suspended || s.EventId != lifted
}

// isReactivated reports whether the last change of the account was a
// reactivation. An account that was never suspended has no event.
func isReactivated(s *storageapiv1.AccountStatus) bool { return !s.Suspended && s.EventId != "" }

// singleSend keeps http.Transport from sending a request body twice, and drops
// the Location header of every response.
type singleSend struct {
	next http.RoundTripper // nil means http.DefaultTransport.
}

func (t singleSend) RoundTrip(r *http.Request) (*http.Response, error) {
	next := t.next
	if next == nil {
		next = http.DefaultTransport
	}

	// http.Transport uses GetBody to send a POST again after an HTTP/2
	// REFUSED_STREAM or GOAWAY. An intermediary can send either after it passed
	// the request on.
	once := *r
	once.GetBody = nil
	resp, err := next.RoundTrip(&once)
	if err != nil {
		return nil, err
	}

	// http.Client returns no response for a redirect with a malformed Location,
	// which would lose the status.
	resp.Header.Del("Location")
	return resp, nil
}

// statusError returns an *Error with what the status and the header h say. It
// takes only a well-formed request ID, because a proxy can set the header too.
func statusError(status int, h http.Header) *Error {
	e := &Error{StatusCode: status, Message: http.StatusText(status)}
	if id := h.Get("X-Request-Id"); ulidForm.MatchString(id) {
		e.RequestID = id
	}
	return e
}

// accountError checks the status and body together because a proxy can answer
// after passing the request on. lifted is as in changeAccount.
func accountError(status int, h http.Header, b []byte, lifted, token string) error {
	e := statusError(status, h)
	unknown := func() error { return fmt.Errorf("%w: %w", ErrOutcomeUnknown, e) }
	var body struct {
		Message   string         `json:"message"`
		RequestID string         `json:"request_id"`
		Account   jsontext.Value `json:"account"`
	}
	if json.Unmarshal(b, &body) != nil || !ulidForm.MatchString(body.RequestID) {
		return unknown()
	}

	// The audit log has the request ID of a change that was attempted.
	e.RequestID = body.RequestID

	// A proxy can echo the Authorization header even with a valid request ID.
	// Check after JSON decoding and reject controls that the CLI would strip.
	if body.Message == "" || strings.IndexFunc(body.Message, unicode.IsControl) >= 0 ||
		strings.Contains(body.Message, "mgt_") || token != "" && strings.Contains(body.Message, token) {
		return unknown()
	}
	var s *storageapiv1.AccountStatus
	if status == http.StatusConflict {
		s = parseAccountStatus(body.Account)
		if s == nil || !isConflict(s, lifted) {
			return unknown()
		}
	}
	e.Message = body.Message

	// A proxy can change a 503 or 409 to a refusal and leave the body
	// intact. Only a conflict carries an account.
	if strings.Contains(body.Message, "could not establish the outcome") || strings.Contains(body.Message, "the outcome is unknown") {
		return unknown()
	}
	if status != http.StatusConflict && (body.Account != nil || !slices.Contains(accountRefusals, status)) {
		return unknown()
	}
	e.Account = s
	return e
}

// parseAccountStatus returns the account status in b, or nil if a field is
// missing or malformed, or if no account can have that state (ADR 0083). A
// missing suspended must not read as an active account.
func parseAccountStatus(b []byte) *storageapiv1.AccountStatus {
	var s storageapiv1.AccountStatus
	var fields map[string]jsontext.Value
	if json.Unmarshal(b, &s) != nil || json.Unmarshal(b, &fields) != nil {
		return nil
	}
	suspended := fields["suspended"]
	if suspended == nil || suspended.Kind() == 'n' || fields["not_before"] == nil || !ulidForm.MatchString(s.AccountId) {
		return nil
	}
	if s.NotBefore != nil && !validCutoff(*s.NotBefore, fields["not_before"]) {
		return nil
	}

	// Only an account that was never suspended has no event. An active account
	// with an event was reactivated, which always sets the cutoff.
	if !s.Suspended && s.NotBefore == nil {
		if string(fields["event_id"]) != `""` {
			return nil
		}
		return &s
	}
	if !ulidForm.MatchString(s.EventId) {
		return nil
	}
	return &s
}

// validCutoff reports whether t, decoded from the JSON string raw, is a whole
// second that a cutoff can have, written in UTC as Spec 13 section 3.1 requires.
func validCutoff(t time.Time, raw jsontext.Value) bool {
	var text string
	if json.Unmarshal(raw, &text) != nil || text != t.UTC().Format(time.RFC3339) {
		return false
	}
	return t.Unix() >= 1 && t.Unix() <= maxNotBefore
}

// unknownOutcome returns ErrOutcomeUnknown with the cause of err if that can't
// hold text from a response. net/http quotes parts of one in other errors, such
// as a malformed Location.
func unknownOutcome(ctx context.Context, err error) error {
	for _, e := range []error{ctx.Err(), err} {
		for _, ended := range []error{context.Canceled, context.DeadlineExceeded} {
			if errors.Is(e, ended) {
				return fmt.Errorf("%w: %w", ErrOutcomeUnknown, ended)
			}
		}
	}
	if op, ok := errors.AsType[*net.OpError](err); ok {
		return fmt.Errorf("%w: %w", ErrOutcomeUnknown, op)
	}
	if cert, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return fmt.Errorf("%w: %w", ErrOutcomeUnknown, cert)
	}
	return fmt.Errorf("%w: no complete answer arrived", ErrOutcomeUnknown)
}
