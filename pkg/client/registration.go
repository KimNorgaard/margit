package client

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// Codes of an *Error from the registration methods (Spec 13 section 4.5).
const (
	// CodeInvalidForgeClient means that storage refused the forge's own
	// credential, which only the operator can repair.
	CodeInvalidForgeClient = "invalid_forge_client"

	// CodeNotRegistered means that the index didn't hold the version, or for
	// RegisterVersion the pull request, when storage read it.
	CodeNotRegistered = "not_registered"

	CodeRegistrationRefused  = "registration_refused"
	CodeRegistrationMismatch = "registration_mismatch"
	CodeRegistrationConflict = "registration_conflict"
	CodeManifestTooLarge     = "manifest_too_large"
	CodeOutcomeUnknown       = "outcome_unknown"

	// CodeWriteDenied means that the person of a browser session has no account or
	// no write access, or isn't the author. Only the methods of Sessions report it,
	// and it doesn't tell what became of the registration (Spec 13 section 14.3).
	CodeWriteDenied = "write_denied"
)

var (
	// ErrRegistrationRequest reports a registration, a credential, a token or a
	// server URL that the registration methods refuse before they send anything.
	ErrRegistrationRequest = errors.New("client: invalid registration request")

	// ErrRegistrationMismatch reports that storage holds the version with other
	// values than the caller expects.
	ErrRegistrationMismatch = errors.New("client: registered with other values")

	errRegistrationFailed   = errors.New("client: registration lookup failed")
	errRegistrationResponse = errors.New("client: malformed registration response")
)

// registrationStatus is the status that storage sends each code with. A code
// with another status didn't come from storage unchanged.
var registrationStatus = map[string]int{
	CodeInvalidForgeClient:   http.StatusForbidden,
	CodeNotRegistered:        http.StatusNotFound,
	CodeRegistrationRefused:  http.StatusConflict,
	CodeRegistrationMismatch: http.StatusConflict,
	CodeRegistrationConflict: http.StatusConflict,
	CodeManifestTooLarge:     http.StatusConflict,
	CodeOutcomeUnknown:       http.StatusServiceUnavailable,
	CodeWriteDenied:          http.StatusForbidden,
}

// registrationRefusals are the codes that prove that a request registered
// nothing. A later version has CodeNotRegistered too.
var (
	registrationRefusals = []string{
		CodeRegistrationRefused, CodeRegistrationMismatch, CodeRegistrationConflict, CodeManifestTooLarge,
	}
	versionRefusals = append([]string{CodeNotRegistered}, registrationRefusals...)
)

const (
	branchPrefix  = "refs/heads/"
	maxBranchSize = 1000

	// "oidc-", an issuer key of 32 characters, ":" and a sub of at most 255 bytes
	// (Spec 4 section 3.5.8).
	maxSubjectSize = 5 + 32 + 1 + 255
)

var (
	forgeClientID = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)
	orgName       = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,37}[a-z0-9])?$`)
	repoName      = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}$`)
	reviewMarker  = regexp.MustCompile(`^(initial|restored)-[0-7][0-9A-HJKMNP-TV-Z]{25}$`)

	// badRefName matches a full ref name that git check-ref-format refuses.
	badRefName = regexp.MustCompile(`\.\.|@\{|[\x00-\x20\x7f~^:?*\[\\]|//|/\.|\.lock(/|$)|[./]$`)
)

// registrationPath is repoPath for names that storage accepts (Spec 6 section 2).
// The answer to any other name would leave the registration pending.
func registrationPath(org, repo, suffix string) (string, error) {
	if !validOrg(org) || !repoName.MatchString(repo) || strings.HasSuffix(repo, ".git") {
		return "", fmt.Errorf("%w: malformed or reserved organization or repository", ErrName)
	}
	return repoPath(org, repo, suffix)
}

// validOrg reports whether storage accepts name for an organization or a service account.
func validOrg(name string) bool { return orgName.MatchString(name) && name != "api" }

// GetRegistration returns nil only if storage holds the version that want names
// with every value of want. SourceRef and TargetRef don't count, because two
// branches can have the same text. want has no author if Automatic is set.
//
// credential is the forge's own, <client ID>:<secret>, and the client's token is
// that of the person it acts for. Both go only to an https server and never to a
// redirect, with the same limits on the base URL as ActiveAccounts.
//
// ErrRegistrationMismatch means that the version is registered with other
// values. CodeNotRegistered doesn't prove that a registration failed, because an
// earlier request can still commit. An *Error without a Code says nothing about
// the registration.
//
// The errors hold no text from the response, the transport or the token source,
// which could echo the credentials.
func (c *Client) GetRegistration(ctx context.Context, org, repo, credential string, want storageapiv1.Registration) error {
	if err := checkRegistration(&want); err != nil {
		return err
	}
	path, err := registrationPath(org, repo, "/review/pull-requests/"+want.PullRequestId+"/versions/"+want.VersionId)
	if err != nil {
		return err
	}
	one, err := c.forRegistration(ctx, credential)
	if err != nil {
		return err
	}
	path += "?" + url.Values{repositoryIDParam: {want.RepositoryId}, "marker": {want.Marker}}.Encode()
	resp, err := one.roundTrip(ctx, http.MethodGet, path, "application/json", nil)
	if err != nil {
		return noAnswer(ctx, errRegistrationFailed, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, errorBodyLimit+1))
	if err != nil {
		return fmt.Errorf("%w: %w", noAnswer(ctx, errRegistrationFailed, err), statusError(resp.StatusCode, resp.Header))
	}
	if resp.StatusCode != http.StatusOK {
		return registrationError(path, resp.StatusCode, resp.Header, b)
	}
	return matchRegistration(b, &want)
}

// RegisterPullRequest registers the pull request that want names with its first
// version, and returns nil only if storage answers with every value of want. The
// opener and author in want are the account and subject of the client's token.
// They aren't sent, because storage takes them from the token. credential is as
// for GetRegistration.
//
// Check an error for ErrOutcomeUnknown first. The version may then be registered
// or may still become so, and the caller keeps it pending until GetRegistration
// or the same request returns nil. That covers every answer that doesn't prove
// that this request registered nothing, such as a 401, a 403 or a 409 without a
// known code, which a proxy can send after storage has committed. The *Error it
// wraps, if a response came, only helps to find the cause.
//
// Without ErrOutcomeUnknown, this request registered nothing. An *Error then has
// one of the 409 codes, and any other error means that nothing was sent. Neither
// says anything about another request for the same IDs
// (docs/adr/0102-registration-manifest-cap.md).
//
// The client sends the request once and sets no deadline of its own. Storage can
// take minutes, and a deadline that ends the call leaves the outcome unknown.
// As for GetRegistration, the errors hold no text from the response, the
// transport or the token source.
func (c *Client) RegisterPullRequest(ctx context.Context, org, repo, credential string, want storageapiv1.Registration) error {
	in, err := openingRequest(&want)
	if err != nil {
		return err
	}
	return c.register(ctx, org, repo, credential, "/review/pull-requests", &want, in, registrationRefusals)
}

// RegisterVersion registers a later version of a registered pull request. The
// author in want is the account and subject of the client's token, and the
// opener, the refs and the first version are those of the pull request. The rest
// is as for RegisterPullRequest, and CodeNotRegistered also proves that this
// request registered nothing, because the pull request isn't registered.
func (c *Client) RegisterVersion(ctx context.Context, org, repo, credential string, want storageapiv1.Registration) error {
	in, err := versionRequest(&want)
	if err != nil {
		return err
	}
	return c.register(ctx, org, repo, credential, "/review/pull-requests/"+want.PullRequestId+"/versions", &want, in, versionRefusals)
}

// openingRequest checks want as checkRegistration does, and returns the request
// that registers it with its first version.
func openingRequest(want *storageapiv1.Registration) (storageapiv1.RegisterPullRequestRequest, error) {
	if want.FirstVersionId != want.VersionId || want.AuthorAccountId != want.OpenerAccountId || want.AuthorSubject != want.OpenerSubject {
		return storageapiv1.RegisterPullRequestRequest{}, fmt.Errorf("%w: the opener must be the author of the first version", ErrRegistrationRequest)
	}
	if err := checkRegistration(want); err != nil {
		return storageapiv1.RegisterPullRequestRequest{}, err
	}
	return storageapiv1.RegisterPullRequestRequest{
		RepositoryId: want.RepositoryId, Marker: want.Marker, PullRequestId: want.PullRequestId, VersionId: want.VersionId,
		SourceRefRaw: want.SourceRefRaw, TargetRefRaw: want.TargetRefRaw,
		SourceOid: want.SourceOid, TargetOid: want.TargetOid, MergeBase: want.MergeBase,
	}, nil
}

// versionRequest is openingRequest for a later version.
func versionRequest(want *storageapiv1.Registration) (storageapiv1.RegisterVersionRequest, error) {
	if want.Automatic {
		return storageapiv1.RegisterVersionRequest{}, fmt.Errorf("%w: a person can't register an automatic version", ErrRegistrationRequest)
	}
	if want.FirstVersionId == want.VersionId {
		return storageapiv1.RegisterVersionRequest{}, fmt.Errorf("%w: a later version needs an ID of its own", ErrRegistrationRequest)
	}
	if err := checkRegistration(want); err != nil {
		return storageapiv1.RegisterVersionRequest{}, err
	}
	return storageapiv1.RegisterVersionRequest{
		RepositoryId: want.RepositoryId, Marker: want.Marker, VersionId: want.VersionId,
		SourceOid: want.SourceOid, TargetOid: want.TargetOid, MergeBase: want.MergeBase,
	}, nil
}

// register checks the names and the credentials, and sends in as
// sendRegistration does.
func (c *Client) register(ctx context.Context, org, repo, credential, route string, want *storageapiv1.Registration, in any, refusals []string) error { //nolint:revive // argument-limit: the repository, the credential and both forms of the request.
	path, err := registrationPath(org, repo, route)
	if err != nil {
		return err
	}
	one, err := c.forRegistration(ctx, credential)
	if err != nil {
		return err
	}
	return one.sendRegistration(ctx, path, want, in, refusals)
}

// sendRegistration sends in once and returns nil only for an answer with every
// value of want. refusals are the codes that prove that it registered nothing. c
// is a copy from withForgeClient.
func (c *Client) sendRegistration(ctx context.Context, path string, want *storageapiv1.Registration, in any, refusals []string) error {
	resp, err := c.roundTrip(ctx, http.MethodPost, path, "application/json", in)
	if err != nil {
		return noAnswer(ctx, ErrOutcomeUnknown, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, errorBodyLimit+1))
	if err != nil {
		return fmt.Errorf("%w: %w", noAnswer(ctx, ErrOutcomeUnknown, err), statusError(resp.StatusCode, resp.Header))
	}
	if resp.StatusCode != http.StatusOK {
		e := registrationError(path, resp.StatusCode, resp.Header, b)
		if slices.Contains(refusals, e.Code) {
			return e
		}
		return fmt.Errorf("%w: %w", ErrOutcomeUnknown, e)
	}
	if err := matchRegistration(b, want); err != nil {
		return fmt.Errorf("%w: %w: %w", ErrOutcomeUnknown, err, statusError(resp.StatusCode, resp.Header))
	}
	return nil
}

// forRegistration checks the server and both credentials, and returns a copy of c
// that sends them. It reads the token here, because a failure of its source sends
// nothing and so has a known outcome. A token that storage couldn't decode is
// refused, because the 401 would leave the registration pending. A 401 for any
// other reason, such as an expired token, still does.
func (c *Client) forRegistration(ctx context.Context, credential string) (*Client, error) {
	if !c.httpsOrigin() {
		return nil, fmt.Errorf("%w: the server must be https://host[:port]", ErrRegistrationRequest)
	}
	if err := checkForgeClient(credential); err != nil {
		return nil, err
	}
	tok, err := c.readToken(ctx, ErrRegistrationRequest)
	if err != nil {
		return nil, err
	}
	if !decodableToken(tok) {
		return nil, fmt.Errorf("%w: missing or malformed access token", ErrRegistrationRequest)
	}
	return c.withForgeClient(credential, tok), nil
}

func checkForgeClient(credential string) error {
	id, secret, _ := strings.Cut(credential, ":")
	if !forgeClientID.MatchString(id) || !validReviewerSecret(secret) {
		return fmt.Errorf("%w: malformed forge credential", ErrRegistrationRequest)
	}
	return nil
}

// withForgeClient returns a copy of c that sends credential, and bearer in
// Authorization, and never sends a request twice.
func (c *Client) withForgeClient(credential, bearer string) *Client {
	one := *c
	one.forgeClient = credential
	one.token = func(context.Context) (string, error) { return bearer, nil }
	hc := *c.hc
	hc.Transport = singleSend{hc.Transport}
	one.hc = &hc
	return &one
}

// checkRegistration refuses a malformed r and replaces its refs with copies,
// because the token source runs later and can change the caller's slices. The
// check bounds every value, so it comes before the copies and before an ID goes
// into a path.
func checkRegistration(r *storageapiv1.Registration) error {
	if !validRegistration(r) {
		return fmt.Errorf("%w: missing or malformed value", ErrRegistrationRequest)
	}
	r.SourceRefRaw, r.TargetRefRaw = bytes.Clone(r.SourceRefRaw), bytes.Clone(r.TargetRefRaw)
	return nil
}

// validRegistration reports whether storage accepts the form of every value of r
// that matchRegistration compares. A malformed value would leave the registration
// pending for good, because storage refuses it each time with a 422 that proves
// nothing. An empty one would match a field that the answer lacks.
//
// An automatic version has no author, and is never the first of its pull request.
func validRegistration(r *storageapiv1.Registration) bool {
	ids := []string{r.RepositoryId, r.PullRequestId, r.VersionId, r.FirstVersionId, r.OpenerAccountId}
	subjects := []string{r.OpenerSubject}
	if r.Automatic {
		if r.AuthorAccountId != "" || r.AuthorSubject != "" || r.VersionId == r.FirstVersionId {
			return false
		}
	} else {
		ids, subjects = append(ids, r.AuthorAccountId), append(subjects, r.AuthorSubject)
	}
	for _, id := range ids {
		if !ulidForm.MatchString(id) {
			return false
		}
	}
	for _, oid := range []string{r.SourceOid, r.TargetOid, r.MergeBase} {
		if !commitID.MatchString(oid) || strings.Trim(oid, "0") == "" {
			return false
		}
	}
	for _, ref := range [][]byte{r.SourceRefRaw, r.TargetRefRaw} {
		if !bytes.HasPrefix(ref, []byte(branchPrefix)) || len(ref) > maxBranchSize || badRefName.Match(ref) {
			return false
		}
	}
	for _, subject := range subjects {
		if len(subject) > maxSubjectSize || !utf8.ValidString(subject) || !humanSubject.MatchString(subject) {
			return false
		}
	}
	return reviewMarker.MatchString(r.Marker) && !bytes.Equal(r.SourceRefRaw, r.TargetRefRaw)
}

// matchRegistration returns nil if b is a registration with every value of want.
// It returns ErrRegistrationMismatch only for a well-formed registration of the
// same version.
func matchRegistration(b []byte, want *storageapiv1.Registration) error {
	var got storageapiv1.Registration
	if len(b) > errorBodyLimit || json.Unmarshal(b, &got) != nil || !hasAuthorFields(b) || !validRegistration(&got) ||
		got.RepositoryId != want.RepositoryId || got.Marker != want.Marker ||
		got.PullRequestId != want.PullRequestId || got.VersionId != want.VersionId {
		return errRegistrationResponse
	}
	if got.Automatic != want.Automatic || got.FirstVersionId != want.FirstVersionId ||
		got.OpenerAccountId != want.OpenerAccountId || got.OpenerSubject != want.OpenerSubject ||
		got.AuthorAccountId != want.AuthorAccountId || got.AuthorSubject != want.AuthorSubject ||
		!bytes.Equal(got.SourceRefRaw, want.SourceRefRaw) || !bytes.Equal(got.TargetRefRaw, want.TargetRefRaw) ||
		got.SourceOid != want.SourceOid || got.TargetOid != want.TargetOid || got.MergeBase != want.MergeBase {
		return ErrRegistrationMismatch
	}
	return nil
}

// hasAuthorFields reports whether the registration b has both author fields as
// strings, and automatic as a boolean if at all. Decoded into a Registration, a
// missing or null field looks like the empty author of an automatic version, or
// like the false of a person's.
func hasAuthorFields(b []byte) bool {
	var raw struct {
		AccountID jsontext.Value `json:"author_account_id"`
		Subject   jsontext.Value `json:"author_subject"`
		Automatic jsontext.Value `json:"automatic"`
	}
	if json.Unmarshal(b, &raw) != nil ||
		raw.AccountID.Kind() != jsontext.KindString || raw.Subject.Kind() != jsontext.KindString {
		return false
	}
	k := raw.Automatic.Kind()
	return raw.Automatic == nil || k == jsontext.KindTrue || k == jsontext.KindFalse
}

// registrationError returns the *Error for a response other than 200 from path. It
// has a Code only if b is a whole error body from storage, and the route sends the
// code with that status, because a proxy can replace either.
func registrationError(path string, status int, h http.Header, b []byte) *Error {
	e := codedError(status, h, b, registrationStatus)
	if e.Code == CodeWriteDenied && !strings.HasPrefix(path, createPath+"/") {
		e.Code = ""
	}
	return e
}

// codedError is registrationError for a route that sends exactly codes.
func codedError(status int, h http.Header, b []byte, codes map[string]int) *Error {
	e := statusError(status, h)
	var body storageapiv1.Error
	if len(b) > errorBodyLimit || json.Unmarshal(b, &body) != nil || body.Message == "" || !ulidForm.MatchString(body.RequestId) {
		return e
	}
	e.RequestID = body.RequestId
	if body.Code != nil {
		// A custom transport can return a status of 0, which is also what the map
		// gives for an unknown code.
		if want, ok := codes[*body.Code]; ok && want == status {
			e.Code = *body.Code
		}
	}
	return e
}

// noAnswer returns failed for err, with the context error when a cancellation or a
// timeout ended the call. It never wraps err, because net/http quotes parts of a
// response in some errors, and a transport can put a credential in any.
func noAnswer(ctx context.Context, failed, err error) error {
	for _, e := range []error{ctx.Err(), err} {
		for _, ended := range []error{context.Canceled, context.DeadlineExceeded} {
			if errors.Is(e, ended) {
				return fmt.Errorf("%w: %w", failed, ended)
			}
		}
	}
	return failed
}
