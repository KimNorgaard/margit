package storageapi_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/wal"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	suspendPath    = "/-/api/v1/accounts/suspend"
	reactivatePath = "/-/api/v1/accounts/reactivate"
	suspensionID   = "01JF000000000000000000000F"
	liftID         = "01JF000000000000000000000G"
)

var (
	suspendedAlice = accounts.AccountStatus{AccountID: aliceID, Suspended: true, EventID: suspensionID}

	// liftedAlice has a cutoff in another time zone than UTC.
	liftedAlice = accounts.AccountStatus{
		AccountID: aliceID, EventID: liftID,
		NotBefore: time.Date(2026, 12, 23, 13, 1, 0, 0, time.FixedZone("CET", 3600)),
	}

	hostAdmins = tokens{
		"human":  {Subject: bob, TokenID: "01JF0000000000000000000007", Scopes: []string{"host:admin"}},
		"admin":  principals["admin"],
		"writer": writers["writer"],
	}
)

// administrator answers every call with status and err, and records what it was
// asked to do. Tests set a status beside each error, so a handler that sends it
// is caught.
type administrator struct {
	status accounts.AccountStatus
	err    error
	calls  []string
	actor  wal.Actor
}

func (a *administrator) Suspend(_ context.Context, actor wal.Actor, subject string) (accounts.AccountStatus, error) {
	a.actor, a.calls = actor, append(a.calls, "suspend "+subject)
	return a.status, a.err
}

func (a *administrator) Reactivate(_ context.Context, actor wal.Actor, subject, suspension string) (accounts.AccountStatus, error) {
	a.actor, a.calls = actor, append(a.calls, "reactivate "+subject+" "+suspension)
	return a.status, a.err
}

func newAdminEnv(t *testing.T, a *administrator) *env {
	t.Helper()
	return newEnvWith(t, builtin.New(), func(c *storageapi.Config) { c.Authn, c.AccountAdmin = hostAdmins, a })
}

func suspendBody(subject string) string { return accountBody(map[string]string{"subject": subject}) }

func reactivateBody(subject, suspension string) string {
	return accountBody(map[string]string{"subject": subject, "suspension_event_id": suspension})
}

func accountBody(fields map[string]string) string {
	b, err := json.Marshal(fields)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// accountRequests holds a valid body for each route.
var accountRequests = map[string]string{
	suspendPath:    suspendBody(alice),
	reactivatePath: reactivateBody(alice, suspensionID),
}

func TestAccountAdmin(t *testing.T) {
	// Every byte of a subject counts.
	odd := authn.HumanSubject("https://idp.example.com", " Ålice:\n1 ")
	for name, tc := range map[string]struct {
		path, token, body string
		status            accounts.AccountStatus
		call              string
		want              map[string]any
	}{
		"suspend": {
			suspendPath, "human", suspendBody(alice), suspendedAlice, "suspend " + alice,
			map[string]any{"account_id": aliceID, "suspended": true, "not_before": nil, "event_id": suspensionID},
		},
		"suspend exact subject": {
			suspendPath, "admin", suspendBody(odd), suspendedAlice, "suspend " + odd,
			map[string]any{"account_id": aliceID, "suspended": true, "not_before": nil, "event_id": suspensionID},
		},
		"reactivate": {
			reactivatePath, "human", reactivateBody(alice, suspensionID), liftedAlice, "reactivate " + alice + " " + suspensionID,
			map[string]any{"account_id": aliceID, "suspended": false, "not_before": "2026-12-23T12:01:00Z", "event_id": liftID},
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := &administrator{status: tc.status}
			r := newAdminEnv(t, a).do("POST", tc.path, tc.token, tc.body)
			var got map[string]any
			r.decode(t, http.StatusOK, &got)
			if !maps.Equal(got, tc.want) {
				t.Errorf("body %s, want %v", r.body, tc.want)
			}
			if !slices.Equal(a.calls, []string{tc.call}) {
				t.Errorf("calls %q, want %q", a.calls, tc.call)
			}
			p := hostAdmins[tc.token]
			if want := (wal.Actor{Subject: p.Subject, TokenID: p.TokenID, RequestID: r.header.Get("X-Request-Id")}); a.actor != want || want.RequestID == "" {
				t.Errorf("actor %+v, want %+v with a request ID", a.actor, want)
			}
		})
	}
}

// The caller is settled before the body is read.
func TestAccountAdminRefused(t *testing.T) {
	a := &administrator{status: suspendedAlice}
	e := newAdminEnv(t, a)
	for path, body := range accountRequests {
		for token, want := range map[string]int{"": http.StatusUnauthorized, "unknown": http.StatusUnauthorized, "writer": http.StatusForbidden} {
			for _, b := range []string{body, "{"} {
				checkRefusal(t, token+" on "+path, e.do("POST", path, token, b), want)
			}
		}
	}

	// No authorizer can let an anonymous caller in, because the audit event has
	// to name somebody.
	open := newEnvWith(t, authz.Func(func(context.Context, authn.Principal, string, authz.Action, authz.Resource) (bool, error) {
		return true, nil
	}), func(c *storageapi.Config) { c.Authn, c.AccountAdmin = hostAdmins, a })
	for path, body := range accountRequests {
		checkRefusal(t, "anonymous on "+path, open.do("POST", path, "", body), http.StatusUnauthorized)
	}
	if len(a.calls) != 0 {
		t.Errorf("calls %q for refused callers", a.calls)
	}
}

func TestAccountAdminBody(t *testing.T) {
	a := &administrator{status: suspendedAlice}
	e := newAdminEnv(t, a)
	subjects := map[string]string{
		"empty":           "",
		"bare sub":        "alice",
		"legacy":          "oidc:alice",
		"no sub":          authn.HumanSubject("https://idp.example.com", ""),
		"leading space":   " " + alice,
		"service account": "serviceaccount:ci",
		"account ID":      aliceID,
	}
	for name, subject := range subjects {
		checkRefusal(t, "suspend: "+name, e.do("POST", suspendPath, "human", suspendBody(subject)), http.StatusUnprocessableEntity)
		checkRefusal(t, "reactivate: "+name, e.do("POST", reactivatePath, "human", reactivateBody(subject, suspensionID)), http.StatusUnprocessableEntity)
	}
	for name, event := range map[string]string{"empty": "", "lowercase": strings.ToLower(suspensionID), "no ULID": "latest"} {
		checkRefusal(t, "suspension: "+name, e.do("POST", reactivatePath, "human", reactivateBody(alice, event)), http.StatusUnprocessableEntity)
	}
	for _, tc := range []struct {
		path, body string
		want       int
	}{
		{suspendPath, `{}`, http.StatusUnprocessableEntity},
		{suspendPath, `{"subject":null}`, http.StatusUnprocessableEntity},
		{suspendPath, `{"account_id":"` + aliceID + `"}`, http.StatusBadRequest},
		{suspendPath, reactivateBody(alice, suspensionID), http.StatusBadRequest},
		{reactivatePath, suspendBody(alice), http.StatusUnprocessableEntity},
		{reactivatePath, `{"subject":"` + alice + `","suspension_event_id":null}`, http.StatusUnprocessableEntity},
		{reactivatePath, `{"subject":"` + alice + `","event_id":"` + suspensionID + `"}`, http.StatusBadRequest},
	} {
		if r := e.do("POST", tc.path, "human", tc.body); r.status != tc.want {
			t.Errorf("%s %s: status %d, want %d: %s", tc.path, tc.body, r.status, tc.want, r.body)
		}
	}
	if len(a.calls) != 0 {
		t.Errorf("calls %q for refused bodies", a.calls)
	}
}

func TestAccountAdminErrors(t *testing.T) {
	boom := errors.New("boom")
	for name, tc := range map[string]struct {
		err  error
		want int
	}{
		"unknown outcome":                 {fmt.Errorf("%w: %w", accounts.ErrUnknownOutcome, boom), http.StatusServiceUnavailable},
		"unknown outcome, then refused":   {fmt.Errorf("%w: %w, then %w", accounts.ErrUnknownOutcome, boom, accounts.ErrActorRefused), http.StatusServiceUnavailable},
		"unknown outcome, then a timeout": {fmt.Errorf("%w: %w, then %w", accounts.ErrUnknownOutcome, boom, context.DeadlineExceeded), http.StatusServiceUnavailable},
		"unknown outcome and conflict":    {fmt.Errorf("%w: %w", accounts.ErrUnknownOutcome, accounts.ErrState), http.StatusServiceUnavailable},
		"unknown outcome, never sent":     {fmt.Errorf("%w: %w, then %w", accounts.ErrUnknownOutcome, accounts.ErrArchiveUnavailable, boom), http.StatusServiceUnavailable},
		"administrator refused":           {fmt.Errorf("%w: boom", accounts.ErrActorRefused), http.StatusUnauthorized},
		"own account":                     {accounts.ErrSelfReactivation, http.StatusForbidden},
		"no account":                      {accounts.ErrUnbound, http.StatusNotFound},

		// These changed nothing, and none is the fault of the client.
		"archive unavailable": {fmt.Errorf("%w: %w", accounts.ErrArchive, accounts.ErrArchiveUnavailable), http.StatusInternalServerError},
		"timeout":             {context.DeadlineExceeded, http.StatusInternalServerError},
		"version 1":           {accounts.ErrSchemaVersion, http.StatusInternalServerError},
		"configuration":       {fmt.Errorf("%w: boom", accounts.ErrMismatch), http.StatusInternalServerError},
		"intent":              {fmt.Errorf("%w: boom", accounts.ErrIntent), http.StatusInternalServerError},
		"other":               {boom, http.StatusInternalServerError},
	} {
		t.Run(name, func(t *testing.T) {
			a := &administrator{status: suspendedAlice, err: tc.err}
			e := newAdminEnv(t, a)
			for path, body := range accountRequests {
				r := e.do("POST", path, "human", body)
				checkRefusal(t, path, r, tc.want)
				if strings.Contains(string(r.body), "boom") {
					t.Errorf("%s: body %s shows the cause", path, r.body)
				}
				if tc.want == http.StatusServiceUnavailable && !strings.Contains(string(r.body), "could not establish the outcome") {
					t.Errorf("%s: body %s, want an outcome that is not established", path, r.body)
				}
				if auth := r.header.Get("WWW-Authenticate"); (auth != "") != (tc.want == http.StatusUnauthorized) {
					t.Errorf("%s: WWW-Authenticate %q with status %d", path, auth, r.status)
				}
			}

			// The handler leaves every retry to the administrator.
			if len(a.calls) != len(accountRequests) {
				t.Errorf("%d calls, want one for each request", len(a.calls))
			}
		})
	}
}

func TestAccountAdminConflict(t *testing.T) {
	never := accounts.AccountStatus{AccountID: aliceID}
	for name, status := range map[string]accounts.AccountStatus{"suspended": suspendedAlice, "active": liftedAlice, "never suspended": never} {
		t.Run(name, func(t *testing.T) {
			a := &administrator{status: status, err: fmt.Errorf("%w: boom", accounts.ErrState)}
			e := newAdminEnv(t, a)
			for path, body := range accountRequests {
				r := e.do("POST", path, "human", body)
				var got storageapiv1.AccountConflict
				r.decode(t, http.StatusConflict, &got)
				if strings.Contains(got.Message, "boom") || got.RequestId == "" || got.RequestId != r.header.Get("X-Request-Id") {
					t.Errorf("%s: body %s, want the request ID and no cause", path, r.body)
				}

				// The change may have committed before another one.
				if !strings.Contains(got.Message, "doesn't apply or was superseded") {
					t.Errorf("%s: message %q leaves out a superseded change", path, got.Message)
				}
				acc := got.Account
				if acc.AccountId != status.AccountID || acc.Suspended != status.Suspended || acc.EventId != status.EventID {
					t.Errorf("%s: body %s, want %+v", path, r.body, status)
				}
				if status.NotBefore.IsZero() != (acc.NotBefore == nil) || acc.NotBefore != nil && !acc.NotBefore.Equal(status.NotBefore) {
					t.Errorf("%s: not_before %v, want %v", path, acc.NotBefore, status.NotBefore)
				}
			}
		})
	}

	// A conflict without a confirmed state is a failure of the server.
	e := newAdminEnv(t, &administrator{err: accounts.ErrState})
	for path, body := range accountRequests {
		checkRefusal(t, "no state on "+path, e.do("POST", path, "human", body), http.StatusInternalServerError)
	}
}

// The reactivation lands without a reply, and another administrator suspends the
// account again before the retry.
func TestAccountAdminRetryAfterNewerSuspension(t *testing.T) {
	newer := liftedAlice
	newer.Suspended, newer.EventID = true, "01JF000000000000000000000H"
	a := &administrator{err: accounts.ErrUnknownOutcome}
	e := newAdminEnv(t, a)
	body := reactivateBody(alice, suspensionID)
	checkRefusal(t, "lost reply", e.do("POST", reactivatePath, "human", body), http.StatusServiceUnavailable)

	a.status, a.err = newer, accounts.ErrState
	var got storageapiv1.AccountConflict
	e.do("POST", reactivatePath, "human", body).decode(t, http.StatusConflict, &got)
	if !got.Account.Suspended || got.Account.EventId != newer.EventID {
		t.Errorf("retry: account %+v, want the newer suspension %s", got.Account, newer.EventID)
	}
}

// blockingAdministrator holds every change until release closes.
type blockingAdministrator struct{ entered, release chan struct{} }

func (a *blockingAdministrator) Suspend(context.Context, wal.Actor, string) (accounts.AccountStatus, error) {
	a.entered <- struct{}{}
	<-a.release
	return suspendedAlice, nil
}

func (a *blockingAdministrator) Reactivate(context.Context, wal.Actor, string, string) (accounts.AccountStatus, error) {
	a.entered <- struct{}{}
	<-a.release
	return liftedAlice, nil
}

// Both routes share one bound, and a refused request never reaches the
// administrator.
func TestAccountAdminOverload(t *testing.T) {
	for path, body := range accountRequests {
		t.Run(path, func(t *testing.T) {
			defer storageapi.SetReadWait(100 * time.Millisecond)()
			a := &blockingAdministrator{make(chan struct{}, storageapi.MaxAccountChanges+len(accountRequests)), make(chan struct{})}
			var log lockedBuffer
			e := newEnvWith(t, builtin.New(), func(c *storageapi.Config) {
				c.Authn, c.AccountAdmin, c.Accounts = hostAdmins, a, &directory{}
				c.Log = slog.New(slog.NewTextHandler(&log, nil))
			})
			release := sync.OnceFunc(func() { close(a.release) })
			defer release()

			var wg sync.WaitGroup
			for range storageapi.MaxAccountChanges {
				wg.Go(func() {
					if r := e.do("POST", path, "human", body); r.status != http.StatusOK {
						t.Errorf("change with a slot: status %d", r.status)
					}
				})
			}
			for range storageapi.MaxAccountChanges {
				select {
				case <-a.entered:
				case <-time.After(10 * time.Second):
					t.Fatal("the changes didn't start")
				}
			}

			for path, body := range accountRequests {
				r := e.do("POST", path, "human", body)
				checkRefusal(t, "no slot on "+path, r, http.StatusTooManyRequests)
				if ra := r.header.Get("Retry-After"); ra != "10" || !r.close {
					t.Errorf("%s: Retry-After %q, close %v, want 10 on a closed connection", path, ra, r.close)
				}
				if got, want := log.String(), `route="POST `+path+`"`; !strings.Contains(got, want) {
					t.Errorf("%s: log %q, want %s", path, got, want)
				}
			}
			if n := len(a.entered); n != 0 {
				t.Errorf("%d changes ran without a slot", n)
			}

			// Caller lookups have slots of their own.
			if r := e.do("GET", callerPath, "human", ""); r.status != http.StatusOK {
				t.Errorf("caller while every change slot is held: status %d", r.status)
			}

			release()
			wg.Wait()
			if r := e.do("POST", path, "human", body); r.status != http.StatusOK {
				t.Errorf("change after the slots came free: status %d", r.status)
			}
		})
	}
}

// Caller lookups that hold all their slots don't keep an administrator from
// suspending someone.
func TestAccountAdminDuringLookups(t *testing.T) {
	defer storageapi.SetReadWait(100 * time.Millisecond)()
	d := &blockingDirectory{make(chan struct{}, storageapi.MaxLookups), make(chan struct{})}
	e := newEnvWith(t, builtin.New(), func(c *storageapi.Config) {
		c.Authn, c.Accounts, c.AccountAdmin = hostAdmins, d, &administrator{status: suspendedAlice}
	})
	var wg sync.WaitGroup
	defer wg.Wait()
	defer close(d.release)
	for range storageapi.MaxLookups {
		wg.Go(func() { e.do("GET", callerPath, "human", "") })
	}
	for range storageapi.MaxLookups {
		select {
		case <-d.entered:
		case <-time.After(10 * time.Second):
			t.Fatal("the lookups didn't start")
		}
	}
	for path, body := range accountRequests {
		if r := e.do("POST", path, "human", body); r.status != http.StatusOK {
			t.Errorf("%s while every lookup slot is held: status %d", path, r.status)
		}
	}
}

func TestAccountAdminNotConfigured(t *testing.T) {
	e := newEnvWith(t, builtin.New(), func(c *storageapi.Config) { c.Authn = hostAdmins })
	for path, body := range accountRequests {
		checkRefusal(t, path, e.do("POST", path, "human", body), http.StatusNotImplemented)
		checkRefusal(t, "writer on "+path, e.do("POST", path, "writer", body), http.StatusForbidden)
	}
}

// An operator finds the cause of an unknown outcome, and who was refused, in the
// log.
func TestAccountAdminLog(t *testing.T) {
	var log lockedBuffer
	a := &administrator{err: fmt.Errorf("%w: boom", accounts.ErrUnknownOutcome)}
	e := newEnvWith(t, builtin.New(), func(c *storageapi.Config) {
		c.Authn, c.AccountAdmin, c.Log = hostAdmins, a, slog.New(slog.NewTextHandler(&log, nil))
	})
	e.do("POST", suspendPath, "human", suspendBody(alice))
	if got := log.String(); !strings.Contains(got, "outcome unknown") || !strings.Contains(got, "boom") {
		t.Errorf("unknown outcome: log %q", got)
	}
	if got, want := log.String(), `route="POST `+suspendPath+`"`; !strings.Contains(got, want) {
		t.Errorf("unknown outcome: log %q, want %s", got, want)
	}
	a.err = accounts.ErrActorRefused
	e.do("POST", suspendPath, "human", suspendBody(alice))
	if got := log.String(); !strings.Contains(got, "credentials refused") || !strings.Contains(got, hostAdmins["human"].TokenID) {
		t.Errorf("refused administrator: log %q", got)
	}
}
