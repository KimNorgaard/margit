package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// oneAccount is a directory that binds one human.
type oneAccount struct{ subject, id string }

func (a oneAccount) LookupHuman(_ context.Context, principal string) (string, error) {
	if principal != a.subject {
		return "", accounts.ErrUnbound
	}
	return a.id, nil
}

// caller asks srv who tok belongs to.
func caller(t *testing.T, srv *httptest.Server, tok string) (*storageapiv1.Caller, error) {
	t.Helper()
	return client.New(srv.URL, nil, srv.Client()).WithToken(tok).Caller(t.Context())
}

type reply struct {
	status    int
	location  string
	requestID string
	cookies   []*http.Cookie
	body      string
	header    http.Header
}

// send returns the reply to req, without following a redirect.
func send(t *testing.T, srv *httptest.Server, req *http.Request) reply {
	t.Helper()
	r, err := trySend(srv, req)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// trySend is send for a goroutine that can't end the test. Its error leaves out the URL,
// which can hold a ticket or a login state.
func trySend(srv *httptest.Server, req *http.Request) (reply, error) {
	hc := *srv.Client()
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := hc.Do(req)
	if err != nil {
		if e, ok := errors.AsType[*url.Error](err); ok {
			err = e.Err
		}
		return reply{}, err
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	return reply{res.StatusCode, res.Header.Get("Location"), res.Header.Get(requestid.Header), res.Cookies(), string(b), res.Header}, err
}

func newRequest(t *testing.T, method, target string, form url.Values) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, target, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	return req
}

var shownToken = regexp.MustCompile(`<pre>(mgt_[^<]+)</pre>`)

// storageLogin signs alice in through storage's own login page.
func storageLogin(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	return storageToken(t, storageCallback(t, srv))
}

// storageToken returns the token in the reply to a storage login's callback.
func storageToken(t *testing.T, callback reply) string {
	t.Helper()
	m := shownToken.FindStringSubmatch(callback.body)
	if m == nil {
		t.Fatalf("callback: status %d, no token\n%s", callback.status, callback.body)
	}
	return m[1]
}

// storageCallback returns the last reply of a login of alice through storage's
// own login page.
func storageCallback(t *testing.T, srv *httptest.Server) reply {
	t.Helper()
	return send(t, srv, storageCallbackRequest(t, srv))
}

// storageCallbackRequest starts a storage login, and returns the request that
// finishes it.
func storageCallbackRequest(t *testing.T, srv *httptest.Server) *http.Request {
	t.Helper()
	login := send(t, srv, newRequest(t, http.MethodGet, srv.URL+"/-/auth/login", nil))
	loc, err := url.Parse(login.location)
	if err != nil || login.status != http.StatusFound {
		t.Fatalf("login: status %d, %v", login.status, err)
	}
	q := url.Values{"state": {loc.Query().Get("state")}, "code": {loc.Query().Get("nonce")}}
	req := newRequest(t, http.MethodGet, srv.URL+"/-/auth/callback?"+q.Encode(), nil)
	for _, c := range login.cookies {
		req.AddCookie(c)
	}
	return req
}

// cliLogin exchanges an ID token for the CLI, as margit auth login does.
func cliLogin(t *testing.T, srv *httptest.Server, idp *forgeIdP) string {
	t.Helper()
	return cliToken(t, cliExchange(t, srv, idp))
}

// cliToken returns the token in the reply to a token exchange.
func cliToken(t *testing.T, exchange reply) string {
	t.Helper()
	var got struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal([]byte(exchange.body), &got); err != nil || got.AccessToken == "" {
		t.Fatalf("exchange: status %d, %v", exchange.status, err)
	}
	return got.AccessToken
}

// cliExchange returns the reply to the token exchange of alice's CLI login.
func cliExchange(t *testing.T, srv *httptest.Server, idp *forgeIdP) reply {
	t.Helper()
	return send(t, srv, cliExchangeRequest(t, srv, idp))
}

func cliExchangeRequest(t *testing.T, srv *httptest.Server, idp *forgeIdP) *http.Request {
	t.Helper()
	return newRequest(t, http.MethodPost, srv.URL+"/-/auth/token", url.Values{
		"grant_type":         {"urn:ietf:params:oauth:grant-type:token-exchange"},
		"subject_token":      {idp.idToken(t, "cli", "")},
		"subject_token_type": {"urn:ietf:params:oauth:token-type:id_token"},
	})
}

// One human gets the same answer through all three sign-ins, and no answer
// through a credential that has ended.
func TestCallerSignIns(t *testing.T) {
	idp, st := newForgeIdP(t), newSessionStore(t)
	alice := authn.HumanSubject(idp.URL, "alice")
	const id = "01JF000000000000000000000A"
	srv := storagePod(t, idp, st, func(c *storageapi.Config) { c.Accounts = oneAccount{alice, id} })
	disabled := storagePod(t, idp, st)

	sessions, digest := client.NewSessions(srv.URL, forgeSecret(1), srv.Client()), digestOf("browser secret")
	session, _, err := sessions.Create(t.Context(), idp.idToken(t, "forge", "n1"), "n1", digest)
	if err != nil {
		t.Fatal(err)
	}
	read, err := sessions.Token(t.Context(), session, digest)
	if err != nil {
		t.Fatal(err)
	}
	signIns := map[string]string{"storage login": storageLogin(t, srv), "CLI": cliLogin(t, srv, idp), "forge session": read}
	for name, tok := range signIns {
		got, err := caller(t, srv, tok)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got.Kind != "human" || got.Subject != alice || got.AccountId == nil || *got.AccountId != id {
			t.Errorf("%s: %+v, want %s with account %s", name, got, alice, id)
		}
		if got, err := caller(t, disabled, tok); err != nil || got.Kind != "human" || got.Subject != alice || got.AccountId != nil {
			t.Errorf("%s, accounts disabled: %+v, %v, want %s without an account", name, got, err, alice)
		}
	}

	keys, err := token.LoadKeys(tokenKeyDir)
	if err != nil {
		t.Fatal(err)
	}
	issue := func(subject string, issued time.Time) string {
		tok, _, err := token.Issue(keys[tokenKeyID(t)], token.Claims{Subject: subject}, issued, 5*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	for name, tok := range map[string]string{
		"expired":        issue(alice, time.Now().Add(-time.Hour)),
		"legacy subject": issue("oidc:alice", time.Now()),
	} {
		if got, err := caller(t, srv, tok); status(err) != http.StatusUnauthorized {
			t.Errorf("%s: %+v, %v, want 401", name, got, err)
		}
	}
	if got, err := client.New(srv.URL, nil, srv.Client()).Caller(t.Context()); status(err) != http.StatusUnauthorized {
		t.Errorf("anonymous: %+v, %v, want 401", got, err)
	}

	// A new pod reads the revocation at once.
	now := time.Now()
	if err := token.RevokeSubject(t.Context(), st, alice, now.Add(token.MaxSkew), now); err != nil {
		t.Fatal(err)
	}
	fresh := storagePod(t, idp, st, func(c *storageapi.Config) { c.Accounts = oneAccount{alice, id} })
	for name, tok := range signIns {
		if got, err := caller(t, fresh, tok); status(err) != http.StatusUnauthorized {
			t.Errorf("%s, revoked: %+v, %v, want 401", name, got, err)
		}
	}
}

// A later binding identifies the caller today, but must not change the signed
// event or give the actor an account retroactively.
func TestAuditBeforeBinding(t *testing.T) {
	idp := newForgeIdP(t)
	b, live, _ := newServedDirectory(t, idp)
	old := storagePod(t, idp, live)
	login := cliExchange(t, old, idp)
	tok := cliToken(t, login)
	old.Close()

	var id string
	for _, event := range auditEvents(t, live) {
		if event.GetTokenIssued() != nil && event.GetRequestId() == login.requestID {
			id = event.GetId()
		}
	}
	if id == "" {
		t.Fatal("missing token issuance event")
	}
	before := stored(t, live, audit.Prefix+id)

	account := bindAlice(t, b)
	srv := storagePod(t, idp, live, func(c *storageapi.Config) {
		c.Accounts, c.Verifier = served(t, b), b.verifier
	})
	alice := authn.HumanSubject(idp.URL, "alice")
	if got, err := caller(t, srv, tok); err != nil || got.Subject != alice || got.AccountId == nil || *got.AccountId != account {
		t.Fatalf("caller: %+v, %v, want %s with account %s", got, err, alice, account)
	}

	admin, _ := accountToken(t, adminAccount, time.Now(), "host:admin")
	req := newRequest(t, http.MethodGet, srv.URL+"/-/api/v1/audit/"+id, nil)
	req.Header.Set("Authorization", "Bearer "+admin)
	got := send(t, srv, req)
	var event storageapiv1.AuditEvent
	if err := json.Unmarshal([]byte(got.body), &event); err != nil || got.status != http.StatusOK {
		t.Fatalf("audit: status %d, %v", got.status, err)
	}
	if event.Id != id || event.Actor != alice || event.TokenIssued == nil || event.TokenIssued.Subject != alice || strings.Contains(got.body, account) {
		t.Errorf("audit event: %s, want %s without an account", got.body, alice)
	}
	if !bytes.Equal(before, stored(t, live, audit.Prefix+id)) {
		t.Error("signed event changed after binding")
	}
}
