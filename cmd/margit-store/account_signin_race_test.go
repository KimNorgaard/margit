package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/oidc"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// signInStep is a point of a sign-in at which pausedPolicy can stop it.
type signInStep string

const (
	beforeAdmit   signInStep = "before admission"
	afterAdmit    signInStep = "before the credential"
	beforeConfirm signInStep = "before confirmation"
	afterConfirm  signInStep = "after confirmation"
)

// pausedPolicy asks the real policy and stops the sign-in at one step. It closes
// reached there and goes on once resume closes. It serves one sign-in.
type pausedPolicy struct {
	oidc.AccountPolicy
	step            signInStep
	reached, resume chan struct{}
}

func (p *pausedPolicy) pause(ctx context.Context, at signInStep) {
	if at != p.step {
		return
	}
	close(p.reached)
	select {
	case <-p.resume:
	case <-ctx.Done():
	}
}

func (p *pausedPolicy) Admit(ctx context.Context, l oidc.Login) error {
	p.pause(ctx, beforeAdmit)
	err := p.AccountPolicy.Admit(ctx, l)
	p.pause(ctx, afterAdmit)
	return err
}

func (p *pausedPolicy) Confirm(ctx context.Context, l oidc.Login, issued time.Time) error {
	p.pause(ctx, beforeConfirm)
	err := p.AccountPolicy.Confirm(ctx, l, issued)
	p.pause(ctx, afterConfirm)
	return err
}

// sessionIDs returns the IDs of the session records in st.
func sessionIDs(t *testing.T, st *fake.Store) []string {
	t.Helper()
	var ids []string
	for o, err := range st.List(t.Context(), "sessions/", "") {
		if err != nil {
			t.Fatal(err)
		}
		if id, ok := strings.CutSuffix(strings.TrimPrefix(o.Key, "sessions/"), "/record"); ok {
			ids = append(ids, id)
		}
	}
	return ids
}

// Another pod suspends the account, and may reactivate it, while a sign-in is
// stopped at one of its steps. Only a sign-in that was already confirmed returns
// a credential, and no credential from before the change works afterwards.
func TestSignInDuringSuspension(t *testing.T) {
	idp := newForgeIdP(t)
	alice := authn.HumanSubject(idp.URL, "alice")
	quiet := slog.New(slog.DiscardHandler)
	admin, _ := accountToken(t, adminAccount, time.Now(), "host:admin")

	for _, step := range []signInStep{beforeAdmit, afterAdmit, beforeConfirm, afterConfirm} {
		// The pause alone must not refuse anyone, which "unchanged" checks.
		for _, change := range []string{"unchanged", "suspended", "reactivated"} {
			for routeName, route := range signInRoutes {
				t.Run(string(step)+"/"+change+"/"+routeName, func(t *testing.T) {
					b, live, _ := newServedDirectory(t, idp)
					bindAlice(t, b)
					p := &pausedPolicy{step: step, reached: make(chan struct{}), resume: make(chan struct{})}
					pod := policyPod(t, idp, live, podOptions{log: quiet, setup: func(f *authSetup) {
						if err := f.useAccounts(t.Context(), b, accounts.ModeAutomatic); err != nil {
							t.Fatal(err)
						}
						p.AccountPolicy, f.accounts = f.accounts, p
					}})
					other := b.accountPod(t, idp, live, accounts.ModeRestricted, quiet)

					// The pod now holds a copy from before the change, which the
					// confirmation must not use.
					old, _ := accountToken(t, alice, time.Now())
					if _, err := caller(t, pod, old); err != nil {
						t.Fatal(err)
					}

					replies := make(chan reply, 1)
					go func() {
						defer close(replies)

						// The route's helpers call t.Fatal, which only a test's own
						// goroutine may do. A subtest has one.
						t.Run("sign-in", func(t *testing.T) { replies <- route.run(t, pod, idp) })
					}()
					resume := sync.OnceFunc(func() { close(p.resume) })

					// The subtest must end before this test does, also after a failure.
					defer func() {
						resume()
						for range replies {
						}
					}()
					select {
					case <-p.reached:
					case got := <-replies:
						t.Fatalf("the sign-in ended before the step: status %d\n%s", got.status, got.body)
					}
					var event string
					if change != "unchanged" {
						got := postAccount(t, other, admin, accountChange{"suspend", alice, ""})
						if got.status != http.StatusOK || !got.account.Suspended {
							t.Fatalf("suspend: status %d\n%s", got.status, got.body)
						}
						event = got.account.EventId
					}
					if change == "reactivated" {
						got := postAccount(t, other, admin, accountChange{"reactivate", alice, event})
						if got.status != http.StatusOK || got.account.Suspended {
							t.Fatalf("reactivate: status %d\n%s", got.status, got.body)
						}
					}
					resume()
					got, ok := <-replies
					if !ok {
						t.Fatal("the sign-in ended without a reply")
					}

					returned := change == "unchanged" || step == afterConfirm
					want := http.StatusForbidden
					if returned {
						want = http.StatusOK
					}
					if got.status != want || returnsCredential(t, live, got) != returned {
						t.Fatalf("status %d, want %d\n%s", got.status, want, got.body)
					}

					// Only the confirmation checks suspension, so a refused sign-in has
					// created a credential too.
					if n := credentialEvents(t, live); n != 1 {
						t.Errorf("%d credentials created, want 1", n)
					}

					// The first pod may use its old copy for 10 seconds, so ask the
					// others. TestServeAccountsSuspension checks that bound.
					cold := b.accountPod(t, idp, live, accounts.ModeRestricted, quiet)
					use := 0
					if change != "unchanged" {
						use = http.StatusUnauthorized
					}
					for name, srv := range map[string]*httptest.Server{"other pod": other, "new pod": cold} {
						if returned && routeName != "forge session" {
							if _, err := caller(t, srv, returnedToken(t, got)); status(err) != use || (use == 0) != (err == nil) {
								t.Errorf("%s, token: %v, want status %d", name, err, use)
							}
						}

						// A refused sign-in leaves a session record behind, and the forge
						// knows its secret.
						ids := sessionIDs(t, live)
						if (len(ids) == 1) != (routeName == "forge session") {
							t.Errorf("%d session records", len(ids))
						}
						for _, id := range ids {
							_, err := client.NewSessions(srv.URL, forgeSecret(1), srv.Client()).Token(t.Context(), id, digestOf("browser secret"))
							if status(err) != use || (use == 0) != (err == nil) {
								t.Errorf("%s, session exchange: %v, want status %d", name, err, use)
							}
						}
					}
				})
			}
		}
	}
}

// returnedToken returns the access token in the reply of a storage login or a CLI
// exchange.
func returnedToken(t *testing.T, r reply) string {
	t.Helper()
	if m := shownToken.FindStringSubmatch(r.body); m != nil {
		return m[1]
	}
	var got struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal([]byte(r.body), &got); err != nil || got.AccessToken == "" {
		t.Fatalf("no token in the reply: %v\n%s", err, r.body)
	}
	return got.AccessToken
}

// A version 2 directory can't store two subjects of one account, so no sign-in can
// use a second one yet. TestSuspensionTwoSubjects in internal/accounts covers the
// decisions with a synthetic directory. Once a format allows two, this test fails,
// and TestSignInDuringSuspension must cover the second subject.
func TestAccountSecondSubjectRefused(t *testing.T) {
	b, _, _ := newServedDirectory(t, newForgeIdP(t))
	id := bindAlice(t, b)
	cur, err := served(t, b).Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		account string
		want    error
	}{
		"own account":     {ulid.New(time.Now()), nil},
		"alice's account": {id, accounts.ErrCorrupt},
	} {
		d := proto.CloneOf(cur.Directory())
		first := d.GetBindings()[0]
		d.EventId = ulid.New(time.Now())
		d.Bindings = append(d.Bindings, &margitv1.AccountBinding{Subject: first.GetSubject() + "-cli", AccountId: tc.account, EventId: d.GetEventId()})
		if _, err := accounts.EncodeV2(b.signer, b.config, d); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
}
