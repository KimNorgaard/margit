package client

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const mergeTicket = "dGlja2V0LV8"

var ticketDeadline = time.Date(2026, 12, 27, 12, 15, 0, 123456000, time.UTC)

func ticketRequest() storageapiv1.MergeTicketRequest {
	return storageapiv1.MergeTicketRequest{Binding: receipt(receiptOp).Binding, Deadline: ticketDeadline}
}

func issueTicket(ctx context.Context, c *Client, cred string) (string, error) {
	return c.IssueMergeTicket(ctx, "acme", "app", cred, ticketRequest())
}

// forgeCalls are receiptCalls, the request for a ticket, the one about moved versions and
// the registration of an automatic version, which have the same rules for credentials,
// transports and errors.
func forgeCalls() []receiptCall {
	return append(receiptCalls(), receiptCall{"ticket", func(ctx context.Context, c *Client, cred string) error {
		_, err := issueTicket(ctx, c, cred)
		return err
	}, func(string) string { return `{"ticket":"` + mergeTicket + `"}` }}, receiptCall{"moved", func(ctx context.Context, c *Client, cred string) error {
		_, err := askMoved(ctx, c, cred)
		return err
	}, func(string) string {
		b, _ := json.Marshal(movedAnswer())
		return string(b)
	}}, receiptCall{"automatic", func(ctx context.Context, c *Client, cred string) error {
		_, err := registerAutomatic(ctx, c, cred)
		return err
	}, func(string) string {
		b, _ := json.Marshal(automaticAnswer())
		return string(b)
	}})
}

func TestIssueMergeTicket(t *testing.T) {
	c, reqs := serveActive(t, http.StatusOK, `{"later":1,"ticket":"`+mergeTicket+`"}`)
	got, err := issueTicket(t.Context(), c, regCredential)
	if err != nil || got != mergeTicket {
		t.Errorf("got %q, %v, want %q", got, err, mergeTicket)
	}
	if len(*reqs) != 1 {
		t.Fatalf("%d requests, want 1", len(*reqs))
	}
	r := (*reqs)[0]
	if r.Method != http.MethodPost || r.URL.RequestURI() != "/-/api/v1/repos/acme/app/review/merge-tickets" || r.Header.Get("Content-Type") != "application/json" {
		t.Errorf("%s %s with %v", r.Method, r.URL.RequestURI(), r.Header)
	}
	want := ticketRequest()
	var sent storageapiv1.MergeTicketRequest
	if err := json.UnmarshalRead(r.Body, &sent, json.RejectUnknownMembers(true)); err != nil || fmt.Sprintf("%+v", sent) != fmt.Sprintf("%+v", want) {
		t.Errorf("sent %+v, %v, want %+v", sent, err, want)
	}
}

func TestIssueMergeTicketNotSent(t *testing.T) {
	c := New("https://git.example", nil, &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		t.Error("request sent")
		return nil, errors.New("sent")
	})})
	for name, change := range badBindings() {
		req := ticketRequest()
		change(&req.Binding)
		_, err := c.IssueMergeTicket(t.Context(), "acme", "app", regCredential, req)
		checkReceiptError(t, name, err, ErrReceiptRequest)
	}
	for _, name := range [][2]string{{"acme", ".."}, {"Acme", "app"}, {"api", "app"}, {"acme", "app.git"}} {
		_, err := c.IssueMergeTicket(t.Context(), name[0], name[1], regCredential, ticketRequest())
		checkReceiptError(t, "name", err, ErrName)
	}
}

// The caller hands the ticket to a browser, so it gets one only in its exact form.
func TestIssueMergeTicketMalformed(t *testing.T) {
	whole := `{"ticket":"` + mergeTicket + `"}`
	bodies := map[string]string{
		"none": "", "null": "null", "empty": "{}", "null ticket": `{"ticket":null}`, "number": `{"ticket":1}`,
		"cut off": whole[:len(whole)-1], "data after": whole + "{}", "repeated field": `{"ticket":"AAAA","ticket":"AAAA"}`,
		"over the limit": whole + strings.Repeat(" ", receiptsLimit),
	}
	for name, ticket := range map[string]string{
		"no characters": "", "padded": "AAA=", "standard alphabet": "AA+/", "space": "AAAA AAAA", "line feed": "AAAA\n", "carriage return": "AA\rAA",
		"not canonical": "AB", "impossible length": "AAAAA", "too long": strings.Repeat("A", 1026), "URL": "https://evil.example",
		"client ID": "forge-1:", "not ASCII": "AAAé",
	} {
		bodies[name] = receiptJSON(t, storageapiv1.MergeTicket{Ticket: ticket})
	}
	for name, body := range bodies {
		c, _ := serveActive(t, http.StatusOK, body)
		got, err := issueTicket(t.Context(), c, regCredential)
		checkReceiptError(t, name, err, errReceiptResponse)
		if got != "" {
			t.Errorf("%s: got the ticket %q", name, got)
		}
	}

	longest := strings.Repeat("A", 1024)
	c, _ := serveActive(t, http.StatusOK, `{"ticket":"`+longest+`"}`)
	if got, err := issueTicket(t.Context(), c, regCredential); err != nil || got != longest {
		t.Errorf("1024 characters: got %d, %v", len(got), err)
	}
}

// A code counts only as storage sends it, and a failure isn't retried, not even by
// http.Transport after REFUSED_STREAM.
func TestIssueMergeTicketRefused(t *testing.T) {
	for _, tt := range []struct {
		status     int
		body, code string
	}{
		{409, regError(CodeMergeRefused), CodeMergeRefused},
		{502, regError(CodeMergeRefused), ""},
		{409, regError(CodeOperationReused), ""},
		{422, `{"message":"m","request_id":"` + receiptOp + `"}`, ""},
		{501, `{"message":"m","request_id":"` + receiptOp + `"}`, ""},
		{201, `{"ticket":"` + mergeTicket + `"}`, ""},
	} {
		c, reqs := serveActive(t, tt.status, tt.body)
		got, err := issueTicket(t.Context(), c, regCredential)
		checkReceiptError(t, fmt.Sprint(tt.status), err, err)
		if e, ok := errors.AsType[*Error](err); !ok || got != "" || e.StatusCode != tt.status || e.Code != tt.code || e.RequestID != "" {
			t.Errorf("%d: got %q, %v, want the code %q and no request ID", tt.status, got, err, tt.code)
		}
		if len(*reqs) != 1 {
			t.Errorf("%d: %d requests, want 1", tt.status, len(*reqs))
		}
	}

	c, n := refuseHTTP2(t, []byte{0, 0, 4, 3, 0, 0, 0, 0, 1, 0, 0, 0, 7})
	_, err := issueTicket(t.Context(), c, regCredential)
	checkReceiptError(t, "refused stream", err, errReceiptFailed)
	if n.Load() != 1 {
		t.Errorf("refused stream: %d requests, want 1", n.Load())
	}
}

// FuzzIssueMergeTicket checks that a 200 gives its ticket exactly when that is 1 to 1024
// characters of canonical unpadded base64url, and otherwise only a fixed error.
func FuzzIssueMergeTicket(f *testing.F) {
	for _, ticket := range []string{
		mergeTicket, "AA", "AAA", strings.Repeat("A", 1024), strings.Repeat("A", 1026),
		"", "A", "AB", "AAA=", "AA+/", "AAAA\n", "AA\rAA", "AAAé", "https://evil.example",
	} {
		f.Add([]byte(receiptJSON(f, storageapiv1.MergeTicket{Ticket: ticket})))
	}
	for _, body := range []string{
		``, `null`, `{}`, `[]`, `{"ticket":null}`, `{"ticket":1}`, `{"ticket":"AAAA"`, `{"ticket":"AAAA"}{}`,
		`{"ticket":"AAAA","ticket":"AAAA"}`, `{"later":1,"ticket":"AAAA"}`, `{"Ticket":"AAAA"}`, `{"ticket":"\u0041AAA"}`,
	} {
		f.Add([]byte(body))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		c := New("https://git.example", nil, &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body))}, nil
		})})
		got, err := issueTicket(t.Context(), c, regCredential)

		// Encoding the decoded ticket again gives the same text only for the canonical form.
		var answer storageapiv1.MergeTicket
		parsed := json.Unmarshal(body, &answer) == nil && len(body) <= receiptsLimit
		raw, decodeErr := base64.RawURLEncoding.DecodeString(answer.Ticket)
		valid := parsed && decodeErr == nil && len(answer.Ticket) >= 1 && len(answer.Ticket) <= 1024 &&
			base64.RawURLEncoding.EncodeToString(raw) == answer.Ticket

		if valid {
			if err != nil || got != answer.Ticket {
				t.Fatalf("body %q gave %q, %v", body, got, err)
			}
			return
		}
		if got != "" || !errors.Is(err, errReceiptResponse) {
			t.Fatalf("body %q gave %q, %v", body, got, err)
		}
		if msg := err.Error(); msg != errReceiptResponse.Error() && msg != errReceiptResponse.Error()+": no well-formed ticket" {
			t.Fatalf("body %q gave the error %q", body, msg)
		}
	})
}
