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
	"unicode"
	"unicode/utf8"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// Codes of an *Error from ReportCheck, with CodeManifestTooLarge and CodeOutcomeUnknown.
const (
	// CodeCheckRefused means that storage takes no report with these values, because of
	// the repository ID, the marker or the number of results that the commit has.
	CodeCheckRefused = "check_refused"

	// CodeCheckConflict means that the current result isn't the one that After names, or
	// has the ID of the report and other values. Older servers also use it when
	// other writes won every attempt.
	CodeCheckConflict = "check_conflict"

	// CodeCheckBusy means that other writes won every attempt of this request.
	CodeCheckBusy = "check_busy"
)

// CodeListChanged is the Code of the 409 *Error from ListChecks when the repository
// changed since the first page. The caller drops the pages it has and starts again
// without a cursor.
const CodeListChanged = "list_changed"

var (
	// ErrCheckRequest reports a value or an access token that ReportCheck or ListChecks
	// refuses before it sends anything.
	ErrCheckRequest = errors.New("client: invalid check request")

	errCheckFailed   = errors.New("client: check request failed")
	errCheckResponse = errors.New("client: malformed check response")
)

// checkStatus and listChecksStatus are registrationStatus for ReportCheck and ListChecks.
var (
	checkStatus = map[string]int{
		CodeCheckRefused:     http.StatusConflict,
		CodeCheckConflict:    http.StatusConflict,
		CodeCheckBusy:        http.StatusConflict,
		CodeManifestTooLarge: http.StatusConflict,
		CodeOutcomeUnknown:   http.StatusServiceUnavailable,
	}
	listChecksStatus = map[string]int{CodeListChanged: http.StatusConflict}
)

var (
	webScheme = regexp.MustCompile(`^https?$`)

	// credentialParam matches the lowercase name of a link parameter that storage refuses
	// (Spec 4 section 3.5.12).
	credentialParam = regexp.MustCompile(`^(access_token|refresh_token|id_token|private_token|job_token|token|` +
		`client_secret|password|api_key|apikey|x-amz-signature|x-goog-signature)$`)
)

const (
	maxCheckContext     = 255
	maxCheckDescription = 255
	maxCheckURL         = 1024

	// checksPerPage is the number of results ListChecks asks for, the most a server
	// allows.
	checksPerPage = 100

	// checksLimit bounds the bytes read from a page. A result stays below 10 KiB, also
	// with every character escaped.
	checksLimit = 1 << 20
)

// ReportCheck reports what the service account of the client's token found for a commit,
// and returns the result that storage then holds, only if it has every value of report.
// The next report of the same check names its Seq in After.
//
// The caller stores report, with an ID of its own, before it calls this. RepositoryId is
// the repository that it means, and Marker and After come from ListChecks or, for After,
// from the result of the report before. The client never fills in or changes a value, and
// refuses a report without After, or with an After of 1, which no result has.
//
// Check an error for ErrOutcomeUnknown first. The report may then be recorded or may still
// become so. That covers every answer that doesn't prove a refusal, such as a 401, a 422 or
// a 409 without a known code, which a proxy can send after storage has committed. What the
// caller does next depends on the *Error it wraps, if a response came.
//   - With the StatusCode 409 it must stop, and the outcome stays unknown.
//   - Otherwise it calls ReportCheck again with the same report, also with a renewed token.
//
// Without ErrOutcomeUnknown, this request recorded nothing. An *Error then has one of the
// 409 codes, and any other error means that nothing was sent. An earlier request with the
// same report may still have committed or can still commit.
//   - After CodeManifestTooLarge, the caller can send the same report again once the
//     repository has room (docs/adr/0119-check-and-policy-manifest-cap.md).
//   - After CodeCheckBusy, the caller may resend the identical report at most twice
//     for contention, with increasing randomized backoff within the original deadline.
//     Other replies and restarts never reset this limit (Spec 13, section 4.9.1).
//   - After CodeCheckConflict or CodeCheckRefused it must stop. It must not send its result
//     with a newer After, because that could replace the result of a newer run.
//
// The client sends the request once and sets no deadline of its own. The errors hold no
// text from the response, the transport or the token source, and no value of the report.
// An *Error has no RequestID, because a proxy can put the ID of the report there.
func (c *Client) ReportCheck(ctx context.Context, org, repo string, report storageapiv1.CheckReport) (*storageapiv1.CheckResult, error) {
	// The token source can change what the caller's pointers point to.
	report.After, report.Description, report.TargetUrl = clonePtr(report.After), clonePtr(report.Description), clonePtr(report.TargetUrl)
	if !validCheckReport(&report) {
		return nil, fmt.Errorf("%w: missing or malformed value", ErrCheckRequest)
	}

	// Storage's answer to a name that it never accepts would leave the outcome unknown.
	path, err := registrationPath(org, repo, "/review/checks")
	if err != nil {
		return nil, err
	}
	one, err := c.forChecks(ctx)
	if err != nil {
		return nil, err
	}
	resp, err := one.roundTrip(ctx, http.MethodPost, path, "application/json", report)
	if err != nil {
		return nil, noAnswer(ctx, ErrOutcomeUnknown, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, errorBodyLimit+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", noAnswer(ctx, ErrOutcomeUnknown, err), statusError(resp.StatusCode, nil))
	}
	if resp.StatusCode != http.StatusOK {
		// A proxy can answer with the ID of the report as the request ID.
		e := codedError(resp.StatusCode, nil, b, checkStatus)
		e.RequestID = ""

		// A code comes only with its own status, and every 409 code is a refusal.
		if e.Code != "" && e.StatusCode == http.StatusConflict {
			return nil, e
		}
		return nil, fmt.Errorf("%w: %w", ErrOutcomeUnknown, e)
	}
	got, err := matchCheckResult(b, &report)
	if err != nil {
		return nil, fmt.Errorf("%w: %w: %w", ErrOutcomeUnknown, err, statusError(resp.StatusCode, nil))
	}
	return got, nil
}

// forChecks returns a copy of c that sends the token it reads here, and a report only once.
// Both routes need a signed-in caller, so a missing token is refused too.
func (c *Client) forChecks(ctx context.Context) (*Client, error) {
	tok, err := c.readToken(ctx, ErrCheckRequest)
	if err != nil {
		return nil, err
	}
	if !decodableToken(tok) {
		return nil, fmt.Errorf("%w: missing or malformed access token", ErrCheckRequest)
	}
	one := *c
	one.token = func(context.Context) (string, error) { return tok, nil }
	hc := *c.hc
	hc.Transport = singleSend{hc.Transport}
	one.hc = &hc
	return &one, nil
}

// CheckQuery selects one page of the current check results of a commit.
type CheckQuery struct {
	// RepositoryID is the ULID of the repository that the caller means.
	RepositoryID string

	// Commit is the full ID of the commit. Storage doesn't say if the repository
	// lacks it, and the list is then empty.
	Commit string

	// Cursor is the Next of the page before, and "" for the first page. It holds
	// until the next commit to the repository.
	Cursor string
}

// CheckPage is one page of check results, in no particular order.
type CheckPage struct {
	// Marker is the review marker that a report has to name. It is set also without
	// results.
	Marker  string
	Results []storageapiv1.CheckResult

	// Next is the opaque cursor of the next page, and "" only for a page without a Link
	// header, which is the last one. The caller has all results only once it has read it.
	Next string
}

// ListChecks reads one page of the current check results of a commit. It refuses a page
// with a missing or malformed value, with two results of one reporter for the same check,
// or with more results than it asked for.
//
// An *Error with CodeListChanged means that the caller has to start again without a
// cursor. ErrLink means that the page has a Link header without a link to the next page
// of this list. Any status but 200 is an *Error, because a 206 holds only part of the page.
// The errors hold no text from the response, the transport or the token source.
func (c *Client) ListChecks(ctx context.Context, org, repo string, q CheckQuery) (*CheckPage, error) {
	if !ulidForm.MatchString(q.RepositoryID) || !validCheckCommit(q.Commit) {
		return nil, fmt.Errorf("%w: malformed repository or commit ID", ErrCheckRequest)
	}
	endpoint, err := repoPath(org, repo, "/review/checks/"+q.Commit)
	if err != nil {
		return nil, err
	}
	params := url.Values{limitParam: {strconv.Itoa(checksPerPage)}, repositoryIDParam: {q.RepositoryID}}
	if q.Cursor != "" {
		params.Set("cursor", q.Cursor)
	}
	one, err := c.forChecks(ctx)
	if err != nil {
		return nil, err
	}
	resp, err := one.roundTrip(ctx, http.MethodGet, endpoint+"?"+params.Encode(), "application/json", nil)
	if err != nil {
		return nil, noAnswer(ctx, errCheckFailed, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, checksLimit+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", noAnswer(ctx, errCheckFailed, err), statusError(resp.StatusCode, resp.Header))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, codedError(resp.StatusCode, resp.Header, b, listChecksStatus)
	}
	if len(b) > checksLimit {
		return nil, ErrTooLarge
	}
	page, err := parseCheckList(b)
	if err != nil {
		return nil, err
	}

	// The error of nextCursor quotes the link. A Link header without a next link would
	// make an incomplete list look complete.
	page.Next, err = nextCursor(resp.Header, endpoint, params)
	if err != nil || page.Next == "" && len(resp.Header.Values("Link")) > 0 || page.Next != "" && page.Next == q.Cursor {
		return nil, ErrLink
	}
	return page, nil
}

// parseCheckList returns the page in b, without Next.
func parseCheckList(b []byte) (*CheckPage, error) {
	// An empty result is 2 bytes in the answer and far more in memory, so the results are
	// counted while they are decoded. ErrUnsupported selects the default decoding.
	n := 0
	limit := json.UnmarshalFromFunc(func(*jsontext.Decoder, *jsontext.Value) error {
		if n++; n > checksPerPage {
			return errCheckResponse
		}
		return errors.ErrUnsupported
	})
	var list struct {
		Marker  string           `json:"marker"`
		Results []jsontext.Value `json:"results"`
	}
	if json.Unmarshal(b, &list, json.WithUnmarshalers(limit)) != nil || !reviewMarker.MatchString(list.Marker) || list.Results == nil {
		return nil, errCheckResponse
	}
	type check struct{ context, reporter string }
	seen := make(map[check]bool, len(list.Results))
	page := &CheckPage{Marker: list.Marker, Results: make([]storageapiv1.CheckResult, len(list.Results))}
	for i, raw := range list.Results {
		r, err := parseCheckResult(raw)
		if err != nil {
			return nil, err
		}
		key := check{r.Context, r.Reporter}
		if seen[key] {
			return nil, errCheckResponse
		}
		seen[key] = true
		page.Results[i] = *r
	}
	return page, nil
}

// matchCheckResult returns the result b if it has every value of report.
func matchCheckResult(b []byte, report *storageapiv1.CheckReport) (*storageapiv1.CheckResult, error) {
	if len(b) > errorBodyLimit {
		return nil, errCheckResponse
	}
	got, err := parseCheckResult(b)
	if err != nil {
		return nil, err
	}
	want := storageapiv1.CheckResult{
		Context: report.Context, State: report.State, Id: report.Id, After: *report.After,
		Reporter: got.Reporter, Seq: got.Seq,
	}
	if report.Description != nil {
		want.Description = *report.Description
	}
	if report.TargetUrl != nil {
		want.TargetUrl = *report.TargetUrl
	}
	if *got != want {
		return nil, errCheckResponse
	}
	return got, nil
}

// parseCheckResult returns the result b if every value is there and has its form.
func parseCheckResult(b []byte) (*storageapiv1.CheckResult, error) {
	// In the generated type, a missing or null after looks like a result that replaced
	// none.
	var got struct {
		Context     string                  `json:"context"`
		Reporter    string                  `json:"reporter"`
		State       storageapiv1.CheckState `json:"state"`
		ID          string                  `json:"id"`
		After       *uint64                 `json:"after"`
		Seq         uint64                  `json:"seq"`
		Description *string                 `json:"description"`
		TargetURL   *string                 `json:"target_url"`
	}
	if json.Unmarshal(b, &got) != nil || got.After == nil || got.Description == nil || got.TargetURL == nil {
		return nil, errCheckResponse
	}

	// Sequence 1 creates the repository, so no report can have it.
	account, ok := strings.CutPrefix(got.Reporter, "serviceaccount:")
	if !ok || !validOrg(account) || !validCheckContext(got.Context) || !got.State.Valid() || !ulidForm.MatchString(got.ID) ||
		got.Seq < 2 || *got.After == 1 || *got.After >= got.Seq || !validCheckDescription(*got.Description) || !validCheckURL(*got.TargetURL) {
		return nil, errCheckResponse
	}
	return &storageapiv1.CheckResult{
		Context: got.Context, Reporter: got.Reporter, State: got.State, Id: got.ID, After: *got.After, Seq: got.Seq,
		Description: *got.Description, TargetUrl: *got.TargetURL,
	}, nil
}

// validCheckReport reports whether storage accepts the form of every value of r. The 422
// for a malformed one would leave the outcome unknown each time. Sequence 1 creates the
// repository, so no report can replace a result there.
func validCheckReport(r *storageapiv1.CheckReport) bool {
	if r.After == nil || *r.After == 1 || !ulidForm.MatchString(r.RepositoryId) || !reviewMarker.MatchString(r.Marker) || !validCheckCommit(r.Commit) ||
		!validCheckContext(r.Context) || !r.State.Valid() || !ulidForm.MatchString(r.Id) {
		return false
	}
	return (r.Description == nil || validCheckDescription(*r.Description)) && (r.TargetUrl == nil || validCheckURL(*r.TargetUrl))
}

func validCheckCommit(oid string) bool {
	return commitID.MatchString(oid) && strings.Trim(oid, "0") != ""
}

func validCheckContext(s string) bool {
	return s != "" && len(s) <= maxCheckContext && utf8.ValidString(s) && !strings.ContainsFunc(s, unicode.IsControl)
}

func validCheckDescription(s string) bool {
	// JSON encoding would replace invalid UTF-8.
	return len(s) <= maxCheckDescription && utf8.ValidString(s)
}

// validCheckURL reports whether s is empty or a link that a result can have.
func validCheckURL(s string) bool {
	if s == "" {
		return true
	}

	// url.Parse accepts control characters in a fragment.
	if len(s) > maxCheckURL || !utf8.ValidString(s) || strings.ContainsFunc(s, unicode.IsControl) {
		return false
	}
	u, err := url.Parse(s)
	return err == nil && webScheme.MatchString(u.Scheme) && u.Hostname() != "" && u.User == nil && !hasCredentialParam(s)
}

// hasCredentialParam reports whether the query or fragment of s has a parameter that
// storage refuses as a credential.
func hasCredentialParam(s string) bool {
	i := strings.IndexAny(s, "?#")
	if i < 0 {
		return false
	}
	for _, param := range strings.FieldsFunc(s[i:], func(r rune) bool { return strings.ContainsRune("?#&;", r) }) {
		name, _, ok := strings.Cut(param, "=")
		if !ok {
			continue
		}

		// A name with a broken escape decodes to "", which doesn't match.
		name, _ = url.QueryUnescape(name)
		if credentialParam.MatchString(strings.ToLower(name)) {
			return true
		}
	}
	return false
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	return new(*p)
}
