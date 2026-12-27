package storageapi_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	activePath     = "/-/api/v1/repos/acme/app/active-accounts"
	activeID       = "01JF000000000000000000000B"
	activeID2      = "01JF000000000000000000000C"
	suspendedID    = "01JF000000000000000000000D"
	unknownID      = "01JF000000000000000000000E"
	reviewerHeader = "Margit-Reviewer-Client"
	reviewerCode   = "invalid_reviewer_client"
)

var _ = storageapi.Config{AccountStates: (*accounts.CredentialChecker)(nil)}

var writers = tokens{
	"writer":    {Subject: alice, TokenID: "01JF0000000000000000000009", Scopes: []string{"acme/app:write"}},
	"orgwriter": {Subject: alice, Scopes: []string{"acme/*:write"}},
	"reader":    {Subject: alice, Scopes: []string{"acme/*:read"}},
	"unbound":   {Subject: bob, Scopes: []string{"acme/*:write"}},
	"ci":        {Subject: "serviceaccount:ci", Scopes: []string{"acme/*:write"}},
	"future":    {Subject: "workload:cluster/ns/name", Scopes: []string{"acme/*:write"}},
}

// secret returns a client credential of 32 bytes of c, as the header has it.
func secret(c byte) string {
	return base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{c}, 32))
}

// states has two active accounts. It also returns one nobody asked about.
type states struct {
	n   atomic.Int32
	err error
}

func (s *states) Active(_ context.Context, ids []string) ([]string, error) {
	s.n.Add(1)
	if s.err != nil {
		return nil, s.err
	}
	active := []string{aliceID}
	for _, id := range ids {
		if id == activeID || id == activeID2 {
			active = append(active, id)
		}
	}
	return active, nil
}

// CountApprovals counts every approval, as if all accounts were active.
func (s *states) CountApprovals(_ context.Context, review reviewindex.MergeReview) (int, error) {
	return len(review.Approvals), s.err
}

type activeEnv struct {
	*env
	d      *directory
	states *states
	repoID string
}

func newActiveEnv(t *testing.T, change func(*storageapi.Config)) *activeEnv {
	t.Helper()
	a := &activeEnv{d: &directory{}, states: &states{}}
	a.env = newEnvWith(t, builtin.New(), func(c *storageapi.Config) {
		c.Authn, c.Accounts, c.AccountStates = writers, a.d, a.states
		c.ReviewerSecrets = [][]byte{bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)}
		if change != nil {
			change(c)
		}
	})
	a.org("acme")
	a.repoID = a.repo("acme", "app", false)
	a.repo("acme", "pub", true)
	return a
}

// request returns a valid request apart from what the arguments make of it.
func (a *activeEnv) request(path, token, body string, credentials ...string) *http.Request {
	a.t.Helper()
	req, err := http.NewRequestWithContext(a.t.Context(), "POST", a.srv.URL+path, strings.NewReader(body))
	if err != nil {
		a.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for _, c := range credentials {
		req.Header.Add(reviewerHeader, c)
	}
	return req
}

func (a *activeEnv) post(path, token, body string, credentials ...string) response {
	a.t.Helper()
	return a.send(a.request(path, token, body, credentials...))
}

func idList(ids ...string) string {
	b, err := json.Marshal(map[string][]string{"account_ids": ids})
	if err != nil {
		panic(err)
	}
	return string(b)
}

// checkReviewerCode fails t unless r is the 403 for a wrong client credential.
func checkReviewerCode(t *testing.T, name string, r response) {
	t.Helper()
	var got storageapiv1.Error
	r.decode(t, http.StatusForbidden, &got)
	if got.Code == nil || *got.Code != reviewerCode || got.Message == "" || got.RequestId == "" {
		t.Errorf("%s: body %s, want the code %s", name, r.body, reviewerCode)
	}
}

func TestActiveAccounts(t *testing.T) {
	a := newActiveEnv(t, nil)
	for _, tc := range []struct {
		name      string
		ids, want []string
		reads     int32
	}{
		{"mixed", []string{activeID2, suspendedID, unknownID, activeID}, []string{activeID2, activeID}, 1},
		{"none active", []string{suspendedID, unknownID}, []string{}, 1},
		{"empty", []string{}, []string{}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a.states.n.Store(0)
			r := a.post(activePath, "writer", idList(tc.ids...), secret(1))
			var got storageapiv1.ActiveAccounts
			r.decode(t, http.StatusOK, &got)
			if got.RepositoryId != a.repoID || !slices.Equal(got.AccountIds, tc.want) {
				t.Errorf("got %s, want repository %s and %v", r.body, a.repoID, tc.want)
			}
			if !strings.Contains(string(r.body), `"account_ids":[`) {
				t.Errorf("body %s has no account_ids list", r.body)
			}
			if n := a.states.n.Load(); n != tc.reads {
				t.Errorf("%d state reads, want %d", n, tc.reads)
			}
		})
	}

	// The most IDs a request may hold, and the second secret of a rotation.
	ids := make([]string, 100)
	for i := range ids {
		ids[i] = fmt.Sprintf("01JF0000000000000000001%03d", i)
	}
	if r := a.post(activePath, "writer", idList(ids...), secret(2)); r.status != http.StatusOK {
		t.Errorf("100 IDs: status %d, want 200: %s", r.status, r.body)
	}
}

// Every credential but one configured secret in one header is refused before
// the body is read and before any account is looked up.
func TestActiveAccountsClientCredential(t *testing.T) {
	a := newActiveEnv(t, nil)
	for name, credentials := range map[string][]string{
		"none":          nil,
		"empty":         {""},
		"other secret":  {secret(3)},
		"padded":        {secret(1) + "="},
		"truncated":     {secret(1)[:42]},
		"not canonical": {secret(1)[:42] + "F"},
		"with a scheme": {"Bearer " + secret(1)},
		"repeated":      {secret(1), secret(1)},
		"joined":        {secret(1) + "," + secret(1)},
		"access token":  {"writer"},
	} {
		for _, body := range []string{idList(activeID), "{"} {
			checkReviewerCode(t, name, a.post(activePath, "writer", body, credentials...))
		}
	}

	// Neither credential stands in for the other, and a query or a cookie
	// carries none.
	checkRefusal(t, "client secret as token", a.post(activePath, secret(1), idList(), secret(1)), http.StatusUnauthorized)
	req := a.request(activePath+"?Margit-Reviewer-Client="+secret(1), "writer", idList())
	req.AddCookie(&http.Cookie{Name: reviewerHeader, Value: secret(1)})
	checkReviewerCode(t, "query and cookie", a.send(req))

	if d, s := a.d.n.Load(), a.states.n.Load(); d != 0 || s != 0 {
		t.Errorf("%d lookups and %d state reads for refused clients", d, s)
	}
}

// The caller's own access is decided first, then the client credential, then
// the caller's account, and the body last.
func TestActiveAccountsOrder(t *testing.T) {
	a := newActiveEnv(t, nil)
	const public, missing = "/-/api/v1/repos/acme/pub/active-accounts", "/-/api/v1/repos/acme/ghost/active-accounts"
	for _, tc := range []struct {
		name, path, token string
		want              int
	}{
		{"anonymous", activePath, "", http.StatusUnauthorized},
		{"anonymous on a public repository", public, "", http.StatusUnauthorized},
		{"unknown token", activePath, "nope", http.StatusUnauthorized},
		{"reader", activePath, "reader", http.StatusForbidden},
		{"reader of a public repository", public, "reader", http.StatusForbidden},
		{"writer of another repository", public, "writer", http.StatusForbidden},
		{"missing repository, no access", missing, "writer", http.StatusForbidden},
		{"missing repository", missing, "orgwriter", http.StatusNotFound},
	} {
		checkRefusal(t, tc.name, a.post(tc.path, tc.token, "{", secret(1)), tc.want)
		checkRefusal(t, tc.name+", no client", a.post(tc.path, tc.token, "{"), tc.want)
	}
	if n := a.d.n.Load(); n != 0 {
		t.Errorf("%d lookups for callers without access", n)
	}

	for _, token := range []string{"ci", "future", "unbound"} {
		checkRefusal(t, token, a.post(activePath, token, "{", secret(1)), http.StatusForbidden)
		checkReviewerCode(t, token+", no client", a.post(activePath, token, "{"))
	}
	if n := a.d.n.Load(); n != 1 {
		t.Errorf("%d lookups, want 1, for the human", n)
	}
	if n := a.states.n.Load(); n != 0 {
		t.Errorf("%d state reads for refused callers", n)
	}
}

func TestActiveAccountsNeedsBearer(t *testing.T) {
	a := newActiveEnv(t, func(c *storageapi.Config) {
		c.Authn = authnFunc(func(*http.Request) (authn.Principal, error) { return writers["writer"], nil })
	})
	req := a.request(activePath, "", idList(activeID), secret(1))
	req.SetBasicAuth("alice", "writer")
	checkRefusal(t, "Basic", a.send(req), http.StatusUnauthorized)
	req = a.request(activePath, "", idList(activeID), secret(1))
	req.Header.Set("Authorization", "bearer writer")
	if r := a.send(req); r.status != http.StatusOK {
		t.Errorf("lowercase scheme: status %d, want 200: %s", r.status, r.body)
	}
}

func TestActiveAccountsBody(t *testing.T) {
	const jsonType = "application/json"
	a := newActiveEnv(t, nil)
	many := make([]string, 101)
	for i := range many {
		many[i] = fmt.Sprintf("01JF0000000000000000001%03d", i)
	}
	for name, tc := range map[string]struct {
		contentType, body string
		want              int
	}{
		"no content type":  {"", idList(), http.StatusUnsupportedMediaType},
		"form":             {"application/x-www-form-urlencoded", "account_ids=" + activeID, http.StatusUnsupportedMediaType},
		"too large":        {jsonType, `{"account_ids":[` + strings.Repeat(" ", 64<<10) + `]}`, http.StatusRequestEntityTooLarge},
		"no body":          {jsonType, "", http.StatusBadRequest},
		"malformed":        {jsonType, `{"account_ids":[`, http.StatusBadRequest},
		"null body":        {jsonType, "null", http.StatusBadRequest},
		"list":             {jsonType, `["` + activeID + `"]`, http.StatusBadRequest},
		"data after":       {jsonType, idList() + "{}", http.StatusBadRequest},
		"unknown field":    {jsonType, `{"account_ids":[],"handle":"kn"}`, http.StatusBadRequest},
		"duplicate field":  {jsonType, `{"account_ids":[],"account_ids":[]}`, http.StatusBadRequest},
		"case variant":     {jsonType, `{"Account_Ids":[]}`, http.StatusBadRequest},
		"string":           {jsonType, `{"account_ids":"` + activeID + `"}`, http.StatusBadRequest},
		"number":           {jsonType, `{"account_ids":[1]}`, http.StatusBadRequest},
		"missing field":    {jsonType, `{}`, http.StatusUnprocessableEntity},
		"null field":       {jsonType, `{"account_ids":null}`, http.StatusUnprocessableEntity},
		"null ID":          {jsonType, `{"account_ids":[null]}`, http.StatusUnprocessableEntity},
		"empty ID":         {jsonType, idList(""), http.StatusUnprocessableEntity},
		"lowercase ID":     {jsonType, idList(strings.ToLower(activeID)), http.StatusUnprocessableEntity},
		"subject":          {jsonType, idList(alice), http.StatusUnprocessableEntity},
		"invalid after ID": {jsonType, idList(activeID, "kn"), http.StatusUnprocessableEntity},
		"repeated ID":      {jsonType, idList(activeID, unknownID, activeID), http.StatusUnprocessableEntity},
		"101 IDs":          {jsonType, idList(many...), http.StatusUnprocessableEntity},
	} {
		t.Run(name, func(t *testing.T) {
			req := a.request(activePath, "writer", tc.body, secret(1))
			req.Header.Del("Content-Type")
			if tc.contentType != "" {
				req.Header.Set("Content-Type", tc.contentType)
			}
			checkRefusal(t, name, a.send(req), tc.want)
		})
	}
	if n := a.states.n.Load(); n != 0 {
		t.Errorf("%d state reads for refused bodies", n)
	}
}

// A server that lacks a part of the configuration answers nobody, not even
// about an empty list.
func TestActiveAccountsNotConfigured(t *testing.T) {
	for _, body := range []string{idList(), idList(activeID)} {
		a := newActiveEnv(t, func(c *storageapi.Config) { c.ReviewerSecrets = nil })
		checkReviewerCode(t, "no secret", a.post(activePath, "writer", body, secret(1)))
		a = newActiveEnv(t, func(c *storageapi.Config) { c.ReviewerSecrets = [][]byte{{}} })
		checkReviewerCode(t, "empty secret", a.post(activePath, "writer", body, secret(1)))
		a = newActiveEnv(t, func(c *storageapi.Config) { c.Accounts = nil })
		checkRefusal(t, "no accounts", a.post(activePath, "writer", body, secret(1)), http.StatusInternalServerError)
		a = newActiveEnv(t, func(c *storageapi.Config) { c.AccountStates = nil })
		checkRefusal(t, "no account state", a.post(activePath, "writer", body, secret(1)), http.StatusInternalServerError)
	}
}

// State that can't be read is a failure and never an empty list.
func TestActiveAccountsUnavailable(t *testing.T) {
	for _, err := range []error{accounts.ErrStale, accounts.ErrArchiveUnavailable, accounts.ErrUnbound, errors.New("boom")} {
		a := newActiveEnv(t, nil)
		a.states.err = err
		checkRefusal(t, "state: "+err.Error(), a.post(activePath, "writer", idList(activeID), secret(1)), http.StatusInternalServerError)
	}
	a := newActiveEnv(t, nil)
	a.d.err = accounts.ErrArchiveUnavailable
	checkRefusal(t, "caller's account", a.post(activePath, "writer", idList(), secret(1)), http.StatusInternalServerError)
	if n := a.states.n.Load(); n != 0 {
		t.Errorf("%d state reads for a caller without a known account", n)
	}
}

func TestActiveAccountsOverload(t *testing.T) {
	defer storageapi.SetReadWait(100 * time.Millisecond)()
	d := &blockingDirectory{make(chan struct{}, storageapi.MaxLookups+1), make(chan struct{})}
	a := newActiveEnv(t, func(c *storageapi.Config) { c.Accounts = d })
	release := sync.OnceFunc(func() { close(d.release) })

	var wg sync.WaitGroup
	defer wg.Wait()
	defer release()
	for range storageapi.MaxLookups {
		wg.Go(func() {
			if r := a.do("GET", callerPath, "writer", ""); r.status != http.StatusOK {
				t.Errorf("caller with a slot: status %d", r.status)
			}
		})
	}
	for range storageapi.MaxLookups {
		select {
		case <-d.entered:
		case <-time.After(10 * time.Second):
			t.Fatal("the lookups didn't start")
		}
	}
	r := a.post(activePath, "writer", idList(), secret(1))
	checkRefusal(t, "no slot", r, http.StatusTooManyRequests)
	if ra := r.header.Get("Retry-After"); ra != "10" || !r.close {
		t.Errorf("Retry-After %q, close %v, want 10 on a closed connection", ra, r.close)
	}
}

// Neither credential reaches the log or a response, whatever the outcome.
func TestActiveAccountsNoLeaks(t *testing.T) {
	const bearer = "bearer-secret-7f3a"
	var log lockedBuffer
	a := newActiveEnv(t, func(c *storageapi.Config) {
		c.Authn = tokens{bearer: writers["writer"], "ci-" + bearer: writers["ci"]}
		c.Log = slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	var out strings.Builder
	for _, r := range []response{
		a.post(activePath, bearer, idList(activeID), secret(1)),
		a.post(activePath, bearer, idList(activeID), secret(3)),
		a.post(activePath, "x"+bearer, idList(activeID), secret(1)),
		a.post(activePath, "ci-"+bearer, idList(activeID), secret(1)),
		a.post(activePath, bearer, "{", secret(1)),
	} {
		out.Write(r.body)
	}
	a.states.err = errors.New("boom")
	r := a.post(activePath, bearer, idList(activeID), secret(1))
	out.Write(r.body)
	if r.status != http.StatusInternalServerError || strings.Contains(string(r.body), "boom") {
		t.Errorf("status %d, body %s, want 500 without the cause", r.status, r.body)
	}

	logged := log.String()
	if !strings.Contains(logged, "reviewer client credential") || !strings.Contains(logged, "boom") {
		t.Fatalf("the refused client or the failure isn't logged:\n%s", logged)
	}
	if !strings.Contains(logged, " repo="+a.repoID+" subject=") {
		t.Errorf("the denial of a caller without an account doesn't name repository %s:\n%s", a.repoID, logged)
	}
	out.WriteString(logged)
	for _, s := range []string{bearer, secret(1), secret(3)} {
		if strings.Contains(out.String(), s) {
			t.Errorf("log or response holds %q:\n%s", s, out.String())
		}
	}
}
