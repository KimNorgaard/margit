package client

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

func approval() Approval {
	v := regVersion()
	return Approval{
		PullRequestID: regPull, VersionID: regLater, ReviewerAccountID: activeB,
		Request: storageapiv1.ApproveRequest{
			RepositoryId: activeRepo, Marker: regMark, OperationId: receiptOp, LatestWithdrawalSeq: ptr(uint64(7)),
			SourceRefRaw: v.SourceRefRaw, TargetRefRaw: v.TargetRefRaw,
			SourceOid: v.SourceOid, TargetOid: v.TargetOid, MergeBase: v.MergeBase,
		},
	}
}

func approvalReceipt() storageapiv1.ReviewReceipt {
	return storageapiv1.ReviewReceipt{
		RepositoryId: activeRepo, Marker: regMark, OperationId: receiptOp, PullRequestId: regPull,
		VersionId: regLater, ReviewerAccountId: activeB, Seq: 9,
	}
}

func TestApproveVersion(t *testing.T) {
	for _, seq := range []uint64{0, 7} {
		c, rec, n := serve(t, http.StatusOK, receiptJSON(t, approvalReceipt()), nil)
		a := approval()
		a.Request.LatestWithdrawalSeq = ptr(seq)
		want := receiptJSON(t, a.Request)
		c.token = func(context.Context) (string, error) {
			a.Request.SourceRefRaw[0], a.Request.TargetRefRaw[0] = 'x', 'y'
			*a.Request.LatestWithdrawalSeq = 10
			return "mgt_xQ", nil
		}
		got, err := c.ApproveVersion(t.Context(), "acme", "app", a)
		if err != nil || got == nil || *got != approvalReceipt() {
			t.Fatalf("got %+v, %v", got, err)
		}
		const path = regPath + "/" + regPull + "/versions/" + regLater + "/approvals"
		var sent storageapiv1.ApproveRequest
		if err := json.Unmarshal([]byte(rec.body), &sent, json.RejectUnknownMembers(true)); err != nil {
			t.Fatal(err)
		}
		if n.Load() != 1 || rec.method != "POST" || rec.path != path || rec.auth != "Bearer mgt_xQ" || rec.ctype != "application/json" || receiptJSON(t, sent) != want {
			t.Errorf("%d requests, last %+v", n.Load(), rec)
		}
	}
}

func TestApproveVersionNotSent(t *testing.T) {
	c, _, n := serve(t, http.StatusOK, receiptJSON(t, approvalReceipt()), nil)
	c.token = static("mgt_xQ")
	for name, change := range map[string]func(*Approval){
		"repository":   func(a *Approval) { a.Request.RepositoryId = "app" },
		"pull request": func(a *Approval) { a.PullRequestID = "../x" },
		"version":      func(a *Approval) { a.VersionID = "" },
		"account":      func(a *Approval) { a.ReviewerAccountID = "" },
		"operation":    func(a *Approval) { a.Request.OperationId = "" },
		"marker":       func(a *Approval) { a.Request.Marker = "restored-" + activeRepo },
		"withdrawal":   func(a *Approval) { a.Request.LatestWithdrawalSeq = nil },
		"creation":     func(a *Approval) { a.Request.LatestWithdrawalSeq = ptr(uint64(1)) },
		"source":       func(a *Approval) { a.Request.SourceRefRaw = []byte("refs/heads/topic.lock") },
		"target":       func(a *Approval) { a.Request.TargetRefRaw = []byte("refs/tags/topic") },
		"same ref":     func(a *Approval) { a.Request.TargetRefRaw = a.Request.SourceRefRaw },
		"tip":          func(a *Approval) { a.Request.SourceOid = strings.Repeat("0", 40) },
		"base":         func(a *Approval) { a.Request.MergeBase = "main" },
	} {
		a := approval()
		change(&a)
		if got, err := c.ApproveVersion(t.Context(), "acme", "app", a); got != nil || !errors.Is(err, ErrApprovalRequest) || errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("%s: got %+v, %v", name, got, err)
		}
	}
	if _, err := c.ApproveVersion(t.Context(), "acme", "app.git", approval()); !errors.Is(err, ErrName) {
		t.Errorf("name: %v", err)
	}
	for _, tok := range []string{"", "mgt_x", "mgt_xQ\n"} {
		c.token = static(tok)
		if _, err := c.ApproveVersion(t.Context(), "acme", "app", approval()); !errors.Is(err, ErrApprovalRequest) {
			t.Errorf("token: %v", err)
		}
	}
	c.token = func(context.Context) (string, error) { return "", ErrOutcomeUnknown }
	_, err := c.ApproveVersion(t.Context(), "acme", "app", approval())
	checkRegFailure(t, err, false)
	if n.Load() != 0 {
		t.Errorf("%d requests, want none", n.Load())
	}
}

func TestApproveVersionOutcomes(t *testing.T) {
	for _, tc := range []struct {
		status     int
		body, code string
		unknown    bool
	}{
		{409, regError("decision_refused"), CodeDecisionRefused, false},
		{409, regError("decision_conflict"), CodeDecisionConflict, false},
		{409, regError("operation_reused"), CodeOperationReused, false},
		{409, regError("manifest_too_large"), CodeManifestTooLarge, false},
		{503, regError("outcome_unknown"), CodeOutcomeUnknown, true},
		{503, regError(CodeDecisionConflict), "", true},
		{409, regError(CodeOutcomeUnknown), "", true},
		{409, regError(CodeCheckRefused), "", true},
		{409, `{"code":"decision_refused","message":"m"}`, "", true},
		{409, regError(CodeDecisionConflict)[:32], "", true},
		{404, regError(CodeNotRegistered), "", true}, // Only a withdrawal can get this.
		{307, "", "", true},
		{401, "", "", true},
		{422, "", "", true},
		{429, "", "", true},
		{201, receiptJSON(t, approvalReceipt()), "", true},
	} {
		body := strings.Replace(tc.body, activeB, receiptOp, 1)
		c, _, n := serve(t, tc.status, body, http.Header{"Location": {"/elsewhere"}, "X-Request-Id": {receiptOp}})
		c.token = static("mgt_xQ")
		got, err := c.ApproveVersion(t.Context(), "acme", "app", approval())
		checkRegFailure(t, err, tc.unknown)
		e, ok := errors.AsType[*Error](err)
		if got != nil || !ok || e.StatusCode != tc.status || e.Code != tc.code || e.RequestID != "" || n.Load() != 1 || strings.Contains(err.Error(), receiptOp) {
			t.Errorf("%+v: %d requests, got %+v, err %v", tc, n.Load(), got, err)
		}
	}
}

func TestApproveVersionReceipt(t *testing.T) {
	b := receiptJSON(t, approvalReceipt())
	for name, bad := range map[string]string{
		"repository":   strings.Replace(b, activeRepo, activeA, 1),
		"marker":       strings.Replace(b, regMark, "initial-"+activeA, 1),
		"operation":    strings.Replace(b, receiptOp, receiptLater, 1),
		"pull request": strings.Replace(b, regPull, regFirst, 1),
		"version":      strings.Replace(b, regLater, regFirst, 1),
		"reviewer":     strings.Replace(b, activeB, activeA, 1),
		"withdrawal":   strings.Replace(b, `"seq":9`, `"seq":7`, 1),
		"absent":       strings.Replace(b, `"seq":9`, `"extra":9`, 1),
		"duplicate":    strings.Replace(b, `"seq":9`, `"seq":9,"seq":9`, 1),
		"cut off":      b[:len(b)-1],
		"large":        b + strings.Repeat(" ", errorBodyLimit),
	} {
		c, _, _ := serve(t, http.StatusOK, bad, nil)
		c.token = static("mgt_xQ")
		got, err := c.ApproveVersion(t.Context(), "acme", "app", approval())
		checkRegFailure(t, err, true)
		if e, ok := errors.AsType[*Error](err); got != nil || !ok || e.StatusCode != 200 || strings.Contains(err.Error(), receiptOp) {
			t.Errorf("%s: got %+v, %v", name, got, err)
		}
	}
}

func TestApproveVersionCreationSequence(t *testing.T) {
	a := approval()
	a.Request.LatestWithdrawalSeq = ptr(uint64(0))
	r := approvalReceipt()
	r.Seq = 1
	c, _, _ := serve(t, http.StatusOK, receiptJSON(t, r), nil)
	c.token = static("mgt_xQ")
	if got, err := c.ApproveVersion(t.Context(), "acme", "app", a); got != nil || !errors.Is(err, ErrOutcomeUnknown) {
		t.Errorf("got %+v, %v, want unknown outcome", got, err)
	}
}

func TestApproveVersionLostReply(t *testing.T) {
	for _, status := range []int{0, 200, 409} {
		c := New("https://git.example", static("mgt_xQ"), &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			if r.GetBody != nil || r.Header.Get("Margit-Forge-Client") != "" {
				t.Error("approval is replayable or carries a forge credential")
			}
			echo := errors.New("mgt_xQ " + receiptOp)
			if status == 0 {
				return nil, echo
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(iotest.ErrReader(echo))}, nil
		})})
		got, err := c.ApproveVersion(t.Context(), "acme", "app", approval())
		checkRegFailure(t, err, true)
		if e, ok := errors.AsType[*Error](err); got != nil || ok != (status != 0) || ok && e.StatusCode != status || strings.Contains(err.Error(), receiptOp) {
			t.Errorf("%d: got %+v, %v", status, got, err)
		}
	}
}

func TestCheckApproval(t *testing.T) {
	a := approval()
	if err := CheckApproval("acme", "app", "mgt_xQ", a); err != nil {
		t.Fatal(err)
	}
	a.ReviewerAccountID = ""
	if err := CheckApproval("acme", "app", "mgt_xQ", a); err != nil {
		t.Fatalf("before identifying the reviewer: %v", err)
	}
	if err := CheckApproval("acme", "app.git", "mgt_xQ", a); !errors.Is(err, ErrName) {
		t.Errorf("repository name: %v", err)
	}
	if err := CheckApproval("acme", "app", "mgt_x", a); err == nil || errors.Is(err, ErrApprovalRequest) {
		t.Errorf("malformed token: %v", err)
	}
	a.ReviewerAccountID = "alice"
	if err := CheckApproval("acme", "app", "mgt_xQ", a); !errors.Is(err, ErrApprovalRequest) {
		t.Errorf("reviewer: %v", err)
	}
	a = approval()
	a.Request.LatestWithdrawalSeq = nil
	if err := CheckApproval("acme", "app", "mgt_xQ", a); !errors.Is(err, ErrApprovalRequest) {
		t.Errorf("missing withdrawal: %v", err)
	}
}
