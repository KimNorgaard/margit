package client

import (
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// CodeInvalidReviewerClient is the Code of the 403 *Error for a client
// credential that storage doesn't accept. Only the operator can repair that,
// and it says nothing about the caller's access.
const CodeInvalidReviewerClient = "invalid_reviewer_client"

// activeLimit bounds the bytes ActiveAccounts reads from a response.
const activeLimit = 64 << 10

var (
	errActiveRequest  = errors.New("client: active accounts need an https://host[:port] server, a client credential and a token")
	errActiveFailed   = errors.New("client: active accounts request failed")
	errActiveResponse = errors.New("client: malformed active accounts response")
)

// ActiveAccounts returns those of ids that are active accounts, and the ID of
// the repository that storage checked the caller's write access on. An empty
// ids checks only that access. credential is the forge's own secret, 32 bytes
// in unpadded URL-safe base64, and the client's token is the caller's.
//
// Both go only to an https server and never to a redirect. The client's base
// URL must be https://host[:port] with no user, path, query or fragment, apart
// from one trailing slash.
//
// The errors hold no text from the response, the transport or the token source,
// which could echo the credentials. An error still matches context.Canceled or
// context.DeadlineExceeded when that ended the call. A server that doesn't know
// the route answers 404, like one without the repository.
//
// A 403 *Error without a Code means that storage denied the caller. A 403 whose
// body can't be read or isn't one that storage sends is no *Error, because it
// could be a refused client credential.
func (c *Client) ActiveAccounts(ctx context.Context, org, repo, credential string, ids []string) (*storageapiv1.ActiveAccounts, error) {
	path, err := repoPath(org, repo, "/active-accounts")
	if err != nil {
		return nil, err
	}

	if !c.httpsOrigin() || !validReviewerSecret(credential) {
		return nil, errActiveRequest
	}
	if ids == nil {
		ids = []string{}
	}

	// The token is read here, so that an error of its source stays apart from
	// the errors of send.
	tok, err := c.readToken(ctx, errActiveRequest)
	if err != nil {
		return nil, err
	}
	if tok == "" {
		return nil, errActiveRequest
	}
	one := *c
	one.reviewerClient = credential
	one.token = func(context.Context) (string, error) { return tok, nil }
	resp, err := one.roundTrip(ctx, http.MethodPost, path, "application/json", storageapiv1.ActiveAccountsRequest{AccountIds: ids})
	if err != nil {
		return nil, activeFailure(ctx, err, errActiveFailed)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, activeError(ctx, resp)
	}

	var out storageapiv1.ActiveAccounts
	body := &io.LimitedReader{R: resp.Body, N: activeLimit + 1}
	if err := json.UnmarshalRead(body, &out); err != nil {
		return nil, activeFailure(ctx, err, errActiveResponse)
	}
	if body.N == 0 {
		return nil, errActiveResponse
	}
	if !validActiveAccounts(&out, ids) {
		return nil, errActiveResponse
	}
	return &out, nil
}

// httpsOrigin reports whether the base URL is https://host[:port]. A path, query or
// fragment in it would send the credentials to another path.
func (c *Client) httpsOrigin() bool {
	// url.Parse drops an empty fragment, so the raw string is checked. New has
	// already removed one trailing slash.
	u, err := url.Parse(c.baseURL)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.Path == "" &&
		!strings.ContainsAny(c.baseURL, "?#")
}

// validReviewerSecret reports whether storage could accept s as the forge's
// reviewer secret, 32 bytes in canonical unpadded URL-safe base64.
func validReviewerSecret(s string) bool {
	const size = 32

	// The decoder skips line breaks, so the length is checked first.
	if len(s) != base64.RawURLEncoding.EncodedLen(size) {
		return false
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(s)
	return err == nil && len(b) == size
}

// validActiveAccounts reports whether out can answer a request for ids. Its
// account IDs must be some of ids, each once and in the same order.
func validActiveAccounts(out *storageapiv1.ActiveAccounts, ids []string) bool {
	if !ulidForm.MatchString(out.RepositoryId) || out.AccountIds == nil {
		return false
	}

	// ids can repeat an ID, so finding each one in rest isn't enough.
	rest := ids
	for n, id := range out.AccountIds {
		i := slices.Index(rest, id)
		if i < 0 || slices.Contains(out.AccountIds[:n], id) {
			return false
		}
		rest = rest[i+1:]
	}
	return true
}

// activeFailure returns the error for err, which sending the request or reading
// the response gave. It is fallback, or errActiveFailed with the context error
// when a cancellation or a timeout ended the call. It never wraps err, because
// net/http quotes parts of a response, such as a malformed Location.
func activeFailure(ctx context.Context, err, fallback error) error {
	for _, e := range []error{ctx.Err(), err} {
		for _, ended := range []error{context.Canceled, context.DeadlineExceeded} {
			if errors.Is(e, ended) {
				return fmt.Errorf("%w: %w", errActiveFailed, ended)
			}
		}
	}
	return fallback
}

// activeError returns the error for a response other than 200. An *Error holds
// only the parts of the body that can't hold a credential.
func activeError(ctx context.Context, resp *http.Response) error {
	b, err := io.ReadAll(io.LimitReader(resp.Body, activeLimit+1))
	if err != nil {
		// The status alone is enough, except for a 403 or when the call ended.
		failure := activeFailure(ctx, err, errActiveResponse)
		if resp.StatusCode == http.StatusForbidden || errors.Is(failure, errActiveFailed) {
			return failure
		}
	}

	// Only an omitted code means a denied caller. body.Code is nil for a null
	// code too, but the raw value of that is not.
	var body storageapiv1.Error
	var fields map[string]jsontext.Value
	valid := err == nil && len(b) <= activeLimit && json.Unmarshal(b, &body) == nil && json.Unmarshal(b, &fields) == nil &&
		body.Message != "" && ulidForm.MatchString(body.RequestId) &&
		(fields["code"] == nil || body.Code != nil && *body.Code == CodeInvalidReviewerClient)
	if !valid {
		if resp.StatusCode == http.StatusForbidden {
			return errActiveResponse
		}
		// Unmarshal can fill in a part of a body that it refuses.
		body = storageapiv1.Error{}
	}
	out := &Error{StatusCode: resp.StatusCode, Message: http.StatusText(resp.StatusCode), RequestID: body.RequestId}
	if body.Code != nil {
		out.Code = *body.Code
	}
	return out
}
