package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"
)

const (
	// forgeToken doesn't have the form of a margit token.
	forgeToken   = "opaque.~+/=token"
	forgeExpires = "2027-01-28T12:00:00Z"
	selfPath     = "/-/forge/v1/repos/acme/app/reviewers/self"

	staleAnswer     = `{"message":"consent value is stale"}`
	noProfileAnswer = `{"message":"only a person with a profile can be listed"}`
)

var (
	oldConsent = strings.Repeat("a", 64)
	newConsent = strings.Repeat("b", 64)

	reviewerCommands = []struct {
		verb, method string
	}{{"opt-in", http.MethodPost}, {"opt-out", http.MethodDelete}}
)

type forgeRequest struct{ method, path, auth, consent, key string }

// fakeForge keeps one listing by the rules of Spec 14 section 6.11.
type fakeForge struct {
	*httptest.Server

	mu       sync.Mutex
	consent  string
	listed   bool
	keys     map[string]bool
	requests []forgeRequest

	// before runs before a request is handled, without mu. It returns true if it
	// answered the request itself.
	before func(w http.ResponseWriter, r *http.Request) bool
	// after runs in place of the answer to a change that was made.
	after func(http.ResponseWriter)
}

func newFakeForge(t *testing.T) *fakeForge {
	t.Helper()
	f := &fakeForge{consent: oldConsent, keys: map[string]bool{}}
	f.Server = httptest.NewTLSServer(f)
	t.Cleanup(f.Close)
	return f
}

func (f *fakeForge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	consent, key := r.Header.Get("Margit-Reviewer-Consent"), r.Header.Get("Idempotency-Key")
	f.mu.Lock()
	f.requests = append(f.requests, forgeRequest{r.Method, r.URL.Path, r.Header.Get("Authorization"), consent, key})
	f.mu.Unlock()
	if f.before != nil && f.before(w, r) {
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method == http.MethodGet {
		_, _ = fmt.Fprintf(w, `{"consent":%q}`, f.consent)
		return
	}
	if consent != f.consent {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, staleAnswer)
		return
	}
	if !f.keys[key] {
		f.keys[key] = true
		f.listed = r.Method == http.MethodPost
		if f.after != nil {
			f.after(w)
			return
		}
	}
	if r.Method == http.MethodDelete {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	_, _ = io.WriteString(w, `{"expires_at":"`+forgeExpires+`"}`)
}

func (f *fakeForge) isListed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listed
}

func (f *fakeForge) all() []forgeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

// writes returns the requests that change the listing.
func (f *fakeForge) writes() []forgeRequest {
	return slices.DeleteFunc(f.all(), func(r forgeRequest) bool { return r.method == http.MethodGet })
}

func (f *fakeForge) vars() map[string]string {
	return map[string]string{"MARGIT_FORGE_HOST": f.URL, "MARGIT_FORGE_TOKEN": forgeToken}
}

// dropReply closes the connection of the request without an answer.
func dropReply(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		t.Error(err)
		return
	}
	_ = conn.Close()
}

// syncBuffer is a buffer that a test can read while a command writes.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// agree is an answer that confirms the question.
const agree = "CODE\n"

// person answers only after the question. CODE in the answer stands for the code in the
// question. Reads continue with then, if it is set.
type person struct {
	answer string
	then   io.Reader
	stderr *syncBuffer // Set by prEnv.
	r      io.Reader
}

func (p *person) Read(b []byte) (int, error) {
	if p.r == nil {
		p.r = strings.NewReader(withCode(p.answer, p.stderr.String()))
		if p.then != nil {
			p.r = io.MultiReader(p.r, p.then)
		}
	}
	return p.r.Read(b)
}

// withCode puts the code of the question in stderr in place of CODE.
func withCode(answer, stderr string) string {
	_, code, _ := strings.Cut(stderr, "\nType ")
	code, _, _ = strings.Cut(code, " to confirm: ")
	return strings.ReplaceAll(answer, "CODE", code)
}

// endless is input without a newline or an end. It counts the bytes read.
type endless struct{ n int }

func (e *endless) Read(b []byte) (int, error) {
	for i := range b {
		b[i] = ' '
	}
	e.n += len(b)
	return len(b), nil
}

// noConfig fails the test if a command looks for hosts.json.
func noConfig(t *testing.T) func() (string, error) {
	t.Helper()
	return func() (string, error) {
		t.Error("the command looked for the stored logins")
		return "", os.ErrNotExist
	}
}

// prEnv is the environment of a command that calls f.
func prEnv(t *testing.T, f *fakeForge, stdin io.Reader, vars map[string]string) (e env, stdout, stderr *syncBuffer) {
	t.Helper()
	stdout, stderr = &syncBuffer{}, &syncBuffer{}
	if p, ok := stdin.(*person); ok {
		p.stderr = stderr
	}
	return env{
		stdin: stdin, stdout: stdout, stderr: stderr,
		getenv:    func(k string) string { return vars[k] },
		configDir: noConfig(t), forgeTransport: f.Client().Transport,
	}, stdout, stderr
}

func runPR(t *testing.T, f *fakeForge, answer string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	e, out, errb := prEnv(t, f, &person{answer: answer}, f.vars())
	code = run(t.Context(), append([]string{"pr", "reviewer"}, args...), e)
	return code, out.String(), errb.String()
}

func shortRetries(t *testing.T) {
	t.Helper()
	old := reviewerRetryDelay
	t.Cleanup(func() { reviewerRetryDelay = old })
	reviewerRetryDelay = time.Millisecond
}

func TestReviewerCommands(t *testing.T) {
	for _, tt := range []struct {
		verb, method, answer string
		json                 bool
		stdout               string
		question             []string
	}{
		{
			"opt-in", http.MethodPost, agree, false, "The forge accepted your opt-in to acme/app, which ends at " + forgeExpires + ".\n",
			[]string{"can then find your handle and assign you", "ends after 30 days", "Writers can still see your assignments after the listing ends"},
		},
		{"opt-in", http.MethodPost, "CODE\r\n", true, `{"expires_at":"` + forgeExpires + `"}` + "\n", nil},
		{"opt-out", http.MethodDelete, "CODE", false, "The forge accepted your withdrawal from acme/app.\n", []string{"This keeps your assignments"}},
		{"opt-out", http.MethodDelete, agree, true, "", nil},
	} {
		f := newFakeForge(t)
		f.listed = tt.method == http.MethodDelete
		args := []string{tt.verb, "acme/app"}
		if tt.json {
			args = append(args, "--json")
		}
		code, out, errs := runPR(t, f, tt.answer, args...)
		if code != 0 || out != tt.stdout || f.isListed() != (tt.method == http.MethodPost) {
			t.Errorf("%v: exit %d, stdout %q, stderr %q, listed %t", args, code, out, errs, f.isListed())
		}
		for _, want := range append(tt.question, "acme/app on "+f.URL) {
			if !strings.Contains(errs, want) {
				t.Errorf("%v: the question %q lacks %q", args, errs, want)
			}
		}
		reqs := f.all()
		if len(reqs) != 2 || reqs[0].method != http.MethodGet || reqs[1].method != tt.method || reqs[1].consent != oldConsent || reqs[1].key == "" {
			t.Errorf("%v: requests %+v", args, reqs)
		}
		for _, r := range reqs {
			if r.path != selfPath || r.auth != "Bearer "+forgeToken {
				t.Errorf("%v: request %+v", args, r)
			}
		}
	}
}

// Each decision gets a key of its own, because the forge answers a used one as a retry.
func TestReviewerNewKey(t *testing.T) {
	f := newFakeForge(t)
	for _, verb := range []string{"opt-in", "opt-out", "opt-in"} {
		if code, _, errs := runPR(t, f, agree, verb, "acme/app"); code != 0 {
			t.Fatalf("%s: exit %d: %s", verb, code, errs)
		}
	}
	if w := f.writes(); len(w) != 3 || w[0].key == w[1].key || w[1].key == w[2].key || w[0].key == w[2].key {
		t.Errorf("writes %+v", w)
	}
	if !f.isListed() {
		t.Error("the second opt-in changed nothing")
	}
}

func TestReviewerDeclined(t *testing.T) {
	for _, c := range reviewerCommands {
		for _, answer := range []string{"", "\n", "n\n", "y\n", "yes\n", "\nCODE\n", " CODE\n", "CODE \n", "CODECODE\n"} {
			f := newFakeForge(t)
			code, out, errs := runPR(t, f, answer, c.verb, "acme/app")
			if code != 1 || out != "" || !strings.Contains(errs, "nothing was sent") || len(f.writes()) != 0 {
				t.Errorf("%s, answer %q: exit %d, stdout %q, stderr %q, writes %+v", c.verb, answer, code, out, errs, f.writes())
			}
		}
	}
}

// Storage's pair is set too, and noConfig reports a read of the stored logins.
func TestReviewerUsage(t *testing.T) {
	f := newFakeForge(t)
	storage := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the command called storage")
	}))
	defer storage.Close()
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the command sent a request without TLS")
	}))
	defer plain.Close()

	for _, tt := range []struct {
		name string
		set  map[string]string
		args []string
		want string
	}{
		{"no forge host", map[string]string{"MARGIT_FORGE_HOST": ""}, nil, "needs both"},
		{"no forge token", map[string]string{"MARGIT_FORGE_TOKEN": ""}, nil, "needs both"},
		{"neither", map[string]string{"MARGIT_FORGE_HOST": "", "MARGIT_FORGE_TOKEN": ""}, nil, "needs both"},
		{"flag", nil, []string{"--host", storage.URL}, "--host"},
		{"flag with the forge's host", nil, []string{"--host", f.URL}, "--host"},
		{"empty flag", nil, []string{"--host="}, "--host"},
		{"loopback http", map[string]string{"MARGIT_FORGE_HOST": plain.URL}, nil, "https://"},
		{"http", map[string]string{"MARGIT_FORGE_HOST": "http://forge.example.com"}, nil, "https://"},
		{"path", map[string]string{"MARGIT_FORGE_HOST": f.URL + "/x"}, nil, "https://"},
		{"token as the host", map[string]string{"MARGIT_FORGE_HOST": forgeToken}, nil, "https://"},
		{"token with a newline", map[string]string{"MARGIT_FORGE_TOKEN": forgeToken + "\n"}, nil, "malformed access token"},
	} {
		for _, c := range reviewerCommands {
			vars := f.vars()
			vars["MARGIT_HOST"], vars["MARGIT_TOKEN"] = storage.URL, "mgt_storage"
			for k, v := range tt.set {
				vars[k] = v
			}
			e, out, errb := prEnv(t, f, &person{answer: agree}, vars)
			code := run(t.Context(), append([]string{"pr", "reviewer", c.verb, "acme/app"}, tt.args...), e)
			if errs := errb.String(); code != 2 || out.String() != "" || !strings.Contains(errs, tt.want) || strings.Contains(errs, forgeToken) {
				t.Errorf("%s, %s: exit %d, stderr %q", tt.name, c.verb, code, errs)
			}
		}
	}
	for _, c := range reviewerCommands {
		code, out, errs := runPR(t, f, agree, c.verb, "acme")
		if code != 2 || out != "" || !strings.Contains(errs, `"acme" is not <org>/<repo>`) {
			t.Errorf("%s without a repository: exit %d, stdout %q, stderr %q", c.verb, code, out, errs)
		}
	}
	if reqs := f.all(); len(reqs) != 0 {
		t.Errorf("the forge got %+v", reqs)
	}
}

func TestReviewerCredentials(t *testing.T) {
	f := newFakeForge(t)
	storage := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the command called storage")
	}))
	defer storage.Close()
	// noConfig reports a read of the stored logins, whichever hosts they are for.
	for _, c := range reviewerCommands {
		vars := f.vars()
		vars["MARGIT_HOST"], vars["MARGIT_TOKEN"] = storage.URL, "mgt_storage"
		e, _, errb := prEnv(t, f, &person{answer: agree}, vars)
		if code := run(t.Context(), []string{"pr", "reviewer", c.verb, "acme/app"}, e); code != 0 {
			t.Errorf("%s: exit %d: %s", c.verb, code, errb)
		}
	}
	for _, r := range f.all() {
		if r.auth != "Bearer "+forgeToken {
			t.Errorf("%s with %q", r.method, r.auth)
		}
	}
}

func TestReviewerRedirect(t *testing.T) {
	other := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the redirect was followed")
	}))
	defer other.Close()
	for _, c := range reviewerCommands {
		for _, method := range []string{http.MethodGet, c.method} {
			f := newFakeForge(t)
			f.before = func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method == method {
					http.Redirect(w, r, other.URL+selfPath, http.StatusTemporaryRedirect)
				}
				return r.Method == method
			}
			code, out, errs := runPR(t, f, agree, c.verb, "acme/app")
			unknown := strings.Contains(errs, "the outcome is unknown")
			if code != 1 || out != "" || unknown != (method == c.method) || len(f.writes()) > 1 {
				t.Errorf("%s, %s redirected: exit %d, stderr %q, writes %+v", c.verb, method, code, errs, f.writes())
			}
		}
	}
}

func TestReviewerNoProfile(t *testing.T) {
	f := newFakeForge(t)
	f.before = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodGet {
			return false
		}
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = io.WriteString(w, noProfileAnswer)
		return true
	}
	code, out, errs := runPR(t, f, agree, "opt-in", "acme/app")
	if code != 1 || out != "" || !strings.Contains(errs, "changed nothing: only a person with a profile can be listed") || len(f.writes()) != 1 {
		t.Errorf("exit %d, stdout %q, stderr %q, writes %+v", code, out, errs, f.writes())
	}
}

// The GET is held past a restore, which replaces the CSRF key, and answered after it. The
// old decision must not get the new value, so nothing is asked or sent before that answer
// (docs/adr/0097-reviewer-consent-after-restore.md).
func TestReviewerDelayedConsent(t *testing.T) {
	for _, c := range reviewerCommands {
		for _, answer := range []string{agree, "n\n"} {
			t.Run(c.verb+" "+strings.TrimSpace(answer), func(t *testing.T) {
				f := newFakeForge(t)
				held, release := make(chan struct{}), make(chan struct{})
				f.before = func(_ http.ResponseWriter, r *http.Request) bool {
					if r.Method == http.MethodGet {
						close(held)
						<-release
					}
					return false
				}
				stdin, person := io.Pipe()
				defer func() { _ = person.Close() }()
				e, out, errb := prEnv(t, f, stdin, f.vars())
				done := make(chan int, 1)
				go func() { done <- run(t.Context(), []string{"pr", "reviewer", c.verb, "acme/app"}, e) }()

				<-held
				time.Sleep(50 * time.Millisecond)
				if errb.String() != "" || len(f.writes()) != 0 {
					t.Errorf("before the reply: stderr %q, writes %+v", errb, f.writes())
				}
				f.mu.Lock()
				f.consent = newConsent
				f.mu.Unlock()
				close(release)

				for deadline := time.Now().Add(10 * time.Second); !strings.HasSuffix(errb.String(), " to confirm: "); time.Sleep(time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatalf("no question after the reply: %q", errb)
					}
				}
				time.Sleep(50 * time.Millisecond)
				if w := f.writes(); len(w) != 0 {
					t.Errorf("before the answer: writes %+v", w)
				}
				if _, err := io.WriteString(person, withCode(answer, errb.String())); err != nil {
					t.Fatal(err)
				}
				code, w := <-done, f.writes()
				if answer == "n\n" {
					if code != 1 || len(w) != 0 {
						t.Errorf("declined: exit %d, writes %+v", code, w)
					}
					return
				}
				if code != 0 || out.String() == "" || len(w) != 1 || w[0].consent != newConsent {
					t.Errorf("confirmed: exit %d, stderr %q, writes %+v", code, errb, w)
				}
			})
		}
	}
}

// The answer is in stdin before the GET is answered, which happens after a restore. Neither
// a yes nor the code of an earlier question confirms the new one.
func TestReviewerPrefilledAnswer(t *testing.T) {
	for _, c := range reviewerCommands {
		f := newFakeForge(t)
		_, _, errs := runPR(t, f, "n\n", c.verb, "acme/app")
		for _, answer := range []string{"y\n", "yes\n", "yes", strings.Repeat("yes\n", 100), withCode(agree, errs)} {
			held, release := make(chan struct{}), make(chan struct{})
			f.before = func(_ http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodGet {
					close(held)
					<-release
				}
				return false
			}
			e, out, errb := prEnv(t, f, strings.NewReader(answer), f.vars())
			done := make(chan int, 1)
			go func() { done <- run(t.Context(), []string{"pr", "reviewer", c.verb, "acme/app"}, e) }()
			<-held
			f.mu.Lock()
			f.consent = newConsent
			f.mu.Unlock()
			close(release)

			if code := <-done; code != 1 || out.String() != "" || !strings.Contains(errb.String(), "nothing was sent") || len(f.writes()) != 0 {
				t.Errorf("%s, answer %q: exit %d, stderr %q, writes %+v", c.verb, answer, code, errb, f.writes())
			}
		}
	}
}

// The code arrives, but the read fails or the line never ends.
func TestReviewerBadInput(t *testing.T) {
	for _, c := range reviewerCommands {
		long := &endless{}
		for _, tt := range []struct {
			then io.Reader
			want string
		}{
			{iotest.ErrReader(errors.New("input failed")), "reading the answer failed: input failed"},
			{iotest.ErrReader(io.ErrUnexpectedEOF), "reading the answer failed"},
			{long, "not confirmed"},
		} {
			f := newFakeForge(t)
			e, out, errb := prEnv(t, f, &person{answer: "CODE", then: tt.then}, f.vars())
			code := run(t.Context(), []string{"pr", "reviewer", c.verb, "acme/app"}, e)
			if code != 1 || out.String() != "" || !strings.Contains(errb.String(), tt.want) || len(f.writes()) != 0 {
				t.Errorf("%s, want %q: exit %d, stderr %q, writes %+v", c.verb, tt.want, code, errb, f.writes())
			}
		}
		if long.n == 0 || long.n > maxAnswer {
			t.Errorf("%s: read %d bytes of endless input", c.verb, long.n)
		}
	}
}

// A first send with a stale value changed nothing, and the command sends no second one,
// because only the person can decide on a new value.
func TestReviewerStaleFirstSend(t *testing.T) {
	for _, c := range reviewerCommands {
		f := newFakeForge(t)
		f.listed = c.method == http.MethodDelete
		before := f.listed
		f.before = func(_ http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodGet {
				f.mu.Lock()
				defer f.mu.Unlock()
				f.consent = newConsent
			}
			return false
		}
		code, out, errs := runPR(t, f, agree, c.verb, "acme/app")
		if code != 1 || out != "" || !strings.Contains(errs, "changed nothing") || !strings.Contains(errs, "consent value is stale") ||
			strings.Contains(errs, "unknown") || len(f.all()) != 2 || f.isListed() != before {
			t.Errorf("%s: exit %d, stderr %q, requests %+v", c.verb, code, errs, f.all())
		}

		// The person decides again, and gets a new value and a new key.
		f.before = nil
		if code, _, errs := runPR(t, f, agree, c.verb, "acme/app"); code != 0 {
			t.Errorf("%s again: exit %d: %s", c.verb, code, errs)
		}
		if w := f.writes(); len(w) != 2 || w[1].consent != newConsent || w[0].key == w[1].key || f.isListed() == before {
			t.Errorf("%s again: writes %+v", c.verb, w)
		}
	}
}

// The first send takes effect and its reply is lost, so the command repeats it.
func TestReviewerLostReply(t *testing.T) {
	shortRetries(t)
	for _, c := range reviewerCommands {
		for _, stale := range []bool{false, true} {
			f := newFakeForge(t)
			f.listed = c.method == http.MethodDelete
			before := f.listed
			f.after = func(w http.ResponseWriter) {
				if stale {
					f.consent = newConsent // The key is replaced without a restore.
				}
				dropReply(t, w)
			}
			code, out, errs := runPR(t, f, agree, c.verb, "acme/app")
			w := f.writes()
			if len(w) != 2 || w[0] != w[1] || w[0].consent != oldConsent || len(f.all()) != 3 {
				t.Errorf("%s, stale %t: requests %+v", c.verb, stale, f.all())
			}
			if strings.Count(errs, " to confirm: ") != 1 || f.isListed() == before {
				t.Errorf("%s, stale %t: stderr %q, listed %t", c.verb, stale, errs, f.isListed())
			}
			if !stale {
				if code != 0 || out == "" {
					t.Errorf("%s: exit %d, stdout %q, stderr %q", c.verb, code, out, errs)
				}
				continue
			}
			if code != 1 || out != "" || !strings.Contains(errs, "it is unknown whether an earlier send took effect") ||
				!strings.Contains(errs, "consent value is stale") || strings.Contains(errs, "changed nothing") {
				t.Errorf("%s after a new key: exit %d, stdout %q, stderr %q", c.verb, code, out, errs)
			}
		}
	}
}

func TestReviewerUnknown(t *testing.T) {
	shortRetries(t)
	for _, tt := range []struct {
		status, sends int // Status 0 drops the reply.
	}{{0, 3}, {200, 3}, {429, 3}, {500, 3}, {503, 3}, {401, 1}, {403, 1}, {409, 1}} {
		for _, c := range reviewerCommands {
			if tt.status == http.StatusOK && c.method == http.MethodPost {
				continue // An empty 200 is covered by the DELETE, which expects a 204.
			}
			f := newFakeForge(t)
			f.before = func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodGet {
					return false
				}
				if tt.status == 0 {
					dropReply(t, w)
				} else {
					w.WriteHeader(tt.status)
				}
				return true
			}
			code, out, errs := runPR(t, f, agree, c.verb, "acme/app")
			w := f.writes()
			if code != 1 || out != "" || !strings.Contains(errs, "you may be listed in acme/app or not") || !strings.Contains(errs, "the outcome is unknown") || len(w) != tt.sends {
				t.Errorf("%s, status %d: exit %d, stderr %q, writes %+v", c.verb, tt.status, code, errs, w)
			}
			for _, r := range w {
				if r != w[0] {
					t.Errorf("%s, status %d: the retry %+v differs from %+v", c.verb, tt.status, r, w[0])
				}
			}
		}
	}
}

// main catches an interrupt, so the command itself has to end each wait.
func TestReviewerInterrupted(t *testing.T) {
	for _, tt := range []struct {
		name, answer, until, want string
		writes                    int
	}{
		{"question", "", " to confirm: ", "nothing was sent", 0},
		{"retry", agree, "Sending the same request again", "you may be listed in acme/app or not", 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeForge(t)
			f.after = func(w http.ResponseWriter) { dropReply(t, w) }
			silent, w := io.Pipe()
			defer func() { _ = w.Close() }()
			e, _, errb := prEnv(t, f, &person{answer: tt.answer, then: silent}, f.vars())
			ctx, interrupt := context.WithCancel(t.Context())
			defer interrupt()
			done := make(chan int, 1)
			go func() { done <- run(ctx, []string{"pr", "reviewer", "opt-in", "acme/app"}, e) }()
			for deadline := time.Now().Add(10 * time.Second); !strings.Contains(errb.String(), tt.until); time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("stderr %q lacks %q", errb, tt.until)
				}
			}
			interrupt()
			select {
			case code := <-done:
				if code != 1 || !strings.Contains(errb.String(), tt.want) || len(f.writes()) != tt.writes {
					t.Errorf("exit %d, stderr %q, writes %+v", code, errb, f.writes())
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the command didn't end")
			}
		})
	}
}

// Without the notice, the person agreed to nothing.
func TestReviewerWriteFailure(t *testing.T) {
	f := newFakeForge(t)
	e, _, _ := prEnv(t, f, &person{answer: agree}, f.vars())
	e.stderr = failWriter{}
	if code := run(t.Context(), []string{"pr", "reviewer", "opt-in", "acme/app"}, e); code != 1 || len(f.writes()) != 0 {
		t.Errorf("exit %d, writes %+v", code, f.writes())
	}
	for _, args := range [][]string{{"opt-in", "acme/app"}, {"opt-in", "acme/app", "--json"}, {"opt-out", "acme/app"}} {
		e, _, errb := prEnv(t, f, &person{answer: agree}, f.vars())
		e.stdout = failWriter{}
		if code := run(t.Context(), append([]string{"pr", "reviewer"}, args...), e); code != 1 || !strings.Contains(errb.String(), "the forge accepted the request") {
			t.Errorf("%v: exit %d, stderr %q", args, code, errb)
		}
	}
}
