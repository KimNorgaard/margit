package client

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// Codes of an *Error from ApproveVersion, with CodeOperationReused,
// CodeManifestTooLarge and CodeOutcomeUnknown (Spec 13 section 4.6).
const (
	// CodeDecisionRefused covers a different repository ID or marker, an
	// unregistered version and a refusal under the approval rules.
	CodeDecisionRefused = "decision_refused"

	// CodeDecisionConflict means that other writes won every attempt.
	CodeDecisionConflict = "decision_conflict"
)

// ErrApprovalRequest reports a missing or malformed value or token that
// ApproveVersion refuses before it sends anything.
var ErrApprovalRequest = errors.New("client: invalid approval request")

var approvalStatus = map[string]int{
	CodeDecisionRefused:  http.StatusConflict,
	CodeOperationReused:  http.StatusConflict,
	CodeDecisionConflict: http.StatusConflict,
	CodeManifestTooLarge: http.StatusConflict,
	CodeOutcomeUnknown:   http.StatusServiceUnavailable,
}

// Approval names the version and the comparison that the reviewer saw.
// ReviewerAccountID is the account to expect in the receipt. Storage takes
// the reviewer from the access token alone.
type Approval struct {
	PullRequestID     string
	VersionID         string
	ReviewerAccountID string
	Request           storageapiv1.ApproveRequest
}

// CheckApproval validates the request and token before the caller saves an
// approval. ReviewerAccountID can be empty until VerifiedCaller has identified
// the account. The caller must use the same token for that check and the POST.
// ErrName and ErrApprovalRequest identify bad inputs other than the token.
// Only storage can authenticate the token and decide whether to approve.
func CheckApproval(org, repo, token string, a Approval) error {
	if a.ReviewerAccountID != "" && !ulidForm.MatchString(a.ReviewerAccountID) {
		return ErrApprovalRequest
	}
	if _, err := approvalPath(org, repo, a); err != nil {
		return err
	}
	if !decodableToken(token) {
		return errors.New("client: missing or malformed access token")
	}
	return nil
}

func approvalPath(org, repo string, a Approval) (string, error) {
	if !validApprovalRequest(a) {
		return "", fmt.Errorf("%w: missing or malformed value", ErrApprovalRequest)
	}
	return registrationPath(org, repo, "/review/pull-requests/"+a.PullRequestID+"/versions/"+a.VersionID+"/approvals")
}

// ApproveVersion sends the approval once and returns a matching receipt. The receipt
// says when the approval was recorded, even if it no longer counts.
//
// Before calling, store a with a fresh operation ID, the destination and the
// reviewer's login (account ID and subject). LatestWithdrawalSeq must be set,
// with zero only to state that there is no withdrawal. The caller must supply
// a token of that login. Checking the reviewer in the reply can't prevent
// approval by the wrong account.
//
// Check an error for ErrOutcomeUnknown first. Only a 409 with one of the
// approval refusal codes proves this send recorded nothing. Other errors
// without ErrOutcomeUnknown mean nothing was sent. Neither settles another
// send that is still running or whose outcome is unknown. Keep reporting
// that outcome as unknown unless the same approval, sent again under the
// same login, gets its receipt. A renewed token of that login is fine.
//
// The transport must follow the rules of New, in particular never retrying
// the POST. Errors omit response text, request IDs and errors from the
// transport and token source, which can all disclose the operation ID or token.
func (c *Client) ApproveVersion(ctx context.Context, org, repo string, a Approval) (*storageapiv1.ReviewReceipt, error) {
	if !ulidForm.MatchString(a.ReviewerAccountID) {
		return nil, fmt.Errorf("%w: missing or malformed value", ErrApprovalRequest)
	}
	path, err := approvalPath(org, repo, a)
	if err != nil {
		return nil, err
	}

	// The token source can change the caller's slices and withdrawal sequence.
	r := &a.Request
	r.SourceRefRaw, r.TargetRefRaw = bytes.Clone(r.SourceRefRaw), bytes.Clone(r.TargetRefRaw)
	r.LatestWithdrawalSeq = clonePtr(r.LatestWithdrawalSeq)
	tok, err := c.readToken(ctx, ErrApprovalRequest)
	if err != nil {
		return nil, err
	}
	if !decodableToken(tok) {
		return nil, fmt.Errorf("%w: missing or malformed access token", ErrApprovalRequest)
	}
	hc := *c.hc
	hc.Transport, hc.Jar = singleSend{hc.Transport}, nil
	one := *c
	one.hc = &hc
	one.token = func(context.Context) (string, error) { return tok, nil }
	resp, err := one.roundTrip(ctx, http.MethodPost, path, "application/json", r)
	if err != nil {
		return nil, noAnswer(ctx, ErrOutcomeUnknown, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, errorBodyLimit+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", noAnswer(ctx, ErrOutcomeUnknown, err), statusError(resp.StatusCode, nil))
	}
	if resp.StatusCode != http.StatusOK {
		e := codedError(resp.StatusCode, nil, b, approvalStatus)
		// A proxy can put the operation ID in the request ID.
		e.RequestID = ""
		if e.StatusCode == http.StatusConflict && e.Code != "" {
			return nil, e
		}
		return nil, fmt.Errorf("%w: %w", ErrOutcomeUnknown, e)
	}

	var got storageapiv1.ReviewReceipt
	if len(b) > errorBodyLimit || json.Unmarshal(b, &got) != nil ||
		got.RepositoryId != r.RepositoryId || got.Marker != r.Marker || got.OperationId != r.OperationId ||
		got.PullRequestId != a.PullRequestID || got.VersionId != a.VersionID || got.ReviewerAccountId != a.ReviewerAccountID ||
		got.Seq < 2 || got.Seq <= *r.LatestWithdrawalSeq {
		return nil, fmt.Errorf("%w: invalid approval receipt: %w", ErrOutcomeUnknown, statusError(resp.StatusCode, nil))
	}
	return &got, nil
}

func validApprovalRequest(a Approval) bool {
	r := a.Request
	for _, id := range []string{a.PullRequestID, a.VersionID, r.RepositoryId, r.OperationId} {
		if !ulidForm.MatchString(id) {
			return false
		}
	}
	for _, ref := range [][]byte{r.SourceRefRaw, r.TargetRefRaw} {
		if !bytes.HasPrefix(ref, []byte(branchPrefix)) || len(ref) > maxBranchSize || badRefName.Match(ref) {
			return false
		}
	}
	return r.LatestWithdrawalSeq != nil && *r.LatestWithdrawalSeq != 1 &&
		strings.HasPrefix(r.Marker, "initial-") && reviewMarker.MatchString(r.Marker) &&
		!bytes.Equal(r.SourceRefRaw, r.TargetRefRaw) && validCheckCommit(r.SourceOid) && validCheckCommit(r.TargetOid) && validCheckCommit(r.MergeBase)
}
