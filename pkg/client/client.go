// Package client is a client for the margit Storage API (Spec 13), and in Forge for the
// pull requests and reviewer listings of the Forge API (Spec 14).
// It has the methods the margit CLI and the web UI use.
package client

import (
	"bytes"
	"cmp"
	"context"
	jsonv1 "encoding/json"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// ErrName reports an organization, repository or file name that would change
// the request path, such as "", "." or a name with a "/". The registration methods,
// GetMovedVersions, ApproveVersion, SubmitMerge, ReportCheck, ExplainAccess and the methods of Forge also
// return it for every other name that storage refuses.
var ErrName = errors.New("client: invalid name")

// ErrLink reports a Link header whose next URI isn't path-absolute, or isn't
// the next page of the commit, ref, check result, merge receipt, membership or pull request list.
// ListChecks, ListPullRequests and Memberships also refuse a Link header without a next link.
// Memberships also refuses more than 8 KiB of Link headers on one page.
var ErrLink = errors.New("client: invalid next link")

// ErrTooLarge reports a response with commits, tags or paths that is over commitsLimit, a list
// of refs over refsLimit, a page of check results over checksLimit, a WAL entry over
// walEntryLimit, a patch over PreviewLimit, a ref policy over refPolicyLimit, memberships
// over membershipsLimit or membershipsMaxPages, an access explanation over accessLimit, or
// a pull request response over the limit of ListPullRequests or GetPullRequest.
var ErrTooLarge = errors.New("client: response too large")

// Error is a non-2xx response, with the body of Spec 13 section 3.2. From
// VerifiedCaller, GetWALPosition, GetWALHead, ListChecks, ListPullRequests, GetPullRequest,
// CheckedWriteIntent, Memberships, ExplainAccess and the patch methods it can also be a 2xx response other than 200.
// From SuspendAccount and ReactivateAccount it can be any response, together with
// ErrOutcomeUnknown when the response doesn't settle the outcome, and so it can
// from RegisterPullRequest, RegisterVersion, RegisterAutomaticVersion, SubmitMerge, ApproveVersion,
// ReportCheck, SetRefPolicy, AddReviewerSelf, RemoveReviewerSelf, AddComment, AssignReviewer, RemoveReviewer,
// OpenPullRequest, RefreshPullRequest, ClosePullRequest, EditDescription and MergePullRequest.
type Error struct {
	StatusCode int

	// Message is the server's message or the HTTP status text. It is empty for a
	// status that has no text.
	Message   string
	RequestID string

	// Code tells apart errors with the same status, such as
	// CodeInvalidReviewerClient. It is empty for most errors. From the
	// registration, receipt, approval and check methods and SetRefPolicy it is
	// empty for a code that isn't one of theirs.
	Code string

	// Account is the confirmed state of the account in a 409 from
	// SuspendAccount or ReactivateAccount, and nil otherwise.
	Account *storageapiv1.AccountStatus
}

func (e *Error) Error() string {
	msg := e.Message
	if msg == "" {
		msg = fmt.Sprintf("status %d", e.StatusCode)
	}
	if e.RequestID == "" {
		return msg
	}
	return fmt.Sprintf("%s (request %s)", msg, e.RequestID)
}

// Query parameters that several routes take.
const (
	limitParam        = "limit"
	repositoryIDParam = "repository_id"
)

// Client calls one margit server.
type Client struct {
	baseURL   string
	token     func(context.Context) (string, error)
	hc        *http.Client
	userAgent string

	// reviewerClient is the forge's credential for one ActiveAccounts call, with
	// a token or a session. It is set only on the copy of the client that makes
	// the call.
	reviewerClient string

	// forgeClient is the forge's credential for one registration, merge or receipt call. It
	// is set only on the copy of the client that makes the call.
	forgeClient string

	// reviewerChange has the headers of one change of a reviewer listing. It is set only on
	// the copy of a Forge's client that makes the call.
	reviewerChange *ReviewerChange

	// Only the copy for one checked intent request holds the IDs from storage.
	expectedAccountID, expectedRepositoryID string

	// Set only on the copy for one write with an intent.
	writeIntent, writeKey string
}

// New returns a client for baseURL, such as https://git.example.com.
// token returns the access token for each request, or "" for an anonymous one.
// A nil token makes every request anonymous, and a nil hc means a zero
// http.Client. The client copies hc and sets it to follow no redirect, so the
// token never reaches another URL.
//
// The caller must trust hc.Transport and every RoundTripper it wraps, because they
// see each request with its credentials and the client can't check what they do.
// They must not
//   - add or change credentials, such as an Authorization or a Cookie header. That
//     rules out the transport of an oauth2 client. A token belongs in token.
//   - follow a redirect, or send the request to another server.
//   - send an https request without TLS or without verifying the certificate.
//   - log or export the Authorization, Cookie, Margit-Forge-Client or
//     Margit-Reviewer-Client header.
//   - log or export Margit-Expected-Account-ID, Margit-Expected-Repository-ID,
//     Margit-Write-Intent, Idempotency-Key, a checked intent response, a comment or
//     the body of a pull request or its answer.
//   - log or export the handle in an assignment request or response body or in
//     the last path segment of a RemoveReviewer request.
//   - log or export the operation ID in the URL of a merge receipt request. It is the
//     last path segment of GetMergeReceipt, and the cursor in the query of
//     ListMergeReceipts and in the Link header of its answer.
//   - log or export the body of a merge, cancellation, receipt or merge ticket request,
//     or of its answer. These hold the merge binding and the ticket.
//   - log or export the body of an approval or its receipt, which hold the
//     operation ID.
//   - log or export the body of a check report or its answer, because a link can hold a
//     secret that nothing recognizes.
//   - send the POST of an account change, a registration, a merge, a cancellation,
//     an approval or a check report, the PUT of a ref policy, or any Forge POST or
//     DELETE, more than once, whatever the answer or the error. The client would see only the
//     last answer. That can be a refusal, although the first request can still commit,
//     and the error then lacks ErrOutcomeUnknown. The client clears GetBody on these
//     requests, which stops http.Transport but not a wrapper that buffers the body.
//
// A transport with its own root CAs, proxy or timeouts is fine, and so is a wrapper
// for metrics or tracing that redacts these values.
func New(baseURL string, token func(context.Context) (string, error), hc *http.Client) *Client {
	if token == nil {
		token = func(context.Context) (string, error) { return "", nil }
	}
	if hc == nil {
		hc = &http.Client{}
	}
	c := *hc
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{
		baseURL:   strings.TrimSuffix(baseURL, "/"),
		token:     token,
		hc:        &c,
		userAgent: "margit/" + version(),
	}
}

func version() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "unknown"
}

// segment escapes one name for a path. Spec 13 answers an invalid name with
// 404, but ".." or a "/" would reach another route first. Section 8.2 has the
// client escape every byte that isn't unreserved, and url.PathEscape leaves
// some of them.
func segment(name string) (string, error) {
	if name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
		return "", fmt.Errorf("%w: %q", ErrName, name)
	}
	return strings.ReplaceAll(url.QueryEscape(name), "+", "%20"), nil
}

func repoPath(org, repo, suffix string) (string, error) {
	o, err := segment(org)
	if err != nil {
		return "", err
	}
	r, err := segment(repo)
	if err != nil {
		return "", err
	}
	return "/-/api/v1/repos/" + o + "/" + r + suffix, nil
}

// do sends one request and decodes a 2xx body into out. It returns the
// response's headers.
func (c *Client) do(ctx context.Context, method, path string, in, out any) (http.Header, error) {
	resp, err := c.send(ctx, method, path, "application/json", in)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := json.UnmarshalRead(resp.Body, out); err != nil {
		return nil, fmt.Errorf("client: decode %s %s: %w", method, path, err)
	}
	return resp.Header, nil
}

// send sends one request and returns a 2xx response, whose body the caller
// closes. Any other status is an *Error.
func (c *Client) send(ctx context.Context, method, path, accept string, in any) (*http.Response, error) {
	resp, err := c.roundTrip(ctx, method, path, accept, in)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		defer func() { _ = resp.Body.Close() }()
		return nil, responseError(resp)
	}
	return resp, nil
}

// roundTrip sends one request and returns the response whatever its status.
// The caller closes the body.
func (c *Client) roundTrip(ctx context.Context, method, path, accept string, in any) (*http.Response, error) {
	var body io.Reader
	if in != nil {
		// The generated request types mark optional fields as pointers with
		// omitempty. encoding/json/v2 omits a pointer to "", so a client
		// would send no field where the caller set an empty, invalid value.
		b, err := jsonv1.Marshal(in)
		if err != nil {
			return nil, fmt.Errorf("client: encode request: %w", err)
		}
		body = bytes.NewReader(b)
	}
	return c.roundTripBody(ctx, method, path, accept, body)
}

// roundTripBody also takes a body whose exact bytes the caller saves before sending.
func (c *Client) roundTripBody(ctx context.Context, method, path, accept string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return nil, fmt.Errorf("client: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", c.userAgent)
	tok, err := c.token(ctx)
	if err != nil {
		return nil, fmt.Errorf("client: token: %w", err)
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	if c.reviewerClient != "" {
		req.Header.Set("Margit-Reviewer-Client", c.reviewerClient)
	}
	if c.forgeClient != "" {
		req.Header.Set("Margit-Forge-Client", c.forgeClient)
	}
	if c.reviewerChange != nil {
		req.Header.Set("Margit-Reviewer-Consent", c.reviewerChange.Consent)
		req.Header.Set("Idempotency-Key", c.reviewerChange.IdempotencyKey)
	}
	if c.writeIntent != "" {
		req.Header.Set("Margit-Write-Intent", c.writeIntent)
		req.Header.Set("Idempotency-Key", c.writeKey)
	}
	if c.expectedAccountID != "" {
		req.Header.Set("Margit-Expected-Account-ID", c.expectedAccountID)
		req.Header.Set("Margit-Expected-Repository-ID", c.expectedRepositoryID)
	}

	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("client: %w", err)
	}
	return resp, nil
}

// errorBodyLimit is the size of the largest error response the client decodes.
const errorBodyLimit = 64 << 10

func responseError(resp *http.Response) error {
	e := &Error{StatusCode: resp.StatusCode, Message: resp.Status}
	var body storageapiv1.Error
	b, err := io.ReadAll(io.LimitReader(resp.Body, errorBodyLimit+1))
	if err == nil && len(b) <= errorBodyLimit && json.Unmarshal(b, &body) == nil && body.Message != "" {
		e.Message = body.Message
		e.RequestID = body.RequestId
		if body.Code != nil {
			e.Code = *body.Code
		}
	}
	return e
}

// call sends one request and decodes the 2xx body as a T.
func call[T any](ctx context.Context, c *Client, method, path string, in any) (*T, error) {
	var out T
	if _, err := c.do(ctx, method, path, in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

const callerPath = "/-/api/v1/caller"

// callerLimit bounds the bytes VerifiedCaller reads from a response.
const callerLimit = 64 << 10

// callerKind is the form of a caller's kind. Later servers can add kinds, so
// the client doesn't refuse one it doesn't know.
var callerKind = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// Caller reads who the client's token belongs to. AccountId is nil for a
// service account, and for a human without an account or on a server with
// accounts disabled. A server that doesn't know the route answers 404.
func (c *Client) Caller(ctx context.Context) (*storageapiv1.Caller, error) {
	return call[storageapiv1.Caller](ctx, c, http.MethodGet, callerPath, nil)
}

// VerifiedCaller is Caller for a client that acts on the account ID alone. It
// refuses any status but 200, and an answer without a well-formed kind, a
// subject, and an account ID that is null or well-formed.
func (c *Client) VerifiedCaller(ctx context.Context) (*storageapiv1.Caller, error) {
	resp, err := c.send(ctx, http.MethodGet, callerPath, "application/json", nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, responseError(resp)
	}

	// A null account_id sets the pointer to nil, and a missing one leaves the
	// empty string, which the check below refuses.
	missing := ""
	out := storageapiv1.Caller{AccountId: &missing}
	body := &io.LimitedReader{R: resp.Body, N: callerLimit + 1}
	if err := json.UnmarshalRead(body, &out); err != nil {
		return nil, fmt.Errorf("client: decode GET %s: %w", callerPath, err)
	}

	// The errors leave out the values, because they identify a person.
	switch {
	case body.N == 0:
		return nil, errors.New("client: caller response too large")
	case !callerKind.MatchString(string(out.Kind)):
		return nil, errors.New("client: caller has a missing or malformed kind")
	case out.Subject == "":
		return nil, errors.New("client: caller has no subject")
	case out.AccountId != nil && !ulidForm.MatchString(*out.AccountId):
		return nil, errors.New("client: caller has a missing or malformed account_id")
	}
	return &out, nil
}

// CreateOrg creates an organization.
func (c *Client) CreateOrg(ctx context.Context, name string) (*storageapiv1.Organization, error) {
	return call[storageapiv1.Organization](ctx, c, http.MethodPost, "/-/api/v1/orgs", storageapiv1.CreateOrganizationRequest{Name: name})
}

// GetOrg reads an organization.
func (c *Client) GetOrg(ctx context.Context, org string) (*storageapiv1.Organization, error) {
	o, err := segment(org)
	if err != nil {
		return nil, err
	}
	return call[storageapiv1.Organization](ctx, c, http.MethodGet, "/-/api/v1/orgs/"+o, nil)
}

// CreateRepo creates a repository in org.
func (c *Client) CreateRepo(ctx context.Context, org string, req storageapiv1.CreateRepositoryRequest) (*storageapiv1.Repository, error) {
	o, err := segment(org)
	if err != nil {
		return nil, err
	}
	return call[storageapiv1.Repository](ctx, c, http.MethodPost, "/-/api/v1/orgs/"+o+"/repos", req)
}

// ListRepos returns every repository of org that the caller may read,
// following the Link header across pages.
func (c *Client) ListRepos(ctx context.Context, org string) ([]storageapiv1.Repository, error) {
	repos, _, err := c.ListReposLimited(ctx, org, 0)
	return repos, err
}

// ListAllRepos reads the repositories of all organizations that the caller may
// read, as far as storage looks them up in one request.
func (c *Client) ListAllRepos(ctx context.Context) (*storageapiv1.HostRepositoryList, error) {
	var list storageapiv1.HostRepositoryList
	if _, err := c.getLimited(ctx, "/-/api/v1/repos", commitsLimit, &list); err != nil {
		return nil, err
	}
	return &list, nil
}

// ListReposLimited reads up to maxPages pages and reports whether another
// page exists. A nonpositive maxPages reads all pages.
func (c *Client) ListReposLimited(ctx context.Context, org string, maxPages int) ([]storageapiv1.Repository, bool, error) {
	o, err := segment(org)
	if err != nil {
		return nil, false, err
	}
	repos := []storageapiv1.Repository{}
	path := "/-/api/v1/orgs/" + o + "/repos"
	for n := 0; path != "" && (maxPages <= 0 || n < maxPages); n++ {
		var page storageapiv1.RepositoryList
		h, err := c.do(ctx, http.MethodGet, path, nil, &page)
		if err != nil {
			return nil, false, err
		}
		repos = append(repos, page.Repositories...)
		if path, err = nextLink(h); err != nil {
			return nil, false, err
		}
	}
	return repos, path != "", nil
}

// nextLink returns the rel="next" URI of a Link header (RFC 8288), or ""
// when there is none. It refuses a URI that could name another host.
func nextLink(h http.Header) (string, error) {
	for _, v := range h.Values("Link") {
		for target, params := range linkValues(v) {
			if !isNext(params) {
				continue
			}
			if !strings.HasPrefix(target, "/") || strings.HasPrefix(target, "//") || strings.ContainsAny(target, "\\\r\n") {
				return "", fmt.Errorf("%w: %q", ErrLink, target)
			}
			return target, nil
		}
	}
	return "", nil
}

// linkValues yields the target and the parameters of each link-value in a
// Link field. A comma inside <...> or a quoted string doesn't end a value.
// A value without <...> yields an empty target, which nextLink refuses.
func linkValues(v string) func(yield func(string, string) bool) {
	return func(yield func(string, string) bool) {
		for v != "" {
			v = strings.TrimLeft(v, " \t,")
			if v == "" {
				return
			}
			var target string
			if v[0] == '<' {
				end := strings.IndexByte(v, '>')
				if end < 0 {
					yield(v, "")
					return
				}
				target, v = v[1:end], v[end+1:]
			}
			end := unquotedIndex(v, ',')
			params := v[:end]
			v = v[end:]
			if !yield(target, params) {
				return
			}
		}
	}
}

// unquotedIndex returns the index of the first sep outside a quoted string,
// or len(v).
func unquotedIndex(v string, sep byte) int {
	quoted := false
	for i := 0; i < len(v); i++ {
		switch v[i] {
		case '\\':
			if quoted {
				i++
			}
		case '"':
			quoted = !quoted
		case sep:
			if !quoted {
				return i
			}
		}
	}
	return len(v)
}

// isNext reports whether params hold rel with the relation type next.
func isNext(params string) bool {
	for params != "" {
		end := unquotedIndex(params, ';')
		p := params[:end]
		params = strings.TrimPrefix(params[end:], ";")
		k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "rel") {
			continue
		}
		for rel := range strings.FieldsSeq(strings.Trim(strings.TrimSpace(v), `"`)) {
			if strings.EqualFold(rel, "next") {
				return true
			}
		}
		// RFC 8288 section 3: only the first rel counts.
		return false
	}
	return false
}

// GetRepo reads a repository.
func (c *Client) GetRepo(ctx context.Context, org, repo string) (*storageapiv1.Repository, error) {
	p, err := repoPath(org, repo, "")
	if err != nil {
		return nil, err
	}
	return call[storageapiv1.Repository](ctx, c, http.MethodGet, p, nil)
}

// GetTree reads the directory at path, which is "" for the root and otherwise
// names separated by "/", as raw bytes. ref is a full ref name or an object
// ID, and "" means the default branch.
func (c *Client) GetTree(ctx context.Context, org, repo, ref, path string) (*storageapiv1.Tree, error) {
	p, err := browsePath(org, repo, "/tree", ref, path)
	if err != nil {
		return nil, err
	}
	return call[storageapiv1.Tree](ctx, c, http.MethodGet, p, nil)
}

// ListPaths reads the paths of all files at ref, which is as in GetTree.
func (c *Client) ListPaths(ctx context.Context, org, repo, ref string) (*storageapiv1.PathList, error) {
	p, err := browsePath(org, repo, "/paths", ref, "")
	if err != nil {
		return nil, err
	}
	var list storageapiv1.PathList
	if _, err := c.getLimited(ctx, p, commitsLimit, &list); err != nil {
		return nil, err
	}
	return &list, nil
}

// GetLastCommits reads the last commit that changed each entry of the
// directory at path. ref and path are as in GetTree.
func (c *Client) GetLastCommits(ctx context.Context, org, repo, ref, path string) (*storageapiv1.LastCommits, error) {
	p, err := browsePath(org, repo, "/last-commits", ref, path)
	if err != nil {
		return nil, err
	}
	var last storageapiv1.LastCommits
	if _, err := c.getLimited(ctx, p, commitsLimit, &last); err != nil {
		return nil, err
	}
	return &last, nil
}

// browsePath returns the request path of a browse route, such as "/tree", for
// the raw bytes of path at ref.
func browsePath(org, repo, route, ref, path string) (string, error) {
	p, err := repoPath(org, repo, route)
	if err != nil {
		return "", err
	}
	if path != "" {
		names := strings.Split(path, "/")
		for i, name := range names {
			if names[i], err = segment(name); err != nil {
				return "", err
			}
		}
		p += "/" + strings.Join(names, "/")
	}
	if ref != "" {
		p += "?" + url.Values{"ref": {ref}}.Encode()
	}
	return p, nil
}

// PreviewLimit is the size in bytes of the largest file GetBlobPreview
// returns.
const PreviewLimit = 1 << 20

// BlobPreview is a file within the limit of the call that read it, or the size
// alone of a larger one.
type BlobPreview struct {
	// Data is the whole file, and nil when TooLarge is set.
	Data []byte

	// Size is the file's length in bytes. It is -1 for a file that is too
	// large and whose response didn't declare a length over the limit.
	Size int64

	TooLarge bool

	// Commit is the ID of the commit that the file was read from, or empty if the
	// server didn't name one.
	Commit string
}

// GetBlobPreview reads the file at path, with ref and path as in GetTree. It
// reads nothing of a file whose declared length is over PreviewLimit, and
// never more than PreviewLimit plus one byte.
func (c *Client) GetBlobPreview(ctx context.Context, org, repo, ref, path string) (*BlobPreview, error) {
	return c.GetBlobLimited(ctx, org, repo, ref, path, PreviewLimit)
}

// GetBlobLimited is GetBlobPreview with limit in place of PreviewLimit.
func (c *Client) GetBlobLimited(ctx context.Context, org, repo, ref, path string, limit int64) (*BlobPreview, error) { //nolint:revive // argument-limit: GetBlobPreview and its limit
	if path == "" {
		return nil, fmt.Errorf("%w: %q", ErrName, path)
	}
	p, err := browsePath(org, repo, "/blob", ref, path)
	if err != nil {
		return nil, err
	}
	resp, err := c.send(ctx, http.MethodGet, p, "*/*", nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	blob, err := readPreview(resp, p, limit)
	if err != nil {
		return nil, err
	}
	if oid := resp.Header.Get("Margit-Commit-Oid"); commitID.MatchString(oid) {
		blob.Commit = oid
	}
	return blob, nil
}

// readPreview reads the body of resp, the response to a GET of path, within
// the limits of GetBlobLimited.
func readPreview(resp *http.Response, path string, limit int64) (*BlobPreview, error) {
	if resp.ContentLength > limit {
		return &BlobPreview{Size: resp.ContentLength, TooLarge: true}, nil
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("client: read GET %s: %w", path, err)
	}
	if int64(len(b)) > limit {
		return &BlobPreview{Size: -1, TooLarge: true}, nil
	}
	return &BlobPreview{Data: b, Size: int64(len(b))}, nil
}

// commitID is the form of a full object ID.
var commitID = regexp.MustCompile(`^[0-9a-f]{40}$`)

// errReview is the error for a comparison whose review is missing or malformed. It
// holds nothing from the response.
var errReview = errors.New("missing or malformed review")

// Compare reads what head adds to base since their merge base. base and head
// are full ref names or commit IDs, and an empty base means the default branch.
// BaseOid and HeadOid are the commits the server compared. An answer without
// them, as from a server that predates them, is an error, and so is one that
// differs from a commit ID in base or head. The ID of an annotated tag is
// therefore an error too, because the server answers with the commit it tags.
// Any other missing field is an error, because its zero value would look like
// a comparison without changes. So is a number of commits other than AheadBy,
// unless Truncated is set, and a commit that has no full ID or is listed twice.
// More than maxCommits commits or maxFiles files are an error too, and Compare
// stops reading at the first one over. Review is always nil.
func (c *Client) Compare(ctx context.Context, org, repo, base, head string) (*storageapiv1.Comparison, error) {
	cmp, _, err := c.getComparison(ctx, org, repo, compareParams(base, head))
	return cmp, err
}

// CompareSigned is Compare with the result of checking each commit's signature. A
// server that is too old for it leaves Commit.Signature nil.
func (c *Client) CompareSigned(ctx context.Context, org, repo, base, head string) (*storageapiv1.Comparison, error) {
	params := compareParams(base, head)
	params.Set("signatures", "true")
	cmp, _, err := c.getComparison(ctx, org, repo, params)
	return cmp, err
}

// CompareForRegistration is Compare for a caller that registers a pull request or matches
// its branches with GetMovedVersions. It asks for the review marker too, and Review is
// never nil without an error. A nil Marker means that review is off or has ended. An
// answer without a well-formed review, as for an anonymous caller or from a server that
// predates it, is an error, because it doesn't say whether review is on. SourceSeq and
// TargetSeq are nil when the server doesn't know them or predates them, which doesn't mean
// that a branch never moved. The review counts toward the size limit, so ErrTooLarge
// doesn't show that a comparison which fits Compare changed.
func (c *Client) CompareForRegistration(ctx context.Context, org, repo, base, head string) (*storageapiv1.Comparison, error) {
	params := compareParams(base, head)
	params.Set("review", "true")
	cmp, review, err := c.getComparison(ctx, org, repo, params)
	if err != nil {
		return nil, err
	}
	if cmp.Review, err = parseReview(review); err != nil {
		return nil, fmt.Errorf("client: compare for registration: %w", err)
	}
	return cmp, nil
}

// getComparison requests and checks a comparison. It returns the review member unread, and
// nil if there is none.
func (c *Client) getComparison(ctx context.Context, org, repo string, params url.Values) (*storageapiv1.Comparison, jsontext.Value, error) {
	p, err := repoPath(org, repo, "/compare")
	if err != nil {
		return nil, nil, err
	}
	p += "?" + params.Encode()

	// The pointers hide the embedded fields of the same name, and stay nil for
	// a missing or null one.
	var cmp struct {
		storageapiv1.Comparison
		AheadBy   *int64 `json:"ahead_by"`
		BehindBy  *int64 `json:"behind_by"`
		Truncated *bool  `json:"truncated"`

		// Review stays raw, so that only CompareForRegistration depends on it.
		Review jsontext.Value `json:"review"`
	}

	// An empty object is 2 bytes in the response and over 100 in memory, so the
	// lists are counted while they are decoded. ErrUnsupported selects the
	// default decoding.
	commits, files := 0, 0
	limits := json.JoinUnmarshalers(
		json.UnmarshalFromFunc(func(*jsontext.Decoder, *storageapiv1.Commit) error {
			if commits++; commits > maxCommits {
				return fmt.Errorf("more than %d commits", maxCommits)
			}
			return errors.ErrUnsupported
		}),
		json.UnmarshalFromFunc(func(*jsontext.Decoder, *storageapiv1.FileChange) error {
			if files++; files > maxFiles {
				return fmt.Errorf("more than %d files", maxFiles)
			}
			return errors.ErrUnsupported
		}),
	)
	if _, err := c.getLimited(ctx, p, commitsLimit, &cmp, json.WithUnmarshalers(limits)); err != nil {
		return nil, nil, err
	}
	for _, tip := range []struct{ field, rev, oid string }{
		{"base_oid", params.Get("base"), cmp.BaseOid},
		{"head_oid", params.Get("head"), cmp.HeadOid},
		{"merge_base", "", cmp.MergeBase},
	} {
		if !commitID.MatchString(tip.oid) {
			return nil, nil, fmt.Errorf("client: GET %s: missing or malformed %s", p, tip.field)
		}
		if commitID.MatchString(tip.rev) && tip.oid != tip.rev {
			return nil, nil, fmt.Errorf("client: GET %s: %s is %s, want %s", p, tip.field, tip.oid, tip.rev)
		}
	}
	if cmp.AheadBy == nil || cmp.BehindBy == nil || cmp.Commits == nil || cmp.Files == nil || cmp.Truncated == nil {
		return nil, nil, fmt.Errorf("client: GET %s: incomplete comparison", p)
	}
	if n := len(cmp.Commits); !*cmp.Truncated && int64(n) != *cmp.AheadBy {
		return nil, nil, fmt.Errorf("client: GET %s: %d commits in a comparison that is %d ahead and not truncated", p, n, *cmp.AheadBy)
	}
	seen := make(map[string]bool, len(cmp.Commits))
	for i := range cmp.Commits {
		oid := cmp.Commits[i].Oid
		if !commitID.MatchString(oid) {
			return nil, nil, fmt.Errorf("client: GET %s: missing or malformed oid of commit %d", p, i)
		}
		if seen[oid] {
			return nil, nil, fmt.Errorf("client: GET %s: commit %s is listed twice", p, oid)
		}
		seen[oid] = true
	}
	out := cmp.Comparison
	out.AheadBy, out.BehindBy, out.Truncated = *cmp.AheadBy, *cmp.BehindBy, *cmp.Truncated
	return &out, cmp.Review, nil
}

// parseReview decodes the review of a comparison. A marker that is missing or
// malformed must not look like null, which means that review is off or has ended. A seq
// may be missing, as from an older server, but not malformed.
func parseReview(raw jsontext.Value) (*storageapiv1.ComparisonReview, error) {
	var in struct {
		Marker    jsontext.Value `json:"marker"`
		SourceSeq *uint64        `json:"source_seq"`
		TargetSeq *uint64        `json:"target_seq"`
	}

	// A missing review or marker is an empty value, which doesn't decode either.
	if json.Unmarshal(raw, &in) != nil {
		return nil, errReview
	}
	for _, seq := range []*uint64{in.SourceSeq, in.TargetSeq} {
		if seq != nil && *seq == 0 {
			return nil, errReview
		}
	}
	review := storageapiv1.ComparisonReview{SourceSeq: in.SourceSeq, TargetSeq: in.TargetSeq}
	if json.Unmarshal(in.Marker, &review.Marker) != nil {
		return nil, errReview
	}
	if review.Marker != nil {
		if id, ok := strings.CutPrefix(*review.Marker, "initial-"); !ok || !ulidForm.MatchString(id) {
			return nil, errReview
		}
	}
	return &review, nil
}

// ComparePatch reads the patch from the merge base of base and head to head,
// in git's format. base and head are full ref names or object IDs. The patch
// can hold bytes that aren't UTF-8. One over PreviewLimit is ErrTooLarge, and
// is read no further than GetBlobPreview reads a file. The server refuses a
// patch over its own, higher limit with a 422 *Error. Any status but 200 is an
// *Error, because a 206 holds only part of the patch.
func (c *Client) ComparePatch(ctx context.Context, org, repo, base, head string) ([]byte, error) {
	p, err := repoPath(org, repo, "/compare")
	if err != nil {
		return nil, err
	}
	return c.getPatch(ctx, p+"?"+compareParams(base, head).Encode())
}

// ComparePatchBetween is ComparePatch for the patch from mergeBase to head, two full
// commit IDs of which the first is an ancestor of the second. It refuses a patch
// unless the server names exactly these two as the commits it made the patch from.
// A server that predates the headers for them names none.
func (c *Client) ComparePatchBetween(ctx context.Context, org, repo, mergeBase, head string) ([]byte, error) {
	p, err := repoPath(org, repo, "/compare")
	if err != nil {
		return nil, err
	}
	return c.getPatchBetween(ctx, p+"?"+compareParams(mergeBase, head).Encode(), mergeBase, head)
}

func compareParams(base, head string) url.Values {
	return url.Values{"base": {base}, "head": {head}}
}

// FilePatchQuery selects one changed file of a comparison.
type FilePatchQuery struct {
	// Base and Head are full commit IDs. The server refuses ref names.
	Base, Head string

	// Path is the file's literal path, as raw bytes. For a deleted file it is
	// the path the file had.
	Path string

	// OldPath is the path before a rename, as raw bytes. It is "" for a file
	// that wasn't renamed.
	OldPath string
}

// CompareFilePatch is ComparePatch for the one changed file that q selects. The
// server's limit is PreviewLimit too, so a larger patch is usually a 422
// *Error. A 404 *Error means that the comparison has no such change, that a
// commit or the repository is missing, or that the server predates the route.
func (c *Client) CompareFilePatch(ctx context.Context, org, repo string, q FilePatchQuery) ([]byte, error) {
	p, err := filePatchPath(org, repo, q)
	if err != nil {
		return nil, err
	}
	return c.getPatch(ctx, p)
}

// CompareFilePatchBetween is CompareFilePatch with the check of
// ComparePatchBetween, where q.Base is the merge base.
func (c *Client) CompareFilePatchBetween(ctx context.Context, org, repo string, q FilePatchQuery) ([]byte, error) {
	p, err := filePatchPath(org, repo, q)
	if err != nil {
		return nil, err
	}
	return c.getPatchBetween(ctx, p, q.Base, q.Head)
}

// filePatchPath returns the path and query that ask for the patch q selects.
func filePatchPath(org, repo string, q FilePatchQuery) (string, error) {
	p, err := repoPath(org, repo, "/compare/file")
	if err != nil {
		return "", err
	}
	if err := checkPath(q.Path); err != nil {
		return "", err
	}
	params := compareParams(q.Base, q.Head)
	params.Set("path", q.Path)
	if q.OldPath != "" {
		if err := checkPath(q.OldPath); err != nil {
			return "", err
		}
		params.Set("old_path", q.OldPath)
	}
	return p + "?" + params.Encode(), nil
}

// checkPath refuses a path for a query parameter that is empty, starts or ends
// with "/", or has an empty, "." or ".." name.
func checkPath(path string) error {
	for name := range strings.SplitSeq(path, "/") {
		if _, err := segment(name); err != nil {
			return err
		}
	}
	return nil
}

// getPatch reads the patch at p within the limits of ComparePatch.
func (c *Client) getPatch(ctx context.Context, p string) ([]byte, error) {
	patch, _, err := c.readPatch(ctx, p)
	return patch, err
}

// getPatchBetween is getPatch with the check of ComparePatchBetween.
func (c *Client) getPatchBetween(ctx context.Context, p, mergeBase, head string) ([]byte, error) {
	patch, header, err := c.readPatch(ctx, p)
	if err != nil {
		return nil, err
	}
	for _, want := range []struct{ name, oid string }{{"Margit-Merge-Base", mergeBase}, {"Margit-Head-Oid", head}} {
		if got := header.Values(want.name); len(got) != 1 || got[0] != want.oid {
			return nil, fmt.Errorf("client: GET %s: %s is %q, want only %s", p, want.name, got, want.oid)
		}
	}
	return patch, nil
}

// readPatch is getPatch with the header of the response.
func (c *Client) readPatch(ctx context.Context, p string) ([]byte, http.Header, error) {
	resp, err := c.send(ctx, http.MethodGet, p, "text/plain", nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, responseError(resp)
	}

	// Compare answers with JSON unless it honors the Accept header.
	if ct := resp.Header.Get("Content-Type"); !isPlainText(ct) {
		return nil, nil, fmt.Errorf("client: GET %s: content type %q, want text/plain", p, ct)
	}
	patch, err := readPreview(resp, p, PreviewLimit)
	if err != nil {
		return nil, nil, err
	}
	if patch.TooLarge {
		return nil, nil, ErrTooLarge
	}
	return patch.Data, resp.Header, nil
}

func isPlainText(contentType string) bool {
	mt, _, err := mime.ParseMediaType(contentType)
	return err == nil && mt == "text/plain"
}

const (
	// commitsPerPage is the number of commits ListCommits asks for.
	commitsPerPage = 30

	// commitsLimit bounds the bytes read from a response with commits. The
	// server sends at most 8 MiB of commits, before JSON escaping.
	commitsLimit = 16 << 20

	// The most a comparison lists (Spec 13 section 8.6).
	maxCommits = 250
	maxFiles   = 300
)

// CommitQuery selects one page of a history.
type CommitQuery struct {
	// Ref is a full ref name or an object ID, and "" means the default branch.
	// It is ignored when Cursor is set, because the cursor holds the commit
	// that the history starts at.
	Ref string

	// Path keeps only the commits that change the file or directory at this
	// literal path, given as raw bytes. "" keeps all commits.
	Path string

	// Cursor is the Next of the page before, and "" for the first page.
	Cursor string

	// Limit is the number of commits on the page, and 0 means 30.
	Limit int

	// Signatures asks for the result of checking each commit's signature. A server
	// that is too old for it leaves Commit.Signature nil.
	Signatures bool
}

// CommitPage is one page of a history, newest first.
type CommitPage struct {
	Commits []storageapiv1.Commit

	// Next is the opaque cursor of the next page, and "" on the last one.
	Next string
}

// ListCommits reads one page of a repository's history.
func (c *Client) ListCommits(ctx context.Context, org, repo string, q CommitQuery) (*CommitPage, error) {
	endpoint, err := repoPath(org, repo, "/commits")
	if err != nil {
		return nil, err
	}
	params := url.Values{limitParam: {strconv.Itoa(cmp.Or(q.Limit, commitsPerPage))}}
	if q.Path != "" {
		if err := checkPath(q.Path); err != nil {
			return nil, err
		}
		params.Set("path", q.Path)
	}
	if q.Cursor != "" {
		params.Set("cursor", q.Cursor)
	} else if q.Ref != "" {
		params.Set("ref", q.Ref)
	}
	if q.Signatures {
		params.Set("signatures", "true")
	}
	var list storageapiv1.CommitList
	h, err := c.getLimited(ctx, endpoint+"?"+params.Encode(), commitsLimit, &list)
	if err != nil {
		return nil, err
	}
	params.Del("ref") // The cursor replaces it.
	if len(list.Commits) > 0 && list.Commits[0].Signature == nil {
		params.Del("signatures") // An older server leaves it out of its link.
	}
	next, err := nextCursor(h, endpoint, params)
	if err != nil {
		return nil, err
	}
	return &CommitPage{Commits: list.Commits, Next: next}, nil
}

// nextCursor returns the cursor in the next link of a list, or "" when there
// is none. params is the query of the request for this page. It refuses a link
// that differs from that request in anything but the cursor. So sending the
// cursor back follows the server's link, and reaches no other endpoint. It
// sets the cursor in params.
func nextCursor(h http.Header, endpoint string, params url.Values) (string, error) {
	next, err := nextLink(h)
	if err != nil || next == "" {
		return "", err
	}
	target, query, _ := strings.Cut(next, "?")
	got, err := url.ParseQuery(query)
	cursor := got.Get("cursor")
	params.Set("cursor", cursor)
	if err != nil || target != endpoint || cursor == "" || got.Encode() != params.Encode() {
		return "", fmt.Errorf("%w: %q", ErrLink, next)
	}
	return cursor, nil
}

const (
	// refsPerPage is the number of refs ListRefs asks for, the most a server
	// allows.
	refsPerPage = 100

	// refsLimit bounds the bytes read from a list of refs. A pushed ref name
	// has at most 1,000 bytes, so a page stays far below it.
	refsLimit = 4 << 20
)

// RefQuery selects one page of a repository's refs.
type RefQuery struct {
	// Prefix keeps only the refs whose full name starts with these raw bytes,
	// such as refs/heads/. "" keeps all refs.
	Prefix string

	// Cursor is the Next of the page before, and "" for the first page.
	Cursor string
}

// RefPage is one page of refs, in byte order of their names.
type RefPage struct {
	Refs []storageapiv1.Ref

	// Next is the opaque cursor of the next page, and "" on the last one.
	Next string
}

// ListRefs reads one page of a repository's refs. NameRaw is the name that
// addresses a ref, because two refs can have the same Name.
func (c *Client) ListRefs(ctx context.Context, org, repo string, q RefQuery) (*RefPage, error) {
	endpoint, err := repoPath(org, repo, "/refs")
	if err != nil {
		return nil, err
	}
	var list storageapiv1.RefList
	next, err := c.listNamed(ctx, endpoint, q, refsLimit, &list)
	if err != nil {
		return nil, err
	}
	return &RefPage{Refs: list.Refs, Next: next}, nil
}

// listNamed reads one page of refs or tags into out, and returns the cursor of
// the next one. out is a response of at most limit bytes.
func (c *Client) listNamed(ctx context.Context, endpoint string, q RefQuery, limit int64, out any) (string, error) {
	params := url.Values{limitParam: {strconv.Itoa(refsPerPage)}}
	if q.Prefix != "" {
		params.Set("prefix", q.Prefix)
	}
	if q.Cursor != "" {
		params.Set("cursor", q.Cursor)
	}
	h, err := c.getLimited(ctx, endpoint+"?"+params.Encode(), limit, out)
	if err != nil {
		return "", err
	}
	return nextCursor(h, endpoint, params)
}

// BranchPage is one page of branches, in byte order of their names.
type BranchPage struct {
	Branches []storageapiv1.Ref

	// Commits holds the commits at the tips of Branches by object ID. A commit past
	// the server's bound is missing.
	Commits map[string]storageapiv1.Commit

	// Next is the cursor of the next page, and "" on the last one.
	Next string
}

// ListBranches reads the page of branches that q selects, with the commit at the tip
// of each. Prefix is that of the full name, as in ListRefs.
func (c *Client) ListBranches(ctx context.Context, org, repo string, q RefQuery) (*BranchPage, error) {
	endpoint, err := repoPath(org, repo, "/branches")
	if err != nil {
		return nil, err
	}
	var list storageapiv1.BranchList
	next, err := c.listNamed(ctx, endpoint, q, commitsLimit, &list)
	if err != nil {
		return nil, err
	}
	page := &BranchPage{Branches: list.Branches, Commits: make(map[string]storageapiv1.Commit, len(list.Commits)), Next: next}
	for _, commit := range list.Commits {
		page.Commits[commit.Oid] = commit
	}
	return page, nil
}

// TagPage is one page of tags, in byte order of their names.
type TagPage struct {
	Tags []storageapiv1.Tag

	// Next is the cursor of the next page, and "" on the last one.
	Next string
}

// ListTags reads the page of tags that q selects, with the result of checking
// each tag's signature. Prefix is that of the full name, as in ListRefs.
func (c *Client) ListTags(ctx context.Context, org, repo string, q RefQuery) (*TagPage, error) {
	endpoint, err := repoPath(org, repo, "/tags")
	if err != nil {
		return nil, err
	}

	// A tagger's name can have any length, so refsLimit doesn't fit.
	var list storageapiv1.TagList
	next, err := c.listNamed(ctx, endpoint, q, commitsLimit, &list)
	if err != nil {
		return nil, err
	}
	return &TagPage{Tags: list.Tags, Next: next}, nil
}

// GetCommit reads the commit with the full object ID oid, with the result of
// checking its signature. A server that is too old for it leaves Signature nil.
func (c *Client) GetCommit(ctx context.Context, org, repo, oid string) (*storageapiv1.Commit, error) {
	id, err := segment(oid)
	if err != nil {
		return nil, err
	}
	p, err := repoPath(org, repo, "/commits/"+id)
	if err != nil {
		return nil, err
	}
	var commit storageapiv1.Commit
	if _, err := c.getLimited(ctx, p+"?signatures=true", commitsLimit, &commit); err != nil {
		return nil, err
	}
	return &commit, nil
}

// getLimited reads path into out. A response over limit bytes is ErrTooLarge,
// and is read no further than one byte past it. It returns the response's
// headers.
func (c *Client) getLimited(ctx context.Context, path string, limit int64, out any, opts ...json.Options) (http.Header, error) {
	resp, err := c.send(ctx, http.MethodGet, path, "application/json", nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.ContentLength > limit {
		return nil, ErrTooLarge
	}
	body := &io.LimitedReader{R: resp.Body, N: limit + 1}
	err = json.UnmarshalRead(body, out, opts...)
	if body.N <= 0 {
		return nil, ErrTooLarge
	}
	if err != nil {
		return nil, fmt.Errorf("client: decode GET %s: %w", path, err)
	}
	return resp.Header, nil
}

// UpdateRepo changes a repository's visibility or default branch.
func (c *Client) UpdateRepo(ctx context.Context, org, repo string, req storageapiv1.UpdateRepositoryRequest) (*storageapiv1.Repository, error) {
	p, err := repoPath(org, repo, "")
	if err != nil {
		return nil, err
	}
	return call[storageapiv1.Repository](ctx, c, http.MethodPatch, p, req)
}

// IssueToken issues a service-account token. The response is its only copy.
func (c *Client) IssueToken(ctx context.Context, req storageapiv1.IssueTokenRequest) (*storageapiv1.IssuedToken, error) {
	return call[storageapiv1.IssuedToken](ctx, c, http.MethodPost, "/-/api/v1/tokens", req)
}

// Revoke revokes one token, or every token of a subject.
func (c *Client) Revoke(ctx context.Context, req storageapiv1.RevokeRequest) (*storageapiv1.Revocation, error) {
	return call[storageapiv1.Revocation](ctx, c, http.MethodPost, "/-/api/v1/revocations", req)
}

// Verify checks a repository's stored objects against its manifest. It can
// run for a long time, so a caller gives it a context and an http.Client
// without an overall deadline.
func (c *Client) Verify(ctx context.Context, org, repo string) (*storageapiv1.VerifyReport, error) {
	p, err := repoPath(org, repo, "/verify")
	if err != nil {
		return nil, err
	}
	return call[storageapiv1.VerifyReport](ctx, c, http.MethodPost, p, nil)
}

// VerifyGit is Verify with a check of the packs by git, which needs free disk
// space on the server for the whole repository. The report's GitChecked is
// true only when the check ran to its end. GitError says why it didn't, and is
// nil too when the server doesn't know the check.
func (c *Client) VerifyGit(ctx context.Context, org, repo string) (*storageapiv1.VerifyReport, error) {
	p, err := repoPath(org, repo, "/verify")
	if err != nil {
		return nil, err
	}
	return call[storageapiv1.VerifyReport](ctx, c, http.MethodPost, p+"?git=true", nil)
}

// Usage reads what a repository's manifest records about its size.
func (c *Client) Usage(ctx context.Context, org, repo string) (*storageapiv1.Usage, error) {
	p, err := repoPath(org, repo, "/usage")
	if err != nil {
		return nil, err
	}
	return call[storageapiv1.Usage](ctx, c, http.MethodGet, p, nil)
}
