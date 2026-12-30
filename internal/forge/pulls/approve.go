package pulls

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"time"

	"github.com/KimNorgaard/margit/pkg/api/reviewdigest"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// Storage checks the review marker, including on retries after a restore.
// Only the caller's bearer token can approve, never the forge's credential.
func (h *handler) approvePull(r *http.Request, c call) (int, any, error) {
	key, a, err := readApproval(r)
	if err != nil {
		return 0, nil, err
	}
	ctx := r.Context()
	caller, repo, err := h.writer(ctx, c)
	if err != nil {
		return 0, nil, err
	}
	req := &a.Request
	if req.RepositoryId != repo {
		return 0, nil, &refusal{http.StatusConflict, "repository ID mismatch"}
	}

	// The reservation checks the comparison but never supplies it. Every
	// send, including a retry, uses the values the reviewer sent this time.
	a.ReviewerAccountID = caller.AccountID
	req.OperationId, err = reserveApproval(ctx, h.db, key, reviewdigest.Approval{
		RepoID: repo, PullRequestID: a.PullRequestID, VersionID: a.VersionID,
		AccountID: caller.AccountID, Subject: caller.Subject, Marker: req.Marker,
		SourceRef: req.SourceRefRaw, TargetRef: req.TargetRefRaw,
		SourceOID: req.SourceOid, TargetOID: req.TargetOid, MergeBase: req.MergeBase,
		WithdrawalSeq: *req.LatestWithdrawalSeq,
	})
	if errors.Is(err, errApprovalComparison) {
		return 0, nil, c.approvalConflict(ctx, repo, "approval does not match the recorded comparison")
	}
	if err != nil {
		return 0, nil, databaseError(err)
	}
	got, err := c.client.ApproveVersion(ctx, c.org, c.repo, a)
	if err != nil {
		return 0, nil, h.approvalError(ctx, c, repo, err)
	}
	if err := c.checkRead(ctx, repo); err != nil {
		return 0, nil, err
	}
	// The receipt also identifies the reviewer and the private operation.
	return http.StatusOK, struct {
		RepositoryID  string `json:"repository_id"`
		PullRequestID string `json:"pull_request_id"`
		VersionID     string `json:"version_id"`
		Seq           uint64 `json:"seq"`
	}{got.RepositoryId, got.PullRequestId, got.VersionId, got.Seq}, nil
}

// Even a refusal can disclose what storage or the forge knows about the version.
func (c call) approvalConflict(ctx context.Context, repo, message string) error {
	if err := c.checkRead(ctx, repo); err != nil {
		return err
	}
	return &refusal{http.StatusConflict, message}
}

func (h *handler) approvalError(ctx context.Context, c call, repo string, err error) error {
	// A refused retry can't settle another attempt (ADR 0106).
	if !errors.Is(err, client.ErrOutcomeUnknown) {
		if e, ok := errors.AsType[*client.Error](err); ok && e.StatusCode == http.StatusConflict {
			switch e.Code {
			case client.CodeDecisionRefused, client.CodeDecisionConflict, client.CodeManifestTooLarge, client.CodeOperationReused:
				return c.approvalConflict(ctx, repo, e.Code+": storage refused this send, the outcome of an earlier send is unknown")
			}
		}
	}
	h.log.WarnContext(ctx, "submit approval: outcome unknown")
	return &refusal{http.StatusServiceUnavailable, "the approval outcome is unknown, retry with the same request and key"}
}

// readApproval deliberately excludes operation_id and the reviewer's identity.
func readApproval(r *http.Request) (string, client.Approval, error) {
	var in struct {
		RepositoryID        string  `json:"repository_id"`
		VersionID           string  `json:"version_id"`
		Marker              string  `json:"marker"`
		SourceRefRaw        string  `json:"source_ref_raw"`
		TargetRefRaw        string  `json:"target_ref_raw"`
		SourceOID           string  `json:"source_oid"`
		TargetOID           string  `json:"target_oid"`
		MergeBase           string  `json:"merge_base"`
		LatestWithdrawalSeq *uint64 `json:"latest_withdrawal_seq"`
	}
	key, err := readPost(r, &in)
	if err != nil {
		return "", client.Approval{}, err
	}
	if err := checkKey(key); err != nil {
		return "", client.Approval{}, invalid(err)
	}
	id := r.PathValue("id")
	if !ulid.MatchString(id) {
		return "", client.Approval{}, databaseError(ErrNotFound)
	}
	source, srcErr := base64.StdEncoding.DecodeString(in.SourceRefRaw)
	target, dstErr := base64.StdEncoding.DecodeString(in.TargetRefRaw)
	if srcErr != nil || dstErr != nil || base64.StdEncoding.EncodeToString(source) != in.SourceRefRaw ||
		base64.StdEncoding.EncodeToString(target) != in.TargetRefRaw {
		return "", client.Approval{}, &refusal{http.StatusUnprocessableEntity, "both refs must be in canonical standard base64"}
	}
	a := client.Approval{
		PullRequestID: id, VersionID: in.VersionID,
		Request: storageapiv1.ApproveRequest{
			RepositoryId: in.RepositoryID, Marker: in.Marker, LatestWithdrawalSeq: in.LatestWithdrawalSeq,
			SourceRefRaw: source, TargetRefRaw: target,
			SourceOid: in.SourceOID, TargetOid: in.TargetOID, MergeBase: in.MergeBase,
		},
	}
	// CheckApproval also checks the operation ID. Only the reservation can
	// tell which ID to send, so give the check a temporary one.
	check := a
	check.Request.OperationId = newID(time.Now())
	if err := client.CheckApproval(r.PathValue("org"), r.PathValue("repo"), bearer(r), check); err != nil {
		switch {
		case errors.Is(err, client.ErrName):
			return "", client.Approval{}, &refusal{http.StatusNotFound, "invalid repository name"}
		case errors.Is(err, client.ErrApprovalRequest):
			return "", client.Approval{}, &refusal{http.StatusUnprocessableEntity, "missing or invalid approval value"}
		default:
			return "", client.Approval{}, &refusal{http.StatusUnauthorized, "a bearer token is required"}
		}
	}
	return key, a, nil
}
