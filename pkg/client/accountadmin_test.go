package client

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	accountSubject = "oidc-0123456789abcdef0123456789abcdef:alice"
	accountEvent   = "01JF000000000000000000000E"

	suspendedStatus = `{"account_id":"` + activeA + `","event_id":"` + accountEvent + `","not_before":null,"suspended":true}`
	activeStatus    = `{"account_id":"` + activeA + `","event_id":"` + activeB + `","not_before":"2026-12-23T12:01:00Z","suspended":false}`
	neverStatus     = `{"account_id":"` + activeA + `","event_id":"","not_before":null,"suspended":false}`

	// newerSuspension is a suspension other than accountEvent.
	newerSuspension = `{"account_id":"` + activeA + `","event_id":"` + activeB + `","not_before":"2026-12-23T12:01:00Z","suspended":true}`

	// activeNamed is what a reactivation finds that names an earlier reactivation
	// by mistake.
	activeNamed = `{"account_id":"` + activeA + `","event_id":"` + accountEvent + `","not_before":"2026-12-23T12:01:00Z","suspended":false}`

	// activeNoCutoff is impossible, because a reactivation sets the cutoff.
	activeNoCutoff = `{"account_id":"` + activeA + `","event_id":"` + activeB + `","not_before":null,"suspended":false}`
)

// accountState is the status of an account with a cutoff.
func accountState(suspended bool, event, cutoff string) string {
	return fmt.Sprintf(`{"account_id":%q,"event_id":%q,"not_before":%q,"suspended":%t}`, activeA, event, cutoff, suspended)
}

// accountCalls are the two account changes, with valid arguments.
var accountCalls = map[string]func(context.Context, *Client) (*storageapiv1.AccountStatus, error){
	"suspend": func(ctx context.Context, c *Client) (*storageapiv1.AccountStatus, error) {
		return c.SuspendAccount(ctx, accountSubject)
	},
	"reactivate": func(ctx context.Context, c *Client) (*storageapiv1.AccountStatus, error) {
		return c.ReactivateAccount(ctx, accountSubject, accountEvent)
	},
}

const (
	accountMessage = "the server's message"

	// These are the wire messages from storage's writeAccountStatus, independent
	// of the text the client adds to an unknown outcome.
	unknownMessage  = "the server could not establish the outcome, so check the account's current state and event ID"
	unknownBody     = `{"message":"` + unknownMessage + `","request_id":"` + activeRepo + `"}`
	busyMessage     = "too many account changes on this server, try again later"
	busyBody        = `{"message":"` + busyMessage + `","request_id":"` + activeRepo + `"}`
	conflictMessage = "the change doesn't apply or was superseded, and account holds the confirmed current state"
)

// accountErrorBody is an error body with accountMessage.
func accountErrorBody(account string) string {
	b := `{"message":"` + accountMessage + `","request_id":"` + activeRepo + `"`
	if account != "" {
		b += `,"account":` + account
	}
	return b + "}"
}

// checkUnknown checks that err is ErrOutcomeUnknown, and also the *Error want
// unless want is nil, which means that no response came.
func checkUnknown(t *testing.T, got *storageapiv1.AccountStatus, err error, want *Error) {
	t.Helper()
	if got != nil || !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("got %+v, err %v, want ErrOutcomeUnknown", got, err)
	}
	e, ok := errors.AsType[*Error](err)
	if ok != (want != nil) {
		t.Fatalf("err %v is an *Error: %t, want %+v", err, ok, want)
	}
	if ok && *e != *want {
		t.Errorf("got %+v, want %+v", e, want)
	}
	if ok && !strings.Contains(err.Error(), e.Error()) {
		t.Errorf("err %v, want it to hold %q", err, e.Error())
	}
	checkNoEcho(t, err)
}

func checkNoEcho(t *testing.T, err error) {
	t.Helper()
	for _, s := range []string{"mgt_x", "alice"} {
		if strings.Contains(err.Error(), s) {
			t.Errorf("err holds %q: %v", s, err)
		}
	}
}

func TestSuspendAccount(t *testing.T) {
	// A sub can hold any character.
	const subject = accountSubject + " <&>\"\n\u00e9/"
	c, rec, _ := serve(t, http.StatusOK, suspendedStatus, nil)
	got, err := c.SuspendAccount(t.Context(), subject)
	if err != nil {
		t.Fatal(err)
	}
	if *got != (storageapiv1.AccountStatus{AccountId: activeA, EventId: accountEvent, Suspended: true}) {
		t.Errorf("got %+v", got)
	}
	var body map[string]string
	if err := json.Unmarshal([]byte(rec.body), &body); err != nil || len(body) != 1 || body["subject"] != subject {
		t.Errorf("body %s, err %v", rec.body, err)
	}
	if rec.method != "POST" || rec.path != "/-/api/v1/accounts/suspend" || rec.auth != "Bearer mgt_x" {
		t.Errorf("request %+v", rec)
	}
}

func TestReactivateAccount(t *testing.T) {
	c, rec, _ := serve(t, http.StatusOK, activeStatus, nil)
	got, err := c.ReactivateAccount(t.Context(), accountSubject, accountEvent)
	if err != nil {
		t.Fatal(err)
	}
	if got.AccountId != activeA || got.EventId != activeB || got.Suspended ||
		got.NotBefore == nil || !got.NotBefore.Equal(time.Date(2026, 12, 23, 12, 1, 0, 0, time.UTC)) {
		t.Errorf("got %+v", got)
	}
	want := `{"subject":"` + accountSubject + `","suspension_event_id":"` + accountEvent + `"}`
	if rec.method != "POST" || rec.path != "/-/api/v1/accounts/reactivate" || rec.auth != "Bearer mgt_x" || rec.body != want {
		t.Errorf("request %+v", rec)
	}
}

// Nothing is sent for a subject that isn't exact, for a missing event ID, or
// without a token from a source that fails.
func TestAccountNotSent(t *testing.T) {
	c, _, n := serve(t, http.StatusOK, suspendedStatus, nil)
	for _, subject := range []string{
		"", "alice", "alice@example.com", "oidc:alice", "serviceaccount:ci", activeA,
		"oidc-0123456789abcdef0123456789abcdef:", "oidc-0123456789ABCDEF0123456789ABCDEF:alice",
		"oidc-0123:alice", " " + accountSubject, accountSubject + "\xff",
	} {
		_, err := c.SuspendAccount(t.Context(), subject)
		_, err2 := c.ReactivateAccount(t.Context(), subject, accountEvent)
		if !errors.Is(err, ErrAccountRequest) || !errors.Is(err2, ErrAccountRequest) {
			t.Errorf("subject %q: err %v and %v, want ErrAccountRequest", subject, err, err2)
			continue
		}
		checkNoEcho(t, err)
	}
	for _, event := range []string{"", "latest", strings.ToLower(accountEvent), accountEvent + "\n"} {
		if _, err := c.ReactivateAccount(t.Context(), accountSubject, event); !errors.Is(err, ErrAccountRequest) {
			t.Errorf("event %q: err %v, want ErrAccountRequest", event, err)
		}
	}

	c.token = func(context.Context) (string, error) { return "", errors.New("boom") }
	for name, call := range accountCalls {
		if _, err := call(t.Context(), c); !errors.Is(err, errTokenSource) || errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("%s: err %v, want only %v", name, err, errTokenSource)
		}
	}
	if n.Load() != 0 {
		t.Errorf("%d requests sent", n.Load())
	}
}

func TestAccountConflict(t *testing.T) {
	for _, tt := range []struct{ action, name, account string }{
		{"suspend", "reactivated meanwhile", activeStatus},
		{"reactivate", "active", activeStatus},
		{"reactivate", "active with the named event", activeNamed},
		{"reactivate", "newer suspension", newerSuspension},
		{"reactivate", "never suspended", neverStatus},
	} {
		t.Run(tt.action+" "+tt.name, func(t *testing.T) {
			body := `{"account":` + tt.account + `,"message":"` + conflictMessage + `","request_id":"` + activeRepo + `"}`
			c, _, n := serve(t, http.StatusConflict, body, nil)
			got, err := accountCalls[tt.action](t.Context(), c)
			e, ok := errors.AsType[*Error](err)
			if got != nil || !ok || errors.Is(err, ErrOutcomeUnknown) {
				t.Fatalf("got %+v, err %v, want an *Error", got, err)
			}
			var want storageapiv1.AccountStatus
			if err := json.Unmarshal([]byte(tt.account), &want); err != nil {
				t.Fatal(err)
			}
			if e.StatusCode != http.StatusConflict || e.Message != conflictMessage || e.RequestID != activeRepo || e.Account == nil {
				t.Fatalf("got %+v", e)
			}
			gb, _ := json.Marshal(e.Account)
			wb, _ := json.Marshal(want)
			if string(gb) != string(wb) {
				t.Errorf("account %s, want %s", gb, wb)
			}
			checkNoEcho(t, err)
			if n.Load() != 1 {
				t.Errorf("%d requests, want 1", n.Load())
			}
		})
	}
}

// A change can't fail on an account in a state to which it applies.
func TestAccountImpossibleConflict(t *testing.T) {
	for _, tt := range []struct{ action, name, account string }{
		{"suspend", "suspended", suspendedStatus},
		{"suspend", "suspended again", newerSuspension},
		{"suspend", "never suspended", neverStatus},
		{"reactivate", "named suspension in effect", suspendedStatus},
		{"reactivate", "named suspension in effect with a cutoff", accountState(true, accountEvent, "2026-12-23T12:01:00Z")},
	} {
		t.Run(tt.action+" "+tt.name, func(t *testing.T) {
			c, _, _ := serve(t, http.StatusConflict, accountErrorBody(tt.account), nil)
			got, err := accountCalls[tt.action](t.Context(), c)
			checkUnknown(t, got, err, &Error{StatusCode: 409, Message: "Conflict", RequestID: activeRepo})
		})
	}
}

// A cutoff is a whole second in UTC from 1 to 2^35 - 1 (Spec 4, section 5.9.4).
func TestAccountCutoff(t *testing.T) {
	last := time.Unix(1<<35-1, 0).UTC()
	for cutoff, valid := range map[string]bool{
		"1970-01-01T00:00:01Z":                     true,
		"2026-12-23T12:01:00Z":                     true,
		last.Format(time.RFC3339):                  true,
		last.Add(time.Second).Format(time.RFC3339): false,
		"9999-12-31T23:59:59Z":                     false,
		"1970-01-01T00:00:00Z":                     false,
		"1969-12-31T23:59:59Z":                     false,
		"0001-01-01T00:00:00Z":                     false,
		"2026-12-23T12:01:00.5Z":                   false,
		"2026-12-23T12:01:00.000000001Z":           false,
		"2026-12-23T12:01:00.000Z":                 false,
		"2026-12-23T12:01:00+00:00":                false,
		"2026-12-23T13:01:00+01:00":                false,
	} {
		for action, call := range accountCalls {
			t.Run(action+" "+cutoff, func(t *testing.T) {
				suspended := action == "suspend"
				c, _, _ := serve(t, http.StatusOK, accountState(suspended, activeB, cutoff), http.Header{"X-Request-Id": {activeRepo}})
				got, err := call(t.Context(), c)
				if !valid {
					checkUnknown(t, got, err, &Error{StatusCode: 200, Message: "OK", RequestID: activeRepo})
				} else if err != nil || got.NotBefore == nil || got.NotBefore.Format(time.RFC3339) != cutoff {
					t.Errorf("200: got %+v, err %v", got, err)
				}

				// The state that makes the change fail is the opposite one.
				c, _, _ = serve(t, http.StatusConflict, accountErrorBody(accountState(!suspended, activeB, cutoff)), nil)
				got, err = call(t.Context(), c)
				if !valid {
					checkUnknown(t, got, err, &Error{StatusCode: 409, Message: "Conflict", RequestID: activeRepo})
					return
				}
				e, ok := errors.AsType[*Error](err)
				if !ok || errors.Is(err, ErrOutcomeUnknown) || e.Account == nil || e.Account.NotBefore == nil ||
					e.Account.NotBefore.Format(time.RFC3339) != cutoff {
					t.Errorf("409: err %v, want a confirmed state", err)
				}
			})
		}
	}
}

func TestAccountRefused(t *testing.T) {
	for _, status := range []int{400, 401, 403, 404, 408, 413, 415, 422, 501} {
		for action, call := range accountCalls {
			c, _, n := serve(t, status, accountErrorBody(""), nil)
			got, err := call(t.Context(), c)
			e, ok := errors.AsType[*Error](err)
			if got != nil || !ok || errors.Is(err, ErrOutcomeUnknown) {
				t.Errorf("%s %d: got %+v, err %v, want an *Error", action, status, got, err)
				continue
			}
			if e.StatusCode != status || e.Message != accountMessage || e.RequestID != activeRepo || e.Account != nil {
				t.Errorf("%s %d: got %+v", action, status, e)
			}
			checkNoEcho(t, err)
			if n.Load() != 1 {
				t.Errorf("%s %d: %d requests, want 1", action, status, n.Load())
			}
		}
	}
}

// Only the first 429 is storage's refusal before the change ran. A proxy
// rewriting a 503 or a 409 can leave the same status on a change that landed.
func TestAccountOverload(t *testing.T) {
	const conflict = `{"account":` + activeStatus + `,"message":"` + conflictMessage + `","request_id":"` + activeRepo + `"}`
	for _, tt := range []struct {
		body, message string
		unknown       bool
	}{
		{busyBody, busyMessage, false},
		{unknownBody, unknownMessage, true},
		{conflict, conflictMessage, true},
	} {
		for action, call := range accountCalls {
			headers := http.Header{
				"Content-Type": {"application/json"}, "X-Request-Id": {activeRepo},
				"Connection": {"close"}, "Retry-After": {"10"},
			}
			c, _, n := serve(t, http.StatusTooManyRequests, tt.body, headers)
			got, err := call(t.Context(), c)
			e, ok := errors.AsType[*Error](err)
			want := Error{StatusCode: http.StatusTooManyRequests, Message: tt.message, RequestID: activeRepo}
			if got != nil || !ok || *e != want || errors.Is(err, ErrOutcomeUnknown) != tt.unknown || n.Load() != 1 {
				t.Errorf("%s on %s: got %+v, err %v, requests %d", action, tt.body, got, err, n.Load())
			}
		}
	}
}

// Every other answer leaves the outcome open, and the client neither tries
// again nor follows a redirect.
func TestAccountUnknownAnswer(t *testing.T) {
	const page = "<html>mgt_x</html>"
	tests := []struct {
		name      string
		status    int
		body      string
		message   string // "" means the status text.
		requestID string
	}{
		{"unavailable", 503, unknownBody, unknownMessage, activeRepo},
		{"503 that a proxy made a 500", 500, unknownBody, unknownMessage, activeRepo},
		{"503 that a proxy made a 501", 501, unknownBody, unknownMessage, activeRepo},
		{"503 that a proxy made a 403", 403, unknownBody, unknownMessage, activeRepo},
		{"500 with another message", 500, accountErrorBody(""), accountMessage, activeRepo},
		{"bad gateway", 502, page, "", ""},
		{"gateway timeout", 504, page, "", ""},
		{"500 of a proxy", 500, page, "", ""},
		{"404 of a proxy", 404, page, "", ""},
		{"undocumented 418", 418, accountErrorBody(""), accountMessage, activeRepo},
		{"429 of a proxy", 429, page, "", ""},
		{"undocumented 499", 499, accountErrorBody(""), accountMessage, activeRepo},
		{"499 of a proxy", 499, page, "", ""},
		{"error without a message", 403, `{"request_id":"` + activeRepo + `"}`, "", activeRepo},
		{"error without a request ID", 403, `{"message":"forbidden"}`, "", ""},
		{"error with an echo as its ID", 403, `{"message":"forbidden","request_id":"mgt_x"}`, "", ""},
		{"proxy echo without ID", 401, `{"message":"invalid bearer mgt_x"}`, "", ""},
		{"proxy echo with bad ID", 403, `{"message":"mgt_x","request_id":"bad"}`, "", ""},
		{"proxy echo with ID", 500, `{"message":"invalid bearer mgt_x","request_id":"` + activeRepo + `"}`, "", activeRepo},
		{"escaped echo", 403, `{"message":"mgt\u005fx","request_id":"` + activeRepo + `"}`, "", activeRepo},
		{"echo across controls", 403, `{"message":"mgt\n_x","request_id":"` + activeRepo + `"}`, "", activeRepo},
		{"echo in conflict", 409, strings.Replace(accountErrorBody(activeStatus), accountMessage, "mgt_x", 1), "", activeRepo},
		{"error over the limit", 403, strings.Repeat(" ", errorBodyLimit) + accountErrorBody(""), "", ""},
		{"302", 302, "", "", ""},
		{"307", 307, accountErrorBody(""), accountMessage, activeRepo},
		{"308", 308, accountErrorBody(""), accountMessage, activeRepo},
		{"other success", 202, suspendedStatus, "", ""},
		{"conflict without a state", 409, accountErrorBody(""), "", activeRepo},
		{"conflict with a null state", 409, accountErrorBody("null"), "", activeRepo},
		{
			"conflict with half a state", 409,
			accountErrorBody(`{"account_id":"` + activeA + `","event_id":"` + accountEvent + `","not_before":null}`),
			"", activeRepo,
		},
		{"conflict, active with an event and no cutoff", 409, accountErrorBody(activeNoCutoff), "", activeRepo},
	}
	for _, tt := range tests {
		for action, call := range accountCalls {
			t.Run(action+" "+tt.name, func(t *testing.T) {
				// The header has the request ID when the body doesn't.
				for _, header := range []string{"", "mgt_x", activeB} {
					want := &Error{StatusCode: tt.status, Message: cmp.Or(tt.message, http.StatusText(tt.status)), RequestID: tt.requestID}
					if want.RequestID == "" && header == activeB {
						want.RequestID = activeB
					}
					c, _, n := serve(t, tt.status, tt.body, http.Header{"Location": {"/elsewhere"}, "X-Request-Id": {header}})
					got, err := call(t.Context(), c)
					checkUnknown(t, got, err, want)
					if n.Load() != 1 {
						t.Errorf("%d requests, want 1", n.Load())
					}
				}
			})
		}
	}
}

func TestAccountMalformedStatus(t *testing.T) {
	const id, event = `"account_id":"` + activeA + `"`, `"event_id":"` + accountEvent + `"`
	for name, body := range map[string]string{
		"no body":           "",
		"null":              "null",
		"cut off":           suspendedStatus[:len(suspendedStatus)-1],
		"data after":        suspendedStatus + "{}",
		"over the limit":    strings.Repeat(" ", errorBodyLimit) + suspendedStatus,
		"no account":        `{` + event + `,"not_before":null,"suspended":true}`,
		"account form":      `{"account_id":"mgt_x",` + event + `,"not_before":null,"suspended":true}`,
		"no event":          `{` + id + `,"not_before":null,"suspended":true}`,
		"empty event":       `{` + id + `,"event_id":"","not_before":null,"suspended":true}`,
		"event form":        `{` + id + `,"event_id":"mgt_x","not_before":null,"suspended":true}`,
		"no cutoff field":   `{` + id + `,` + event + `,"suspended":true}`,
		"cutoff form":       `{` + id + `,` + event + `,"not_before":"mgt_x","suspended":true}`,
		"no suspended":      `{` + id + `,` + event + `,"not_before":"2026-12-23T12:01:00Z"}`,
		"null suspended":    `{` + id + `,` + event + `,"not_before":"2026-12-23T12:01:00Z","suspended":null}`,
		"never suspended":   neverStatus,
		"active, no cutoff": activeNoCutoff,
	} {
		for action, call := range accountCalls {
			t.Run(action+" "+name, func(t *testing.T) {
				c, _, _ := serve(t, http.StatusOK, body, http.Header{"X-Request-Id": {activeRepo}})
				got, err := call(t.Context(), c)
				checkUnknown(t, got, err, &Error{StatusCode: 200, Message: "OK", RequestID: activeRepo})
			})
		}
	}

	// A valid status that contradicts the request. A reactivation has an event ID
	// of its own.
	for _, tt := range []struct{ action, body string }{
		{"suspend", activeStatus},
		{"reactivate", suspendedStatus},
		{"reactivate", newerSuspension},
		{"reactivate", activeNamed},
	} {
		c, _, _ := serve(t, http.StatusOK, tt.body, nil)
		got, err := accountCalls[tt.action](t.Context(), c)
		checkUnknown(t, got, err, &Error{StatusCode: 200, Message: "OK"})
	}
}

// A lost reply is reported as one, whether it is the headers or the body that
// didn't arrive.
func TestAccountLostReply(t *testing.T) {
	echo := errors.New("mgt_x alice")
	canceled, cancel := context.WithCancelCause(t.Context())
	cancel(echo)
	reset := &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")}
	for _, tt := range []struct {
		name string
		ctx  context.Context
		err  error
		want error // nil means no cause.
	}{
		{"other", t.Context(), echo, nil},
		{"cut off", t.Context(), io.ErrUnexpectedEOF, nil},
		{"reset", t.Context(), fmt.Errorf("%w: %w", echo, reset), reset},
		{"canceled", t.Context(), fmt.Errorf("%w: %w", echo, context.Canceled), context.Canceled},
		{"deadline", t.Context(), fmt.Errorf("%w: %w", echo, context.DeadlineExceeded), context.DeadlineExceeded},
		{"canceled with a cause", canceled, echo, context.Canceled},
	} {
		for action, call := range accountCalls {
			t.Run(action+" "+tt.name, func(t *testing.T) {
				for _, status := range []int{0, 200, 403, 409, 503} {
					n := 0
					c := New("https://git.example", static("mgt_x"), &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
						n++
						if status == 0 {
							return nil, tt.err
						}
						return &http.Response{
							StatusCode: status,
							Header:     http.Header{"X-Request-Id": {activeRepo}},
							Body:       io.NopCloser(iotest.ErrReader(tt.err)),
							Request:    r,
						}, nil
					})})
					got, err := call(tt.ctx, c)
					var want *Error
					if status != 0 {
						want = &Error{StatusCode: status, Message: http.StatusText(status), RequestID: activeRepo}
					}
					checkUnknown(t, got, err, want)
					if tt.want != nil && !errors.Is(err, tt.want) {
						t.Errorf("status %d: err %v, want the cause %v", status, err, tt.want)
					}
					if n != 1 {
						t.Errorf("status %d: %d requests, want 1", status, n)
					}
				}
			})
		}
	}
}

// A connection that a real server closes inside the body leaves the status and
// the request ID of the header.
func TestAccountCutOffBody(t *testing.T) {
	for _, tt := range []struct {
		status     int
		id, wantID string
	}{
		{200, activeRepo, activeRepo},
		{403, activeRepo, activeRepo},
		{503, activeRepo, activeRepo},
		{503, "mgt_x", ""},
		{503, strings.ToLower(activeRepo), ""},
	} {
		for action, call := range accountCalls {
			c, _, n := serve(t, tt.status, `{"message":"mgt_x`, http.Header{"Content-Length": {"100"}, "X-Request-Id": {tt.id}})
			got, err := call(t.Context(), c)
			checkUnknown(t, got, err, &Error{StatusCode: tt.status, Message: http.StatusText(tt.status), RequestID: tt.wantID})
			if n.Load() != 1 {
				t.Errorf("%s %d: %d requests, want 1", action, tt.status, n.Load())
			}
		}
	}
}

// http.Client quotes a malformed Location in its error and drops the status.
func TestAccountMalformedLocation(t *testing.T) {
	for _, call := range accountCalls {
		c, _, n := serve(t, http.StatusTemporaryRedirect, "", http.Header{"Location": {"https://%zz/mgt_x"}})
		got, err := call(t.Context(), c)
		checkUnknown(t, got, err, &Error{StatusCode: 307, Message: "Temporary Redirect"})
		if n.Load() != 1 {
			t.Errorf("%d requests, want 1", n.Load())
		}
	}
}

// http.Transport replays a POST that has a GetBody after either frame, although
// an intermediary can have passed the first request on.
func TestAccountNoHTTP2Replay(t *testing.T) {
	for name, refusal := range map[string][]byte{
		// RST_STREAM on stream 1 with REFUSED_STREAM.
		"REFUSED_STREAM": {0, 0, 4, 3, 0, 0, 0, 0, 1, 0, 0, 0, 7},

		// GOAWAY with last stream 0 and NO_ERROR.
		"GOAWAY": {0, 0, 8, 7, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},
	} {
		for action, call := range accountCalls {
			t.Run(action+" "+name, func(t *testing.T) {
				c, n := refuseHTTP2(t, refusal)
				got, err := call(t.Context(), c)
				checkUnknown(t, got, err, nil)
				if n.Load() != 1 {
					t.Errorf("%d requests, want 1", n.Load())
				}
			})
		}
	}
}

// refuseHTTP2 returns a client of an HTTP/2 server that answers the first
// request with the frame refusal and closes the connection of any later one. It
// also returns the number of complete requests.
func refuseHTTP2(t *testing.T, refusal []byte) (*Client, *atomic.Int32) {
	t.Helper()

	// This server only lends its certificate and a client that trusts it.
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	tr, ok := srv.Client().Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport %T", srv.Client().Transport)
	}
	tr.ForceAttemptHTTP2 = true

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln = tls.NewListener(ln, &tls.Config{Certificates: srv.TLS.Certificates, NextProtos: []string{"h2"}})
	t.Cleanup(func() { _ = ln.Close() })
	var n atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go refuseStreams(conn, refusal, &n)
		}
	}()
	return New("https://"+ln.Addr().String(), static("mgt_xQ"), srv.Client()), &n
}

// refuseStreams serves one connection of refuseHTTP2. A frame starts with 3
// bytes of length, the type, the flags and 4 bytes of stream ID (RFC 9113,
// section 4.1).
func refuseStreams(conn net.Conn, refusal []byte, n *atomic.Int32) {
	const data, headers, settings = 0, 1, 4
	defer func() { _ = conn.Close() }()
	if _, err := io.CopyN(io.Discard, conn, int64(len("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"))); err != nil {
		return
	}
	if _, err := conn.Write([]byte{0, 0, 0, settings, 0, 0, 0, 0, 0}); err != nil {
		return
	}
	for {
		var head [9]byte
		if _, err := io.ReadFull(conn, head[:]); err != nil {
			return
		}
		length := int64(head[0])<<16 | int64(head[1])<<8 | int64(head[2])
		if _, err := io.CopyN(io.Discard, conn, length); err != nil {
			return
		}

		// Flag 1 is ACK on SETTINGS, and END_STREAM on DATA and HEADERS.
		kind, flagged := head[3], head[4]&1 != 0
		var reply []byte
		switch {
		case kind == settings && !flagged:
			reply = []byte{0, 0, 0, settings, 1, 0, 0, 0, 0}
		case (kind == data || kind == headers) && flagged:
			if n.Add(1) > 1 {
				return
			}
			reply = refusal
		}
		if _, err := conn.Write(reply); err != nil {
			return
		}
	}
}
