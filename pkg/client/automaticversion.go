package client

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// Codes of an *Error from RegisterAutomaticVersion, with CodeRegistrationRefused,
// CodeRegistrationMismatch, CodeRegistrationConflict, CodeManifestTooLarge and
// CodeOutcomeUnknown (Spec 13 section 4.5.3).
const (
	// CodeSourceSeqAhead means that storage saw no move of the source as late as the one
	// in the request. The same request can succeed later.
	CodeSourceSeqAhead = "source_seq_ahead"

	// CodeSuperseded means that storage will never register the version, because the source
	// has moved again, or the move isn't later than the previous version or already has an
	// automatic version. It is the only final refusal.
	CodeSuperseded = "superseded"
)

// automaticStatus is registrationStatus for RegisterAutomaticVersion.
var automaticStatus = map[string]int{
	CodeRegistrationRefused:  http.StatusConflict,
	CodeRegistrationMismatch: http.StatusConflict,
	CodeRegistrationConflict: http.StatusConflict,
	CodeManifestTooLarge:     http.StatusConflict,
	CodeSourceSeqAhead:       http.StatusConflict,
	CodeSuperseded:           http.StatusConflict,
	CodeOutcomeUnknown:       http.StatusServiceUnavailable,
}

// RegisterAutomaticVersion asks storage to register the version that req names, for a
// move of the pull request's source branch. It returns an answer only if that has the
// pull request ID, every value of req and three commit IDs, which storage chose.
//
// credential is as for GetMergeReceipt, with the same limits on the server and the
// transport. The client's token is neither read nor sent, because storage refuses this
// request with one (docs/adr/0112-automatic-pull-request-versions.md#storage-routes).
//
// Check an error for ErrOutcomeUnknown first. The version may then be registered or may
// still become so. That covers every answer that doesn't prove a refusal, such as a 403, a
// 409 without a known code or a malformed 200, which a proxy can send after storage has
// committed. Without ErrOutcomeUnknown, this request registered nothing. The error is then
// an *Error with one of the codes for a 409, or nothing was sent.
//
// The client sends the request once and sets no deadline of its own. Sending the same one
// again is safe, and storage repeats its first answer if it registered the version. Only
// CodeSuperseded without ErrOutcomeUnknown means that it never will. The errors hold no
// text from the response or the transport and no value of the request, and an *Error has
// no RequestID.
func (c *Client) RegisterAutomaticVersion(ctx context.Context, org, repo, credential, pullRequestID string, req storageapiv1.RegisterAutomaticVersionRequest) (*storageapiv1.AutomaticVersion, error) { //nolint:revive // argument-limit: the path, the credential and the body.
	one, _, err := c.forReceipts(credential)
	if err != nil {
		return nil, err
	}
	if !ulidForm.MatchString(pullRequestID) || !validAutomaticRequest(&req) {
		return nil, fmt.Errorf("%w: malformed ID or marker, equal version IDs or a sequence below 2", ErrReceiptRequest)
	}
	path, err := registrationPath(org, repo, "/review/pull-requests/"+pullRequestID+"/automatic-versions")
	if err != nil {
		return nil, err
	}
	_, b, err := one.readReceipts(ctx, http.MethodPost, path, req, automaticStatus)
	if err != nil {
		// A code comes only with its own status, and every 409 code is a refusal.
		if e, ok := errors.AsType[*Error](err); ok && e.Code != "" && e.StatusCode == http.StatusConflict {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %w", ErrOutcomeUnknown, err)
	}
	got, err := parseAutomaticVersion(b, pullRequestID, &req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrOutcomeUnknown, err)
	}
	return got, nil
}

func validAutomaticRequest(req *storageapiv1.RegisterAutomaticVersionRequest) bool {
	// Storage registers for no other marker, because a restore ends review. Sequence 1
	// creates the repository, so no branch can have moved there.
	return ulidForm.MatchString(req.RepositoryId) && reviewMarker.MatchString(req.Marker) && strings.HasPrefix(req.Marker, "initial-") &&
		ulidForm.MatchString(req.VersionId) && ulidForm.MatchString(req.PreviousVersionId) &&
		req.VersionId != req.PreviousVersionId && req.SourceSeq >= 2
}

// parseAutomaticVersion returns the answer b if it is a whole one to req, which must be
// valid. A missing or null field of b then never equals that of req.
func parseAutomaticVersion(b []byte, pullRequestID string, req *storageapiv1.RegisterAutomaticVersionRequest) (*storageapiv1.AutomaticVersion, error) {
	var got storageapiv1.AutomaticVersion
	if json.Unmarshal(b, &got) != nil || got != (storageapiv1.AutomaticVersion{
		RepositoryId: req.RepositoryId, Marker: req.Marker, PullRequestId: pullRequestID,
		VersionId: req.VersionId, PreviousVersionId: req.PreviousVersionId, SourceSeq: req.SourceSeq,
		SourceOid: got.SourceOid, TargetOid: got.TargetOid, MergeBase: got.MergeBase,
	}) {
		return nil, errReceiptResponse
	}
	for _, oid := range []string{got.SourceOid, got.TargetOid, got.MergeBase} {
		if !commitID.MatchString(oid) || strings.Trim(oid, "0") == "" {
			return nil, errReceiptResponse
		}
	}
	return &got, nil
}
