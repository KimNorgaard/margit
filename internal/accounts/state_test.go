package accounts_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const lastNotBefore = 1<<35 - 1

// state returns a record. A notBefore of 0 leaves the field unset.
func state(account int, suspended bool, notBefore int64, event int) *margitv1.AccountState {
	s := &margitv1.AccountState{AccountId: id(account), Suspended: suspended, EventId: id(event)}
	if notBefore != 0 {
		s.NotBefore = &timestamppb.Timestamp{Seconds: notBefore}
	}
	return s
}

// stateBindings binds accounts 10, 11 and 12, with subjects in another order
// than the account IDs.
func stateBindings() []*margitv1.AccountBinding {
	return []*margitv1.AccountBinding{
		{Subject: "alice", AccountId: id(12), EventId: id(20)},
		{Subject: "bob", AccountId: id(10), EventId: id(21)},
		{Subject: "carol", AccountId: id(11), EventId: id(22)},
	}
}

func TestMaxStateSize(t *testing.T) {
	largest := state(10, true, lastNotBefore, 30)
	if err := accounts.ValidateStates(stateBindings(), []*margitv1.AccountState{largest}); err != nil {
		t.Fatal(err)
	}
	size := func(s *margitv1.AccountState) int {
		return protowire.SizeTag(15) + protowire.SizeBytes(proto.Size(s))
	}
	if n := size(largest); n != accounts.MaxStateSize {
		t.Errorf("largest record takes %d bytes, want %d", n, accounts.MaxStateSize)
	}
	if n := size(state(10, true, lastNotBefore+1, 30)); n <= accounts.MaxStateSize {
		t.Errorf("a later not_before takes %d bytes, so the limit is too low", n)
	}
}

func TestCheckStateCapacity(t *testing.T) {
	if err := accounts.CheckStateCapacity(nil); err != nil {
		t.Errorf("no bindings: %v", err)
	}

	// These fill the version 1 limit, so they leave no room for state.
	full := fullBindings(t)
	if err := accounts.CheckStateCapacity(full); !errors.Is(err, accounts.ErrFull) {
		t.Errorf("full version 1 directory: got %v, want ErrFull", err)
	}

	each := proto.Size(&margitv1.AccountDirectory{Bindings: full[:1]}) + accounts.MaxStateSize
	n := accounts.MaxBindingsSize / each
	fits := slices.Clone(full[:n])
	if err := accounts.CheckStateCapacity(fits); err != nil {
		t.Errorf("%d bindings: %v", n, err)
	}
	if err := accounts.CheckStateCapacity(full[:n+1]); !errors.Is(err, accounts.ErrFull) {
		t.Errorf("%d bindings: got %v, want ErrFull", n+1, err)
	}

	// One subject takes the bytes that are left. It is longer than a valid one,
	// but its length prefixes keep their size.
	fits[0] = proto.CloneOf(fits[0])
	fits[0].Subject += strings.Repeat("s", accounts.MaxBindingsSize-n*each)
	if err := accounts.CheckStateCapacity(fits); err != nil {
		t.Errorf("exactly full: %v", err)
	}
	fits[0].Subject += "s"
	if err := accounts.CheckStateCapacity(fits); !errors.Is(err, accounts.ErrFull) {
		t.Errorf("one byte over: got %v, want ErrFull", err)
	}
}

func TestValidateStates(t *testing.T) {
	type states = []*margitv1.AccountState
	for name, s := range map[string]states{
		"none":              nil,
		"suspended":         {state(10, true, 0, 30)},
		"suspended again":   {state(10, true, 100, 30)},
		"reactivated":       {state(10, false, 100, 30)},
		"earliest cutoff":   {state(10, false, 1, 30)},
		"every account":     {state(10, true, 0, 32), state(11, false, 100, 31), state(12, true, 100, 30)},
		"account in middle": {state(11, true, 0, 30)},
	} {
		if err := accounts.ValidateStates(stateBindings(), s); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	nanos := state(10, true, 100, 30)
	nanos.NotBefore.Nanos = 1
	zero := state(10, true, 0, 30)
	zero.NotBefore = &timestamppb.Timestamp{}
	noEvent := state(10, true, 0, 30)
	noEvent.EventId = ""
	for name, s := range map[string]states{
		"nil record":            {nil},
		"no binding":            {state(13, true, 0, 30)},
		"duplicate account":     {state(10, true, 0, 30), state(10, true, 0, 31)},
		"unsorted":              {state(11, true, 0, 30), state(10, true, 0, 31)},
		"no event":              {noEvent},
		"duplicate event":       {state(10, true, 0, 30), state(11, true, 0, 30)},
		"event of a binding":    {state(10, true, 0, 22)},
		"active without cutoff": {state(10, false, 0, 30)},
		"zero cutoff":           {zero},
		"negative cutoff":       {state(10, true, -1, 30)},
		"cutoff too late":       {state(10, true, lastNotBefore+1, 30)},
		"cutoff with nanos":     {nanos},
	} {
		if err := accounts.ValidateStates(stateBindings(), s); !errors.Is(err, accounts.ErrCorrupt) {
			t.Errorf("%s: got %v, want ErrCorrupt", name, err)
		}
	}
}

func TestFindState(t *testing.T) {
	states := []*margitv1.AccountState{state(10, true, 0, 30), state(12, false, 100, 31)}
	for _, want := range states {
		if got := accounts.FindState(states, want.GetAccountId()); got != want {
			t.Errorf("%s: got %v", want.GetAccountId(), got)
		}
	}
	if got := accounts.FindState(states, id(11)); got != nil {
		t.Errorf("account without a record: got %v", got)
	}
}

func TestCheckStateTransition(t *testing.T) {
	type states = []*margitv1.AccountState
	other := state(12, true, 50, 29)
	for name, tt := range map[string]struct {
		prev, next states
		want       error
	}{
		"first suspension":          {states{other}, states{state(10, true, 0, 40), other}, nil},
		"reactivation":              {states{state(10, true, 0, 30), other}, states{state(10, false, 100, 40), other}, nil},
		"suspension again":          {states{state(10, false, 100, 30)}, states{state(10, true, 100, 40)}, nil},
		"reactivation, same cutoff": {states{state(10, true, 100, 30)}, states{state(10, false, 100, 40)}, nil},
		"reactivation, later":       {states{state(10, true, 100, 30)}, states{state(10, false, 101, 40)}, nil},

		"no change":                  {states{other}, states{other}, accounts.ErrSuccessor},
		"other event":                {nil, states{state(10, true, 0, 41)}, accounts.ErrSuccessor},
		"event reused":               {states{state(10, true, 0, 40)}, states{state(10, false, 100, 40)}, accounts.ErrSuccessor},
		"suspends a suspended":       {states{state(10, true, 0, 30)}, states{state(10, true, 0, 40)}, accounts.ErrSuccessor},
		"reactivates an active":      {states{state(10, false, 100, 30)}, states{state(10, false, 101, 40)}, accounts.ErrSuccessor},
		"reactivates without record": {nil, states{state(10, false, 100, 40)}, accounts.ErrSuccessor},
		"cutoff moves back":          {states{state(10, true, 100, 30)}, states{state(10, false, 99, 40)}, accounts.ErrSuccessor},
		"suspension drops cutoff":    {states{state(10, false, 100, 30)}, states{state(10, true, 0, 40)}, accounts.ErrSuccessor},
		"suspension moves cutoff":    {states{state(10, false, 100, 30)}, states{state(10, true, 101, 40)}, accounts.ErrSuccessor},
		"first suspension, cutoff":   {nil, states{state(10, true, 100, 40)}, accounts.ErrSuccessor},
		"drops another":              {states{other}, states{state(10, true, 0, 40)}, accounts.ErrSuccessor},
		"changes another":            {states{other}, states{state(10, true, 0, 40), state(12, false, 50, 29)}, accounts.ErrSuccessor},
		"adds another":               {nil, states{state(10, true, 0, 40), state(11, true, 0, 41)}, accounts.ErrSuccessor},

		"previous invalid":           {states{state(10, false, 0, 30)}, states{state(10, true, 0, 40)}, accounts.ErrCorrupt},
		"next invalid":               {nil, states{state(10, false, 0, 40)}, accounts.ErrCorrupt},
		"suspends without a binding": {nil, states{state(13, true, 0, 40)}, accounts.ErrCorrupt},
	} {
		if err := accounts.CheckStateTransition(stateBindings(), tt.prev, tt.next, id(40)); !errors.Is(err, tt.want) {
			t.Errorf("%s: got %v, want %v", name, err, tt.want)
		}
	}
}

// The message declares the field for version 2, which must not make version 1
// accept it.
func TestVersion1RefusesStates(t *testing.T) {
	for name, s := range map[string]*margitv1.AccountState{
		"suspended":   state(10, true, 0, 30),
		"reactivated": state(11, false, 100, 31),
		"empty":       {},
	} {
		d := withStates(directory(resign), s)
		if _, err := accounts.Encode(signingtest.Signer(), config(d), d); !errors.Is(err, accounts.ErrCorrupt) {
			t.Errorf("%s: Encode: got %v, want ErrCorrupt", name, err)
		}
		b := marshal(t, envelope(t, marshal(t, d)))
		if _, err := accounts.Decode(t.Context(), verifierFunc(accept), config(d), b); !errors.Is(err, accounts.ErrCorrupt) {
			t.Errorf("%s: Decode: got %v, want ErrCorrupt", name, err)
		}
	}
}
