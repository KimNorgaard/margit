package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	commentCrash  = 13
	commentText   = "café <fix>\r\n\x1b[2J"
	commentParent = "01JF0000000000000000000044"
	commentID     = "01JF0000000000000000000045"
)

// Offset the exit code to distinguish the CLI from a failed test process.
func exitCommentProcess(code int) {
	os.Exit(10 + code) //nolint:forbidigo,revive // Only the child exits, without running cleanup.
}

type commentOutput struct {
	io.Writer
	fault string
}

func (o commentOutput) Write(p []byte) (int, error) {
	if (o.fault == "registration" || o.fault == "superseded" || o.fault == "canceled") && bytes.Contains(p, []byte(" refused: ")) {
		return 0, io.ErrClosedPipe
	}
	notice := bytes.Contains(p, []byte("margit pr retry "))
	if o.fault == "notice" && notice || o.fault == "prompt" && bytes.Contains(p, []byte(" to confirm: ")) {
		return 0, io.ErrClosedPipe
	}
	if o.fault == "before send" && notice || o.fault == "before output" {
		exitCommentProcess(commentCrash)
	}
	n, err := o.Writer.Write(p)
	if o.fault == "after output" && err == nil {
		exitCommentProcess(commentCrash)
	}
	return n, err
}

// Isolate the test roots from the other commands. Storage, including a token
// exchange during refresh, uses the system trust store in the CLI.
func TestPRCommentProcess(t *testing.T) {
	dir := os.Getenv("MARGIT_TEST_COMMENT_DIR")
	if dir == "" {
		return
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(os.Getenv("MARGIT_TEST_CA"))) {
		t.Fatal("no test certificate")
	}
	x509.SetFallbackRoots(roots)
	fault := os.Getenv("MARGIT_TEST_FAULT")
	stderr := &syncBuffer{}
	e := env{
		stdin:  &person{answer: os.Getenv("MARGIT_TEST_ANSWER"), stderr: stderr},
		stdout: os.Stdout, stderr: io.MultiWriter(stderr, os.Stderr),
		getenv: os.Getenv, configDir: func() (string, error) { return dir, nil },
	}
	if len(os.Args) > 3 && os.Args[3] == prEdit {
		path := strings.NewReader(filepath.Join(dir, "comment") + "\r\n")
		e.stdin = io.MultiReader(editPathAnswer{path, stderr}, e.stdin)
	}
	switch fault {
	case "before output", "after output":
		e.stdout = commentOutput{e.stdout, fault}
	case "failed output":
		e.stdout = failWriter{}
	case "before send", "prompt", "notice", "registration", "superseded", "canceled":
		e.stderr = commentOutput{e.stderr, fault}
	}
	code := run(t.Context(), append([]string{"pr"}, os.Args[3:]...), e)
	exitCommentProcess(code)
}

type commentPost struct{ key, intent, body string }

type commentCLI struct {
	t              *testing.T
	dir            string
	storage, forge *httptest.Server
	vars           map[string]string
	args           []string

	mu     sync.Mutex
	fault  string
	checks string
	posts  []commentPost
}

func newCommentCLI(t *testing.T) *commentCLI {
	t.Helper()
	c := &commentCLI{t: t, dir: t.TempDir()}
	c.storage = httptest.NewTLSServer(http.HandlerFunc(c.readStorage))
	t.Cleanup(c.storage.Close)
	c.forge = httptest.NewTLSServer(http.HandlerFunc(c.writeForge))
	t.Cleanup(c.forge.Close)
	c.vars = map[string]string{
		"MARGIT_HOST": c.storage.URL, "MARGIT_TOKEN": "mgt_xQ",
		"MARGIT_FORGE_HOST": c.forge.URL, "MARGIT_FORGE_TOKEN": forgeToken,
	}
	body := filepath.Join(c.dir, "comment")
	if err := os.WriteFile(body, []byte(commentText), 0o600); err != nil {
		t.Fatal(err)
	}
	c.args = []string{"comment", "acme/app", pullID, approveVersion, "--body-file", body, "--parent-id", commentParent}
	return c
}

func (c *commentCLI) readStorage(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r.URL.Path == "/-/auth/token" {
		c.checks += "refresh "
		if r.FormValue("subject_token") != "idt-refresh" || r.Header.Get("Authorization") != "" {
			c.t.Error("wrong credential at exchange")
		}
		writeTestJSON(w, map[string]string{"access_token": "mgt_xQ", "token_type": "Bearer"})
		return
	}
	if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer mgt_xQ" {
		c.t.Error("wrong method or token at storage")
	}
	switch r.URL.Path {
	case "/-/api/v1/caller":
		c.checks += "caller "
		id := aliceAccount
		if c.fault == "changed account" {
			id = activeEvent
		}
		if c.fault == "bad account" {
			id = "invalid"
		}
		writeTestJSON(w, map[string]string{"kind": "human", "account_id": id, "subject": aliceSubject})
	case "/-/api/v1/repos/acme/app":
		c.checks += "repo "
		id := statusRepo
		if c.fault == "changed repo" {
			id = activeEvent
		}
		if c.fault == "bad repo" {
			id = "invalid"
		}
		writeTestJSON(w, map[string]string{"id": id, "org": "acme", "name": "app"})
	default:
		c.t.Errorf("storage got %s", r.URL)
	}
}

func (c *commentCLI) writeForge(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+forgeToken {
		c.t.Error("wrong token at forge")
	}
	w.Header().Set("X-Request-ID", accountReqID)
	if r.Method == http.MethodGet && r.URL.Path == "/-/forge/v1/repos/acme/app/write-intent/checked" {
		c.checks += "intent "
		if r.Header.Get("Margit-Expected-Account-ID") != aliceAccount || r.Header.Get("Margit-Expected-Repository-ID") != statusRepo {
			c.t.Error("sent different IDs to the forge")
		}
		switch c.fault {
		case "mismatch":
			w.WriteHeader(409)
			_, _ = io.WriteString(w, `{"message":"write identity mismatch"}`)
		case "old forge":
			writeTestJSON(w, map[string]string{"intent": oldConsent})
		case "stale", "restored":
			writeTestJSON(w, map[string]string{"checked_intent": newConsent})
		default:
			writeTestJSON(w, map[string]string{"checked_intent": oldConsent})
		}
		return
	}
	wantID := []byte(strconv.Quote(pullID))
	switch c.args[0] {
	case prOpen:
		wantID = nil
		if r.Method != http.MethodPost || r.RequestURI != pullPath {
			c.t.Errorf("unexpected forge request %s %s", r.Method, r.URL)
		}
	case prAssign, prUnassign:
		c.checkAssignment(r)
	case prEdit, prClose, prRefresh, prMerge:
		if c.args[0] == prEdit && r.Method == http.MethodGet && r.RequestURI == pullPath+"/"+pullID {
			c.readEdit(w)
			return
		}
		suffix := map[string]string{prClose: "/close", prEdit: "/description", prRefresh: "/versions", prMerge: "/merge"}[c.args[0]]
		if r.Method != http.MethodPost || r.RequestURI != pullPath+"/"+pullID+suffix {
			c.t.Errorf("unexpected forge request %s %s", r.Method, r.URL)
		}
	default:
		if r.Method != http.MethodPost || r.URL.Path != pullPath+"/"+pullID+"/comments" {
			c.t.Errorf("unexpected forge request %s %s", r.Method, r.URL)
			return
		}
	}
	body, err := io.ReadAll(r.Body)
	p := commentPost{r.Header.Get("Idempotency-Key"), r.Header.Get("Margit-Write-Intent"), string(body)}
	if !approvalID.MatchString(p.key) {
		c.t.Error("sent an invalid idempotency key")
		return
	}
	var rec prWriteRecord
	saved, readErr := os.ReadFile(c.path(p.key))
	if err != nil || readErr != nil || json.Unmarshal(saved, &rec) != nil ||
		rec.Command != c.args[0] || !bytes.Equal(rec.PullRequestID, wantID) || rec.Key != p.key || rec.Intent != p.intent || rec.Body != p.body || rec.State["kind"] != prPending ||
		bytes.Contains(saved, []byte(forgeToken)) || bytes.Contains(saved, []byte("mgt_xQ")) {
		c.t.Errorf("wrong record at send: body %v, record %v", err, readErr)
	}
	c.posts = append(c.posts, p)
	switch c.fault {
	case "lost":
		dropReply(c.t, w)
	case "denied":
		w.WriteHeader(403)
		_, _ = io.WriteString(w, `{"message":"sensitive detail"}`)
	case "stale":
		w.WriteHeader(409)
		_, _ = io.WriteString(w, `{"message":"intent value is stale"}`)
	case "reused":
		w.WriteHeader(409)
		_, _ = io.WriteString(w, `{"message":"the Idempotency-Key was used for another request"}`)
	default:
		switch c.args[0] {
		case prAssign, prUnassign:
			c.answerAssignment(w)
		case prEdit, prClose:
			c.answerPullChange(w)
		case prOpen, prRefresh:
			c.answerOpenRefresh(w)
		case prMerge:
			c.answerMerge(w)
		default:
			w.WriteHeader(201)
			writeTestJSON(w, commentReply())
		}
	}
}

func commentReply() map[string]any {
	return map[string]any{"id": commentID, "body": commentText, "parent_id": commentParent, "created_at": forgeExpires}
}

func (c *commentCLI) path(key string) string {
	return filepath.Join(c.dir, "margit", "pr-writes", key+".json")
}

func (c *commentCLI) run(want int, fault, answer string, args ...string) (stdout, stderr string) {
	c.t.Helper()
	c.mu.Lock()
	c.fault, c.checks = fault, ""
	c.mu.Unlock()

	ctx, cancel := context.WithTimeout(c.t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestPRCommentProcess$", "--"}, args...)...)
	// The TLS test servers share a certificate.
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.storage.Certificate().Raw})
	cmd.Env = append(os.Environ(), "GODEBUG=x509usefallbackroots=1", "GORACE=atexit_sleep_ms=0", "MARGIT_TEST_CA="+string(cert),
		"MARGIT_TEST_COMMENT_DIR="+c.dir, "MARGIT_TEST_FAULT="+fault, "MARGIT_TEST_ANSWER="+answer)
	for k, v := range c.vars {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	err := cmd.Run()
	// The subprocess can exit while the server is finishing its request.
	c.mu.Lock()
	defer c.mu.Unlock()
	if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 10+want {
		c.t.Fatalf("%s %s: %v, want exit %d, stdout %q, stderr %q", args[0], fault, err, want, out.String(), errs.String())
	}
	for _, s := range []string{"mgt_xQ", forgeToken, accountReqID, "sensitive detail", oldConsent, newConsent} {
		if strings.Contains(errs.String()+out.String(), s) {
			c.t.Errorf("%s: exposed private data", fault)
		}
	}
	return out.String(), errs.String()
}

func (c *commentCLI) saved(kind string) string {
	c.t.Helper()
	files, err := filepath.Glob(c.path("*"))
	if err != nil || len(files) != 1 {
		c.t.Fatalf("want one %s record, got %v, %v", kind, files, err)
	}
	key := strings.TrimSuffix(filepath.Base(files[0]), ".json")
	data, err := os.ReadFile(files[0])
	a, decodeErr := decodePRWrite(data, key)
	if err != nil || decodeErr != nil || a.State.Kind != kind || a.Command != c.args[0] ||
		a.Command == prComment && (a.Body != commentText || a.ParentID != commentParent) ||
		(a.Command == prAssign || a.Command == prUnassign) && a.Handle != assignmentHandle ||
		a.AccountID != aliceAccount || a.RepositoryID != statusRepo || a.StorageOrigin != c.storage.URL || a.ForgeOrigin != c.forge.URL {
		c.t.Fatalf("want %s, got %+v: %v, %v", kind, a.State, err, decodeErr)
	}
	return key
}

func (c *commentCLI) removed(key string) {
	c.t.Helper()
	if _, err := os.Stat(c.path(key)); !errors.Is(err, os.ErrNotExist) {
		c.t.Errorf("after cleanup: %v", err)
	}
}

func TestPRComment(t *testing.T) {
	c := newCommentCLI(t)
	idp := newFakeIdP(t)
	idp.mu.Lock()
	idp.refreshToken = "r1"
	idp.mu.Unlock()
	writeHosts(t, c.dir, map[string]*entry{c.storage.URL: {RefreshToken: "r1", TokenEndpoint: idp.srv.URL + "/token", ClientID: "cli"}})
	c.vars["MARGIT_HOST"], c.vars["MARGIT_TOKEN"] = "", ""
	out, errs := c.run(0, "", agree, append(c.args, "--json")...)
	checkPRJSON(t, out, commentReply())
	if c.checks != "refresh caller repo intent " || len(c.posts) != 1 || readHosts(t, c.dir)[c.storage.URL].RefreshToken != "r2" {
		t.Fatalf("checks %q, posts %v", c.checks, c.posts)
	}
	p := c.posts[0]
	checkPRJSON(t, p.body, map[string]any{"version_id": approveVersion, "body": commentText, "parent_id": commentParent})
	for _, s := range []string{
		c.storage.URL, c.forge.URL, "acme/app", statusRepo, aliceAccount, pullID, approveVersion, commentParent,
		strconv.QuoteToASCII(commentText), "margit pr retry " + p.key + " --host '" + c.storage.URL + "'",
	} {
		if !strings.Contains(errs, s) {
			t.Errorf("stderr %q lacks %q", errs, s)
		}
	}
	c.removed(p.key)
}

func TestPRCommentRetry(t *testing.T) {
	c := newCommentCLI(t)
	out, errs := c.run(1, "lost", agree, c.args...)
	key := c.saved(prPending)
	if out != "" || !strings.Contains(errs, "outcome is unknown") || len(c.posts) != 1 || c.posts[0].intent != oldConsent {
		t.Fatalf("lost reply: %q, %q, %v", out, errs, c.posts)
	}
	if err := os.Remove(c.args[5]); err != nil {
		t.Fatal(err)
	}
	retry := []string{"retry", key, "--host", c.storage.URL + "/"}
	_, errs = c.run(1, "stale", agree, retry...)
	if !strings.Contains(errs, "outcome is unknown") || len(c.posts) != 2 || c.posts[1] != c.posts[0] || c.saved(prStale) != key {
		t.Fatalf("retry replaced the intent or request: %q, %v", errs, c.posts)
	}
	_, errs = c.run(1, "restored", withCode(agree, errs), retry...)
	if !strings.Contains(errs, "duplicate") || !strings.Contains(errs, "outcome is unknown") || c.saved(prStale) != key || len(c.posts) != 2 {
		t.Fatalf("old code: %q, %v", errs, c.posts)
	}
	out, errs = c.run(0, "restored", agree, retry...)
	want := c.posts[0]
	want.intent = newConsent
	if out != "comment:  "+commentID+"\n" || !strings.Contains(errs, "duplicate") || !strings.Contains(errs, strconv.QuoteToASCII(commentText)) ||
		c.checks != "caller repo intent " || len(c.posts) != 3 || c.posts[2] != want {
		t.Errorf("reconfirmed: %q, %q, %v", out, errs, c.posts)
	}
	c.removed(key)
}

func TestPRCommentStopped(t *testing.T) {
	c := newCommentCLI(t)
	_, errs := c.run(1, "stale", agree, c.args...)
	if !strings.Contains(errs, "refused") || strings.Contains(errs, "unknown") || len(c.posts) != 1 {
		t.Fatalf("first stale: %q", errs)
	}
	c.removed(c.posts[0].key)
	_, errs = c.run(1, "denied", agree, c.args...)
	key := c.saved(prPending)
	if !strings.Contains(errs, "outcome is unknown") || key == c.posts[0].key {
		t.Fatalf("lost access: %q", errs)
	}
	for _, fault := range []string{"reused", ""} {
		out, errs := c.run(1, fault, agree, "retry", key)
		if out != "" || !strings.Contains(errs, "refused") || !strings.Contains(errs, "outcome is unknown") ||
			c.saved(prStopped) != key || len(c.posts) != 3 || fault == "" && c.checks != "" {
			t.Fatalf("stopped: %q, %q, %q, %v", out, errs, c.checks, c.posts)
		}
	}
}

func TestPRCommentIdentity(t *testing.T) {
	c := newCommentCLI(t)
	for _, fault := range []string{"mismatch", "old forge", "bad account", "bad repo"} {
		_, errs := c.run(1, fault, agree, c.args...)
		if strings.Contains(errs, "to confirm") || len(c.posts) != 0 || fault == "mismatch" && c.checks != "caller repo intent " {
			t.Errorf("%s: checks %q, stderr %q", fault, c.checks, errs)
		}
	}
	c.run(1, "lost", agree, c.args...)
	key := c.saved(prPending)
	for _, fault := range []string{"changed account", "changed repo", "mismatch"} {
		_, errs := c.run(1, fault, agree, "retry", key)
		if strings.Contains(errs, "to confirm") || !strings.Contains(errs, "outcome is unknown") || len(c.posts) != 1 || c.saved(prPending) != key {
			t.Errorf("%s: checks %q, stderr %q", fault, c.checks, errs)
		}
	}
}

func TestPRCommentDestinations(t *testing.T) {
	c := newCommentCLI(t)
	c.run(1, "lost", agree, c.args...)
	key := c.saved(prPending)

	// A helper could disclose a token before the first network request.
	marker := filepath.Join(c.dir, "called")
	if err := os.WriteFile(filepath.Join(c.dir, "docker-credential-probe"), []byte("#!/bin/sh\n: > \"$MARGIT_TEST_COMMENT_DIR/called\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	c.vars["PATH"] = c.dir
	c.vars["MARGIT_TOKEN"] = ""
	other := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("contacted another origin") }))
	t.Cleanup(other.Close)
	httpHost := strings.Replace(c.storage.URL, "https:", "http:", 1)
	writeHosts(t, c.dir, map[string]*entry{c.storage.URL: {CredentialStore: "probe"}, other.URL: {CredentialStore: "probe"}, httpHost: {CredentialStore: "probe"}})
	for _, tc := range []struct {
		storage, forge, token string
		retry                 bool
	}{
		{c.storage.URL, c.storage.URL + "/", forgeToken, false},
		{httpHost, c.forge.URL, forgeToken, false},
		{c.storage.URL, httpHost, forgeToken, false},
		{c.storage.URL, c.forge.URL, "bad token", false},
		{other.URL, c.forge.URL, forgeToken, true},
		{c.storage.URL, other.URL, forgeToken, true},
	} {
		c.vars["MARGIT_HOST"], c.vars["MARGIT_FORGE_HOST"], c.vars["MARGIT_FORGE_TOKEN"] = tc.storage, tc.forge, tc.token
		args, code := c.args, 2
		if tc.retry {
			args, code = []string{"retry", key}, 1
		}
		_, errs := c.run(code, "", agree, args...)
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) || c.checks != "" || len(c.posts) != 1 || strings.Contains(errs, "to confirm") {
			t.Fatalf("contacted a host or helper: %v, %q, %q", err, c.checks, errs)
		}
	}
}

func TestPRCommentInvalid(t *testing.T) {
	c := newCommentCLI(t)
	for _, args := range [][]string{c.args[:4], append(c.args, "--parent-id", "bad"), {"retry", "../x"}, {"retry", pullID, "--body-file", c.args[5]}} {
		c.run(2, "", agree, args...)
	}
	// Under 16 KiB as a file, over it once encoded.
	if err := os.WriteFile(c.args[5], bytes.Repeat([]byte{'"'}, 9000), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, errs := c.run(2, "", agree, c.args...); strings.Contains(errs, "to confirm") {
		t.Fatal("asked to confirm an oversized request")
	}
	if err := os.WriteFile(c.args[5], []byte(commentText), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, fault := range []string{"prompt", "notice"} {
		c.run(1, fault, agree, c.args...)
	}
	key := c.saved(prPending)
	if len(c.posts) != 0 {
		t.Fatal("sent without a prompt or notice")
	}
	_, errs := c.run(1, "failed output", agree, "retry", key)
	if !strings.Contains(errs, "recorded") || strings.Contains(errs, "unknown") || c.saved(prPending) != key || len(c.posts) != 1 {
		t.Errorf("failed output: %q, %v", errs, c.posts)
	}
}

func TestPRCommentCrash(t *testing.T) {
	c := newCommentCLI(t)
	c.run(commentCrash, "before send", agree, c.args...)
	key := c.saved(prPending)
	if len(c.posts) != 0 {
		t.Fatal("sent before the retry command")
	}
	for _, fault := range []string{"before output", "after output"} {
		out, _ := c.run(commentCrash, fault, agree, "retry", key)
		if (out != "") != (fault == "after output") || c.saved(prPending) != key {
			t.Fatalf("%s: stdout %q", fault, out)
		}
	}
	c.run(0, "", agree, "retry", key)
	if len(c.posts) != 3 || c.posts[0].key != key || c.posts[0] != c.posts[1] || c.posts[0] != c.posts[2] {
		t.Errorf("retried with different requests: %v", c.posts)
	}
	c.removed(key)
}
