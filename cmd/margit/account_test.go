package main

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	aliceSubject = "oidc-0123456789abcdef0123456789abcdef:alice"
	aliceAccount = "01JF000000000000000000000A"
	suspendEvent = "01JF000000000000000000000B"
	activeEvent  = "01JF000000000000000000000C"
	accountReqID = "01JF000000000000000000000D"
	newerEvent   = "01JF000000000000000000000E"

	accountConflictMessage = "the change doesn't apply or was superseded, and account holds the confirmed current state"
	accountConflictErr     = "margit: " + accountConflictMessage + " (request " + accountReqID + ")\n"
	accountBusyMessage     = "too many account changes on this server, try again later"
	accountUnknownMessage  = "the server could not establish the outcome, so check the account's current state and event ID"

	aliceSuspended = `{"account_id":"` + aliceAccount + `","event_id":"` + suspendEvent + `","not_before":null,"suspended":true}`
	aliceActive    = `{"account_id":"` + aliceAccount + `","event_id":"` + activeEvent + `","not_before":"2026-12-23T12:01:00Z","suspended":false}`

	suspendedText = "account:    " + aliceAccount + "\nsuspended:  true\nevent id:   " + suspendEvent + "\n"
	activeText    = "account:     " + aliceAccount + "\nsuspended:   false\nevent id:    " + activeEvent + "\nnot before:  2026-12-23T12:01:00Z\n"
)

var (
	suspendArgs    = []string{"admin", "account", "suspend", "--subject", aliceSubject}
	reactivateArgs = []string{"admin", "account", "reactivate", "--subject", aliceSubject, "--event-id", suspendEvent}
)

// accountCLI runs margit against a server that answers every request with
// status and body, and returns the requests as "METHOD path body".
func accountCLI(t *testing.T, status int, body string, args ...string) (code int, stdout, stderr string, reqs []string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		reqs = append(reqs, r.Method+" "+r.URL.Path+" "+string(b))
		w.Header().Set("Location", "/elsewhere")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	code, stdout, stderr = runIn(t, t.TempDir(), map[string]string{"MARGIT_HOST": srv.URL, "MARGIT_TOKEN": "mgt_x"}, args...)
	srv.Close()
	return code, stdout, stderr, reqs
}

func TestAdminAccount(t *testing.T) {
	const (
		suspendReq    = `POST /-/api/v1/accounts/suspend {"subject":"` + aliceSubject + `"}`
		reactivateReq = `POST /-/api/v1/accounts/reactivate {"subject":"` + aliceSubject + `","suspension_event_id":"` + suspendEvent + `"}`

		conflict  = `{"message":"` + accountConflictMessage + `","request_id":"` + accountReqID + `","account":`
		unbound   = `{"message":"the subject has no account","request_id":"` + accountReqID + `"}`
		disabled  = `{"message":"accounts are not enabled on this server","request_id":"` + accountReqID + `"}`
		failure   = `{"message":"internal error","request_id":"` + accountReqID + `"}`
		noMessage = `{"request_id":"` + accountReqID + `"}`

		busy         = `{"message":"` + accountBusyMessage + `","request_id":"` + accountReqID + `"}`
		busyErr      = "margit: " + accountBusyMessage + " (request " + accountReqID + ")\n"
		unknown      = `{"message":"` + accountUnknownMessage + `","request_id":"` + accountReqID + `"}`
		unknownErr   = "margit: client: the outcome is unknown, the change may have taken effect or may still do so: "
		unknownReply = unknownErr + accountUnknownMessage + " (request " + accountReqID + ")\n"
	)
	never := `{"account_id":"` + aliceAccount + `","event_id":"","not_before":null,"suspended":false}`
	newer := strings.Replace(aliceSuspended, suspendEvent, newerEvent, 1)
	for _, tt := range []struct {
		name           string
		args           []string
		status         int
		body           string
		code           int
		stdout, stderr string
		req            string
	}{
		{"suspend", suspendArgs, 200, aliceSuspended, 0, suspendedText, "", suspendReq},
		{"reactivate", reactivateArgs, 200, aliceActive, 0, activeText, "", reactivateReq},
		{"suspend conflict", suspendArgs, 409, conflict + aliceActive + "}", 1, activeText, accountConflictErr, suspendReq},
		{
			"reactivate conflict", reactivateArgs, 409, conflict + newer + "}", 1,
			strings.Replace(suspendedText, suspendEvent, newerEvent, 1), accountConflictErr, reactivateReq,
		},
		{
			"never suspended", reactivateArgs, 409, conflict + never + "}", 1,
			"account:    " + aliceAccount + "\nsuspended:  false\nevent id:   none\n", accountConflictErr, reactivateReq,
		},
		{"no account", suspendArgs, 404, unbound, 1, "", "margit: the subject has no account (request " + accountReqID + ")\n", suspendReq},
		{"not enabled", suspendArgs, 501, disabled, 1, "", "margit: accounts are not enabled on this server (request " + accountReqID + ")\n", suspendReq},
		{"busy", suspendArgs, 429, busy, 1, "", busyErr, suspendReq},
		{"busy reactivation", reactivateArgs, 429, busy, 1, "", busyErr, reactivateReq},
		{"unknown", suspendArgs, 503, unknown, 1, "", unknownReply, suspendReq},
		{"unknown reactivation", reactivateArgs, 503, unknown, 1, "", unknownReply, reactivateReq},
		{"503 rewritten to 429", suspendArgs, 429, unknown, 1, "", unknownReply, suspendReq},
		{"503 rewritten to 403", reactivateArgs, 403, unknown, 1, "", unknownReply, reactivateReq},
		{"503 rewritten to 501", suspendArgs, 501, unknown, 1, "", unknownReply, suspendReq},
		{"500", suspendArgs, 500, failure, 1, "", unknownErr + "internal error (request " + accountReqID + ")\n", suspendReq},
		{"no message", suspendArgs, 503, noMessage, 1, "", unknownErr + "Service Unavailable (request " + accountReqID + ")\n", suspendReq},
		{"status without a text", suspendArgs, 499, noMessage, 1, "", unknownErr + "status 499 (request " + accountReqID + ")\n", suspendReq},
		{
			"impossible conflict", reactivateArgs, 409, conflict + strings.Replace(aliceActive, `"2026-12-23T12:01:00Z"`, "null", 1) + "}", 1,
			"", unknownErr + "Conflict (request " + accountReqID + ")\n", reactivateReq,
		},
		{
			"conflict with the named suspension", reactivateArgs, 409, conflict + aliceSuspended + "}", 1,
			"", unknownErr + "Conflict (request " + accountReqID + ")\n", reactivateReq,
		},
		{"redirect", reactivateArgs, 307, "mgt_x", 1, "", unknownErr + "Temporary Redirect\n", reactivateReq},
	} {
		t.Run(tt.name, func(t *testing.T) {
			code, out, errs, reqs := accountCLI(t, tt.status, tt.body, tt.args...)
			if code != tt.code || out != tt.stdout || errs != tt.stderr {
				t.Errorf("exit %d\nstdout %q\nstderr %q", code, out, errs)
			}
			if len(reqs) != 1 || reqs[0] != tt.req {
				t.Errorf("requests %q, want one %q", reqs, tt.req)
			}
		})
	}
}

// An administrator looks up the message on stderr to decide whether to retry.
func TestAdminAccountRunbook(t *testing.T) {
	doc, err := os.ReadFile("../../docs/how-to/authentication.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range []string{accountConflictMessage, accountBusyMessage, accountUnknownMessage} {
		if !strings.Contains(string(doc), message) {
			t.Errorf("docs/how-to/authentication.md is missing %q", message)
		}
	}
}

func TestAdminAccountJSON(t *testing.T) {
	args := append([]string{"--json"}, suspendArgs...)
	code, out, errs, _ := accountCLI(t, 200, aliceSuspended, args...)
	var s storageapiv1.AccountStatus
	if err := json.Unmarshal([]byte(out), &s); code != 0 || errs != "" || err != nil ||
		s.AccountId != aliceAccount || s.EventId != suspendEvent || !s.Suspended {
		t.Errorf("success: exit %d, %v, stdout %q, stderr %q", code, err, out, errs)
	}

	// Use storage's golden conflict with concrete IDs in place of its ULID
	// placeholders. A superseded suspension and a stale reactivation can
	// leave opposite states.
	golden, err := os.ReadFile("../../internal/transport/storageapi/testdata/golden/error_account_conflict.json")
	if err != nil {
		t.Fatal(err)
	}
	var conflict storageapiv1.AccountConflict
	if err := json.Unmarshal(golden, &conflict); err != nil {
		t.Fatal(err)
	}
	conflict.RequestId = accountReqID
	conflict.Account.AccountId = aliceAccount
	for _, tt := range []struct {
		args      []string
		event     string
		suspended bool
	}{
		{suspendArgs, activeEvent, false},
		{reactivateArgs, newerEvent, true},
	} {
		conflict.Account.EventId = tt.event
		conflict.Account.Suspended = tt.suspended
		body, err := json.Marshal(conflict)
		if err != nil {
			t.Fatal(err)
		}
		code, out, errs, _ := accountCLI(t, 409, string(body), append([]string{"--json"}, tt.args...)...)
		var c storageapiv1.AccountConflict
		if err := json.Unmarshal([]byte(out), &c); err != nil || code != 1 || errs != accountConflictErr ||
			c.Message != accountConflictMessage || c.RequestId != accountReqID || c.Account.AccountId != aliceAccount ||
			c.Account.EventId != tt.event || c.Account.Suspended != tt.suspended {
			t.Errorf("%v: exit %d, %v, stdout %q, stderr %q", tt.args, code, err, out, errs)
		}
	}
}

func TestAdminAccountProxyEcho(t *testing.T) {
	for _, tt := range []struct {
		status int
		body   string
	}{
		{401, `{"message":"invalid bearer mgt_x"}`},
		{503, `{"message":"invalid bearer mgt_x","request_id":"` + accountReqID + `"}`},
		{409, `{"message":"invalid bearer mgt_x","request_id":"` + accountReqID + `","account":` + aliceActive + `}`},
	} {
		code, out, errs, reqs := accountCLI(t, tt.status, tt.body, append([]string{"--json"}, suspendArgs...)...)
		if code != 1 || out != "" || strings.Contains(errs, "mgt_x") || !strings.Contains(errs, "the outcome is unknown") || len(reqs) != 1 {
			t.Errorf("%d: exit %d, stdout %q, stderr %q, requests %q", tt.status, code, out, errs, reqs)
		}
	}
}

func TestAdminAccountWriteFailure(t *testing.T) {
	for _, tt := range []struct {
		args       []string
		status     int
		body, want string
	}{
		{suspendArgs, 200, aliceSuspended, "request succeeded (account " + aliceAccount + ", suspended true, event ID " + suspendEvent + "), do not retry"},
		{reactivateArgs, 200, aliceActive, "request succeeded (account " + aliceAccount + ", suspended false, event ID " + activeEvent + "), do not retry"},
		{
			suspendArgs, 409, `{"message":"` + accountConflictMessage + `","request_id":"` + accountReqID + `","account":` + aliceActive + `}`,
			accountConflictMessage + " (request " + accountReqID + ") (account " + aliceAccount + ", suspended false, event ID " + activeEvent + ")",
		},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tt.status)
			_, _ = io.WriteString(w, tt.body)
		}))
		t.Cleanup(srv.Close)
		vars := map[string]string{"MARGIT_HOST": srv.URL, "MARGIT_TOKEN": "mgt_x"}
		for _, args := range [][]string{tt.args, append([]string{"--json"}, tt.args...)} {
			var stderr strings.Builder
			e := env{stdout: failWriter{}, stderr: &stderr, getenv: func(k string) string { return vars[k] }}
			code := run(t.Context(), args, e)
			want := "margit: " + tt.want + ": writing account state: " + io.ErrClosedPipe.Error() + "\n"
			if code != 1 || stderr.String() != want {
				t.Errorf("%v: exit %d, stderr %q, want %q", args, code, stderr.String(), want)
			}
		}
	}
}

// Storage can take a minute after it has authenticated the request, so the
// commands wait longer than others, but not forever.
func TestAdminAccountTimeout(t *testing.T) {
	if accountHeaderTimeout <= headerTimeout {
		t.Errorf("account changes wait %v, want more than %v", accountHeaderTimeout, headerTimeout)
	}
	old := accountHeaderTimeout
	t.Cleanup(func() { accountHeaderTimeout = old })
	accountHeaderTimeout = 100 * time.Millisecond

	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		// The server notices a closed connection only after it has read the body.
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	vars := map[string]string{"MARGIT_HOST": srv.URL, "MARGIT_TOKEN": "mgt_x"}
	for _, args := range [][]string{suspendArgs, reactivateArgs} {
		t.Run(args[2], func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var stdout, stderr strings.Builder
			code := run(ctx, args, env{stdout: &stdout, stderr: &stderr, getenv: func(k string) string { return vars[k] }})
			if ctx.Err() != nil {
				t.Fatal("the command didn't use accountHeaderTimeout")
			}
			if code != 1 || stdout.String() != "" || !strings.Contains(stderr.String(), "the outcome is unknown") {
				t.Errorf("exit %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
			}
		})
	}
}

// Use the issuer vectors from TestHumanSubject. A subject can need revocation
// before the first exchange, when there is no audit event to read.
func TestSubjectSnippet(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("needs python3")
	}
	doc, err := os.ReadFile("../../docs/how-to/authentication.md")
	if err != nil {
		t.Fatal(err)
	}
	const start = "SUBJECT=$(python3 "
	_, snippet, found := strings.Cut(string(doc), start)
	snippet, _, closed := strings.Cut(snippet, "```")
	if !found || !closed {
		t.Fatal("docs/how-to/authentication.md has no command that sets SUBJECT with python3")
	}
	script := start + snippet + "\nstatus=$?\nprintf '<%s>' \"$SUBJECT\"\nexit $status"

	const (
		issuer = "https://idp.example.com"
		prefix = "oidc-6e2977ae82314db30124ba2850e1a8d5:"
		quoted = `alice: 'a' "b" $(id) \n * é `
	)
	encoded, err := json.Marshal(quoted)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ name, issuer, input, want string }{
		{"no audit event", issuer, `"alice"`, prefix + "alice"},
		{"same sub at another issuer", issuer + "/", `"alice"`, "oidc-d36c3be4d3fed734f7d833ccbe7061d3:alice"},
		{"shell characters", issuer, string(encoded), prefix + quoted},
		{"missing issuer", "", `"alice"`, ""},
		{"auth status", issuer, `{"subject":"` + aliceSubject + `"}`, ""},
		{"old audit event", issuer, `{"token_issued":{"subject":"` + aliceSubject + `"}}`, ""},
		{"trailing newline", issuer, `"alice\n"`, ""},
		{"inner newline", issuer, `"alice\nb"`, ""},
		{"carriage return", issuer, `"alice\r"`, ""},
		{"NUL", issuer, `"alice\u0000"`, ""},
		{"tab", issuer, `"alice\t"`, ""},
		{"DEL", issuer, `"alice\u007f"`, ""},
		{"C1 control", issuer, `"alice\u0085"`, ""},
		{"empty sub", issuer, `""`, ""},
		{"invalid UTF-8", issuer, "\"alice\xff\"", ""},
		{"unpaired surrogate", issuer, `"alice\udc80"`, ""},
		{"not a string", issuer, `["alice"]`, ""},
		{"two values", issuer, `"alice" "b"`, ""},
		{"empty file", issuer, "", ""},
		{"not JSON", issuer, aliceSubject, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "sub.json"), []byte(tt.input), 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "sh", "-c", script)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "ISSUER="+tt.issuer)
			out, err := cmd.Output()
			if string(out) != "<"+tt.want+">" || (err == nil) != (tt.want != "") {
				t.Errorf("SUBJECT %q, err %v, want %q", out, err, tt.want)
			}
		})
	}
}

func TestAdminAccountUsage(t *testing.T) {
	for _, args := range [][]string{
		{"bogus"},
		{"suspend"},
		{"suspend", "--subject", ""},
		{"suspend", aliceSubject},
		{"suspend", "--subject", "alice"},
		{"suspend", "--subject", "alice@example.com"},
		{"suspend", "--subject", "serviceaccount:ci"},
		{"suspend", "--subject", aliceSubject, "--event-id", suspendEvent},
		{"reactivate", "--subject", aliceSubject},
		{"reactivate", "--event-id", suspendEvent},
		{"reactivate", "--subject", "alice", "--event-id", suspendEvent},
		{"reactivate", "--subject", aliceSubject, "--event-id", "latest"},
	} {
		code, out, errs, reqs := accountCLI(t, 200, aliceSuspended, append([]string{"admin", "account"}, args...)...)
		if code != 2 || out != "" || !strings.HasPrefix(errs, "margit: ") || len(reqs) != 0 {
			t.Errorf("%v: exit %d, stdout %q, stderr %q, requests %q", args, code, out, errs, reqs)
		}
	}
}
