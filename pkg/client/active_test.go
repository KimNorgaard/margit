package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	activeRepo = "01JF0000000000000000000001"
	activeA    = "01JF000000000000000000000A"
	activeB    = "01JF000000000000000000000B"
)

var activeSecret = strings.Repeat("A", 43)

// serveActive returns a client of a server that answers every request with
// status and body, and the requests it got.
func serveActive(t *testing.T, status int, body string) (*Client, *[]*http.Request) {
	t.Helper()
	var got []*http.Request
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(b)))
		got = append(got, r)
		w.Header().Set("Location", "/elsewhere")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL, static("mgt_x"), srv.Client()), &got
}

func TestActiveAccounts(t *testing.T) {
	for _, tt := range []struct {
		name, body, resp string
		ids, want        []string
	}{
		{"subset", `{"account_ids":["` + activeA + `","` + activeB + `"]}`, `{"repository_id":"` + activeRepo + `","account_ids":["` + activeB + `"]}`, []string{activeA, activeB}, []string{activeB}},
		{"empty", `{"account_ids":[]}`, `{"repository_id":"` + activeRepo + `","account_ids":[]}`, []string{}, []string{}},
		{"nil", `{"account_ids":[]}`, `{"repository_id":"` + activeRepo + `","account_ids":[],"later":1}`, nil, []string{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, reqs := serveActive(t, http.StatusOK, tt.resp)
			got, err := c.ActiveAccounts(t.Context(), "acme", "app", activeSecret, tt.ids)
			if err != nil {
				t.Fatal(err)
			}
			if got.RepositoryId != activeRepo || !slices.Equal(got.AccountIds, tt.want) {
				t.Errorf("got %+v, want %v", got, tt.want)
			}
			r := (*reqs)[0]
			body, _ := io.ReadAll(r.Body)
			if r.Method != "POST" || r.URL.RequestURI() != "/-/api/v1/repos/acme/app/active-accounts" || string(body) != tt.body {
				t.Errorf("request %s %s %s", r.Method, r.URL.RequestURI(), body)
			}
			if r.Header.Get("Authorization") != "Bearer mgt_x" || !slices.Equal(r.Header.Values("Margit-Reviewer-Client"), []string{activeSecret}) {
				t.Errorf("headers %v", r.Header)
			}

			// The credential goes with this call only.
			_, _ = c.GetRepo(t.Context(), "acme", "app")
			if len(*reqs) != 2 || (*reqs)[1].Header.Get("Margit-Reviewer-Client") != "" {
				t.Error("another request carries the client credential")
			}
		})
	}
}

// A URL scheme is case-insensitive, so an uppercase one is https too. One
// trailing slash and a port are fine.
func TestActiveAccountsBaseURL(t *testing.T) {
	const path = "/-/api/v1/repos/acme/app/active-accounts"
	for base, want := range map[string]string{
		"HTTPS://git.example.com":       "https://git.example.com" + path,
		"https://git.example.com/":      "https://git.example.com" + path,
		"https://git.example.com:8443/": "https://git.example.com:8443" + path,
		"https://[::1]:8080":            "https://[::1]:8080" + path,
	} {
		c := New(base, static("mgt_x"), &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() != want {
				t.Errorf("%s: request to %s, want %s", base, r.URL, want)
			}
			body := `{"repository_id":"` + activeRepo + `","account_ids":[]}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})})
		if _, err := c.ActiveAccounts(t.Context(), "acme", "app", activeSecret, nil); err != nil {
			t.Errorf("%s: %v", base, err)
		}
	}
}

// Nothing is sent without both credentials, to a server that isn't https, or
// for a base URL or a name that would change the path.
func TestActiveAccountsNotSent(t *testing.T) {
	boom := errors.New("boom")
	fail := func(context.Context) (string, error) { return "", boom }
	for name, tt := range map[string]struct {
		base, repo, secret string
		token              func(context.Context) (string, error)
		want               error
	}{
		"plain HTTP":        {"http://git.example", "app", activeSecret, static("mgt_x"), errActiveRequest},
		"uppercase HTTP":    {"HTTP://git.example", "app", activeSecret, static("mgt_x"), errActiveRequest},
		"no scheme":         {"git.example", "app", activeSecret, static("mgt_x"), errActiveRequest},
		"no host":           {"https:git.example", "app", activeSecret, static("mgt_x"), errActiveRequest},
		"query":             {"https://git.example?a=b", "app", activeSecret, static("mgt_x"), errActiveRequest},
		"empty query":       {"https://git.example?", "app", activeSecret, static("mgt_x"), errActiveRequest},
		"query and slash":   {"https://git.example?/", "app", activeSecret, static("mgt_x"), errActiveRequest},
		"fragment":          {"https://git.example#a", "app", activeSecret, static("mgt_x"), errActiveRequest},
		"empty fragment":    {"https://git.example#", "app", activeSecret, static("mgt_x"), errActiveRequest},
		"fragment, slash":   {"https://git.example/#/", "app", activeSecret, static("mgt_x"), errActiveRequest},
		"userinfo":          {"https://user:pw@git.example", "app", activeSecret, static("mgt_x"), errActiveRequest},
		"empty userinfo":    {"https://@git.example", "app", activeSecret, static("mgt_x"), errActiveRequest},
		"? in userinfo":     {"https://user?pw@git.example", "app", activeSecret, static("mgt_x"), errActiveRequest},
		"# in userinfo":     {"https://user#pw@git.example", "app", activeSecret, static("mgt_x"), errActiveRequest},
		"path":              {"https://git.example/sub", "app", activeSecret, static("mgt_x"), errActiveRequest},
		"two slashes":       {"https://git.example//", "app", activeSecret, static("mgt_x"), errActiveRequest},
		"no credential":     {"https://git.example", "app", "", static("mgt_x"), errActiveRequest},
		"padded credential": {"https://git.example", "app", activeSecret + "=", static("mgt_x"), errActiveRequest},
		"newline":           {"https://git.example", "app", activeSecret + "\n", static("mgt_x"), errActiveRequest},
		"line break":        {"https://git.example", "app", activeSecret[:42] + "\n", static("mgt_x"), errActiveRequest},
		"trailing bits":     {"https://git.example", "app", activeSecret[:42] + "B", static("mgt_x"), errActiveRequest},
		"no token":          {"https://git.example", "app", activeSecret, static(""), errActiveRequest},
		"token error":       {"https://git.example", "app", activeSecret, fail, boom},
		"name":              {"https://git.example", "..", activeSecret, static("mgt_x"), ErrName},
	} {
		c := New(tt.base, tt.token, &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
			t.Errorf("%s: request sent", name)
			return nil, errors.New("sent")
		})})
		if got, err := c.ActiveAccounts(t.Context(), "acme", tt.repo, tt.secret, nil); got != nil || !errors.Is(err, tt.want) {
			t.Errorf("%s: %+v, err %v, want %v", name, got, err, tt.want)
		}
	}
}

// An error keeps the status, the known code and the request ID, and no other
// text of a response that echoes the credentials.
func TestActiveAccountsErrors(t *testing.T) {
	echo := `mgt_x ` + activeSecret
	for _, tt := range []struct {
		name, body, code, id string
		status               int
	}{
		{"client refused", `{"code":"invalid_reviewer_client","message":"` + echo + `","request_id":"` + activeRepo + `"}`, CodeInvalidReviewerClient, activeRepo, 403},
		{"caller denied", `{"message":"forbidden","request_id":"` + activeRepo + `"}`, "", activeRepo, 403},
		{"echo", `{"code":"` + echo + `","message":"` + echo + `","request_id":"` + echo + `"}`, "", "", 500},
		{"unauthorized", `{"message":"unauthorized"}`, "", "", 401},
		{"busy", `{"message":"busy"}`, "", "", 429},
		{"not JSON", echo, "", "", 502},
		{"redirect", echo, "", "", 307},
		{"other success", `{"repository_id":"` + activeRepo + `","account_ids":[]}`, "", "", 202},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, reqs := serveActive(t, tt.status, tt.body)
			got, err := c.ActiveAccounts(t.Context(), "acme", "app", activeSecret, []string{activeA})
			var e *Error
			if got != nil || !errors.As(err, &e) {
				t.Fatalf("got %+v, err %v, want an *Error", got, err)
			}
			if e.StatusCode != tt.status || e.Code != tt.code || e.RequestID != tt.id || e.Message != http.StatusText(tt.status) {
				t.Errorf("got %+v", e)
			}
			if len(*reqs) != 1 {
				t.Errorf("%d requests, want 1", len(*reqs))
			}
		})
	}
}

// checkActiveFailure fails t unless err matches want and neither its text nor
// an error it wraps holds a credential.
func checkActiveFailure(t *testing.T, got *storageapiv1.ActiveAccounts, err, want error) {
	t.Helper()
	if got != nil || !errors.Is(err, want) {
		t.Fatalf("got %+v, err %v, want %v", got, err, want)
	}
	if u, ok := errors.AsType[*url.Error](err); ok {
		t.Errorf("err wraps the transport error %v", u)
	}
	for name, s := range map[string]string{"token": "mgt_x", "client credential": activeSecret} {
		if strings.Contains(err.Error(), s) {
			t.Errorf("err holds the %s: %v", name, err)
		}
	}
}

// http.Client parses Location before it calls CheckRedirect, and quotes a
// malformed one in its error.
func TestActiveAccountsMalformedLocation(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Header().Set("Location", "https://%zz/"+r.Header.Get("Authorization")+"/"+r.Header.Get("Margit-Reviewer-Client"))
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	c := New(srv.URL, static("mgt_x"), srv.Client())
	got, err := c.ActiveAccounts(t.Context(), "acme", "app", activeSecret, nil)
	checkActiveFailure(t, got, err, errActiveFailed)
	if n.Load() != 1 {
		t.Errorf("%d requests, want 1", n.Load())
	}
}

// A failure to send the request or to read the body keeps only whether a
// cancellation or a timeout caused it.
func TestActiveAccountsTransportErrors(t *testing.T) {
	echo := errors.New("mgt_x " + activeSecret)
	canceled, cancel := context.WithCancelCause(t.Context())
	cancel(echo)
	for _, tt := range []struct {
		name               string
		ctx                context.Context
		err                error
		wantSend, wantRead error
	}{
		{"other", t.Context(), echo, errActiveFailed, errActiveResponse},
		{"canceled", t.Context(), fmt.Errorf("%w: %w", echo, context.Canceled), context.Canceled, context.Canceled},
		{"deadline", t.Context(), fmt.Errorf("%w: %w", echo, context.DeadlineExceeded), context.DeadlineExceeded, context.DeadlineExceeded},
		{"canceled with a cause", canceled, echo, context.Canceled, context.Canceled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := New("https://git.example", static("mgt_x"), &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
				return nil, tt.err
			})})
			got, err := c.ActiveAccounts(tt.ctx, "acme", "app", activeSecret, nil)
			checkActiveFailure(t, got, err, tt.wantSend)

			c = New("https://git.example", static("mgt_x"), &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(iotest.ErrReader(tt.err))}, nil
			})})
			got, err = c.ActiveAccounts(tt.ctx, "acme", "app", activeSecret, nil)
			checkActiveFailure(t, got, err, tt.wantRead)
		})
	}
}

// A 403 whose body is cut off or isn't one of storage's could be a refused
// client credential, so it is never reported as a denied caller.
func TestActiveAccountsForbiddenMalformed(t *testing.T) {
	const id = `,"request_id":"` + activeRepo + `"}`
	refused := `{"code":"invalid_reviewer_client","message":"m"` + id
	for name, body := range map[string]string{
		"no body":             "",
		"null":                "null",
		"not JSON":            "mgt_x " + activeSecret,
		"cut off":             refused[:len(refused)-1],
		"data after":          refused + "{}",
		"repeated field":      `{"message":"m","message":"m"` + id,
		"no message":          `{"code":"invalid_reviewer_client"` + id,
		"null message":        `{"message":null` + id,
		"empty message":       `{"message":""` + id,
		"message of a number": `{"message":1` + id,
		"no request ID":       `{"message":"forbidden"}`,
		"null request ID":     `{"message":"forbidden","request_id":null}`,
		"ID of a number":      `{"message":"forbidden","request_id":1}`,
		"malformed ID":        `{"message":"forbidden","request_id":"` + activeSecret + `"}`,
		"unknown code":        `{"code":"` + activeSecret + `","message":"m"` + id,
		"null code":           `{"code":null,"message":"forbidden"` + id,
		"empty code":          `{"code":"","message":"m"` + id,
		"code of other type":  `{"code":1,"message":"m"` + id,
		"over the size limit": strings.Repeat(" ", activeLimit) + refused,
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := serveActive(t, http.StatusForbidden, body)
			got, err := c.ActiveAccounts(t.Context(), "acme", "app", activeSecret, nil)
			checkActiveFailure(t, got, err, errActiveResponse)
			if e, ok := errors.AsType[*Error](err); ok {
				t.Errorf("err is the status error %+v", e)
			}
		})
	}
}

// The body fails after a part of it arrived. Only a 403 needs its body, but the
// end of the call is reported whatever the status is.
func TestActiveAccountsErrorBodyFails(t *testing.T) {
	const part = `{"code":"invalid_reviewer_client","message":"m`
	echo := errors.New("mgt_x " + activeSecret)
	canceled, cancel := context.WithCancelCause(t.Context())
	cancel(echo)
	for _, tt := range []struct {
		name   string
		ctx    context.Context
		err    error
		status int
		want   error // nil means an *Error with the status alone.
	}{
		{"403", t.Context(), echo, 403, errActiveResponse},
		{"403 cut off", t.Context(), io.ErrUnexpectedEOF, 403, errActiveResponse},
		{"403 canceled", t.Context(), fmt.Errorf("%w: %w", echo, context.Canceled), 403, context.Canceled},
		{"403 deadline", t.Context(), fmt.Errorf("%w: %w", echo, context.DeadlineExceeded), 403, context.DeadlineExceeded},
		{"403 canceled with a cause", canceled, echo, 403, context.Canceled},
		{"429", t.Context(), echo, 429, nil},
		{"500 canceled", canceled, echo, 500, context.Canceled},
		{"500 deadline", t.Context(), fmt.Errorf("%w: %w", echo, context.DeadlineExceeded), 500, context.DeadlineExceeded},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := New("https://git.example", static("mgt_x"), &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
				body := io.MultiReader(strings.NewReader(part), iotest.ErrReader(tt.err))
				return &http.Response{StatusCode: tt.status, Body: io.NopCloser(body)}, nil
			})})
			got, err := c.ActiveAccounts(tt.ctx, "acme", "app", activeSecret, nil)
			e, ok := errors.AsType[*Error](err)
			if tt.want == nil {
				if got != nil || !ok || *e != (Error{StatusCode: tt.status, Message: http.StatusText(tt.status)}) {
					t.Errorf("got %+v, err %v, want the status alone", got, err)
				}
				return
			}
			checkActiveFailure(t, got, err, tt.want)
			if ok {
				t.Errorf("err is the status error %+v", e)
			}
		})
	}
}

func TestActiveAccountsClientTimeout(t *testing.T) {
	c := New("https://git.example", static("mgt_x"), &http.Client{
		Timeout: time.Millisecond,
		Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		}),
	})
	got, err := c.ActiveAccounts(t.Context(), "acme", "app", activeSecret, nil)
	checkActiveFailure(t, got, err, context.DeadlineExceeded)
}

func TestActiveAccountsMalformed(t *testing.T) {
	const repo = `{"repository_id":"` + activeRepo + `",`
	valid := repo + `"account_ids":[]}`
	for name, body := range map[string]string{
		"no body":             "",
		"null":                "null",
		"no repository":       `{"account_ids":[]}`,
		"repository form":     `{"repository_id":"` + activeSecret + `","account_ids":[]}`,
		"no list":             `{"repository_id":"` + activeRepo + `"}`,
		"null list":           repo + `"account_ids":null}`,
		"ID nobody asked for": repo + `"account_ids":["` + activeRepo + `"]}`,
		"repeated ID":         repo + `"account_ids":["` + activeA + `","` + activeA + `"]}`,
		"other order":         repo + `"account_ids":["` + activeB + `","` + activeA + `"]}`,
		"repeated field":      repo + `"account_ids":[],"account_ids":[]}`,
		"data after":          valid + "{}",
		"over the limit":      strings.Repeat(" ", activeLimit) + valid,
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := serveActive(t, http.StatusOK, body)
			got, err := c.ActiveAccounts(t.Context(), "acme", "app", activeSecret, []string{activeA, activeB})
			if got != nil || !errors.Is(err, errActiveResponse) {
				t.Errorf("got %+v, err %v, want %v", got, err, errActiveResponse)
			}
		})
	}
}

// A request that repeats an ID doesn't let the response repeat it.
func TestActiveAccountsRepeatedInBoth(t *testing.T) {
	for name, ids := range map[string][]string{
		"adjacent": {activeA, activeA},
		"apart":    {activeA, activeB, activeA},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := serveActive(t, http.StatusOK, `{"repository_id":"`+activeRepo+`","account_ids":["`+strings.Join(ids, `","`)+`"]}`)
			got, err := c.ActiveAccounts(t.Context(), "acme", "app", activeSecret, ids)
			if got != nil || !errors.Is(err, errActiveResponse) {
				t.Errorf("got %+v, err %v, want %v", got, err, errActiveResponse)
			}
		})
	}
}
