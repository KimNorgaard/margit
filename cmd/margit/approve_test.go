package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	approvePull    = "01JF0000000000000000000002"
	approveVersion = "01JF0000000000000000000003"
	approveSource  = "refs/heads/caf\xff"
	approveTarget  = "refs/heads/main"
	approveSubject = aliceSubject + "é"
	approvePath    = "/-/api/v1/repos/acme/app/review/pull-requests/" + approvePull + "/versions/" + approveVersion + "/approvals"
	approveTip     = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	approveBase    = "cccccccccccccccccccccccccccccccccccccccc"
)

func approveArgs() []string {
	return []string{
		"acme/app", approvePull, approveVersion, "--repository-id", statusRepo, "--marker", statusMarker,
		"--source-ref-raw", base64.StdEncoding.EncodeToString([]byte(approveSource)), "--target-ref-raw", base64.StdEncoding.EncodeToString([]byte(approveTarget)),
		"--source-oid", statusOID, "--target-oid", approveTip, "--merge-base", approveBase, "--latest-withdrawal-seq", "0",
	}
}

func approved(op string) storageapiv1.ReviewReceipt {
	return storageapiv1.ReviewReceipt{
		RepositoryId: statusRepo, Marker: statusMarker, OperationId: op,
		PullRequestId: approvePull, VersionId: approveVersion, ReviewerAccountId: aliceAccount, Seq: 9,
	}
}

type approvalCLI struct {
	t                *testing.T
	dir, host, token string
	stdout, stderr   io.Writer
	posts            atomic.Int32
}

func newApprovalCLI(t *testing.T, post func(http.ResponseWriter, *http.Request, string, int32)) *approvalCLI {
	t.Helper()
	c := &approvalCLI{t: t, dir: t.TempDir(), token: "mgt_xQ"}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /-/api/v1/caller", func(w http.ResponseWriter, r *http.Request) {
		account := aliceAccount
		caller := storageapiv1.Caller{Kind: "human", Subject: approveSubject, AccountId: &account}
		switch r.Header.Get("Authorization") {
		case "Bearer mgt_xQ", "Bearer mgt_xg": // Renewed token of the same login.
		case "Bearer mgt_YQ":
			account = activeEvent
		case "Bearer mgt_Yg":
			caller.Subject = aliceSubject
		case "Bearer mgt_Yw":
			caller.Kind, caller.AccountId = "service", nil
		case "Bearer mgt_ZA":
			w.WriteHeader(http.StatusUnauthorized)
			writeTestJSON(w, map[string]string{"message": "secret detail", "request_id": accountReqID})
			return
		default:
			t.Error("unexpected caller token")
		}
		writeTestJSON(w, caller)
	})
	mux.HandleFunc("POST "+approvePath, func(w http.ResponseWriter, r *http.Request) {
		attempt := c.posts.Add(1)
		var req storageapiv1.ApproveRequest
		if err := json.UnmarshalRead(r.Body, &req); err != nil {
			t.Error(err)
			return
		}
		// Even a process that exits here must leave the exact request for retry.
		b, err := os.ReadFile(c.path(req.OperationId))
		var saved savedApproval
		if err != nil || json.Unmarshal(b, &saved) != nil || !reflect.DeepEqual(saved.Approval.Request, req) ||
			bytes.Contains(b, []byte("mgt_")) || saved.Subject != approveSubject || saved.Origin != "http://"+r.Host {
			t.Errorf("missing or incorrect saved approval at POST: %v", err)
		}
		if req.RepositoryId != statusRepo || req.Marker != statusMarker || req.LatestWithdrawalSeq == nil || *req.LatestWithdrawalSeq != 0 ||
			string(req.SourceRefRaw) != approveSource || string(req.TargetRefRaw) != approveTarget || req.SourceOid != statusOID || req.TargetOid != approveTip || req.MergeBase != approveBase {
			t.Errorf("unexpected request %+v", req)
		}
		post(w, r, req.OperationId, attempt)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c.host = srv.URL
	return c
}

func (c *approvalCLI) path(op string) string {
	return filepath.Join(c.dir, "margit", "approvals", op+".json")
}

func (c *approvalCLI) run(answer string, args ...string) (code int, out, errs string) {
	c.t.Helper()
	vars := map[string]string{"MARGIT_HOST": c.host, "MARGIT_TOKEN": c.token}
	stdout, stderr := &syncBuffer{}, &syncBuffer{}
	e := env{
		stdin: &person{answer: answer, stderr: stderr}, stdout: stdout, stderr: stderr,
		getenv: func(k string) string { return vars[k] }, configDir: func() (string, error) { return c.dir, nil },
	}
	if c.stdout != nil {
		e.stdout = c.stdout
	}
	if c.stderr != nil {
		e.stderr = io.MultiWriter(stderr, c.stderr)
	}
	ctx, cancel := context.WithTimeout(c.t.Context(), 10*time.Second)
	defer cancel()
	code = run(ctx, append([]string{"approve"}, args...), e)
	if ctx.Err() != nil {
		c.t.Fatal("approval timed out")
	}
	return code, stdout.String(), stderr.String()
}

func (c *approvalCLI) pending() string {
	c.t.Helper()
	files, err := os.ReadDir(filepath.Dir(c.path("")))
	if err != nil || len(files) != 1 {
		c.t.Fatalf("got %v, %v, want one pending approval", files, err)
	}
	return strings.TrimSuffix(files[0].Name(), ".json")
}

func refuseApproval(w http.ResponseWriter) {
	w.WriteHeader(http.StatusConflict)
	_, _ = io.WriteString(w, `{"code":"decision_refused","message":"refused","request_id":"`+accountReqID+`"}`)
}

func TestApproveRetry(t *testing.T) {
	c := newApprovalCLI(t, func(w http.ResponseWriter, r *http.Request, op string, attempt int32) {
		if attempt > 1 && r.Header.Get("Authorization") != "Bearer mgt_xg" {
			t.Error("wrong token on retry")
		}
		switch attempt {
		case 1:
			dropReply(t, w)
		case 2:
			refuseApproval(w)
		default:
			writeTestJSON(w, approved(op))
		}
	})
	code, out, errs := c.run(agree, append(approveArgs(), "--json")...)
	if code != 1 || out != "" || !strings.Contains(errs, "outcome is unknown") || c.posts.Load() != 1 {
		t.Fatalf("exit %d, stdout %q, stderr %q, posts %d", code, out, errs, c.posts.Load())
	}
	op := c.pending()
	for _, want := range []string{
		c.host, "acme/app", approvePull, approveVersion, statusRepo, statusMarker, aliceAccount,
		strconv.QuoteToASCII(approveSubject), strconv.QuoteToASCII(approveSource), strconv.QuoteToASCII(approveTarget),
		statusOID, approveTip, approveBase, "latest withdrawal seq: 0", "margit approve --retry " + op,
	} {
		if !strings.Contains(errs, want) {
			t.Errorf("stderr %q lacks %q", errs, want)
		}
	}
	before, err := os.ReadFile(c.path(op))
	if err != nil {
		t.Fatal(err)
	}
	retry := []string{"--retry", op, "--json"}
	stale := withCode(agree, errs)
	if code, _, errs := c.run(stale, retry...); code != 1 || c.posts.Load() != 1 ||
		!strings.Contains(errs, "to confirm") || !strings.Contains(errs, "the earlier outcome is unknown") {
		t.Errorf("stale answer: exit %d, stderr %q", code, errs)
	}
	c.token = "mgt_xg"
	code, out, errs = c.run(agree, retry...)
	if code != 1 || out != "" || !strings.Contains(errs, "outcome is unknown") || !strings.Contains(errs, "decision_refused") ||
		strings.Contains(errs, accountReqID) || c.posts.Load() != 2 {
		t.Errorf("refused retry: exit %d, stdout %q, stderr %q", code, out, errs)
	}
	if after, err := os.ReadFile(c.path(op)); err != nil || !bytes.Equal(before, after) {
		t.Errorf("the saved approval changed: %v", err)
	}
	code, out, errs = c.run(agree, retry...)
	var receipt storageapiv1.ReviewReceipt
	if code != 0 || json.Unmarshal([]byte(out), &receipt) != nil || receipt != approved(op) || c.posts.Load() != 3 {
		t.Errorf("receipt: exit %d, stdout %q, stderr %q", code, out, errs)
	}
	if _, err := os.Stat(c.path(op)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("after receipt: %v", err)
	}
}

func TestApproveRetryExplicitHost(t *testing.T) {
	c := newApprovalCLI(t, func(w http.ResponseWriter, _ *http.Request, op string, attempt int32) {
		if attempt == 1 {
			dropReply(t, w)
			return
		}
		writeTestJSON(w, approved(op))
	})
	host := c.host
	writeHosts(t, c.dir, map[string]*entry{host: {Token: c.token}, "https://other.example": {Token: "mgt_YQ"}})
	c.host, c.token = "", ""
	code, _, errs := c.run(agree, append(approveArgs(), "--host", host+"/")...)
	op := c.pending()
	if code != 1 || !strings.Contains(errs, "margit approve --retry "+op+" --host '"+host+"'") {
		t.Fatalf("initial approval: exit %d, stderr %q", code, errs)
	}
	if code, _, errs := c.run(agree, "--retry", op, "--host", host); code != 0 || c.posts.Load() != 2 {
		t.Errorf("retry: exit %d, stderr %q", code, errs)
	}
}

func TestApproveRetryUnsafeFile(t *testing.T) {
	c := newApprovalCLI(t, func(w http.ResponseWriter, _ *http.Request, _ string, _ int32) { dropReply(t, w) })
	if code, _, errs := c.run(agree, approveArgs()...); code != 1 || c.posts.Load() != 1 {
		t.Fatalf("initial approval: exit %d, stderr %q", code, errs)
	}
	op := c.pending()
	if err := os.Chmod(c.path(op), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := c.run(agree, "--retry", op); code != 1 || c.posts.Load() != 1 ||
		!strings.Contains(errs, "cannot determine the earlier outcome") {
		t.Errorf("unsafe approval: exit %d, stderr %q", code, errs)
	}
}

func TestApproveRefused(t *testing.T) {
	c := newApprovalCLI(t, func(w http.ResponseWriter, _ *http.Request, _ string, _ int32) { refuseApproval(w) })
	code, out, errs := c.run(agree, approveArgs()...)
	if code != 1 || out != "" || !strings.Contains(errs, "approval refused") || !strings.Contains(errs, "decision_refused") ||
		strings.Contains(errs, "outcome is unknown") || strings.Contains(errs, accountReqID) || c.posts.Load() != 1 {
		t.Errorf("exit %d, stdout %q, stderr %q", code, out, errs)
	}
	if files, err := os.ReadDir(filepath.Dir(c.path(""))); err != nil || len(files) != 0 {
		t.Errorf("after refusal: %v, %v", files, err)
	}
}

func TestApproveTimeout(t *testing.T) {
	old := approvalHeaderTimeout
	if old != 4*time.Minute {
		t.Errorf("approval header timeout %v", old)
	}
	t.Cleanup(func() { approvalHeaderTimeout = old })
	approvalHeaderTimeout = 100 * time.Millisecond
	c := newApprovalCLI(t, func(_ http.ResponseWriter, r *http.Request, _ string, _ int32) { <-r.Context().Done() })
	code, out, errs := c.run(agree, approveArgs()...)
	if code != 1 || out != "" || !strings.Contains(errs, "outcome is unknown") || c.posts.Load() != 1 {
		t.Errorf("exit %d, stdout %q, stderr %q", code, out, errs)
	}
	c.pending()
}

// Fail after confirmation, just before the POST.
type failRetryNotice struct{}

func (failRetryNotice) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("margit approve --retry")) {
		return 0, io.ErrClosedPipe
	}
	return len(p), nil
}

func TestApproveInterrupted(t *testing.T) {
	c := newApprovalCLI(t, func(w http.ResponseWriter, _ *http.Request, op string, _ int32) { writeTestJSON(w, approved(op)) })
	c.stderr = failRetryNotice{}
	if code, _, errs := c.run(agree, approveArgs()...); code != 1 || c.posts.Load() != 0 {
		t.Fatalf("failed retry notice: exit %d, stderr %q", code, errs)
	}
	op := c.pending()
	c.stderr = nil
	c.stdout = failWriter{}
	if code, _, errs := c.run(agree, "--retry", op); code != 1 || c.posts.Load() != 1 || c.pending() != op ||
		!strings.Contains(errs, "approval recorded") || strings.Contains(errs, "outcome is unknown") {
		t.Fatalf("failed output: exit %d, stderr %q", code, errs)
	}
	c.stdout = nil
	if code, out, errs := c.run(agree, "--retry", op); code != 0 || out != "seq:  9\n" || c.posts.Load() != 2 {
		t.Errorf("retry: exit %d, stdout %q, stderr %q", code, out, errs)
	}
}

func TestApproveRefreshRejected(t *testing.T) {
	l := expiring(t)
	l.idp.refreshToken = "spent elsewhere"
	args := append([]string{"approve"}, approveArgs()...)
	code, out, errs := l.run(args...)
	if code != 1 || out != "" || !strings.Contains(errs, "run margit auth login") || strings.Contains(errs, "secret detail") {
		t.Errorf("rejected refresh: exit %d, stdout %q, stderr %q", code, out, errs)
	}
	if l.entry().RefreshToken != "" {
		t.Error("kept the rejected refresh token")
	}
	if err := os.Chmod(filepath.Join(l.dir, "margit", "hosts.json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := l.run(args...); code != 1 || !strings.Contains(errs, "chmod 600") {
		t.Errorf("unsafe permissions: exit %d, stderr %q", code, errs)
	}
}

func TestApproveRetryIdentity(t *testing.T) {
	c := newApprovalCLI(t, func(w http.ResponseWriter, _ *http.Request, _ string, _ int32) { dropReply(t, w) })
	if code, _, errs := c.run(agree, approveArgs()...); code != 1 || c.posts.Load() != 1 {
		t.Fatalf("initial approval: exit %d, stderr %q", code, errs)
	}
	op := c.pending()
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("contacted another host") }))
	t.Cleanup(other.Close)
	for name, tc := range map[string]struct{ host, token string }{
		"host": {other.URL, c.token}, "account": {c.host, "mgt_YQ"}, "subject": {c.host, "mgt_Yg"},
		"expired": {c.host, "mgt_ZA"},
	} {
		c.host, c.token = tc.host, tc.token
		code, out, errs := c.run(agree, "--retry", op)
		if name == "expired" && (!strings.Contains(errs, "run margit auth login") || strings.Contains(errs, "secret detail") || strings.Contains(errs, accountReqID)) {
			t.Errorf("expired login: stderr %q", errs)
		}
		if code != 1 || out != "" || strings.Contains(errs, "to confirm") || c.posts.Load() != 1 || c.pending() != op ||
			!strings.Contains(errs, "the earlier outcome is unknown") {
			t.Errorf("%s: exit %d, stdout %q, stderr %q", name, code, out, errs)
		}
	}
}

func TestApproveInvalid(t *testing.T) {
	c := newApprovalCLI(t, func(http.ResponseWriter, *http.Request, string, int32) { t.Error("sent an invalid approval") })
	for _, args := range [][]string{
		approveArgs()[:len(approveArgs())-2],
		append(approveArgs(), "--latest-withdrawal-seq", "1"),
		append(approveArgs(), "--source-ref-raw", "not base64"),
		append(approveArgs(), "--target-oid", "main"),
		{"--retry", "../x"},
		{"--retry", approvePull, "--marker", statusMarker},
		append(approveArgs(), "--retry", approvePull),
	} {
		if code, _, errs := c.run(agree, args...); code != 2 || strings.Contains(errs, "to confirm") {
			t.Errorf("%v: exit %d, stderr %q", args, code, errs)
		}
	}
	for _, c.token = range []string{"mgt_x", "mgt_Yw"} {
		if code, _, errs := c.run(agree, approveArgs()...); code == 0 || strings.Contains(errs, "to confirm") {
			t.Errorf("invalid credentials: exit %d, stderr %q", code, errs)
		}
	}
	if files, err := os.ReadDir(filepath.Dir(c.path(""))); len(files) != 0 || err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Errorf("after invalid inputs: %v, %v", files, err)
	}
}
