package client

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	// maxMovedVersions is the most versions that storage takes in one request.
	maxMovedVersions = 100

	// movedVersionsLimit bounds the answer that is decoded. One for maxMovedVersions
	// takes about 20 KiB, and an empty object is much larger in memory than in JSON.
	movedVersionsLimit = 64 << 10
)

// movedVersionsStatus is registrationStatus for GetMovedVersions.
var movedVersionsStatus = map[string]int{CodeNotRegistered: http.StatusNotFound}

// GetMovedVersions asks storage whether the branches of 1 to 100 registered versions have
// moved since their registration. It returns an answer only if that is for the repository
// ID and the marker of req, and has every value for each version of req, in the same order,
// with no sequence below 2 and the same values wherever req repeats a version.
//
// credential is as for GetMergeReceipt, with the same limits on the server and the
// transport. The client's token is neither read nor sent, because storage refuses this
// request with one (docs/adr/0112-automatic-pull-request-versions.md#storage-routes).
//
// After an error the caller knows nothing about any of the versions. The only Code is
// CodeNotRegistered, which means that at least one of them isn't registered. The client
// sends the request once. It writes nothing in storage, so asking again is safe. The errors
// hold no text from the response or the transport and no value of the request, and an
// *Error has no RequestID.
func (c *Client) GetMovedVersions(ctx context.Context, org, repo, credential string, req storageapiv1.MovedVersionsRequest) (*storageapiv1.MovedVersions, error) {
	one, _, err := c.forReceipts(credential)
	if err != nil {
		return nil, err
	}
	if !validMovedRequest(&req) {
		return nil, fmt.Errorf("%w: malformed ID or marker, or not 1 to %d versions", ErrReceiptRequest, maxMovedVersions)
	}
	path, err := registrationPath(org, repo, "/review/moved-versions")
	if err != nil {
		return nil, err
	}
	_, b, err := one.readReceipts(ctx, http.MethodPost, path, req, movedVersionsStatus)
	if err != nil {
		return nil, err
	}
	return parseMovedVersions(b, &req)
}

func validMovedRequest(req *storageapiv1.MovedVersionsRequest) bool {
	if n := len(req.Versions); n == 0 || n > maxMovedVersions {
		return false
	}
	for _, v := range req.Versions {
		if !ulidForm.MatchString(v.PullRequestId) || !ulidForm.MatchString(v.VersionId) {
			return false
		}
	}

	// Storage answers for no other marker, because a restore ends review.
	return ulidForm.MatchString(req.RepositoryId) && reviewMarker.MatchString(req.Marker) && strings.HasPrefix(req.Marker, "initial-")
}

// parseMovedVersions returns the answer b if it is a whole one to req.
func parseMovedVersions(b []byte, req *storageapiv1.MovedVersionsRequest) (*storageapiv1.MovedVersions, error) {
	// In the generated type, a missing or null boolean looks like a branch that hasn't moved.
	var got struct {
		RepositoryID string `json:"repository_id"`
		Marker       string `json:"marker"`
		Versions     []struct {
			PullRequestID string  `json:"pull_request_id"`
			VersionID     string  `json:"version_id"`
			SourceMoved   *bool   `json:"source_moved"`
			SourceSeq     *uint64 `json:"source_seq"`
			TargetMoved   *bool   `json:"target_moved"`
			TargetSeq     *uint64 `json:"target_seq"`
		} `json:"versions"`
	}
	if len(b) > movedVersionsLimit || json.Unmarshal(b, &got) != nil ||
		got.RepositoryID != req.RepositoryId || got.Marker != req.Marker || len(got.Versions) != len(req.Versions) {
		return nil, errReceiptResponse
	}
	out := &storageapiv1.MovedVersions{RepositoryId: got.RepositoryID, Marker: got.Marker, Versions: make([]storageapiv1.MovedVersion, len(got.Versions))}
	answers := make(map[storageapiv1.RegisteredVersion]storageapiv1.MovedVersion, len(got.Versions))
	for i, v := range got.Versions {
		// Sequence 1 creates the repository, so no branch can have moved there.
		if v.PullRequestID != req.Versions[i].PullRequestId || v.VersionID != req.Versions[i].VersionId ||
			v.SourceMoved == nil || v.TargetMoved == nil ||
			v.SourceSeq == nil || *v.SourceSeq < 2 || v.TargetSeq == nil || *v.TargetSeq < 2 {
			return nil, errReceiptResponse
		}
		out.Versions[i] = storageapiv1.MovedVersion{
			PullRequestId: v.PullRequestID, VersionId: v.VersionID,
			SourceMoved: *v.SourceMoved, SourceSeq: *v.SourceSeq, TargetMoved: *v.TargetMoved, TargetSeq: *v.TargetSeq,
		}

		// Storage answers from one manifest, so a repeated version has the same answer.
		if first, ok := answers[req.Versions[i]]; ok && first != out.Versions[i] {
			return nil, errReceiptResponse
		}
		answers[req.Versions[i]] = out.Versions[i]
	}
	return out, nil
}
