package storageapi

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/ulid"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	// reviewerClientHeader carries the forge's credential, because
	// Authorization holds the caller's token.
	reviewerClientHeader = "Margit-Reviewer-Client"

	// invalidReviewerClient is the error code that tells a wrong forge
	// credential from a caller without access.
	invalidReviewerClient = "invalid_reviewer_client"

	// maxActiveAccounts bounds the account IDs in one request.
	maxActiveAccounts = 100
)

var (
	errReviewerClient = errors.New("reviewer client credential is missing, invalid or not configured")
	errNoAccountState = errors.New("storageapi: account state is not configured")
)

// accountStates knows which accounts are active.
type accountStates interface {
	// Active returns those of ids that are accounts and aren't suspended. It
	// decides from a confirmed directory read that began less than 10 seconds
	// ago, and any error means the state is unknown.
	Active(ctx context.Context, ids []string) ([]string, error)

	// CountApprovals returns how many approvals of a merge count by the state of
	// their accounts, and any error means the number is unknown.
	CountApprovals(ctx context.Context, review reviewindex.MergeReview) (int, error)
}

// getActiveAccounts answers which of the given accounts are active, for the
// forge on behalf of a human who may write to the repository. Everything about
// the caller is settled before the body is read. See
// docs/adr/0084-reviewer-search-and-assignment.md.
func (h *handler) getActiveAccounts(w http.ResponseWriter, r *http.Request, c *call) {
	if !bearer(r) {
		h.unauthorized(w, r)
		return
	}
	if !h.reviewerClient(r) {
		h.refusals.Unauthenticated(r.Context(), r.Pattern, errReviewerClient)
		h.errorCode(w, r, http.StatusForbidden, invalidReviewerClient, "invalid client credentials")
		return
	}
	if !h.hasAccount(w, r, c) {
		return
	}

	var req storageapiv1.ActiveAccountsRequest
	if !h.decode(w, r, &req) {
		return
	}
	ids := req.AccountIds
	if msg := checkAccountIDs(ids); msg != "" {
		h.error(w, r, http.StatusUnprocessableEntity, msg)
		return
	}

	// An empty list only checks the caller.
	if len(ids) > 0 {
		active, err := h.AccountStates.Active(r.Context(), slices.Clone(ids))
		if err != nil {
			h.fail(w, r, err)
			return
		}
		ids = slices.DeleteFunc(ids, func(id string) bool { return !slices.Contains(active, id) })
	}
	h.write(w, r, http.StatusOK, &storageapiv1.ActiveAccounts{RepositoryId: c.repoID, AccountIds: ids})
}

// bearer reports whether r has its access token as a Bearer token. The routes that
// also take a credential of the forge refuse Basic credentials, because a browser
// can attach them to a request on its own.
func bearer(r *http.Request) bool {
	scheme, _, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	return strings.EqualFold(scheme, "Bearer")
}

// reviewerClient reports whether r carries one of the configured secrets in
// one header. It compares against every secret in constant time.
func (h *handler) reviewerClient(r *http.Request) bool {
	const size = 32
	v := r.Header.Values(reviewerClientHeader)
	if len(v) != 1 || len(v[0]) != base64.RawURLEncoding.EncodedLen(size) {
		return false
	}
	got, err := base64.RawURLEncoding.Strict().DecodeString(v[0])
	if err != nil || len(got) != size {
		return false
	}
	match := 0
	for _, want := range h.ReviewerSecrets {
		match |= subtle.ConstantTimeCompare(got, want)
	}
	return match == 1
}

// hasAccount checks that the caller is a human with an account. It answers the
// request and returns false when the request may not go on.
func (h *handler) hasAccount(w http.ResponseWriter, r *http.Request, c *call) bool {
	var id *string
	if authn.IsHuman(c.principal.Subject) {
		// Without a directory nobody has an account, but that is a failure of the
		// server and no answer about the caller.
		if h.Accounts == nil || h.AccountStates == nil {
			h.fail(w, r, errNoAccountState)
			return false
		}
		var err error
		id, err = h.accountID(r.Context(), c.principal.Subject)
		if errors.Is(err, errBusy) {
			h.Log.WarnContext(r.Context(), "storage api: active accounts refused, no free account lookup")
			h.busy(w, r, "too many account lookups on this server, try again later")
			return false
		}
		if err != nil {
			h.fail(w, r, err)
			return false
		}
	}
	if id == nil {
		h.refusals.Denied(r.Context(), r.Pattern, c.repoID, c.principal)
		h.error(w, r, http.StatusForbidden, "forbidden")
		return false
	}
	return true
}

// checkAccountIDs returns what is wrong with the account IDs of a request, or
// "". A nil list means the field is missing or null.
func checkAccountIDs(ids []string) string {
	if ids == nil || len(ids) > maxActiveAccounts {
		return "account_ids must be a list of 0 to 100 account IDs"
	}
	for i, id := range ids {
		if !ulid.Valid(id) {
			return "account_ids holds an invalid account ID"
		}
		if slices.Contains(ids[:i], id) {
			return "account_ids holds an account ID twice"
		}
	}
	return ""
}
