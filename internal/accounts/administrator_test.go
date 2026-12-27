package accounts_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
)

const robot = "serviceaccount:admin"

func principalOf(sub string) string { return authn.HumanSubject(issuer, sub) }

// requestBy returns the actor of a new request, with a token issued now.
func requestBy(subject string) wal.Actor {
	return wal.Actor{Subject: subject, TokenID: ulid.New(now()), RequestID: ulid.New(now())}
}

// adminBuckets returns the buckets of stateBuckets with one more account, zoe,
// that was never suspended. alice and alina are suspended by events 50 and 61,
// and bob is active since event 51.
func adminBuckets(t *testing.T) *bucketsV2 {
	t.Helper()
	b, _ := stateBuckets(t)
	getOrBind(t, b.pod(t), "zoe")
	return b
}

func (b *bucketsV2) admin(t *testing.T) *accounts.Administrator {
	t.Helper()
	return accounts.NewAdministrator(b.pod(t))
}

// status returns the state of sub that a pod with nothing cached finds.
func (b *bucketsV2) status(t *testing.T, sub string) accounts.AccountStatus {
	t.Helper()
	d := load(t, b.pod(t))
	for _, bound := range d.GetBindings() {
		if bound.GetSubject() != sub {
			continue
		}
		s := accounts.FindState(d.GetStates(), bound.GetAccountId())
		out := accounts.AccountStatus{AccountID: bound.GetAccountId(), Suspended: s.GetSuspended(), EventID: s.GetEventId()}
		if nb := s.GetNotBefore(); nb != nil {
			out.NotBefore = nb.AsTime()
		}
		return out
	}
	t.Fatalf("%s has no account", sub)
	return accounts.AccountStatus{}
}

// must returns the status of a call that has to succeed.
func must(t *testing.T) func(accounts.AccountStatus, error) accounts.AccountStatus {
	t.Helper()
	return func(s accounts.AccountStatus, err error) accounts.AccountStatus {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
}

// wantNoStatus fails t unless a call returned want and no status.
func wantNoStatus(t *testing.T, name string, got accounts.AccountStatus, err, want error) {
	t.Helper()
	if got != (accounts.AccountStatus{}) || !errors.Is(err, want) {
		t.Errorf("%s: got %+v, %v, want no status and %v", name, got, err, want)
	}
}

// wantConflict fails t unless a call returned ErrState and the status want.
func wantConflict(t *testing.T, name string, got accounts.AccountStatus, err error, want accounts.AccountStatus) {
	t.Helper()
	if got != want || !errors.Is(err, accounts.ErrState) || errors.Is(err, accounts.ErrUnknownOutcome) {
		t.Errorf("%s: got %+v, %v, want %+v and only ErrState", name, got, err, want)
	}
}

func TestActorAccount(t *testing.T) {
	b := adminBuckets(t)
	r := b.pod(t)
	check := b.unchanged(t)
	old := requestBy(principalOf("bob"))
	old.TokenID = ulid.New(b.status(t, "bob").NotBefore.Add(-time.Second))
	noToken := requestBy(principalOf("bob"))
	noToken.TokenID = ""
	for name, tt := range map[string]struct {
		actor wal.Actor
		want  error
	}{
		"active":                 {requestBy(principalOf("bob")), nil},
		"never suspended":        {requestBy(principalOf("zoe")), nil},
		"suspended":              {requestBy(principalOf("alina")), accounts.ErrActorRefused},
		"from before the cutoff": {old, accounts.ErrActorRefused},
		"unbound":                {requestBy(principalOf("nobody")), accounts.ErrUnbound},
		"service account":        {requestBy(robot), accounts.ErrUnbound},
		"other issuer":           {requestBy(authn.HumanSubject("https://other.example", "bob")), accounts.ErrActorRefused},
		"anonymous":              {requestBy(""), accounts.ErrActorRefused},
		"no token ID":            {noToken, accounts.ErrIntent},
	} {
		got, err := r.ActorAccount(t.Context(), tt.actor)
		if tt.want != nil {
			checkRefused(t, name, got, err, tt.want)
			continue
		}
		_, sub, _ := strings.Cut(tt.actor.Subject, ":")
		if want := b.status(t, sub).AccountID; err != nil || got != want {
			t.Errorf("%s: got %q, %v, want %q", name, got, err, want)
		}
	}
	check("ActorAccount")

	// A pod that knew bob as active sees his suspension at once.
	must(t)(b.admin(t).Suspend(t.Context(), requestBy(robot), principalOf("bob")))
	got, err := r.ActorAccount(t.Context(), requestBy(principalOf("bob")))
	checkRefused(t, "suspended since", got, err, accounts.ErrActorRefused)
}

func TestAdministrator(t *testing.T) {
	b := adminBuckets(t)
	zoe := principalOf("zoe")
	account := b.status(t, "zoe").AccountID
	bob := requestBy(principalOf("bob"))

	first := must(t)(b.admin(t).Suspend(t.Context(), bob, zoe))
	if want := (accounts.AccountStatus{AccountID: account, Suspended: true, EventID: first.EventID}); first != want || first.EventID == "" {
		t.Errorf("suspend: got %+v, want %+v with an event", first, want)
	}
	if got := b.status(t, "zoe"); got != first {
		t.Errorf("suspend: the directory has %+v, want %+v", got, first)
	}
	_, e, err := audit.Read(t.Context(), b.live, b.opts.Verifier, audit.Prefix+first.EventID)
	if err != nil {
		t.Fatal(err)
	}
	if got := (wal.Actor{Subject: e.GetActor(), TokenID: e.GetActorTokenId(), RequestID: e.GetRequestId()}); got != bob {
		t.Errorf("signed intent names %+v, want %+v", got, bob)
	}
	if in := e.GetAccountDirectoryIntent(); in.GetMutation() != suspend || in.GetAccountId() != account {
		t.Errorf("signed intent is %v", in)
	}

	check := b.unchanged(t)
	if got := must(t)(b.admin(t).Suspend(t.Context(), requestBy(robot), zoe)); got != first {
		t.Errorf("second suspend: got %+v, want %+v", got, first)
	}
	check("second suspend")

	lifted := must(t)(b.admin(t).Reactivate(t.Context(), requestBy(robot), zoe, first.EventID))
	want := accounts.AccountStatus{AccountID: account, NotBefore: now().Add(time.Minute).UTC(), EventID: lifted.EventID}
	if lifted != want || lifted.EventID == first.EventID {
		t.Errorf("reactivate: got %+v, want %+v with a new event", lifted, want)
	}

	// The reply was lost, and the administrator sends the request again.
	check = b.unchanged(t)
	got, err := b.admin(t).Reactivate(t.Context(), bob, zoe, first.EventID)
	wantConflict(t, "second reactivate", got, err, lifted)
	check("second reactivate")

	// The old request arrives once more, after another suspension.
	again := must(t)(b.admin(t).Suspend(t.Context(), requestBy(robot), zoe))
	if !again.Suspended || again.EventID == first.EventID || !again.NotBefore.Equal(lifted.NotBefore) {
		t.Errorf("suspend again: got %+v after %+v", again, lifted)
	}
	check = b.unchanged(t)
	got, err = b.admin(t).Reactivate(t.Context(), bob, zoe, first.EventID)
	wantConflict(t, "delayed reactivate", got, err, again)
	check("delayed reactivate")
}

func TestAdministratorActor(t *testing.T) {
	b := adminBuckets(t)
	admin := b.admin(t)
	old := requestBy(principalOf("bob"))
	old.TokenID = id(40) // Issued at the Unix epoch, before the cutoff of bob.
	suspended := b.status(t, "alina")
	check := b.unchanged(t)

	for name, actor := range map[string]wal.Actor{
		"service account": requestBy(robot),
		"bound human":     requestBy(principalOf("bob")),
		"unbound human":   requestBy(principalOf("nobody")),
	} {
		if got, err := admin.Suspend(t.Context(), actor, principalOf("alina")); err != nil || got != suspended {
			t.Errorf("%s: got %+v, %v, want %+v", name, got, err, suspended)
		}
	}
	for name, actor := range map[string]wal.Actor{
		"suspended":              requestBy(principalOf("alice")),
		"token before cutoff":    old,
		"other issuer":           requestBy(authn.HumanSubject("https://other.example", "bob")),
		"other issuer, unbound":  requestBy(authn.HumanSubject("https://other.example", "nobody")),
		"no sub":                 requestBy(principalOf("")),
		"legacy subject":         requestBy("oidc:bob"),
		"bare sub":               requestBy("bob"),
		"anonymous":              requestBy(""),
		"service without a name": requestBy("serviceaccount:"),
		"bad service name":       requestBy("serviceaccount:Not A Name"),
	} {
		// A refused actor doesn't learn whether the subject is suspended or bound.
		for _, sub := range []string{"alina", "zoe", "nobody"} {
			got, err := admin.Suspend(t.Context(), actor, principalOf(sub))
			wantNoStatus(t, name+" suspends "+sub, got, err, accounts.ErrActorRefused)
			got, err = admin.Reactivate(t.Context(), actor, principalOf(sub), suspended.EventID)
			wantNoStatus(t, name+" reactivates "+sub, got, err, accounts.ErrActorRefused)
		}
	}
	check("actors")

	// Neither kind of actor without an account is limited to repeated requests.
	must(t)(admin.Reactivate(t.Context(), requestBy(principalOf("nobody")), principalOf("alina"), suspended.EventID))
	must(t)(admin.Suspend(t.Context(), requestBy(robot), principalOf("alina")))
}

func TestAdministratorRejects(t *testing.T) {
	b := adminBuckets(t)
	admin, bob := b.admin(t), requestBy(principalOf("bob"))
	noToken, noRequest := bob, bob
	noToken.TokenID, noRequest.RequestID = "", ""
	check := b.unchanged(t)
	for name, tt := range map[string]struct {
		actor   wal.Actor
		subject string
		want    error
	}{
		"unbound":         {bob, principalOf("nobody"), accounts.ErrUnbound},
		"other case":      {bob, principalOf("Zoe"), accounts.ErrUnbound},
		"other issuer":    {bob, authn.HumanSubject("https://other.example", "zoe"), accounts.ErrUnbound},
		"bare sub":        {bob, "zoe", accounts.ErrMismatch},
		"service account": {bob, robot, accounts.ErrMismatch},
		"no token ID":     {noToken, principalOf("zoe"), accounts.ErrIntent},
		"no request ID":   {noRequest, principalOf("zoe"), accounts.ErrIntent},
	} {
		got, err := admin.Suspend(t.Context(), tt.actor, tt.subject)
		wantNoStatus(t, name+": Suspend", got, err, tt.want)
		got, err = admin.Reactivate(t.Context(), tt.actor, tt.subject, id(50))
		wantNoStatus(t, name+": Reactivate", got, err, tt.want)
	}
	got, err := admin.Reactivate(t.Context(), bob, principalOf("alice"), "")
	wantNoStatus(t, "no suspension", got, err, accounts.ErrIntent)
	got, err = admin.Reactivate(t.Context(), bob, principalOf("bob"), id(51))
	wantNoStatus(t, "self-reactivation", got, err, accounts.ErrSelfReactivation)
	check("rejected")

	v1 := newBucket(t)
	r, _ := v1.initialized(t)
	getOrBind(t, r, "zoe")
	got, err = accounts.NewAdministrator(r).Suspend(t.Context(), requestBy(robot), principalOf("zoe"))
	wantNoStatus(t, "version 1", got, err, accounts.ErrSchemaVersion)
}

// Another pod commits between the read and the write.
func TestAdministratorLoses(t *testing.T) {
	bob, zoe, alina := principalOf("bob"), principalOf("zoe"), principalOf("alina")

	// setup returns an administrator whose first write rival overtakes.
	setup := func(t *testing.T, rival func(t *testing.T, r *accounts.Repository, other *accounts.Administrator)) (*bucketsV2, *accounts.Administrator) {
		t.Helper()
		b := adminBuckets(t)
		r := b.pod(t)
		var once sync.Once
		b.opts.Store = &interrupted{Store: b.live, before: func() {
			once.Do(func() { rival(t, r, accounts.NewAdministrator(r)) })
		}}
		return b, b.admin(t)
	}

	t.Run("actor suspended", func(t *testing.T) {
		b, admin := setup(t, func(t *testing.T, _ *accounts.Repository, other *accounts.Administrator) {
			t.Helper()
			must(t)(other.Suspend(t.Context(), requestBy(robot), bob))
		})
		got, err := admin.Suspend(t.Context(), requestBy(bob), zoe)
		wantNoStatus(t, "Suspend", got, err, accounts.ErrActorRefused)
		if errors.Is(err, accounts.ErrUnknownOutcome) {
			t.Errorf("got %v, want a known outcome", err)
		}
		if b.status(t, "zoe").Suspended {
			t.Error("a suspended administrator suspended zoe")
		}
	})

	t.Run("actor suspended and reactivated", func(t *testing.T) {
		b, admin := setup(t, func(t *testing.T, _ *accounts.Repository, other *accounts.Administrator) {
			t.Helper()
			s := must(t)(other.Suspend(t.Context(), requestBy(robot), bob))
			must(t)(other.Reactivate(t.Context(), requestBy(robot), bob, s.EventID))
		})
		got, err := admin.Reactivate(t.Context(), requestBy(bob), alina, id(61))
		wantNoStatus(t, "Reactivate", got, err, accounts.ErrActorRefused)
		if !b.status(t, "alina").Suspended {
			t.Error("a credential from before the cutoff reactivated alina")
		}
	})

	t.Run("other change", func(t *testing.T) {
		b, admin := setup(t, func(t *testing.T, r *accounts.Repository, _ *accounts.Administrator) {
			t.Helper()
			getOrBind(t, r, "yan")
		})
		got := must(t)(admin.Suspend(t.Context(), requestBy(bob), zoe))
		if want := b.status(t, "zoe"); got != want || !got.Suspended {
			t.Errorf("got %+v, want %+v", got, want)
		}
	})

	t.Run("same suspension", func(t *testing.T) {
		var won accounts.AccountStatus
		b, admin := setup(t, func(t *testing.T, _ *accounts.Repository, other *accounts.Administrator) {
			t.Helper()
			won = must(t)(other.Suspend(t.Context(), requestBy(robot), zoe))
		})
		if got := must(t)(admin.Suspend(t.Context(), requestBy(bob), zoe)); got != won || b.status(t, "zoe") != won {
			t.Errorf("got %+v, want the winner's %+v", got, won)
		}
	})

	for name, suspendAgain := range map[string]bool{"same reactivation": false, "newer suspension": true} {
		t.Run(name, func(t *testing.T) {
			var won accounts.AccountStatus
			b, admin := setup(t, func(t *testing.T, _ *accounts.Repository, other *accounts.Administrator) {
				t.Helper()
				won = must(t)(other.Reactivate(t.Context(), requestBy(robot), alina, id(61)))
				if suspendAgain {
					won = must(t)(other.Suspend(t.Context(), requestBy(robot), alina))
				}
			})
			got, err := admin.Reactivate(t.Context(), requestBy(bob), alina, id(61))
			wantConflict(t, "Reactivate", got, err, won)
			if b.status(t, "alina") != won {
				t.Errorf("the directory has %+v, want %+v", b.status(t, "alina"), won)
			}
		})
	}
}

// The process confirmed the winner's reactivation. Then the audit log gets another
// signed intent with the same event ID, which names the loser's request. If a later
// generation is live, the recovery record of the reactivation gets it too. The
// loser must not take the reactivation for its own.
func TestAdministratorContradictingIntent(t *testing.T) {
	alina := principalOf("alina")
	for name, superseded := range map[string]bool{"latest generation": false, "earlier generation": true} {
		t.Run(name, func(t *testing.T) {
			b := adminBuckets(t)
			st := &interrupted{Store: b.live}
			b.opts.Store = st
			r := b.pod(t)
			admin, loser := accounts.NewAdministrator(r), requestBy(principalOf("bob"))

			var won accounts.AccountStatus
			st.before = func() {
				st.before = nil
				won = must(t)(admin.Reactivate(t.Context(), requestBy(robot), alina, id(61)))
				key := audit.Prefix + won.EventID
				_, e, err := audit.Read(t.Context(), b.live, b.opts.Verifier, key)
				if err != nil {
					t.Fatal(err)
				}
				e.Actor, e.ActorTokenId, e.RequestId = loser.Subject, loser.TokenID, loser.RequestID
				forged := signEvent(t, signingtest.Signer(), e)
				if superseded {
					// The envelope of the reactivation stays the same.
					g := accounts.Generation{Directory: load(t, r), Envelope: read(t, b.live, accounts.Key), Intent: forged}
					record, err := accounts.EncodeRecordV2(g)
					if err != nil {
						t.Fatal(err)
					}
					getOrBind(t, r, "yan")
					setRecord(t, b.arch, g.Directory.GetGeneration(), record)
				}
				overwrite(t, b.live, key, marshal(t, forged))
			}
			got, err := admin.Reactivate(t.Context(), loser, alina, id(61))
			wantConflict(t, "Reactivate", got, err, won)
			if superseded {
				return
			}

			// A pod that reads the contradicting intent refuses the archive for good.
			cold := b.pod(t)
			for range 2 {
				_, err = cold.Load(t.Context())
				checkRejected(t, "cold pod", err, accounts.ErrArchiveConflict)
			}
		})
	}
}

// Two administrators suspend each other at once. Whoever commits first stops the
// other.
func TestAdministratorsSuspendEachOther(t *testing.T) {
	b := adminBuckets(t)
	subs := [2]string{"bob", "zoe"}
	var (
		wg   sync.WaitGroup
		errs [2]error
	)
	for i := range subs {
		admin := b.admin(t)
		wg.Go(func() {
			_, errs[i] = admin.Suspend(t.Context(), requestBy(principalOf(subs[i])), principalOf(subs[1-i]))
		})
	}
	wg.Wait()

	winner := 0
	if errs[0] != nil {
		winner = 1
	}
	if errs[winner] != nil || !errors.Is(errs[1-winner], accounts.ErrActorRefused) {
		t.Fatalf("got %v and %v, want one success and one ErrActorRefused", errs[0], errs[1])
	}
	if b.status(t, subs[winner]).Suspended || !b.status(t, subs[1-winner]).Suspended {
		t.Errorf("%s won, but bob is %+v and zoe is %+v", subs[winner], b.status(t, "bob"), b.status(t, "zoe"))
	}
}

// Every write below lands, and its reply is lost.
func TestAdministratorLostReply(t *testing.T) {
	bob, zoe := principalOf("bob"), principalOf("zoe")
	boom := errors.New("boom")

	// setup returns an administrator whose writes after follows.
	setup := func(t *testing.T, after func(t *testing.T, b *bucketsV2, other *accounts.Administrator)) (*bucketsV2, *accounts.Administrator) {
		t.Helper()
		b := adminBuckets(t)
		other := b.admin(t)
		b.opts.Store = &interrupted{Store: b.live, after: func() { after(t, b, other) }}
		return b, b.admin(t)
	}
	failReads := func(b *bucketsV2, times int) {
		b.live.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Times: times, Fault: fake.Fail(boom)})
	}
	failReread := func(_ *testing.T, b *bucketsV2, _ *accounts.Administrator) { failReads(b, 1) }

	t.Run("suspend", func(t *testing.T) {
		b, admin := setup(t, failReread)
		before := events(t, b.live)
		got := must(t)(admin.Suspend(t.Context(), requestBy(bob), zoe))
		if want := b.status(t, "zoe"); got != want || !got.Suspended || events(t, b.live) != before+1 {
			t.Errorf("got %+v, want %+v from one write", got, want)
		}
	})

	// A plain comparison of states would report a conflict here.
	t.Run("reactivate", func(t *testing.T) {
		b, admin := setup(t, failReread)
		got := must(t)(admin.Reactivate(t.Context(), requestBy(bob), principalOf("alina"), id(61)))
		if want := b.status(t, "alina"); got != want || got.Suspended {
			t.Errorf("got %+v, want %+v", got, want)
		}
	})

	t.Run("own account", func(t *testing.T) {
		b, admin := setup(t, failReread)
		got := must(t)(admin.Suspend(t.Context(), requestBy(bob), bob))
		if want := b.status(t, "bob"); got != want || !got.Suspended {
			t.Errorf("got %+v, want %+v", got, want)
		}
	})

	t.Run("actor suspended afterwards", func(t *testing.T) {
		b, admin := setup(t, func(t *testing.T, _ *bucketsV2, other *accounts.Administrator) {
			t.Helper()
			must(t)(other.Suspend(t.Context(), requestBy(robot), bob))
		})
		got := must(t)(admin.Suspend(t.Context(), requestBy(bob), zoe))
		if want := b.status(t, "zoe"); got != want || !got.Suspended {
			t.Errorf("got %+v, want %+v", got, want)
		}
	})

	// A second write would undo the reactivation.
	t.Run("lifted", func(t *testing.T) {
		var lifted accounts.AccountStatus
		b, admin := setup(t, func(t *testing.T, b *bucketsV2, other *accounts.Administrator) {
			t.Helper()
			lifted = must(t)(other.Reactivate(t.Context(), requestBy(robot), zoe, b.status(t, "zoe").EventID))
		})
		got, err := admin.Suspend(t.Context(), requestBy(bob), zoe)
		wantConflict(t, "Suspend", got, err, lifted)
		if b.status(t, "zoe") != lifted {
			t.Errorf("the directory has %+v, want %+v", b.status(t, "zoe"), lifted)
		}
	})

	t.Run("lifted, then actor suspended", func(t *testing.T) {
		_, admin := setup(t, func(t *testing.T, b *bucketsV2, other *accounts.Administrator) {
			t.Helper()
			must(t)(other.Reactivate(t.Context(), requestBy(robot), zoe, b.status(t, "zoe").EventID))
			must(t)(other.Suspend(t.Context(), requestBy(robot), bob))
		})
		got, err := admin.Suspend(t.Context(), requestBy(bob), zoe)
		wantNoStatus(t, "Suspend", got, err, accounts.ErrUnknownOutcome)
		wantNoStatus(t, "Suspend", got, err, accounts.ErrActorRefused)
	})

	t.Run("directory unreadable", func(t *testing.T) {
		b, admin := setup(t, func(_ *testing.T, b *bucketsV2, _ *accounts.Administrator) { failReads(b, 2) })
		got, err := admin.Suspend(t.Context(), requestBy(bob), zoe)
		wantNoStatus(t, "Suspend", got, err, accounts.ErrUnknownOutcome)
		wantNoStatus(t, "Suspend", got, err, boom)

		// The next request finds the suspension and writes nothing.
		landed := b.status(t, "zoe")
		check := b.unchanged(t)
		if got := must(t)(admin.Suspend(t.Context(), requestBy(bob), zoe)); got != landed || !got.Suspended {
			t.Errorf("retry: got %+v, want %+v", got, landed)
		}
		check("retry")
	})
}

// The write may still land, so there is neither an answer nor a second write.
func TestAdministratorNotLanded(t *testing.T) {
	b := adminBuckets(t)
	admin, bob := b.admin(t), requestBy(principalOf("bob"))
	before := events(t, b.live)
	b.live.Add(fake.Rule{Op: fake.OpPut, Key: accounts.Key, Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
	got, err := admin.Suspend(t.Context(), bob, principalOf("zoe"))
	wantNoStatus(t, "Suspend", got, err, accounts.ErrUnknownOutcome)
	if n := events(t, b.live); n != before+1 || b.status(t, "zoe").Suspended {
		t.Errorf("%d intents, want 1 and no suspension", n-before)
	}
	must(t)(admin.Suspend(t.Context(), requestBy(bob.Subject), principalOf("zoe")))
}

func TestAdministratorArchiveOutage(t *testing.T) {
	b := adminBuckets(t)
	bob, zoe := principalOf("bob"), principalOf("zoe")
	admin := b.admin(t)
	alina := must(t)(admin.Suspend(t.Context(), requestBy(bob), principalOf("alina")))

	// Before the live write, nothing changed and the outcome is known. A repeated
	// suspension needs no write, so a pod that confirmed the generation answers.
	check := b.unchanged(t)
	b.arch.Add(fake.Rule{Op: fake.OpGet, Times: 1, Fault: fake.Fail(errArchiveDown)})
	if got := must(t)(admin.Suspend(t.Context(), requestBy(bob), principalOf("alina"))); got != alina {
		t.Errorf("repeated: got %+v, want %+v", got, alina)
	}
	got, err := admin.Suspend(t.Context(), requestBy(bob), zoe)
	wantNoStatus(t, "preflight", got, err, accounts.ErrArchiveUnavailable)
	if errors.Is(err, accounts.ErrUnknownOutcome) {
		t.Errorf("preflight: got %v, want a known outcome", err)
	}
	b.arch.Add(fake.Rule{Op: fake.OpGet, Times: 1, Fault: fake.Fail(errArchiveDown)})
	got, err = b.admin(t).Suspend(t.Context(), requestBy(bob), zoe)
	wantNoStatus(t, "cold pod", got, err, accounts.ErrArchiveUnavailable)
	check("before the write")

	// The write lands, and neither it nor the reread can export it.
	b.arch.Add(fake.Rule{Op: fake.OpPut, Times: 2, Fault: fake.Fail(errArchiveDown)})
	got, err = admin.Suspend(t.Context(), requestBy(bob), zoe)
	wantNoStatus(t, "export", got, err, accounts.ErrUnknownOutcome)
	wantNoStatus(t, "export", got, err, accounts.ErrArchiveUnavailable)

	// The next request finishes the export and finds the suspension.
	n := events(t, b.live)
	got = must(t)(admin.Suspend(t.Context(), requestBy(bob), zoe))
	if want := b.status(t, "zoe"); got != want || !got.Suspended || events(t, b.live) != n {
		t.Errorf("after the outage: got %+v, want %+v without a write", got, want)
	}

	// One failed export is settled within the call.
	b.arch.Add(fake.Rule{Op: fake.OpPut, Times: 1, Fault: fake.Fail(errArchiveDown)})
	lifted := must(t)(admin.Reactivate(t.Context(), requestBy(bob), zoe, got.EventID))
	if want := b.status(t, "zoe"); lifted != want || lifted.Suspended {
		t.Errorf("one failed export: got %+v, want %+v", lifted, want)
	}
}

// The preflight finds a changed record and refuses the archive for good, so the
// reread fails too. No write was sent, and the outcome is known.
func TestAdministratorArchiveChanged(t *testing.T) {
	bob := principalOf("bob")
	for name, call := range map[string]func(*accounts.Administrator) (accounts.AccountStatus, error){
		"Suspend": func(a *accounts.Administrator) (accounts.AccountStatus, error) {
			return a.Suspend(t.Context(), requestBy(bob), principalOf("zoe"))
		},
		"Reactivate": func(a *accounts.Administrator) (accounts.AccountStatus, error) {
			return a.Reactivate(t.Context(), requestBy(bob), principalOf("alina"), id(61))
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := adminBuckets(t)
			r := b.pod(t)

			// Once r has confirmed the generation, only the preflight reads its record.
			gen := load(t, r).GetGeneration()
			setRecord(t, b.arch, gen, []byte("other"))
			check := b.unchanged(t)
			got, err := call(accounts.NewAdministrator(r))
			wantNoStatus(t, name, got, err, accounts.ErrArchiveConflict)
			checkRejected(t, name, err, accounts.ErrArchiveConflict)
			if errors.Is(err, accounts.ErrUnknownOutcome) {
				t.Errorf("got %v, want a known outcome", err)
			}
			check(name)
		})
	}
}

// As in TestArchiveRejectedBeforeWrite, another call rejects the archive while
// this one signs. The intent is recorded, but no write is sent.
func TestAdministratorArchiveRejectedBeforeWrite(t *testing.T) {
	for name, at := range map[string]int{"audit event": 1, "directory": 2} {
		t.Run(name, func(t *testing.T) {
			b := adminBuckets(t)
			signer := &hookedSigner{Signer: b.opts.Signer}
			b.opts.Signer = signer
			r := b.pod(t)
			s, err := r.Load(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			live, before := read(t, b.live, accounts.Key), events(t, b.live)

			signatures := 0
			signer.before = func() {
				signatures++
				if signatures != at {
					return
				}
				setRecord(t, b.arch, s.Directory().GetGeneration(), []byte("other"))
				_, err := r.Replace(t.Context(), operator, s, bindTo("yan"))
				checkRejected(t, "concurrent Replace", err, accounts.ErrArchiveConflict)
			}
			got, err := accounts.NewAdministrator(r).Suspend(t.Context(), requestBy(principalOf("bob")), principalOf("zoe"))
			wantNoStatus(t, "Suspend", got, err, accounts.ErrArchiveConflict)
			checkRejected(t, "Suspend", err, accounts.ErrArchiveConflict)
			if errors.Is(err, accounts.ErrUnknownOutcome) {
				t.Errorf("got %v, want a known outcome", err)
			}
			if signatures != 2 || events(t, b.live) != before+1 {
				t.Errorf("%d signatures and %d intents, want 2 and 1", signatures, events(t, b.live)-before)
			}
			if !bytes.Equal(read(t, b.live, accounts.Key), live) {
				t.Error("wrote the directory after the rejection")
			}
		})
	}
}

// No write was sent, so a failed reread must not hide the error that stopped it.
func TestAdministratorUnsentRereadFails(t *testing.T) {
	errPut, errReread := errors.New("put refused"), errors.New("reread failed")
	for name, tt := range map[string]struct {
		fault func(b *bucketsV2)
		want  error
	}{
		"preflight": {func(b *bucketsV2) {
			b.arch.Add(fake.Rule{Op: fake.OpGet, Times: 1, Fault: fake.Fail(errArchiveDown)})
		}, accounts.ErrArchiveUnavailable},
		"store sends no request": {func(b *bucketsV2) {
			b.live.Add(fake.Rule{Op: fake.OpPut, Key: accounts.Key, Times: 1, Fault: fake.Fail(errPut)})
		}, errPut},
	} {
		t.Run(name, func(t *testing.T) {
			b := adminBuckets(t)
			r := b.pod(t)
			load(t, r)
			tt.fault(b)

			// The first read of the call succeeds, and the second is the reread.
			b.live.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Skip: 1, Times: 1, Fault: fake.Fail(errReread)})
			got, err := accounts.NewAdministrator(r).Suspend(t.Context(), requestBy(principalOf("bob")), principalOf("zoe"))
			wantNoStatus(t, "Suspend", got, err, tt.want)
			if errors.Is(err, errReread) || errors.Is(err, accounts.ErrUnknownOutcome) {
				t.Errorf("got %v, want only the first error", err)
			}

			// A reread that never happened would leave the rule for this read.
			if load(t, r); b.status(t, "zoe").Suspended {
				t.Error("zoe is suspended")
			}
		})
	}
}

// Other calls suspend the account and then the administrator while this one signs.
// No write is sent, so the refusal is a known outcome.
func TestAdministratorUnsentActorSuspended(t *testing.T) {
	b := adminBuckets(t)
	signer := &hookedSigner{Signer: b.opts.Signer}
	b.opts.Signer = signer
	admin := b.admin(t)
	bob, zoe := principalOf("bob"), principalOf("zoe")

	var won accounts.AccountStatus
	signatures := 0
	signer.before = func() {
		// The first signature is that of the intent.
		if signatures++; signatures != 2 {
			return
		}
		signer.before = nil
		won = must(t)(admin.Suspend(t.Context(), requestBy(robot), zoe))
		must(t)(admin.Suspend(t.Context(), requestBy(robot), bob))
	}
	got, err := admin.Suspend(t.Context(), requestBy(bob), zoe)
	wantNoStatus(t, "Suspend", got, err, accounts.ErrActorRefused)
	if errors.Is(err, accounts.ErrUnknownOutcome) {
		t.Errorf("got %v, want a known outcome", err)
	}
	if b.status(t, "zoe") != won {
		t.Errorf("the directory has %+v, want %+v", b.status(t, "zoe"), won)
	}
}

// An administrator that loses every write stops at the deadline.
func TestAdministratorDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := adminBuckets(t)
		other, wins := b.pod(t), 0
		b.opts.Store = &interrupted{Store: b.live, before: func() {
			wins++
			getOrBind(t, other, fmt.Sprintf("rival%d", wins))
		}}

		// The wait before the third attempt is at least 250 ms.
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		got, err := b.admin(t).Suspend(ctx, requestBy(principalOf("bob")), principalOf("zoe"))
		wantNoStatus(t, "Suspend", got, err, accounts.ErrUnknownOutcome)
		wantNoStatus(t, "Suspend", got, err, context.DeadlineExceeded)
		if wins != 2 || b.status(t, "zoe").Suspended {
			t.Errorf("%d attempts, zoe is %+v", wins, b.status(t, "zoe"))
		}
	})
}
