package accounts_test

import (
	"errors"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func suspension(account string) accounts.Change {
	return accounts.Change{Mutation: suspend, AccountID: account}
}

func reactivation(account, event string) accounts.Change {
	return accounts.Change{Mutation: reactivate, AccountID: account, Suspension: event}
}

// Each change publishes one state record, and a signed intent that names the
// account and the administrator. The archive replays all of them.
func TestReplaceStateV2(t *testing.T) {
	b, chain := stateBuckets(t)
	clock := now()
	b.opts.Now = func() time.Time { return clock }
	r := b.pod(t)
	s, err := r.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	admin := wal.Actor{Subject: "admin", TokenID: id(70), RequestID: id(71)}

	// change publishes ch and returns the event ID of the new state record, which
	// must be want in every other field.
	change := func(ch accounts.Change, want *margitv1.AccountState) string {
		t.Helper()
		prev := s.Directory()
		var err error
		if s, err = r.Replace(t.Context(), admin, s, ch); err != nil {
			t.Fatalf("%s: %v", ch.Mutation, err)
		}
		d := s.Directory()
		event := d.GetEventId()

		// Only the header and the one record may differ.
		all := proto.CloneOf(d)
		all.Bindings, all.Clients, all.States = prev.GetBindings(), prev.GetClients(), proto.CloneOf(prev).GetStates()
		want.EventId = event
		setState(all, want)
		if !proto.Equal(d, all) {
			t.Errorf("%s: got %v, want %v", ch.Mutation, d, all)
		}

		_, e, err := audit.Read(t.Context(), b.live, b.opts.Verifier, audit.Prefix+event)
		if err != nil {
			t.Fatalf("%s: intent: %v", ch.Mutation, err)
		}
		if got := (wal.Actor{Subject: e.GetActor(), TokenID: e.GetActorTokenId(), RequestID: e.GetRequestId()}); got != admin {
			t.Errorf("%s: actor %v, want %v", ch.Mutation, got, admin)
		}
		wantIntent := &margitv1.AccountDirectoryIntent{
			DirectoryId: d.GetDirectoryId(), Epoch: d.GetEpoch(), Generation: prev.GetGeneration() + 1,
			WriterToken: d.GetWriterToken(), Mutation: ch.Mutation, AccountId: ch.AccountID,
		}
		if got := e.GetAccountDirectoryIntent(); !proto.Equal(got, wantIntent) {
			t.Errorf("%s: intent %v, want %v", ch.Mutation, got, wantIntent)
		}
		if got := load(t, b.pod(t)); !proto.Equal(got, d) {
			t.Errorf("%s: cold pod got %v, want %v", ch.Mutation, got, d)
		}
		return event
	}

	// alice is suspended by event 50 and has no cutoff yet. The clock is past a
	// whole second, so the cutoff rounds up.
	clock = now().Add(time.Nanosecond)
	cutoff := now().Unix() + 61
	change(reactivation(id(10), id(50)), state(10, false, cutoff, 0))
	if err := accounts.ConfirmSignIn(s.Directory(), "alice", clock, clock); !errors.Is(err, accounts.ErrRefused) {
		t.Errorf("old credential: got %v, want ErrRefused", err)
	}
	at := time.Unix(cutoff, 0)
	if err := accounts.ConfirmSignIn(s.Directory(), "alice", at, at); err != nil {
		t.Errorf("new credential: %v", err)
	}

	// A clock that is behind doesn't move the cutoff back.
	event := change(suspension(id(10)), state(10, true, cutoff, 0))
	clock = now().Add(-time.Hour)
	change(reactivation(id(10), event), state(10, false, cutoff, 0))

	// A later reactivation moves it ahead. A whole second isn't rounded.
	event = change(suspension(id(10)), state(10, true, cutoff, 0))
	clock = now().Add(time.Hour)
	change(reactivation(id(10), event), state(10, false, clock.Unix()+60, 0))

	// The first suspension of an account inserts its record.
	if s, err = r.Replace(t.Context(), operator, s, bindTo("zoe")); err != nil {
		t.Fatal(err)
	}
	bindings := s.Directory().GetBindings()
	zoe := bindings[len(bindings)-1].GetAccountId()
	change(suspension(zoe), &margitv1.AccountState{AccountId: zoe, Suspended: true})

	c := chain[0].c
	replay, err := accounts.NewReplayV2(t.Context(), b.opts.Verifier, c, getRecord(t, b.arch, c.StartGeneration))
	if err != nil {
		t.Fatal(err)
	}
	for gen := c.StartGeneration + 1; gen <= s.Directory().GetGeneration(); gen++ {
		if err := replay.Next(t.Context(), c, getRecord(t, b.arch, gen)); err != nil {
			t.Fatalf("replay generation %d: %v", gen, err)
		}
	}
	if got := replay.Generation().Directory; !proto.Equal(got, s.Directory()) {
		t.Errorf("replay got %v, want %v", got, s.Directory())
	}
}

// A rejected change leaves no audit event.
func TestReplaceStateV2Rejects(t *testing.T) {
	// Accounts 10 and 12 are suspended by events 50 and 61, and 11 is active
	// since event 51.
	b, _ := stateBuckets(t)
	r := b.pod(t)
	s, err := r.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	noToken := operator
	noToken.TokenID = ""
	check := b.unchanged(t)
	for name, tt := range map[string]struct {
		actor wal.Actor
		ch    accounts.Change
		state bool
	}{
		"suspends a suspended":        {operator, suspension(id(10)), true},
		"reactivates an active":       {operator, reactivation(id(11), id(51)), true},
		"reactivates an unbound":      {operator, reactivation(id(13), id(50)), true},
		"lifts another's suspension":  {operator, reactivation(id(10), id(61)), true},
		"suspends an unbound":         {operator, suspension(id(13)), false},
		"suspends no ULID":            {operator, suspension("x"), false},
		"suspends without account":    {operator, suspension(""), false},
		"reactivates without event":   {operator, reactivation(id(10), ""), false},
		"reactivates without account": {operator, reactivation("", id(50)), false},
		"suspends with event":         {operator, accounts.Change{Mutation: suspend, AccountID: id(11), Suspension: id(51)}, false},
		"suspends with subject":       {operator, accounts.Change{Mutation: suspend, AccountID: id(11), Subject: "bob"}, false},
		"re-signs with account":       {operator, accounts.Change{Mutation: resign, AccountID: id(11)}, false},
		"re-signs with event":         {operator, accounts.Change{Mutation: resign, Suspension: id(50)}, false},
		"suspends without token":      {noToken, suspension(id(11)), false},
		"reactivates without token":   {noToken, reactivation(id(10), id(50)), false},
		"suspends without actor":      {wal.Actor{TokenID: id(40)}, suspension(id(11)), false},
	} {
		_, err := r.Replace(t.Context(), tt.actor, s, tt.ch)
		if !errors.Is(err, accounts.ErrIntent) || errors.Is(err, accounts.ErrState) != tt.state {
			t.Errorf("%s: got %v, want ErrIntent, and ErrState %t", name, err, tt.state)
		}
		check(name)
	}
}

// A reactivation that arrives late or twice doesn't lift a later suspension.
func TestDelayedReactivationV2(t *testing.T) {
	b, _ := stateBuckets(t)
	r := b.pod(t)
	first, err := r.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	lift := reactivation(id(10), id(50))
	s := first
	for _, ch := range []accounts.Change{lift, suspension(id(10))} {
		if s, err = r.Replace(t.Context(), operator, s, ch); err != nil {
			t.Fatalf("%s: %v", ch.Mutation, err)
		}
	}
	check := b.unchanged(t)
	if _, err := r.Replace(t.Context(), operator, s, lift); !errors.Is(err, accounts.ErrState) {
		t.Errorf("current snapshot: got %v, want ErrState", err)
	}
	for name, pod := range map[string]*accounts.Repository{"warm": r, "cold": b.pod(t)} {
		if _, err := pod.Replace(t.Context(), operator, first, lift); !errors.Is(err, accounts.ErrConflict) {
			t.Errorf("%s pod, old snapshot: got %v, want ErrConflict", name, err)
		}
	}
	check("late reactivation")
}
