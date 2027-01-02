package storageapi_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
)

const (
	callerPath = "/-/api/v1/caller"
	aliceID    = "01JF000000000000000000000A"
)

var (
	alice = authn.HumanSubject("https://idp.example.com", "alice")
	bob   = authn.HumanSubject("https://idp.example.com", "bob")
)

// callers holds principals with everything a response must leave out.
var callers = tokens{
	"alice":   {Subject: alice, TokenID: "01JF0000000000000000000009", Groups: []string{"dev"}, Scopes: []string{"acme/*:read"}},
	"alice2":  {Subject: alice, TokenID: "01JF0000000000000000000008"},
	"bob":     {Subject: bob},
	"ci":      {Subject: "serviceaccount:ci", Scopes: []string{"host:admin"}},
	"bare":    {Subject: "alice", Scopes: []string{"host:admin"}},
	"legacy":  {Subject: "oidc:alice"},
	"nosub":   {Subject: authn.HumanSubject("https://idp.example.com", "")},
	"badname": {Subject: "serviceaccount:Not A Name"},
	"future":  {Subject: "workload:cluster/ns/name"},
}

// directory binds alice only, and counts its lookups.
type directory struct {
	n   atomic.Int32
	err error
}

func (d *directory) LookupHuman(ctx context.Context, principal string) (string, error) {
	d.n.Add(1)
	// A cold replay can outlast any limit the handler picks.
	if _, ok := ctx.Deadline(); ok {
		return "", errors.New("lookup has a deadline")
	}
	switch {
	case d.err != nil:
		return "", d.err
	case principal == alice:
		return aliceID, nil
	default:
		return "", accounts.ErrUnbound
	}
}

func newCallerEnv(t *testing.T, az authz.Authorizer, d *directory) *env {
	t.Helper()
	return newEnvWith(t, az, func(c *storageapi.Config) {
		c.Authn = callers
		if d != nil {
			c.Accounts = d
		}
	})
}

// checkCaller fails t unless r is exactly the three fields of a caller.
func checkCaller(t *testing.T, r response, kind, subject string, accountID any) {
	t.Helper()
	var got map[string]any
	r.decode(t, http.StatusOK, &got)
	if want := map[string]any{"kind": kind, "subject": subject, "account_id": accountID}; !maps.Equal(got, want) {
		t.Errorf("caller %s, want %v", r.body, want)
	}
	if cc := r.header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control %q, want no-store", cc)
	}
}

func TestCaller(t *testing.T) {
	d := &directory{}
	enabled, disabled := newCallerEnv(t, builtin.New(), d), newCallerEnv(t, builtin.New(), nil)
	for _, tc := range []struct {
		name, token, kind, subject string
		id                         any
		lookups                    int32
	}{
		{"bound human", "alice", "human", alice, aliceID, 1},
		{"other token of the same human, without scopes", "alice2", "human", alice, aliceID, 1},
		{"unbound human", "bob", "human", bob, nil, 1},
		{"service account", "ci", "service", "serviceaccount:ci", nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d.n.Store(0)
			checkCaller(t, enabled.do("GET", callerPath, tc.token, ""), tc.kind, tc.subject, tc.id)
			if n := d.n.Load(); n != tc.lookups {
				t.Errorf("%d lookups, want %d", n, tc.lookups)
			}
			checkCaller(t, disabled.do("GET", callerPath, tc.token, ""), tc.kind, tc.subject, nil)
		})
	}
}

// Only the credential selects the caller, whatever else the request names.
func TestCallerIgnoresSuppliedIdentity(t *testing.T) {
	e := newCallerEnv(t, builtin.New(), &directory{})
	req, err := http.NewRequestWithContext(t.Context(), "GET", e.srv.URL+callerPath+"?kind=human&name=alice&account_id="+aliceID+"&subject="+alice, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Subject", "Account-Id", "X-Remote-User", "X-Forwarded-User"} {
		req.Header.Set(name, alice)
	}
	if r := e.send(req.Clone(t.Context())); r.status != http.StatusUnauthorized {
		t.Errorf("anonymous: status %d, want 401: %s", r.status, r.body)
	}
	for token, want := range map[string][2]string{"bob": {"human", bob}, "ci": {"service", "serviceaccount:ci"}} {
		r := req.Clone(t.Context())
		r.Header.Set("Authorization", "Bearer "+token)
		checkCaller(t, e.send(r), want[0], want[1], nil)
	}
}

// The route takes no body fields, but a body it gets anyway follows the rules
// of every other route.
func TestCallerBody(t *testing.T) {
	const jsonType = "application/json"
	d := &directory{}
	e := newCallerEnv(t, builtin.New(), d)
	send := func(t *testing.T, token, contentType, body string) response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), "GET", e.srv.URL+callerPath, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		return e.send(req)
	}
	for name, tc := range map[string]struct {
		contentType, body string
		want              int
	}{
		"no content type": {"", `{}`, http.StatusUnsupportedMediaType},
		"text":            {"text/plain", `{}`, http.StatusUnsupportedMediaType},
		"too large":       {jsonType, `{` + strings.Repeat(" ", 64<<10) + `}`, http.StatusRequestEntityTooLarge},
		"malformed":       {jsonType, `{`, http.StatusBadRequest},
		"not an object":   {jsonType, `null`, http.StatusBadRequest},
		"data after":      {jsonType, `{} {}`, http.StatusBadRequest},
		"unknown field":   {jsonType, `{"nope":1}`, http.StatusBadRequest},
		"subject":         {jsonType, `{"subject":"` + alice + `"}`, http.StatusBadRequest},
		"account ID":      {jsonType, `{"account_id":"` + aliceID + `"}`, http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			for _, token := range []string{"bob", "ci"} {
				checkRefusal(t, token, send(t, token, tc.contentType, tc.body), tc.want)
			}
		})
	}
	// The credential is checked before the body.
	checkRefusal(t, "anonymous", send(t, "", jsonType, `{`), http.StatusUnauthorized)
	if n := d.n.Load(); n != 0 {
		t.Errorf("%d lookups for refused bodies", n)
	}
	checkCaller(t, send(t, "alice", jsonType, `{}`), "human", alice, aliceID)
}

func TestCallerRefused(t *testing.T) {
	d := &directory{}
	e := newCallerEnv(t, builtin.New(), d)
	for token, want := range map[string]int{
		"":        http.StatusUnauthorized,
		"unknown": http.StatusUnauthorized,
		"bare":    http.StatusInternalServerError,
		"legacy":  http.StatusInternalServerError,
		"nosub":   http.StatusInternalServerError,
		"badname": http.StatusInternalServerError,
		"future":  http.StatusInternalServerError,
	} {
		checkRefusal(t, token, e.do("GET", callerPath, token, ""), want)
	}

	// A suspended account and an expired session reach the API as a refused
	// credential, and unreadable revocations as another error.
	for name, tc := range map[string]struct {
		err  error
		want int
	}{
		"refused credential":     {fmt.Errorf("%w: suspended %s", authn.ErrUnauthenticated, aliceID), http.StatusUnauthorized},
		"revocations unreadable": {errors.New("revocations unreadable"), http.StatusInternalServerError},
	} {
		e := newEnvWith(t, builtin.New(), func(c *storageapi.Config) {
			c.Accounts = d
			c.Authn = authnFunc(func(*http.Request) (authn.Principal, error) { return authn.Principal{}, tc.err })
		})
		checkRefusal(t, name, e.do("GET", callerPath, "alice", ""), tc.want)
	}
	if n := d.n.Load(); n != 0 {
		t.Errorf("%d lookups for refused callers", n)
	}
}

// checkRefusal fails t unless r has status want and names no identity.
func checkRefusal(t *testing.T, name string, r response, want int) {
	t.Helper()
	if r.status != want {
		t.Errorf("%s: status %d, want %d", name, r.status, want)
	}
	var body map[string]any
	if err := json.Unmarshal(r.body, &body); err != nil {
		t.Fatalf("%s: %v: %s", name, err, r.body)
	}
	if keys := slices.Sorted(maps.Keys(body)); !slices.Equal(keys, []string{"message", "request_id"}) || strings.Contains(string(r.body), aliceID) {
		t.Errorf("%s: body %s, want an error without an identity", name, r.body)
	}
}

func TestCallerAuthorizer(t *testing.T) {
	for name, tc := range map[string]struct {
		allowed bool
		err     error
		want    int
	}{
		"allows": {true, nil, http.StatusOK},
		"denies": {false, nil, http.StatusForbidden},
		"fails":  {true, errors.New("openfga unreachable"), http.StatusInternalServerError},
	} {
		t.Run(name, func(t *testing.T) {
			d := &directory{}
			e := newCallerEnv(t, authz.Func(func(_ context.Context, p authn.Principal, _ string, act authz.Action, res authz.Resource) (bool, error) {
				if p.Subject != alice || act != authz.ReadSelf || res != (authz.Resource{}) {
					t.Errorf("checked %s, action %d on %+v, want ReadSelf on the host", p.Subject, act, res)
				}
				return tc.allowed, tc.err
			}), d)
			if r := e.do("GET", callerPath, "alice", ""); r.status != tc.want {
				t.Errorf("status %d, want %d", r.status, tc.want)
			}
			if n := d.n.Load(); (n != 0) != (tc.want == http.StatusOK) {
				t.Errorf("%d lookups", n)
			}
		})
	}
}

// A directory that can't answer is never "no account".
func TestCallerLookupFails(t *testing.T) {
	for _, err := range []error{
		accounts.ErrMissing, accounts.ErrMismatch, accounts.ErrArchive, accounts.ErrArchiveUnavailable,
		context.DeadlineExceeded, errors.New("boom"),
	} {
		e := newCallerEnv(t, builtin.New(), &directory{err: err})
		checkRefusal(t, err.Error(), e.do("GET", callerPath, "alice", ""), http.StatusInternalServerError)
	}
}

// waitingDirectory holds every lookup until its context ends.
type waitingDirectory struct{ entered, ended chan struct{} }

func (d *waitingDirectory) LookupHuman(ctx context.Context, _ string) (string, error) {
	d.entered <- struct{}{}
	<-ctx.Done()
	d.ended <- struct{}{}
	return "", ctx.Err()
}

// A lookup ends with its request and gives its slot back.
func TestCallerClientLeaves(t *testing.T) {
	d := &waitingDirectory{make(chan struct{}, 1), make(chan struct{}, 1)}
	e := newEnvWith(t, builtin.New(), func(c *storageapi.Config) { c.Authn, c.Accounts = callers, d })
	wait := func(c <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-c:
		case <-time.After(10 * time.Second):
			t.Fatalf("the lookup didn't %s", what)
		}
	}

	// One more request than there are slots, so a lost slot stops the last one.
	for range storageapi.MaxLookups + 1 {
		ctx, cancel := context.WithCancel(t.Context())
		req, err := http.NewRequestWithContext(ctx, "GET", e.srv.URL+callerPath, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer alice")
		errc := make(chan error, 1)
		go func() {
			res, err := noRedirect.Do(req)
			if err == nil {
				_ = res.Body.Close()
			}
			errc <- err
		}()
		wait(d.entered, "start")
		cancel()
		wait(d.ended, "end with its request")
		if err := <-errc; !errors.Is(err, context.Canceled) {
			t.Errorf("request: %v, want canceled", err)
		}
	}
}

// blockingDirectory holds every lookup until release closes.
type blockingDirectory struct{ entered, release chan struct{} }

func (d *blockingDirectory) LookupHuman(context.Context, string) (string, error) {
	d.entered <- struct{}{}
	<-d.release
	return aliceID, nil
}

func TestCallerOverload(t *testing.T) {
	defer storageapi.SetReadWait(100 * time.Millisecond)()
	d := &blockingDirectory{make(chan struct{}, storageapi.MaxLookups+1), make(chan struct{})}
	e := newEnvWith(t, builtin.New(), func(c *storageapi.Config) { c.Authn, c.Accounts = callers, d })
	release := sync.OnceFunc(func() { close(d.release) })
	defer release()

	var wg sync.WaitGroup
	for range storageapi.MaxLookups {
		wg.Go(func() {
			if r := e.do("GET", callerPath, "alice", ""); r.status != http.StatusOK {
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

	r := e.do("GET", callerPath, "alice", "")
	checkRefusal(t, "caller without a slot", r, http.StatusTooManyRequests)
	if ra := r.header.Get("Retry-After"); ra != "10" || !r.close {
		t.Errorf("Retry-After %q, close %v, want 10 on a closed connection", ra, r.close)
	}

	// A service account needs no lookup, so it takes no slot.
	checkCaller(t, e.do("GET", callerPath, "ci", ""), "service", "serviceaccount:ci", nil)

	release()
	wg.Wait()
	checkCaller(t, e.do("GET", callerPath, "alice", ""), "human", alice, aliceID)
}
