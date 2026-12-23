package accounts_test

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// setState adds s to d or replaces the record of the same account.
func setState(d *margitv1.AccountDirectory, s *margitv1.AccountState) {
	kept := slices.DeleteFunc(d.GetStates(), func(o *margitv1.AccountState) bool { return o.GetAccountId() == s.GetAccountId() })
	kept = append(kept, s)
	slices.SortFunc(kept, func(a, b *margitv1.AccountState) int { return strings.Compare(a.GetAccountId(), b.GetAccountId()) })
	d.States = kept
}

// Every other mutation keeps the state records.
func TestVerifySuccessorV2(t *testing.T) {
	v := signingtest.Verifier(t, fake.New(now))
	for _, from := range mutationsV2 {
		d := directoryV2(from)
		prev := signed(t, d)
		for _, m := range []margitv1.AccountMutation{bind, setClients, resign} {
			want := successor(d, prev.Envelope, m)
			next := signed(t, want)
			next.Config.StartGeneration = prev.Config.StartGeneration
			got, err := accounts.VerifySuccessorV2(t.Context(), v, prev, next)
			if err != nil {
				t.Errorf("%s after %s: %v", m, from, err)
				continue
			}
			if !proto.Equal(got, want) {
				t.Errorf("%s after %s: got %v, want %v", m, from, got, want)
			}
		}
	}
}

// One account goes through every state change, while another stays suspended.
func TestSuspendAndReactivate(t *testing.T) {
	v := signingtest.Verifier(t, fake.New(now))
	d := directoryV2(bind)
	prev := signed(t, d)
	for i, step := range []struct {
		mutation margitv1.AccountMutation
		state    *margitv1.AccountState
	}{
		{suspend, state(11, true, 0, 60)},
		{resign, nil},
		{reactivate, state(11, false, 200, 62)},
		{suspend, state(11, true, 200, 63)},
		{reactivate, state(11, false, 200, 64)},
		{suspend, state(11, true, 200, 65)},
		{reactivate, state(11, false, 201, 66)},
	} {
		n := successor(d, prev.Envelope, step.mutation)
		n.WriterToken = bytes.Repeat([]byte{byte(100 + i)}, 16)
		n.EventId = id(60 + i)
		if step.state != nil {
			setState(n, step.state)
		}
		next := signed(t, n)
		got, err := accounts.VerifySuccessorV2(t.Context(), v, prev, next)
		if err != nil {
			t.Fatalf("step %d, %s: %v", i, step.mutation, err)
		}
		if !proto.Equal(got, n) {
			t.Errorf("step %d, %s: got %v, want %v", i, step.mutation, got, n)
		}
		d, prev = n, next
	}
}

// Each next directory is valid and signed on its own.
func TestVerifySuccessorV2Rejects(t *testing.T) {
	type (
		dir    = margitv1.AccountDirectory
		states = []*margitv1.AccountState
	)
	v := signingtest.Verifier(t, fake.New(now))
	d := directoryV2(resign)
	d.States[0] = state(10, true, 100, 50)
	prev := signed(t, d)

	// Account 10 is suspended and 11 is active, both with cutoff 100. The write
	// has event 30.
	suspended, active := d.GetStates()[0], d.GetStates()[1]
	suspend11 := state(11, true, 100, 30)
	reactivate10 := state(10, false, 100, 30)

	for name, tt := range map[string]struct {
		mutation margitv1.AccountMutation
		change   func(n *dir)
	}{
		"resign drops a state":          {resign, func(n *dir) { n.States = states{active} }},
		"resign lifts a suspension":     {resign, func(n *dir) { n.States = states{state(10, false, 100, 50), active} }},
		"resign changes an event":       {resign, func(n *dir) { n.States = states{state(10, true, 100, 52), active} }},
		"set clients moves a cutoff":    {setClients, func(n *dir) { n.States = states{suspended, state(11, false, 99, 51)} }},
		"bind drops a state":            {bind, func(n *dir) { n.States = states{active} }},
		"suspends a suspended":          {suspend, func(n *dir) { n.States = states{state(10, true, 100, 30), active} }},
		"reactivates an active":         {reactivate, func(n *dir) { n.States = states{suspended, state(11, false, 200, 30)} }},
		"suspension drops the cutoff":   {suspend, func(n *dir) { n.States = states{suspended, state(11, true, 0, 30)} }},
		"suspension moves the cutoff":   {suspend, func(n *dir) { n.States = states{suspended, state(11, true, 200, 30)} }},
		"reactivation moves it back":    {reactivate, func(n *dir) { n.States = states{state(10, false, 99, 30), active} }},
		"suspension drops another":      {suspend, func(n *dir) { n.States = states{suspend11} }},
		"suspension lifts another":      {suspend, func(n *dir) { n.States = states{state(10, false, 100, 50), suspend11} }},
		"reactivation suspends another": {reactivate, func(n *dir) { n.States = states{reactivate10, state(11, true, 100, 51)} }},
		"reactivation reuses the event": {reactivate, func(n *dir) { n.EventId = id(50); n.States = states{state(10, false, 100, 50), active} }},
		"suspension adds a binding":     {suspend, func(n *dir) { n.States = states{suspended, suspend11}; insert(n, "carol", 13, 31) }},
		"suspension changes a subject":  {suspend, func(n *dir) { n.States = states{suspended, suspend11}; n.Bindings[0].Subject = "Alice" }},
		"reactivation changes an event": {reactivate, func(n *dir) { n.States = states{reactivate10, active}; n.Bindings[0].EventId = id(31) }},
		"suspension changes clients":    {suspend, func(n *dir) { n.States = states{suspended, suspend11}; n.Clients.Cli = "cli2" }},
		"suspension skips a generation": {suspend, func(n *dir) { n.States = states{suspended, suspend11}; n.Generation++ }},
		"suspension of another history": {suspend, func(n *dir) { n.States = states{suspended, suspend11}; n.PreviousSha384 = make([]byte, 48) }},
	} {
		n := successor(d, prev.Envelope, tt.mutation)
		tt.change(n)
		next := signed(t, n)
		if _, err := accounts.DecodeV2(t.Context(), v, next.Config, next.Envelope); err != nil {
			t.Errorf("%s: next isn't valid on its own: %v", name, err)
		}
		if _, err := accounts.VerifySuccessorV2(t.Context(), v, prev, next); !errors.Is(err, accounts.ErrSuccessor) {
			t.Errorf("%s: got %v, want ErrSuccessor", name, err)
		}
	}
}

// Only a recovery can change the version, and it starts an epoch.
func TestVerifySuccessorVersions(t *testing.T) {
	v := signingtest.Verifier(t, fake.New(now))
	for _, tt := range []struct {
		prev, next uint32
		v1, v2     error
	}{
		{1, 1, nil, accounts.ErrSchemaVersion},
		{1, 2, accounts.ErrSchemaVersion, accounts.ErrSchemaVersion},
		{2, 1, accounts.ErrSchemaVersion, accounts.ErrSchemaVersion},
		{2, 2, accounts.ErrSchemaVersion, nil},
	} {
		d := directory(resign)
		d.SchemaVersion = tt.prev
		prev := signed(t, d)
		n := successor(d, prev.Envelope, resign)
		n.SchemaVersion = tt.next
		next := signed(t, n)
		if _, err := accounts.VerifySuccessor(t.Context(), v, prev, next); !errors.Is(err, tt.v1) {
			t.Errorf("%d to %d: VerifySuccessor: got %v, want %v", tt.prev, tt.next, err, tt.v1)
		}
		if _, err := accounts.VerifySuccessorV2(t.Context(), v, prev, next); !errors.Is(err, tt.v2) {
			t.Errorf("%d to %d: VerifySuccessorV2: got %v, want %v", tt.prev, tt.next, err, tt.v2)
		}
	}
}

// The archive checks take a decoded live directory, so they must refuse a
// version 2 generation after a version 1 history themselves.
func TestArchiveHistoryVersions(t *testing.T) {
	_, chain, o := filledArchive(t)
	a := newArchive(t, o)
	last := chain[3]
	for m, states := range map[margitv1.AccountMutation][]*margitv1.AccountState{
		resign:  nil,
		suspend: {state(12, true, 0, 60)},
	} {
		d := successor(last.Directory, last.Envelope, m)
		d.SchemaVersion, d.EventId, d.States = accounts.SchemaVersion2, id(60), states
		live := archiveGeneration(t, signingtest.Signer(), d)
		wantRefused(t, m.String()+": CheckHistory", a.CheckHistory(t.Context(), live, 1), accounts.ErrSchemaVersion)
		wantRefused(t, m.String()+": CheckGap", a.CheckGap(t.Context(), last, live, 1), accounts.ErrSchemaVersion)
	}
}

// A full directory can suspend its last account without a record.
func TestSuspendFullDirectory(t *testing.T) {
	v := signingtest.Verifier(t, fake.New(now))
	full, states := fullV2(t)
	d := directoryV2(resign)
	d.Bindings, d.States = full[:len(states)], states[1:]
	prev := signed(t, d)
	n := successor(d, prev.Envelope, suspend)
	setState(n, state(1_000_000, true, 0, 30))
	got, err := accounts.VerifySuccessorV2(t.Context(), v, prev, signed(t, n))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.GetStates()) != len(states) {
		t.Errorf("got %d states, want %d", len(got.GetStates()), len(states))
	}
}
