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
	"reflect"
	"regexp"
	"strconv"
	"strings"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// CodeReceiptNotFound is the Code of the 404 *Error from GetMergeReceipt when
// storage holds no receipt for the operation. It doesn't prove that the merge
// failed, because an earlier request can still commit.
const CodeReceiptNotFound = "receipt_not_found"

// Codes of an *Error from SubmitMerge and CancelMerge, with CodeManifestTooLarge and
// CodeOutcomeUnknown. SubmitMerge also has CodeInvalidForgeClient. None of them ends
// the merge.
const (
	// CodeMergeRefused means that storage takes no request with the binding's marker or
	// repository ID, even if it holds a receipt of the merge. After a restore that never
	// changes, but GetMergeReceipt still works, and a matching receipt settles the
	// merge. Without one, only an operator can settle it. From SubmitMerge it can also
	// mean that admission, the ref policy or another rule refused the merge.
	CodeMergeRefused = "merge_refused"

	// CodeOperationReused means that storage has a receipt of another request
	// under the operation ID. ApproveVersion can also return it.
	CodeOperationReused = "operation_reused"

	// CodeMergeConflict means that other writes won every attempt.
	CodeMergeConflict = "merge_conflict"
)

var (
	// ErrReceiptRequest reports a binding, a repository ID, a credential, a token or a
	// server URL that the merge and receipt methods refuse before they send anything,
	// and every value that GetMovedVersions and RegisterAutomaticVersion refuse, except a
	// name.
	ErrReceiptRequest = errors.New("client: invalid merge receipt request")

	// ErrReceiptMismatch reports that storage holds a receipt for the operation ID
	// with another binding than the caller expects.
	ErrReceiptMismatch = errors.New("client: receipt of another merge")

	errReceiptFailed   = errors.New("client: merge receipt request failed")
	errReceiptResponse = errors.New("client: malformed merge receipt response")
)

// getReceiptStatus, cancelStatus and submitStatus are registrationStatus for
// GetMergeReceipt, CancelMerge and SubmitMerge. The list has no codes.
var (
	getReceiptStatus = map[string]int{CodeReceiptNotFound: http.StatusNotFound}
	cancelStatus     = map[string]int{
		CodeMergeRefused:     http.StatusConflict,
		CodeOperationReused:  http.StatusConflict,
		CodeMergeConflict:    http.StatusConflict,
		CodeManifestTooLarge: http.StatusConflict,
		CodeOutcomeUnknown:   http.StatusServiceUnavailable,
	}
	submitStatus = map[string]int{
		CodeInvalidForgeClient: http.StatusForbidden,
		CodeMergeRefused:       http.StatusConflict,
		CodeOperationReused:    http.StatusConflict,
		CodeMergeConflict:      http.StatusConflict,
		CodeManifestTooLarge:   http.StatusConflict,
		CodeOutcomeUnknown:     http.StatusServiceUnavailable,
	}
)

// requestDigest matches a SHA-384 in lowercase hex.
var requestDigest = regexp.MustCompile(`^[0-9a-f]{96}$`)

const (
	// receiptsPerPage is the number of receipts ListMergeReceipts asks for, the most
	// a server allows.
	receiptsPerPage = 100

	// receiptsLimit bounds the bytes read from an answer. A receipt has two refs of
	// at most 1,000 bytes and stays below 8 KiB.
	receiptsLimit = 1 << 20
)

// GetMergeReceipt returns the receipt of the merge that want names, or of its
// cancellation, only if storage recorded every value of want. The caller takes the
// result from Outcome.
//
// want is the binding that the caller stored before it sent the merge, with the
// request digest that it computed then (docs/adr/0100-review-request-digest.md). It
// must not come from a response, such as a listed receipt. The client checks the form
// of the digest and compares it, but doesn't compute it.
//
// credential is the forge's own, <client ID>:<secret>, and want names the same
// client ID. The client's token is neither read nor sent, because storage refuses
// these requests with one (docs/adr/0108-merge-receipt-credentials.md). The
// credential goes only to an https server and never to a redirect, with the same
// limits on the base URL as ActiveAccounts. This holds only with an HTTP transport
// that keeps the rules of New. One that adds an Authorization header sends a person's
// token here, and the client can't detect it.
//
// Only a receipt ends a merge. After any error, CodeReceiptNotFound included, the
// outcome is as unknown as before. The errors hold no text from the response or the
// transport, and no value of a binding. An *Error has no RequestID, because a proxy
// can put such a value there.
func (c *Client) GetMergeReceipt(ctx context.Context, org, repo, credential string, want storageapiv1.MergeBinding) (*storageapiv1.MergeReceipt, error) {
	one, err := c.forBinding(credential, &want)
	if err != nil {
		return nil, err
	}
	path, err := repoPath(org, repo, "/review/merges/"+want.OperationId)
	if err != nil {
		return nil, err
	}
	_, b, err := one.readReceipts(ctx, http.MethodGet, path+"?"+url.Values{repositoryIDParam: {want.RepositoryId}}.Encode(), nil, getReceiptStatus)
	if err != nil {
		return nil, err
	}
	return matchReceipt(b, &want)
}

// CancelMerge asks storage to record that the merge that want names never happens,
// and returns the receipt that storage then holds. That is a committed one if the
// merge came first, so the caller takes the result from Outcome.
//
// A cancellation can't be undone. The caller sends it only after the deadline of the
// merge, and only if GetMergeReceipt then returned an *Error with CodeReceiptNotFound.
// The client checks neither.
//
// want, credential and the errors are as for GetMergeReceipt. Only a receipt ends a
// merge, and storage records either the merge or its cancellation, never both. An
// *Error with one of the codes for a 409 proves that this request recorded nothing,
// but another request for the same operation may have committed or can still commit.
// After CodeOutcomeUnknown or a lost reply, this request may have committed too. The
// client sends the request once, and sending the same one again is safe.
func (c *Client) CancelMerge(ctx context.Context, org, repo, credential string, want storageapiv1.MergeBinding) (*storageapiv1.MergeReceipt, error) {
	one, err := c.forBinding(credential, &want)
	if err != nil {
		return nil, err
	}
	path, err := repoPath(org, repo, "/review/merge-cancellations")
	if err != nil {
		return nil, err
	}
	_, b, err := one.readReceipts(ctx, http.MethodPost, path, want, cancelStatus)
	if err != nil {
		return nil, err
	}
	return matchReceipt(b, &want)
}

// SubmitMerge asks storage to commit the merge that want names, and returns the receipt
// that storage then holds. That is the receipt of a cancellation if one came first, so
// the caller takes the result from Outcome.
//
// want and credential are as for GetMergeReceipt, and the caller stores want before it
// calls this. The client's token is that of the person in want, and storage refuses the
// merge if it is someone else's. Both credentials go only to an https server and never
// to a redirect, and no cookie goes with them.
//
// Only a receipt ends the merge, so the caller keeps it pending after every error. An
// error without ErrOutcomeUnknown means that this request recorded nothing. It is an
// *Error with one of the codes for a 409, or nothing was sent. Another request for the
// same operation may still have committed or can still commit. Every other answer, and
// a lost one, is ErrOutcomeUnknown, also a 401, a 403 or a 409 without a known code,
// because a proxy can send it after storage has committed. With ErrReceiptMismatch,
// storage holds another merge under the operation ID.
//
// The client sends the request once and sets no deadline of its own. An error proves
// that nothing was recorded only with an HTTP transport that keeps the rules of New,
// because one that retries can hide an unknown outcome behind a refusal. Calling
// SubmitMerge again with the same binding is safe. As for GetMergeReceipt, the errors hold no text from the response,
// the transport or the token source and no value of a binding, and an *Error has no
// RequestID.
func (c *Client) SubmitMerge(ctx context.Context, org, repo, credential string, want storageapiv1.MergeBinding) (*storageapiv1.MergeReceipt, error) {
	one, err := c.forBinding(credential, &want)
	if err != nil {
		return nil, err
	}

	// Storage's answer to a name that it never accepts would leave the merge pending.
	path, err := registrationPath(org, repo, "/review/merges")
	if err != nil {
		return nil, err
	}

	// The token source can change the caller's slices.
	want.SourceRefRaw, want.TargetRefRaw = bytes.Clone(want.SourceRefRaw), bytes.Clone(want.TargetRefRaw)
	tok, err := c.readToken(ctx, ErrReceiptRequest)
	if err != nil {
		return nil, err
	}
	if !decodableToken(tok) {
		return nil, fmt.Errorf("%w: missing or malformed access token", ErrReceiptRequest)
	}
	one.token = func(context.Context) (string, error) { return tok, nil }

	_, b, err := one.readReceipts(ctx, http.MethodPost, path, want, submitStatus)
	if err != nil {
		// A code comes only with its own status, and every 409 code is a refusal.
		if e, ok := errors.AsType[*Error](err); ok && e.Code != "" && e.StatusCode == http.StatusConflict {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %w", ErrOutcomeUnknown, err)
	}
	got, err := matchReceipt(b, &want)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrOutcomeUnknown, err)
	}
	return got, nil
}

// forBinding is forReceipts for a request about the merge that want names.
func (c *Client) forBinding(credential string, want *storageapiv1.MergeBinding) (*Client, error) {
	one, clientID, err := c.forReceipts(credential)
	if err != nil {
		return nil, err
	}
	if !validBinding(want) || want.ForgeClientId != clientID {
		return nil, fmt.Errorf("%w: malformed binding, or one of another forge client", ErrReceiptRequest)
	}
	return one, nil
}

// matchReceipt returns the receipt b if it has every value of want. It returns
// ErrReceiptMismatch only for a well-formed receipt of the same operation.
func matchReceipt(b []byte, want *storageapiv1.MergeBinding) (*storageapiv1.MergeReceipt, error) {
	var got storageapiv1.MergeReceipt
	if json.Unmarshal(b, &got) != nil || !validReceipt(&got, want.RepositoryId, want.ForgeClientId) || got.Binding.OperationId != want.OperationId {
		return nil, errReceiptResponse
	}

	// Nothing here checks that a digest is that of its binding, so an equal digest
	// doesn't replace the comparison of the other values.
	if !reflect.DeepEqual(got.Binding, *want) {
		return nil, ErrReceiptMismatch
	}
	return &got, nil
}

// ReceiptQuery selects one page of a forge client's merge receipts.
type ReceiptQuery struct {
	// RepositoryID is the ULID of the repository that the caller means.
	RepositoryID string

	// Cursor is the Next of the page before, and "" for the first page.
	Cursor string
}

// ReceiptPage is one page of merge receipts, in the order of their operation IDs.
type ReceiptPage struct {
	Receipts []storageapiv1.MergeReceipt

	// Next is the opaque cursor of the next page, and "" on the last one.
	Next string
}

// ListMergeReceipts reads one page of the receipts of the forge client in
// credential, which is as for GetMergeReceipt.
//
// The list alone is never enough to recover a merge. The client has no binding to
// compare a listed receipt with, and doesn't check that its digest is that of its
// values. Before the caller uses an Outcome, it must compare the whole binding,
// digest included, with the one it stored before it sent the merge. GetMergeReceipt
// does that. A receipt that isn't in the list proves nothing about its merge.
//
// The errors are as for GetMergeReceipt, but without a Code. ErrLink means that the
// link to the next page isn't one of this list.
func (c *Client) ListMergeReceipts(ctx context.Context, org, repo, credential string, q ReceiptQuery) (*ReceiptPage, error) {
	one, clientID, err := c.forReceipts(credential)
	if err != nil {
		return nil, err
	}
	if !ulidForm.MatchString(q.RepositoryID) {
		return nil, fmt.Errorf("%w: malformed repository ID", ErrReceiptRequest)
	}
	endpoint, err := repoPath(org, repo, "/review/merges")
	if err != nil {
		return nil, err
	}
	params := url.Values{limitParam: {strconv.Itoa(receiptsPerPage)}, repositoryIDParam: {q.RepositoryID}}
	if q.Cursor != "" {
		params.Set("cursor", q.Cursor)
	}
	h, b, err := one.readReceipts(ctx, http.MethodGet, endpoint+"?"+params.Encode(), nil, nil)
	if err != nil {
		return nil, err
	}
	receipts, err := parseReceipts(b, q.RepositoryID, clientID)
	if err != nil {
		return nil, err
	}

	// The error of nextCursor quotes the link.
	next, err := nextCursor(h, endpoint, params)
	if err != nil || next != "" && next == q.Cursor {
		return nil, ErrLink
	}
	return &ReceiptPage{Receipts: receipts, Next: next}, nil
}

// forReceipts checks the server and the credential, and returns a copy of c that
// sends only the credential, with the client ID in it. It keeps the caller's
// transport, which New requires to add no credentials, for its root CAs and metrics.
func (c *Client) forReceipts(credential string) (one *Client, clientID string, err error) {
	if !c.httpsOrigin() {
		return nil, "", fmt.Errorf("%w: the server must be https://host[:port]", ErrReceiptRequest)
	}
	id, secret, _ := strings.Cut(credential, ":")
	if !forgeClientID.MatchString(id) || !validReviewerSecret(secret) {
		return nil, "", fmt.Errorf("%w: malformed forge credential", ErrReceiptRequest)
	}
	forge := *c
	forge.forgeClient = credential
	forge.token = func(context.Context) (string, error) { return "", nil }
	hc := *c.hc
	hc.Jar = nil

	// This drops the Location header and sends a merge or a cancellation only once. A GET has no
	// body, so http.Transport can still send it again if a reused connection closes
	// before the answer.
	hc.Transport = singleSend{hc.Transport}
	forge.hc = &hc
	return &forge, id, nil
}

// readReceipts makes one request, with the body in unless it is nil, and returns the
// headers and the body of a 200. codes are the codes of the route, each with its
// status.
func (c *Client) readReceipts(ctx context.Context, method, path string, in any, codes map[string]int) (http.Header, []byte, error) {
	resp, err := c.roundTrip(ctx, method, path, "application/json", in)
	if err != nil {
		return nil, nil, noAnswer(ctx, errReceiptFailed, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, receiptsLimit+1))
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", noAnswer(ctx, errReceiptFailed, err), statusError(resp.StatusCode, nil))
	}
	if resp.StatusCode != http.StatusOK {
		// A proxy can answer with the operation ID as the request ID.
		e := codedError(resp.StatusCode, nil, b, codes)
		e.RequestID = ""
		return nil, nil, e
	}
	if len(b) > receiptsLimit {
		return nil, nil, errReceiptResponse
	}
	return resp.Header, b, nil
}

// receiptList decodes at most receiptsPerPage receipts. An empty receipt is 2 bytes in
// the answer and hundreds in memory, so it stops at the first one over the limit.
type receiptList []storageapiv1.MergeReceipt

// UnmarshalJSONFrom implements json.UnmarshalerFrom.
func (l *receiptList) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	start, err := dec.ReadToken()
	if err != nil {
		return err
	}
	if start.Kind() != jsontext.KindBeginArray {
		return errReceiptResponse
	}
	*l = receiptList{}
	for dec.PeekKind() != jsontext.KindEndArray {
		if len(*l) == receiptsPerPage {
			return errReceiptResponse
		}
		var r storageapiv1.MergeReceipt
		if err := json.UnmarshalDecode(dec, &r); err != nil {
			return err
		}
		*l = append(*l, r)
	}
	_, err = dec.ReadToken()
	return err
}

// parseReceipts returns the receipts in the list b, which must be in strict order.
func parseReceipts(b []byte, repoID, clientID string) ([]storageapiv1.MergeReceipt, error) {
	var list struct {
		Receipts receiptList `json:"receipts"`
	}
	if json.Unmarshal(b, &list) != nil || list.Receipts == nil {
		return nil, errReceiptResponse
	}
	last := ""
	for i := range list.Receipts {
		r := &list.Receipts[i]
		if !validReceipt(r, repoID, clientID) || r.Binding.OperationId <= last {
			return nil, errReceiptResponse
		}
		last = r.Binding.OperationId
	}
	return list.Receipts, nil
}

// validReceipt reports whether every value of r has its form and r is a receipt of the
// repository and the forge client.
func validReceipt(r *storageapiv1.MergeReceipt, repoID, clientID string) bool {
	b := &r.Binding
	// Sequence 1 creates the repository, so it can't record a merge or cancellation.
	if !r.Outcome.Valid() || r.Seq < 2 || !validBinding(b) || b.RepositoryId != repoID || b.ForgeClientId != clientID {
		return false
	}

	// Storage commits only a fast-forward, but it can cancel any merge.
	if r.Outcome == storageapiv1.Committed && (b.MergeBase != b.TargetOid || b.SourceOid == b.TargetOid) {
		return false
	}
	id, ok := strings.CutPrefix(r.EntryKey, fmt.Sprintf("repos/%s/wal/%020d-", repoID, r.Seq))
	return ok && ulidForm.MatchString(id)
}

// validBinding reports whether every value of b has the form that storage records. The
// values that a registration has too have the same forms there. It doesn't check that
// the digest is that of the other values.
func validBinding(b *storageapiv1.MergeBinding) bool {
	return ulidForm.MatchString(b.OperationId) && forgeClientID.MatchString(b.ForgeClientId) &&
		requestDigest.MatchString(b.RequestDigest) && strings.HasPrefix(b.Marker, "initial-") &&
		validRegistration(&storageapiv1.Registration{
			RepositoryId: b.RepositoryId, Marker: b.Marker, PullRequestId: b.PullRequestId, VersionId: b.VersionId, FirstVersionId: b.VersionId,
			OpenerAccountId: b.ActorAccountId, OpenerSubject: b.ActorSubject, AuthorAccountId: b.ActorAccountId, AuthorSubject: b.ActorSubject,
			SourceRefRaw: b.SourceRefRaw, TargetRefRaw: b.TargetRefRaw,
			SourceOid: b.SourceOid, TargetOid: b.TargetOid, MergeBase: b.MergeBase,
		})
}
