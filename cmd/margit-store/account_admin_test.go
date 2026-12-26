package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

const adminAccount = "serviceaccount:admin"

// accountToken returns an access token of subject and its ID.
func accountToken(t *testing.T, subject string, issued time.Time, scopes ...string) (tok, id string) {
	t.Helper()
	keys, err := token.LoadKeys(tokenKeyDir)
	if err != nil {
		t.Fatal(err)
	}
	tok, id, err = token.Issue(keys[tokenKeyID(t)], token.Claims{Subject: subject, Scopes: scopes}, issued, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return tok, id
}

type accountReply struct {
	reply

	// account is the state in a 200 or a 409.
	account storageapiv1.AccountStatus
}

// accountChange is a request to suspend or reactivate the account of subject.
type accountChange struct {
	// action is suspend or reactivate.
	action, subject string

	// suspension is the event ID that a reactivation lifts.
	suspension string
}

// postAccount sends change to srv.
func postAccount(t *testing.T, srv *httptest.Server, tok string, change accountChange) accountReply {
	t.Helper()
	fields := map[string]string{"subject": change.subject}
	if change.suspension != "" {
		fields["suspension_event_id"] = change.suspension
	}
	body, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/-/api/v1/accounts/"+change.action, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	got := accountReply{reply: send(t, srv, req)}
	switch got.status {
	case http.StatusOK:
		err = json.Unmarshal([]byte(got.body), &got.account)
	case http.StatusConflict:
		var c storageapiv1.AccountConflict
		err = json.Unmarshal([]byte(got.body), &c)
		got.account = c.Account
	}
	if err != nil {
		t.Fatalf("%s: %v\n%s", change.action, err, got.body)
	}
	return got
}

// stateIntents returns the audit intents of suspensions and reactivations.
func stateIntents(t *testing.T, live *fake.Store) []*margitv1.AuditEvent {
	t.Helper()
	var out []*margitv1.AuditEvent
	for _, e := range auditEvents(t, live) {
		m := e.GetAccountDirectoryIntent().GetMutation()
		if m == margitv1.AccountMutation_ACCOUNT_MUTATION_SUSPEND || m == margitv1.AccountMutation_ACCOUNT_MUTATION_REACTIVATE {
			out = append(out, e)
		}
	}
	return out
}

// A suspension through one pod ends every credential and sign-in on that pod at
// once, and on a pod with a warm copy of the directory within 10 seconds. A
// reactivation brings back the account and none of its old credentials.
func TestServeAccountsSuspension(t *testing.T) {
	idp := newForgeIdP(t)
	b, live, _ := newServedDirectory(t, idp)
	id, alice := bindAlice(t, b), authn.HumanSubject(idp.URL, "alice")
	quiet := slog.New(slog.DiscardHandler)

	// The modes control new accounts only, so neither changes a suspension.
	first := b.accountPod(t, idp, live, accounts.ModeAutomatic, quiet)
	second := b.accountPod(t, idp, live, accounts.ModeDisabled, quiet)
	pods := map[string]*httptest.Server{"first": first, "second": second}
	admin, adminID := accountToken(t, adminAccount, time.Now(), "host:admin")

	digest := digestOf("browser secret")
	sessions := func(srv *httptest.Server) *client.Sessions {
		return client.NewSessions(srv.URL, forgeSecret(1), srv.Client())
	}
	session, _, err := sessions(first).Create(t.Context(), idp.idToken(t, "forge", "n1"), "n1", digest)
	if err != nil {
		t.Fatal(err)
	}
	read, err := sessions(first).Token(t.Context(), session, digest)
	if err != nil {
		t.Fatal(err)
	}
	humans := map[string]string{"storage login": storageLogin(t, first), "CLI": cliLogin(t, first, idp), "forge session": read}
	for pod, srv := range pods {
		for name, tok := range humans {
			if _, err := caller(t, srv, tok); err != nil {
				t.Fatalf("%s pod, %s: %v", pod, name, err)
			}
		}
	}

	// A sign-in loads the newest directory, which also ends the use of an older
	// copy. The credentials therefore come first.
	refused := func(state string, srv *httptest.Server) {
		t.Helper()
		for name, tok := range humans {
			if got, err := caller(t, srv, tok); status(err) != http.StatusUnauthorized {
				t.Errorf("%s, %s: %+v, %v, want 401", state, name, got, err)
			}
		}
		if _, err := sessions(srv).Token(t.Context(), session, digest); status(err) != http.StatusUnauthorized {
			t.Errorf("%s, session exchange: %v, want 401", state, err)
		}
		for name, route := range signInRoutes {
			if got := route.run(t, srv, idp); got.status != http.StatusForbidden || returnsCredential(t, live, got) {
				t.Errorf("%s, new %s: status %d, want 403\n%s", state, name, got.status, got.body)
			}
		}
	}

	suspended := postAccount(t, first, admin, accountChange{"suspend", alice, ""})
	if a := suspended.account; suspended.status != http.StatusOK || !a.Suspended || a.AccountId != id || a.EventId == "" || a.NotBefore != nil {
		t.Fatalf("suspend: status %d\n%s", suspended.status, suspended.body)
	}
	bound := time.Now().Add(10 * time.Second)
	refused("suspended, first pod", first)

	// Any copy that a request can still use now was read after the suspension.
	time.Sleep(time.Until(bound))
	refused("suspended, second pod", second)

	lifted := postAccount(t, second, admin, accountChange{"reactivate", alice, suspended.account.EventId})
	if a := lifted.account; lifted.status != http.StatusOK || a.Suspended || a.AccountId != id || a.EventId == suspended.account.EventId || a.NotBefore == nil {
		t.Fatalf("reactivate: status %d\n%s", lifted.status, lifted.body)
	}
	refused("reactivated, second pod", second)
	refused("reactivated, first pod", first)

	// The cutoff is up to a second further ahead than a token may be issued.
	cutoff := *lifted.account.NotBefore
	time.Sleep(time.Until(cutoff.Add(-token.MaxSkew)))
	early, _ := accountToken(t, alice, cutoff.Add(-time.Millisecond))
	current, _ := accountToken(t, alice, cutoff)
	for pod, srv := range pods {
		if got, err := caller(t, srv, early); status(err) != http.StatusUnauthorized {
			t.Errorf("%s pod, token from before the cutoff: %+v, %v, want 401", pod, got, err)
		}
		got, err := caller(t, srv, current)
		if err != nil {
			t.Errorf("%s pod, token from the cutoff: %v", pod, err)
			continue
		}
		if got.Subject != alice || got.AccountId == nil || *got.AccountId != id {
			t.Errorf("%s pod, token from the cutoff: %+v, want %s with account %s", pod, got, alice, id)
		}
	}

	intents := stateIntents(t, live)
	if len(intents) != 2 {
		t.Fatalf("%d intents, want a suspension and a reactivation", len(intents))
	}
	for i, want := range []accountReply{suspended, lifted} {
		e := intents[i]
		if want.requestID == "" || e.GetId() != want.account.EventId || e.GetActor() != adminAccount || e.GetActorTokenId() != adminID ||
			e.GetRequestId() != want.requestID || e.GetAccountDirectoryIntent().GetAccountId() != id {
			t.Errorf("intent %v, want event %s of token %s in request %s", e, want.account.EventId, adminID, want.requestID)
		}
	}
}

// Every pod checks an administrator in the newest directory before a change, even
// while its copy for other requests still accepts that administrator.
func TestServeAccountsAdministrators(t *testing.T) {
	idp := newForgeIdP(t)
	b, live, _ := newServedDirectory(t, idp)
	bindAlice(t, b)
	r, err := accounts.NewResolver(served(t, b), accounts.ModeRestricted)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Preprovision(t.Context(), b.config.Issuer, "bob"); err != nil {
		t.Fatal(err)
	}
	quiet := slog.New(slog.DiscardHandler)
	first := b.accountPod(t, idp, live, accounts.ModeRestricted, quiet)
	second := b.accountPod(t, idp, live, accounts.ModeRestricted, quiet)
	alice, bob := authn.HumanSubject(idp.URL, "alice"), authn.HumanSubject(idp.URL, "bob")
	aliceToken, _ := accountToken(t, alice, time.Now(), "host:admin")
	bobToken, _ := accountToken(t, bob, time.Now(), "host:admin")

	if _, err := caller(t, second, aliceToken); err != nil {
		t.Fatal(err)
	}
	suspended := postAccount(t, first, bobToken, accountChange{"suspend", alice, ""})
	if suspended.status != http.StatusOK || !suspended.account.Suspended {
		t.Fatalf("suspend: status %d\n%s", suspended.status, suspended.body)
	}
	if got := postAccount(t, second, aliceToken, accountChange{"suspend", bob, ""}); got.status != http.StatusUnauthorized {
		t.Errorf("suspended administrator: status %d, want 401\n%s", got.status, got.body)
	}
	if _, err := caller(t, second, bobToken); err != nil {
		t.Errorf("the other administrator: %v", err)
	}
	if got := postAccount(t, second, bobToken, accountChange{"suspend", alice, ""}); got.status != http.StatusOK || got.account != suspended.account {
		t.Errorf("repeated suspension: status %d, want %+v\n%s", got.status, suspended.account, got.body)
	}

	event := suspended.account.EventId
	if got := postAccount(t, first, bobToken, accountChange{"reactivate", bob, event}); got.status != http.StatusForbidden {
		t.Errorf("own account: status %d, want 403\n%s", got.status, got.body)
	}
	if got := postAccount(t, second, bobToken, accountChange{"reactivate", alice, event}); got.status != http.StatusOK || got.account.Suspended {
		t.Fatalf("reactivate: status %d\n%s", got.status, got.body)
	}
	for name, srv := range map[string]*httptest.Server{"first": first, "second": second} {
		if got := postAccount(t, srv, aliceToken, accountChange{"suspend", bob, ""}); got.status != http.StatusUnauthorized {
			t.Errorf("%s pod, administrator's old token: status %d, want 401\n%s", name, got.status, got.body)
		}
	}

	// A late copy of the reactivation must not lift the next suspension.
	again := postAccount(t, first, bobToken, accountChange{"suspend", alice, ""})
	if again.status != http.StatusOK || again.account.EventId == event {
		t.Fatalf("second suspension: status %d\n%s", again.status, again.body)
	}
	if got := postAccount(t, second, bobToken, accountChange{"reactivate", alice, event}); got.status != http.StatusConflict || !got.account.Suspended || got.account.EventId != again.account.EventId {
		t.Errorf("late reactivation: status %d, want 409 with event %s\n%s", got.status, again.account.EventId, got.body)
	}
	if n := len(stateIntents(t, live)); n != 3 {
		t.Errorf("%d intents, want one for each of the 3 changes", n)
	}
}

// A request that can't be decided or recorded changes neither bucket.
func TestServeAccountsAdminFails(t *testing.T) {
	idp := newForgeIdP(t)
	alice := authn.HumanSubject(idp.URL, "alice")
	quiet := slog.New(slog.DiscardHandler)
	admin, _ := accountToken(t, adminAccount, time.Now(), "host:admin")
	other, _ := accountToken(t, adminAccount, time.Now(), "acme/*:admin")
	down := fake.Fail(errors.New("store down"))

	for name, tc := range map[string]struct {
		// setup replaces the one that turns accounts on.
		setup         func(*authSetup)
		live, archive []fake.Rule
		// unprotected takes the default retention from the archive.
		unprotected bool

		// tok and subject are admin and alice by default.
		tok, subject *string

		want int
		// intents is how many audit intents the request leaves.
		intents int
	}{
		"accounts off":   {setup: func(*authSetup) {}, want: http.StatusNotImplemented},
		"pin mismatch":   {setup: (*authSetup).closeAccounts, want: http.StatusInternalServerError},
		"directory down": {live: []fake.Rule{{Op: fake.OpGet, Key: accounts.Key, Times: 1, Fault: down}}, want: http.StatusInternalServerError},
		"archive down":   {archive: []fake.Rule{{Op: fake.OpGet, Fault: down}}, want: http.StatusInternalServerError},
		"no retention":   {unprotected: true, want: http.StatusInternalServerError},
		"audit log down": {live: []fake.Rule{{Op: fake.OpPut, Key: "audit/*", Fault: down}}, want: http.StatusInternalServerError},
		"unknown outcome": {
			live: []fake.Rule{{Op: fake.OpPut, Key: accounts.Key, Fault: fake.Fail(objectstore.ErrUnknownOutcome)}},
			want: http.StatusServiceUnavailable, intents: 1,
		},
		"anonymous":       {tok: new(""), want: http.StatusUnauthorized},
		"no host:admin":   {tok: &other, want: http.StatusForbidden},
		"unknown subject": {subject: new(authn.HumanSubject(idp.URL, "carol")), want: http.StatusNotFound},
	} {
		for _, change := range []string{"suspend", "reactivate"} {
			t.Run(name+"/"+change, func(t *testing.T) {
				b, live, archive := newServedDirectory(t, idp)
				bindAlice(t, b)
				event := ""
				if change == "reactivate" {
					got := postAccount(t, b.accountPod(t, idp, live, accounts.ModeRestricted, quiet), admin, accountChange{"suspend", alice, ""})
					if got.status != http.StatusOK {
						t.Fatalf("suspend: status %d\n%s", got.status, got.body)
					}
					event = got.account.EventId
				}
				before, intents, records := stored(t, live, accounts.Key), len(stateIntents(t, live)), countKeys(t, archive, "")
				for _, r := range tc.live {
					live.Add(r)
				}
				for _, r := range tc.archive {
					archive.Add(r)
				}
				if tc.unprotected {
					b.archive = fakeArchive{Store: archive, unprotected: errors.New("no default retention")}
				}

				var srv *httptest.Server
				if tc.setup != nil {
					srv = policyPod(t, idp, live, podOptions{log: quiet, setup: tc.setup})
				} else {
					srv = b.accountPod(t, idp, live, accounts.ModeRestricted, quiet)
				}
				tok, subject := admin, alice
				if tc.tok != nil {
					tok = *tc.tok
				}
				if tc.subject != nil {
					subject = *tc.subject
				}
				if got := postAccount(t, srv, tok, accountChange{change, subject, event}); got.status != tc.want {
					t.Errorf("status %d, want %d\n%s", got.status, tc.want, got.body)
				}
				if !bytes.Equal(stored(t, live, accounts.Key), before) || countKeys(t, archive, "") != records {
					t.Error("the request changed the directory or the archive")
				}
				if n := len(stateIntents(t, live)) - intents; n != tc.intents {
					t.Errorf("%d intents, want %d", n, tc.intents)
				}
			})
		}
	}
}
