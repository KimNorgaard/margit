package pulls

import (
	"context"
	"crypto/hmac"
	"crypto/sha512"
	"encoding/base64"
	"net/http"
	"strings"
)

// intentHeader carries the WriteIntent of a request that writes.
const intentHeader = "Margit-Write-Intent"

// WriteIntent returns the value that every write of the account to the
// repository through the API must carry. It stays the same until the operator
// replaces the forge's CSRF key, which a restore requires, so a request from
// before the restore is refused afterwards
// (docs/adr/0099-forge-writes-after-restore.md).
//
// The caller authenticates the person and checks write access first. Both IDs
// come from storage's answers.
func WriteIntent(csrfKey [32]byte, accountID, repositoryID string) string {
	m := hmac.New(sha512.New384, csrfKey[:])
	m.Write([]byte(strings.Join([]string{"margit-write-intent-v1", accountID, repositoryID}, "\x00")))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// getIntent returns the caller's WriteIntent. It uses no database.
func (h *handler) getIntent(r *http.Request, c call) (int, any, error) {
	caller, repositoryID, err := h.writer(r.Context(), c)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, struct {
		Intent string `json:"intent"`
	}{WriteIntent(h.csrfKey, caller.AccountID, repositoryID)}, nil
}

// intentWriter is writer for a route that changes something. It then checks the
// request's intent value, so a caller without write access doesn't learn whether
// a value is stale. Nothing may be looked up in the database before it returns.
func (h *handler) intentWriter(ctx context.Context, c call, header http.Header) (Actor, string, error) {
	caller, repositoryID, err := h.writer(ctx, c)
	if err != nil {
		return Actor{}, "", err
	}
	if err := RequireIntent(header, h.csrfKey, caller.AccountID, repositoryID); err != nil {
		return Actor{}, "", err
	}
	return caller, repositoryID, nil
}

// RequireIntent refuses a request unless the WriteIntent for the two IDs is the
// only intent value in its header. The error has a method HTTPStatus, and its
// text may be shown to the caller. The caller of RequireIntent has made the checks
// that WriteIntent requires, and looks nothing up in the database before it.
func RequireIntent(header http.Header, csrfKey [32]byte, accountID, repositoryID string) error {
	return checkIntent(header.Values(intentHeader), WriteIntent(csrfKey, accountID, repositoryID))
}

// checkIntent refuses values unless want is the only one.
func checkIntent(values []string, want string) error {
	malformed := len(values) != 1 || len(values[0]) != len(want)
	if !malformed {
		// The decoder skips line breaks, which only the decoded length rules out.
		b, err := base64.RawURLEncoding.DecodeString(values[0])
		malformed = err != nil || len(b) != sha512.Size384
	}
	if malformed {
		return &refusal{http.StatusBadRequest, "exactly one " + intentHeader + " header with the value from a GET of write-intent is required"}
	}
	if !hmac.Equal([]byte(values[0]), []byte(want)) {
		return &refusal{http.StatusConflict, "intent value is stale"}
	}
	return nil
}
