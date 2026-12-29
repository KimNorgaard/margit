package client

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// PullRequest includes the recorded version (Spec 14 section 6.3). A replay
// returns the original version with the current description. Only a list
// omits Description. DescriptionEditedAt is absent before the first edit.
type PullRequest struct {
	ID                        string      `json:"id"`
	RepositoryID              string      `json:"repository_id"`
	Title                     string      `json:"title"`
	State                     string      `json:"state"`
	CreatedAt                 string      `json:"created_at"`
	Description               *string     `json:"description,omitzero"`
	DescriptionRevision       int64       `json:"description_revision"`
	DescriptionEditedAt       *string     `json:"description_edited_at,omitzero"`
	IndependentReviewEligible bool        `json:"independent_review_eligible"`
	Version                   PullVersion `json:"version"`
}

// PullVersion holds the recorded refs and commits. Only GetPullRequest
// sets Outdated and, on a forge with ADR 0112, PullComparison.
type PullVersion struct {
	ID           string `json:"id"`
	SourceRef    string `json:"source_ref"`
	TargetRef    string `json:"target_ref"`
	SourceOID    string `json:"source_oid"`
	TargetOID    string `json:"target_oid"`
	MergeBaseOID string `json:"merge_base_oid"`
	CreatedAt    string `json:"created_at"`
	Outdated     *bool  `json:"outdated,omitzero"`
	*PullComparison
}

// PullComparison describes the current tips. A nil movement flag means
// unknown. FastForwardReason is present only when FastForward is unknown.
// None of these fields says whether a merge is allowed.
type PullComparison struct {
	SourceMoved       *bool   `json:"source_moved"`
	TargetMoved       *bool   `json:"target_moved"`
	FastForward       *string `json:"fast_forward"`
	FastForwardReason *string `json:"fast_forward_reason"`
}

const (
	pullOpen      = "open"
	pullPageLimit = 2 << 20
	pullViewLimit = 256 << 10
)

// GetPullRequest gets the pull request with the given ULID. It refuses a
// response over 256 KiB or one that names a different pull request.
func (f *Forge) GetPullRequest(ctx context.Context, org, repo, id string) (*PullRequest, error) {
	if !ulidForm.MatchString(id) {
		return nil, fmt.Errorf("%w: invalid pull request ID", ErrForgeRequest)
	}
	path, err := forgePathFor(org, repo, "/pulls/"+id)
	if err != nil {
		return nil, err
	}
	_, b, err := f.readPulls(ctx, path, pullViewLimit)
	if err != nil {
		return nil, err
	}
	var p PullRequest
	if !decodePull(b, &p, pullView) || p.ID != id {
		return nil, errForgeResponse
	}
	return &p, nil
}

// ListPullRequests returns up to limit pull requests in descending ID order
// and whether more remain. The limit must be 1 to 10,000. Pages can reflect
// different moments. Any error, including a page over 2 MiB or needing more
// than 100 pages, returns no items.
func (f *Forge) ListPullRequests(ctx context.Context, org, repo string, limit int) ([]PullRequest, bool, error) {
	if limit < 1 || limit > 10000 {
		return nil, false, fmt.Errorf("%w: pull request limit must be 1 to 10000", ErrForgeRequest)
	}
	path, err := forgePathFor(org, repo, "/pulls")
	if err != nil {
		return nil, false, err
	}
	size := min(limit, 100)
	next := path + "?limit=" + strconv.Itoa(size)
	seen := map[string]bool{}
	out := []PullRequest{}
	for range 100 {
		h, b, err := f.readPulls(ctx, next, pullPageLimit)
		if err != nil {
			return nil, false, err
		}
		page, err := parsePullPage(b, size)
		if err != nil {
			return nil, false, err
		}
		for _, p := range page {
			if len(out) > 0 && (p.RepositoryID != out[0].RepositoryID || p.ID >= out[len(out)-1].ID) {
				return nil, false, errForgeResponse
			}
			out = append(out, p)
		}
		next, err = nextPullPage(h, path, size, seen)
		if err != nil {
			return nil, false, err
		}
		if len(out) >= limit || next == "" {
			return out[:min(limit, len(out))], len(out) > limit || next != "", nil
		}
	}
	return nil, false, errors.New("client: pull request list needs more than 100 pages")
}

// readPulls keeps even a non-JSON 404 distinguishable from a malformed success.
func (f *Forge) readPulls(ctx context.Context, path string, limit int) (http.Header, []byte, error) {
	resp, err := f.api.roundTrip(ctx, http.MethodGet, path, "application/json", nil)
	if err != nil {
		return nil, nil, noAnswer(ctx, errForgeFailed, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		limit = errorBodyLimit
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		failed := noAnswer(ctx, errForgeFailed, err)
		if resp.StatusCode == http.StatusOK {
			return nil, nil, fmt.Errorf("%w: incomplete response", failed)
		}
		return nil, nil, fmt.Errorf("%w: %w", failed, statusError(resp.StatusCode, nil))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, nil, f.responseError(ctx, resp.StatusCode, b)
	}
	if len(b) > limit {
		return nil, nil, ErrTooLarge
	}
	return resp.Header, b, nil
}

// The forge sends one link and one relation. Taking just the first next
// link would silently accept a second cursor or a damaged last page.
var pullLink = regexp.MustCompile(`(?i)^[ \t]*<([a-z0-9._~!$&'()*+,=:@/?%-]+)>[ \t]*;[ \t]*rel[ \t]*=[ \t]*("next"|next)[ \t]*$`)

func nextPullPage(h http.Header, path string, size int, seen map[string]bool) (string, error) {
	links := h.Values("Link")
	if len(links) == 0 {
		return "", nil
	}
	match := pullLink.FindStringSubmatch(links[0])
	if len(links) != 1 || match == nil {
		return "", ErrLink
	}
	endpoint, raw, _ := strings.Cut(match[1], "?")
	q, err := url.ParseQuery(raw)
	cursor := q.Get("cursor")
	if err != nil || endpoint != path || strings.Count(raw, "&") != 1 || q.Get(limitParam) != strconv.Itoa(size) || cursor == "" || seen[cursor] {
		return "", ErrLink
	}
	seen[cursor] = true
	return match[1], nil
}

// Count while decoding so a page of tiny objects can't allocate a large
// slice of PullRequests.
func parsePullPage(b []byte, size int) ([]PullRequest, error) {
	n := 0
	item := json.UnmarshalFromFunc(func(dec *jsontext.Decoder, p *PullRequest) error {
		if n++; n > size {
			return errForgeResponse
		}
		raw, err := dec.ReadValue()
		if err != nil || !decodePull(raw, p, pullListItem) {
			return errForgeResponse
		}
		return nil
	})
	var list struct {
		Pulls []PullRequest `json:"pull_requests"`
	}
	if json.Unmarshal(b, &list, json.WithUnmarshalers(item)) != nil || list.Pulls == nil {
		return nil, errForgeResponse
	}
	return list.Pulls, nil
}

type pullShape uint8

const (
	pullListItem pullShape = iota
	pullView
	pullPost
)

// decodePull also checks field presence. A nil pointer alone can't tell
// an unknown comparison from an older forge that didn't send these fields.
func decodePull(raw []byte, p *PullRequest, shape pullShape) bool {
	var fields struct {
		Eligible    *bool          `json:"independent_review_eligible"`
		Description jsontext.Value `json:"description"`
		Edited      jsontext.Value `json:"description_edited_at"`
		Version     struct {
			Outdated jsontext.Value `json:"outdated"`
			Source   jsontext.Value `json:"source_moved"`
			Target   jsontext.Value `json:"target_moved"`
			Forward  jsontext.Value `json:"fast_forward"`
			Reason   jsontext.Value `json:"fast_forward_reason"`
		} `json:"version"`
	}
	if json.Unmarshal(raw, p, json.RejectUnknownMembers(shape == pullPost)) != nil || json.Unmarshal(raw, &fields) != nil || fields.Eligible == nil {
		return false
	}
	v := &p.Version
	if !ulidForm.MatchString(p.ID) || !ulidForm.MatchString(p.RepositoryID) || !ulidForm.MatchString(v.ID) ||
		!validCheckCommit(v.SourceOID) || !validCheckCommit(v.TargetOID) || !validCheckCommit(v.MergeBaseOID) ||
		!pullTime(p.CreatedAt) || !pullTime(v.CreatedAt) || p.Title == "" || utf8.RuneCountInString(p.Title) > 256 || strings.ContainsRune(p.Title, 0) ||
		!pullBranch(v.SourceRef) || !pullBranch(v.TargetRef) || v.SourceRef == v.TargetRef {
		return false
	}
	switch p.State {
	case pullOpen, "merging", "merged", "closed":
	default:
		return false
	}
	if p.DescriptionRevision < 1 || (len(fields.Edited) != 0) != (p.DescriptionRevision > 1) ||
		p.DescriptionRevision > 1 && (p.DescriptionEditedAt == nil || !pullTime(*p.DescriptionEditedAt)) {
		return false
	}
	m := fields.Version
	if shape == pullListItem {
		return len(fields.Description) == 0 && len(m.Outdated) == 0 && v.PullComparison == nil
	}
	if p.Description == nil || strings.ContainsRune(*p.Description, 0) {
		return false
	}
	if shape == pullPost {
		return len(m.Outdated) == 0 && v.PullComparison == nil
	}
	if v.Outdated == nil {
		return false
	}
	if v.PullComparison == nil {
		return true
	}
	if len(m.Source) == 0 || len(m.Target) == 0 || len(m.Forward) == 0 || len(m.Reason) == 0 ||
		v.SourceMoved != nil && (!*v.SourceMoved || !*v.Outdated) || v.TargetMoved != nil && (!*v.TargetMoved || !*v.Outdated) {
		return false
	}
	if v.FastForward == nil {
		return v.FastForwardReason != nil && *v.FastForwardReason != ""
	}
	return v.FastForwardReason == nil && (*v.FastForward == "possible" || *v.FastForward == "rebase_needed" || *v.FastForward == "integrated")
}

func pullBranch(ref string) bool {
	return strings.HasPrefix(ref, branchPrefix) && len(ref) > len(branchPrefix) && len(ref) <= maxBranchSize && !strings.ContainsRune(ref, 0)
}

// time.Parse alone accepts a single digit hour and a comma before fractions.
var pullTimestamp = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]+)?Z$`)

func pullTime(s string) bool {
	if !pullTimestamp.MatchString(s) {
		return false
	}
	_, err := time.Parse(time.RFC3339, s)
	return err == nil
}
