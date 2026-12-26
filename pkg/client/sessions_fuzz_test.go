package client

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"slices"
	"testing"
)

// FuzzSessionActiveAccounts checks that a response gives only a repository ID
// and requested account IDs in their order, and that an error holds no text
// from it.
func FuzzSessionActiveAccounts(f *testing.F) {
	const repo = `{"repository_id":"` + activeRepo + `",`
	for _, seed := range []struct {
		status int
		body   string
	}{
		{200, repo + `"account_ids":[]}`},
		{200, repo + `"account_ids":["` + activeB + `"]}`},
		{200, repo + `"account_ids":["` + activeA + `","` + activeB + `"]}`},
		{200, repo + `"account_ids":["` + activeB + `","` + activeA + `"]}`},
		{200, repo + `"account_ids":["` + activeA + `","` + activeA + `"]}`},
		{200, repo + `"account_ids":["` + activeRepo + `"]}`},
		{200, repo + `"account_ids":null}`},
		{200, repo + `"account_ids":[],"account_ids":[]}`},
		{200, repo + `"account_ids":[],"token":"leak"}`},
		{200, repo + `"account_ids":[]}{}`},
		{200, `{"repository_id":"leak","account_ids":[]}`},
		{200, `null`},
		{200, ``},
		{202, repo + `"account_ids":[]}`},
		{204, ``},
		{307, `leak`},
		{403, `{"message":"leak","code":"write_denied"}`},
		{403, `{"message":"leak","code":"invalid_reviewer_client"}`},
		{403, `{"message":"leak","code":"leak"}`},
		{404, `{"message":"not found"}`},
		{404, `{"message":"repository not found"}`},
		{503, `leak`},
	} {
		f.Add(seed.status, []byte(seed.body))
	}
	ids := []string{activeA, activeB}
	answers := [][]string{{}, {activeA}, {activeB}, {activeA, activeB}}

	f.Fuzz(func(t *testing.T, status int, body []byte) {
		s := NewSessions("https://git.example", "forge", &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body))}, nil
		})})
		got, err := s.ActiveAccounts(t.Context(), SessionActiveQuery{ID: "session", Digest: "digest", Org: "acme", Repo: "widgets", Credential: activeSecret, AccountIDs: ids})
		if err == nil {
			if status != http.StatusOK || !ulidForm.MatchString(got.RepositoryId) ||
				!slices.ContainsFunc(answers, func(want []string) bool { return slices.Equal(got.AccountIds, want) }) {
				t.Fatalf("status %d with body %q gave %+v", status, body, got)
			}
			return
		}
		if got != nil {
			t.Fatalf("got %+v with the error %v", got, err)
		}

		e, ok := errors.AsType[*Error](err)
		if !ok {
			unavailable := status == http.StatusNotFound && err == ErrActiveAccountsUnavailable //nolint:errorlint // A wrapped error could hold text from the response.
			if !unavailable && err != errSession {                                              //nolint:errorlint // As above.
				t.Fatalf("status %d with body %q gave %v", status, body, err)
			}
			return
		}
		safe := Error{StatusCode: status, Message: http.StatusText(status), Code: e.Code}
		if *e != safe || e.Code != "" && (status != http.StatusForbidden || e.Code != CodeInvalidReviewerClient) {
			t.Fatalf("status %d with body %q gave %#v", status, body, e)
		}
		denied := status == http.StatusForbidden && e.Code == "" && errors.Is(err, ErrWriteDenied)
		if want := ErrWriteDenied.Error() + ": " + safe.Error(); err != error(e) && (!denied || err.Error() != want) { //nolint:errorlint // As above.
			t.Fatalf("status %d with body %q gave %v", status, body, err)
		}
	})
}
