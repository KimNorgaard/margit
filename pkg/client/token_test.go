package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"golang.org/x/oauth2"
)

// tokenCalls are the methods that read the token before they send anything.
func tokenCalls() map[string]func(context.Context, *Client) error {
	calls := map[string]func(context.Context, *Client) error{
		"active accounts": func(ctx context.Context, c *Client) error {
			_, err := c.ActiveAccounts(ctx, "acme", "app", activeSecret, nil)
			return err
		},
	}
	for name, call := range accountCalls {
		calls[name] = func(ctx context.Context, c *Client) error {
			_, err := call(ctx, c)
			return err
		}
	}
	for _, call := range regCalls() {
		calls[call.name] = func(ctx context.Context, c *Client) error {
			return call.send(ctx, c, regCredential, call.want)
		}
	}
	return calls
}

// unsent returns a client that fails t if it sends a request.
func unsent(t *testing.T, token func(context.Context) (string, error)) *Client {
	t.Helper()
	return New("https://git.example", token, &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		t.Error("request sent")
		return nil, errors.New("sent")
	})})
}

// An identity provider can echo a credential in the error of a refresh, and a source
// can return an error that elsewhere means a request was sent. Only a cancellation
// or a deadline stays recognizable.
func TestTokenSourceErrorRedacted(t *testing.T) {
	const secret = "refresh-secret"
	refused := &oauth2.RetrieveError{Response: &http.Response{Status: "400"}, Body: []byte(secret), ErrorDescription: secret}
	canceled, cancel := context.WithCancelCause(t.Context())
	cancel(ErrOutcomeUnknown)
	for name, call := range tokenCalls() {
		for _, tt := range []struct {
			ctx         context.Context
			cause, want error
		}{
			{t.Context(), errors.New(secret), errTokenSource},
			{t.Context(), ErrOutcomeUnknown, errTokenSource},
			{t.Context(), ErrRegistrationMismatch, errTokenSource},
			{t.Context(), &Error{StatusCode: http.StatusConflict, Code: CodeRegistrationRefused}, errTokenSource},
			{t.Context(), context.Canceled, context.Canceled},
			{t.Context(), context.DeadlineExceeded, context.DeadlineExceeded},
			{canceled, context.Cause(canceled), context.Canceled},
		} {
			for _, source := range []error{tt.cause, fmt.Errorf("%s: %w: %w", secret, refused, tt.cause)} {
				err := call(tt.ctx, unsent(t, func(context.Context) (string, error) { return "", source }))
				if !errors.Is(err, errTokenSource) || !errors.Is(err, tt.want) {
					t.Errorf("%s: source error %v: err %v, want %v", name, tt.cause, err, tt.want)
				}
				if errors.Is(err, ErrOutcomeUnknown) || errors.Is(err, ErrRegistrationMismatch) {
					t.Errorf("%s: source error %v: err %v means that a request was sent", name, tt.cause, err)
				}
				if _, ok := errors.AsType[*Error](err); ok {
					t.Errorf("%s: err gives access to the source's *Error", name)
				}
				if _, ok := errors.AsType[*oauth2.RetrieveError](err); ok {
					t.Errorf("%s: err gives access to the provider's response", name)
				}
				if strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), secret) {
					t.Errorf("%s: err holds the credential", name)
				}
			}
		}
	}
}

// A token that no request can carry, or that is over the limit, is refused before
// anything is sent, so the outcome is known.
func TestTokenNotSent(t *testing.T) {
	want := map[string]error{"active accounts": errActiveRequest, "suspend": ErrAccountRequest, "reactivate": ErrAccountRequest}
	for name, call := range tokenCalls() {
		for _, tok := range []string{"mgt_xQ\n", "mgt_xQ\r\nA: b", "mgt_xQ\x00", "mgt_xQ\x7f", "mgt_" + strings.Repeat("a", 4093)} {
			err := call(t.Context(), unsent(t, static(tok)))
			refused := want[name]
			if refused == nil {
				refused = ErrRegistrationRequest
			}
			if !errors.Is(err, refused) || errors.Is(err, ErrOutcomeUnknown) {
				t.Errorf("%s: err %v, want %v", name, err, refused)
			}
			if err != nil && strings.Contains(err.Error(), "mgt_") {
				t.Errorf("%s: err holds the token", name)
			}
		}
	}
}

// Storage's 401 for a token of another form stays an *Error where it is a
// definite answer.
func TestOtherTokenUnauthorized(t *testing.T) {
	for name, call := range tokenCalls() {
		if name != "active accounts" && name != "suspend" && name != "reactivate" {
			continue
		}
		c, reqs := serveActive(t, http.StatusUnauthorized, `{"message":"unauthorized","request_id":"`+activeB+`"}`)
		c.token = static("other")
		err := call(t.Context(), c)
		if e, ok := errors.AsType[*Error](err); !ok || e.StatusCode != http.StatusUnauthorized || errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("%s: err %v, want the 401", name, err)
		}
		if len(*reqs) != 1 {
			t.Errorf("%s: %d requests, want 1", name, len(*reqs))
		}
	}
}
