package client

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
	"unicode"
)

const (
	// forgeToken doesn't have the form of a margit token.
	forgeToken = "opaque.~+/=token"

	forgePath    = "/-/forge/v1/repos/acme/app/reviewers/self"
	forgeExpires = "2027-01-28T12:00:00.123456Z"
)

var (
	forgeConsent = strings.Repeat("Aa0_-9zZ", 8)
	forgeChange  = ReviewerChange{Consent: forgeConsent, IdempotencyKey: "key-1"}
)

type forgeCall struct {
	name, method string
	status       int
	answer       string
	send         func(context.Context, *Forge) error
}

// forgeWrites are the calls that change a listing, with the forge's answer to a success.
func forgeWrites() []forgeCall {
	return []forgeCall{
		{"add", http.MethodPost, http.StatusOK, `{"expires_at":"` + forgeExpires + `"}`, func(ctx context.Context, f *Forge) error {
			got, err := f.AddReviewerSelf(ctx, "acme", "app", forgeChange)
			if want := err == nil; got.IsZero() == want {
				return fmt.Errorf("expires at %v with err %w", got, err)
			}
			return err
		}},
		{"remove", http.MethodDelete, http.StatusNoContent, "", func(ctx context.Context, f *Forge) error {
			return f.RemoveReviewerSelf(ctx, "acme", "app", forgeChange)
		}},
	}
}

func forgeReviewerCalls() []forgeCall {
	return append(forgeWrites(), forgeCall{"consent", http.MethodGet, http.StatusOK, `{"consent":"` + forgeConsent + `"}`, func(ctx context.Context, f *Forge) error {
		got, err := f.ReviewerConsent(ctx, "acme", "app")
		if want := err == nil; (got == forgeConsent) != want {
			return fmt.Errorf("consent %q with err %w", got, err)
		}
		return err
	}})
}

// forgeOf returns a Forge for the server and the transport of c.
func forgeOf(t *testing.T, c *Client) *Forge {
	t.Helper()
	f, err := NewForge(c.baseURL, forgeToken, c.hc)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// forgeWith returns a Forge whose requests go to rt.
func forgeWith(t *testing.T, rt roundTripper) *Forge {
	t.Helper()
	return forgeOf(t, New("https://forge.example", nil, &http.Client{Transport: rt}))
}

func TestForgeRequests(t *testing.T) {
	for _, call := range forgeReviewerCalls() {
		t.Run(call.name, func(t *testing.T) {
			c, reqs := serveActive(t, call.status, call.answer)
			jar, err := cookiejar.New(nil)
			if err != nil {
				t.Fatal(err)
			}
			u, err := url.Parse(c.baseURL)
			if err != nil {
				t.Fatal(err)
			}
			jar.SetCookies(u, []*http.Cookie{{Name: "session", Value: "secret", Secure: true}})
			c.hc.Jar = jar
			f := forgeOf(t, c)

			// A retry is a second call with the same values.
			for range 2 {
				if err := call.send(t.Context(), f); err != nil {
					t.Fatal(err)
				}
			}
			if len(*reqs) != 2 {
				t.Fatalf("%d requests, want 2", len(*reqs))
			}
			for _, r := range *reqs {
				if r.Method != call.method || r.URL.RequestURI() != forgePath {
					t.Errorf("%s %s, want %s %s", r.Method, r.URL.RequestURI(), call.method, forgePath)
				}
				want := map[string]string{"Authorization": "Bearer " + forgeToken, "Accept": "application/json"}
				body := ""
				if call.method != http.MethodGet {
					want["Margit-Reviewer-Consent"], want["Idempotency-Key"] = forgeConsent, "key-1"
					want["Content-Type"], body = "application/json", "{}"
				}
				for _, name := range []string{"Authorization", "Accept", "Margit-Reviewer-Consent", "Idempotency-Key", "Content-Type", "Cookie", "Margit-Forge-Client", "Margit-Reviewer-Client", "Margit-Write-Intent"} {
					if got := strings.Join(r.Header.Values(name), ","); got != want[name] {
						t.Errorf("%s: %q, want %q", name, got, want[name])
					}
				}
				if b, _ := io.ReadAll(r.Body); string(b) != body {
					t.Errorf("body %q, want %q", b, body)
				}
			}
		})
	}
}

func TestAddReviewerSelfExpires(t *testing.T) {
	c, _ := serveActive(t, http.StatusOK, `{"expires_at":"`+forgeExpires+`"}`)
	got, err := forgeOf(t, c).AddReviewerSelf(t.Context(), "acme", "app", forgeChange)
	if err != nil || got.Format(time.RFC3339Nano) != forgeExpires {
		t.Errorf("got %v, %v, want %s", got, err, forgeExpires)
	}
}

func TestNewForgeRefuses(t *testing.T) {
	for _, base := range []string{
		"", "forge.example", "http://forge.example", "http://127.0.0.1:8080", "http://localhost", "https://", "https://user@forge.example",
		"https://forge.example/path", "https://forge.example?q", "https://forge.example?", "https://forge.example#", "https://forge.example//",
	} {
		if f, err := NewForge(base, forgeToken, nil); f != nil || !errors.Is(err, ErrForgeRequest) {
			t.Errorf("origin %q: got %v, %v, want ErrForgeRequest", base, f, err)
		}
	}
	for _, tok := range []string{"", "secret\n", "secret\r\nA: b", " secret", "secret ", "sec ret", "secret\x00", "secret\x7f", "secreté"} {
		f, err := NewForge("https://forge.example", tok, nil)
		if f != nil || !errors.Is(err, ErrForgeRequest) {
			t.Errorf("token %q: got %v, %v, want ErrForgeRequest", tok, f, err)
		}
		if err != nil && strings.Contains(err.Error(), "secret") {
			t.Errorf("err holds the token: %v", err)
		}
	}
	for _, base := range []string{"https://forge.example", "https://forge.example/", "https://127.0.0.1:8443"} {
		if _, err := NewForge(base, forgeToken, nil); err != nil {
			t.Errorf("origin %q: %v", base, err)
		}
	}
}

func TestForgeNotSent(t *testing.T) {
	f := forgeWith(t, func(*http.Request) (*http.Response, error) {
		t.Error("request sent")
		return nil, errors.New("sent")
	})
	check := func(name string, err, want error) {
		t.Helper()
		if !errors.Is(err, want) || errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("%s: err %v, want %v", name, err, want)
		}
	}
	for _, name := range [][2]string{{"", "app"}, {"..", "app"}, {"acme", ""}, {"acme", ".."}, {"acme", "a/b"}, {"Acme", "app"}, {"api", "app"}, {"acme", "app.git"}, {"acme", "a?b"}} {
		_, err := f.ReviewerConsent(t.Context(), name[0], name[1])
		check("consent", err, ErrName)
		_, err = f.AddReviewerSelf(t.Context(), name[0], name[1], forgeChange)
		check("add", err, ErrName)
		check("remove", f.RemoveReviewerSelf(t.Context(), name[0], name[1], forgeChange), ErrName)
	}
	for name, change := range map[string]ReviewerChange{
		"no consent":    {"", "key"},
		"short consent": {forgeConsent[1:], "key"},
		"long consent":  {forgeConsent + "A", "key"},
		"line feed":     {forgeConsent + "\n", "key"},
		"padded":        {forgeConsent[1:] + "=", "key"},
		"no key":        {forgeConsent, ""},
		"key space":     {forgeConsent, "a b"},
		"key control":   {forgeConsent, "a\r\nB: c"},
		"key non-ASCII": {forgeConsent, "é"},
		"long key":      {forgeConsent, strings.Repeat("k", 256)},
	} {
		_, err := f.AddReviewerSelf(t.Context(), "acme", "app", change)
		check(name, err, ErrForgeRequest)
		check(name, f.RemoveReviewerSelf(t.Context(), "acme", "app", change), ErrForgeRequest)
	}
}

func TestForgeLongestKey(t *testing.T) {
	c, reqs := serveActive(t, http.StatusNoContent, "")
	key := strings.Repeat("~", 255)
	if err := forgeOf(t, c).RemoveReviewerSelf(t.Context(), "acme", "app", ReviewerChange{forgeConsent, key}); err != nil {
		t.Fatal(err)
	}
	if len(*reqs) != 1 || (*reqs)[0].Header.Get("Idempotency-Key") != key {
		t.Error("want one request with the whole key")
	}
}

// Only a refusal that the forge sends for the method proves that a change did nothing.
func TestForgeOutcomes(t *testing.T) {
	const stale = `{"message":"consent value is stale"}`
	for _, tt := range []struct {
		name, body, message string
		status              int
		stale, known        bool
	}{
		{"stale", stale, "consent value is stale", 409, true, true},
		{"key reused", `{"message":"the Idempotency-Key was used for another request"}`, "the Idempotency-Key was used for another request", 409, false, true},
		{"no profile", `{"message":"only a person with a profile can be listed"}`, "only a person with a profile can be listed", 422, false, true},
		{"stale with another status", stale, "consent value is stale", 503, false, false},
		{"409 without a body", "", "Conflict", 409, false, false},
		{"409 without a message", "{}", "Conflict", 409, false, false},
		{"409 cut off", stale[:len(stale)-1], "Conflict", 409, false, false},
		{"409 over the limit", stale + strings.Repeat(" ", errorBodyLimit), "Conflict", 409, false, false},
		{"422 of a proxy", "<html>", "Unprocessable Entity", 422, false, false},
		{"409 of a proxy", `{"message":"upstream conflict"}`, "upstream conflict", 409, false, false},
		{"422 of a proxy in JSON", `{"message":"invalid request"}`, "invalid request", 422, false, false},
		{"stale with a longer message", `{"message":"upstream: consent value is stale"}`, "upstream: consent value is stale", 409, false, false},
		{"stale with a 422", stale, "consent value is stale", 422, false, false},
		{"no profile with a 409", `{"message":"only a person with a profile can be listed"}`, "only a person with a profile can be listed", 409, false, false},
		{"token across controls", `{"message":"opaque\n` + strings.TrimPrefix(forgeToken, "opaque") + `"}`, "Conflict", 409, false, false},
		{"token across controls in a 403", `{"message":"opaque\u009b` + strings.TrimPrefix(forgeToken, "opaque") + `"}`, "Forbidden", 403, false, false},
		{"escaped token", `{"message":"\u006f` + forgeToken[1:] + `"}`, "Conflict", 409, false, false},
		{"echoed token", `{"message":"bad ` + forgeToken + `"}`, "Conflict", 409, false, false},
		{"400", `{"message":"malformed"}`, "malformed", 400, false, false},
		{"401", `{"message":"unauthorized"}`, "unauthorized", 401, false, false},
		{"403", `{"message":"denied"}`, "denied", 403, false, false},
		{"404", `{"message":"not found"}`, "not found", 404, false, false},
		{"429", `{"message":"busy"}`, "busy", 429, false, false},
		{"503", `{"message":"unavailable"}`, "unavailable", 503, false, false},
		{"202", "", "Accepted", 202, false, false},
		{"307", "", "Temporary Redirect", 307, false, false},
	} {
		for _, call := range forgeReviewerCalls() {
			c, reqs := serveActive(t, tt.status, tt.body)
			err := call.send(t.Context(), forgeOf(t, c))
			e, ok := errors.AsType[*Error](err)
			if !ok || e.StatusCode != tt.status || e.Message != tt.message {
				t.Errorf("%s, %s: err %v, want status %d with %q", call.name, tt.name, err, tt.status, tt.message)
			}
			write := call.method != http.MethodGet

			// The forge refuses only an opt-in for a missing profile.
			known := tt.known && (tt.status != http.StatusUnprocessableEntity || call.method == http.MethodPost)
			if errors.Is(err, ErrOutcomeUnknown) != (write && !known) || errors.Is(err, ErrConsentStale) != (write && tt.stale) {
				t.Errorf("%s, %s: err %v, want stale %t and a known outcome %t", call.name, tt.name, err, tt.stale, known)
			}
			if len(*reqs) != 1 {
				t.Errorf("%s, %s: %d requests, want 1", call.name, tt.name, len(*reqs))
			}
		}
	}
}

// A success with a malformed answer isn't one, and the status of one route doesn't count
// for another.
func TestForgeMalformedSuccess(t *testing.T) {
	for _, call := range forgeReviewerCalls() {
		for name, tt := range map[string]struct {
			status int
			body   string
		}{
			"empty":       {200, ""},
			"null":        {200, "null"},
			"no field":    {200, "{}"},
			"null field":  {200, `{"consent":null,"expires_at":null}`},
			"bad value":   {200, `{"consent":"short","expires_at":"tomorrow"}`},
			"data after":  {200, call.answer + "{}"},
			"over limit":  {200, call.answer + strings.Repeat(" ", errorBodyLimit)},
			"201":         {201, call.answer},
			"another 2xx": {map[bool]int{true: 200, false: 204}[call.method == http.MethodDelete], ""},
		} {
			c, _ := serveActive(t, tt.status, tt.body)
			err := call.send(t.Context(), forgeOf(t, c))
			if err == nil || errors.Is(err, ErrOutcomeUnknown) != (call.method != http.MethodGet) {
				t.Errorf("%s, %s: err %v", call.name, name, err)
			}
		}
	}
}

func pullWriteCalls() []forgeCall {
	return slices.Concat(assignmentCalls(), []forgeCall{commentCall(), mergeCall()}, pullChangeCalls(), openRefreshCalls())
}

func TestForgeLostReply(t *testing.T) {
	echo := errors.New("echo " + forgeToken + assignmentRequest().Handle)
	for _, call := range append(forgeReviewerCalls(), pullWriteCalls()...) {
		for _, cause := range []error{
			echo, &net.OpError{Op: "read", Net: "tcp", Err: echo}, io.ErrUnexpectedEOF,
			fmt.Errorf("%w: %w", echo, context.Canceled), fmt.Errorf("%w: %w", echo, context.DeadlineExceeded),
		} {
			for _, status := range []int{0, 200, 201, 204, 409} {
				n := 0
				f := forgeWith(t, func(*http.Request) (*http.Response, error) {
					n++
					if status == 0 {
						return nil, cause
					}
					return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(iotest.ErrReader(cause))}, nil
				})
				err := call.send(t.Context(), f)
				if err == nil || errors.Is(err, ErrOutcomeUnknown) != (call.method != http.MethodGet) ||
					strings.Contains(err.Error(), forgeToken) || strings.Contains(err.Error(), assignmentRequest().Handle) {
					t.Errorf("%s, status %d, %v: err %v", call.name, status, cause, err)
				}
				for _, ended := range []error{context.Canceled, context.DeadlineExceeded} {
					if errors.Is(err, ended) != errors.Is(cause, ended) {
						t.Errorf("%s, status %d: err %v, want the cause %v", call.name, status, err, cause)
					}
				}
				if n != 1 {
					t.Errorf("%s, status %d: %d requests, want 1", call.name, status, n)
				}
			}
		}
	}
}

func TestForgeNoRedirect(t *testing.T) {
	other := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the redirect was followed")
	}))
	defer other.Close()
	for _, status := range []int{301, 302, 303, 307, 308} {
		for _, location := range []string{other.URL + forgePath, "https://%zz/"} {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", location)
				w.WriteHeader(status)
			}))
			for _, call := range append(forgeReviewerCalls(), pullWriteCalls()...) {
				err := call.send(t.Context(), forgeOf(t, New(srv.URL, nil, srv.Client())))
				if e, ok := errors.AsType[*Error](err); !ok || e.StatusCode != status {
					t.Errorf("%s: err %v, want status %d", call.name, err, status)
				}
			}
			srv.Close()
		}
	}
}

// http.Transport takes a request with an Idempotency-Key for one that it can repeat when
// a connection that it reuses closes before the answer.
func TestForgeNoReplay(t *testing.T) {
	for _, call := range append(forgeWrites(), pullWriteCalls()...) {
		var writes atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				_, _ = io.WriteString(w, `{"consent":"`+forgeConsent+`"}`)
				return
			}
			writes.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
		}))
		f := forgeOf(t, New(srv.URL, nil, srv.Client()))
		if _, err := f.ReviewerConsent(t.Context(), "acme", "app"); err != nil {
			t.Fatal(err)
		}
		if err := call.send(t.Context(), f); !errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("%s: err %v, want ErrOutcomeUnknown", call.name, err)
		}
		if n := writes.Load(); n != 1 {
			t.Errorf("%s: %d requests, want 1", call.name, n)
		}
		srv.Close()
	}
}

func TestForgeNoHTTP2Replay(t *testing.T) {
	for _, call := range append(forgeWrites(), pullWriteCalls()...) {
		// RST_STREAM on stream 1 with REFUSED_STREAM.
		c, n := refuseHTTP2(t, []byte{0, 0, 4, 3, 0, 0, 0, 0, 1, 0, 0, 0, 7})
		if err := call.send(t.Context(), forgeOf(t, c)); !errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("%s: err %v, want ErrOutcomeUnknown", call.name, err)
		}
		if n.Load() != 1 {
			t.Errorf("%s: %d requests, want 1", call.name, n.Load())
		}
	}
}

func FuzzForgeAnswer(f *testing.F) {
	for _, call := range forgeReviewerCalls() {
		f.Add(call.status, call.answer)
	}
	f.Add(409, `{"message":"consent value is stale"}`)
	f.Add(409, `{"message":"upstream conflict"}`)
	f.Add(422, `{"message":"`+forgeToken+`"}`)
	f.Add(422, `{"message":"opaque\n`+strings.TrimPrefix(forgeToken, "opaque")+`"}`)
	f.Fuzz(func(t *testing.T, status int, body string) {
		forge := forgeWith(t, func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		for _, call := range forgeReviewerCalls() {
			err := call.send(t.Context(), forge)
			if err == nil && status != call.status {
				t.Errorf("%s: status %d is a success", call.name, status)
			}
			if err != nil && (strings.Contains(err.Error(), forgeToken) || strings.ContainsFunc(err.Error(), unicode.IsControl)) {
				t.Errorf("%s: err holds the token or a control character", call.name)
			}
			if err != nil && call.method != http.MethodGet && !errors.Is(err, ErrOutcomeUnknown) {
				e, ok := errors.AsType[*Error](err)
				if !ok || !slices.Contains([]string{staleMessage, reusedMessage, noProfileMessage}, e.Message) || status != 409 && status != 422 {
					t.Errorf("%s: status %d has the known outcome %v", call.name, status, err)
				}
			}
		}
	})
}

var (
	checkedValue = strings.Repeat("Z1_-b2Qw", 8)
	checkedBody  = `{"checked_intent":"` + checkedValue + `"}`
)

func TestCheckedWriteIntent(t *testing.T) {
	const account, repo = "Margit-Expected-Account-ID", "Margit-Expected-Repository-ID"
	calls := 0
	f := forgeWith(t, func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 2 {
			if r.URL.RequestURI() != forgePath || len(r.Header.Values(account)) > 0 || len(r.Header.Values(repo)) > 0 {
				t.Error("expected a subsequent reviewer request without the IDs")
			}
			return pullResponse(`{"consent":"` + forgeConsent + `"}`), nil
		}
		if r.Method != http.MethodGet || r.URL.String() != "https://forge.example/-/forge/v1/repos/acme/app/write-intent/checked" || r.Body != nil {
			t.Error("expected a GET to the checked intent route without a body")
		}
		for name, value := range map[string]string{
			account: activeA, repo: activeRepo, "Authorization": "Bearer " + forgeToken, "Accept": "application/json",
		} {
			if !slices.Equal(r.Header.Values(name), []string{value}) {
				t.Errorf("wrong %s header", name)
			}
		}
		for _, name := range []string{"Cookie", "Margit-Forge-Client", "Margit-Reviewer-Client", "Idempotency-Key", "Margit-Write-Intent"} {
			if len(r.Header.Values(name)) > 0 {
				t.Errorf("unexpected %s header", name)
			}
		}
		// A complete response at the limit is still valid.
		return pullResponse(checkedBody + strings.Repeat(" ", errorBodyLimit-len(checkedBody))), nil
	})
	value, err := f.CheckedWriteIntent(t.Context(), "acme", "app", activeA, activeRepo)
	if err != nil || value != checkedValue || calls != 1 {
		t.Fatalf("expected one successful checked GET, got %d calls and error %v", calls, err)
	}
	if _, err := f.ReviewerConsent(t.Context(), "acme", "app"); err != nil || calls != 2 {
		t.Errorf("subsequent request: %d calls, error %v", calls, err)
	}
}

func TestCheckedWriteIntentInvalid(t *testing.T) {
	f := forgeWith(t, func(*http.Request) (*http.Response, error) {
		t.Error("sent an invalid request")
		return nil, errors.New("unexpected request")
	})
	check := func(org, repo, accountID, repositoryID string, want error) {
		t.Helper()
		value, err := f.CheckedWriteIntent(t.Context(), org, repo, accountID, repositoryID)
		if value != "" || !errors.Is(err, want) || strings.Contains(err.Error(), activeA) || strings.Contains(err.Error(), activeRepo) {
			t.Errorf("expected empty intent and redacted %v", want)
		}
	}
	check("api", "app", activeA, activeRepo, ErrName)
	check("acme", "app/../other", activeA, activeRepo, ErrName)
	for _, id := range []string{"", strings.ToLower(activeA), "8" + activeA[1:], activeA + "," + activeRepo, activeA + "\r\n", activeA + "\u202e"} {
		check("acme", "app", id, activeRepo, ErrForgeRequest)
		check("acme", "app", activeA, id, ErrForgeRequest)
	}
}

func TestCheckedWriteIntentErrors(t *testing.T) {
	secrets := strings.Join([]string{activeA, activeRepo, forgeToken, checkedValue}, " ")
	for _, status := range []int{201, 204, 206, 301, 302, 303, 307, 308, 400, 401, 403, 404, 409, 503} {
		calls := 0
		f := forgeWith(t, func(*http.Request) (*http.Response, error) {
			calls++
			body := `{"message":"` + secrets + `"}`
			if status < 300 {
				body = checkedBody
			}
			resp := pullResponse(body)
			resp.StatusCode, resp.Status = status, secrets
			resp.Header.Set("Location", "https://other.example/")
			resp.Header.Set("X-Request-Id", activeA)
			return resp, nil
		})
		value, err := f.CheckedWriteIntent(t.Context(), "acme", "app", activeA, activeRepo)
		if e, ok := errors.AsType[*Error](err); !ok || *e != (Error{StatusCode: status, Message: http.StatusText(status)}) || value != "" || calls != 1 {
			t.Errorf("status %d: expected only a status error after one send", status)
		}
	}
	for _, interrupted := range []bool{false, true} {
		f := forgeWith(t, func(*http.Request) (*http.Response, error) {
			err := fmt.Errorf("%s: %w", secrets, context.DeadlineExceeded)
			if !interrupted {
				return nil, err
			}
			resp := pullResponse(checkedBody)
			resp.Body = io.NopCloser(io.MultiReader(resp.Body, iotest.ErrReader(err)))
			return resp, nil
		})
		value, err := f.CheckedWriteIntent(t.Context(), "acme", "app", activeA, activeRepo)
		if value != "" || !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, errForgeFailed) || strings.Contains(err.Error(), secrets) {
			t.Error("expected a redacted timeout error without an intent")
		}
	}
}

func TestCheckedWriteIntentResponse(t *testing.T) {
	for name, body := range map[string]string{
		"empty": "", "null": `null`, "missing": `{}`, "wrong type": `{"checked_intent":true}`,
		"old":          `{"intent":"` + checkedValue + `"}`,
		"both":         `{"intent":"` + checkedValue + `",` + checkedBody[1:],
		"duplicate":    checkedBody[:len(checkedBody)-1] + "," + checkedBody[1:],
		"extra":        `{"extra":1,` + checkedBody[1:],
		"case":         strings.Replace(checkedBody, "checked", "Checked", 1),
		"short":        strings.Replace(checkedBody, "Z", "", 1),
		"long":         strings.Replace(checkedBody, "Z", "ZZ", 1),
		"padding":      strings.Replace(checkedBody, "Z", "=", 1),
		"not URL safe": strings.Replace(checkedBody, "-", "+", 1),
		"trailing":     checkedBody + "{}",
		"over limit":   checkedBody + strings.Repeat(" ", errorBodyLimit+1-len(checkedBody)),
	} {
		t.Run(name, func(t *testing.T) {
			f := forgeWith(t, func(*http.Request) (*http.Response, error) { return pullResponse(body), nil })
			value, err := f.CheckedWriteIntent(t.Context(), "acme", "app", activeA, activeRepo)
			if value != "" || !errors.Is(err, errForgeResponse) {
				t.Error("expected a malformed response error without an intent")
			}
		})
	}
}

func FuzzCheckedWriteIntent(f *testing.F) {
	f.Add([]byte(checkedBody))
	f.Add([]byte(`{"intent":"` + checkedValue + `"}`))
	f.Add([]byte(`{"checked_intent":null}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		value, err := parseCheckedIntent(data)
		if err != nil {
			if value != "" || !errors.Is(err, errForgeResponse) {
				t.Error("malformed response exposed data")
			}
			return
		}
		var fields map[string]string
		raw, err := base64.RawURLEncoding.Strict().DecodeString(value)
		if len(data) > errorBodyLimit || json.Unmarshal(data, &fields) != nil || len(fields) != 1 ||
			fields["checked_intent"] != value || err != nil || len(raw) != 48 || len(value) != 64 {
			t.Error("accepted a malformed checked intent")
		}
	})
}
