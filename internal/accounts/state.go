package accounts

import (
	"fmt"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// MaxStateSize is the size of the largest valid AccountState as an element of a
// repeated field numbered 15 or lower, its tag and length included.
const MaxStateSize = 68

// maxNotBefore is the last second whose varint takes five bytes, in the year
// 3058. A negative or later one would exceed MaxStateSize.
const maxNotBefore = 1<<35 - 1

// CheckStateCapacity returns ErrFull unless bindings leave room within
// MaxBindingsSize for a state record of every account, so a full directory can
// still suspend any of them.
func CheckStateCapacity(bindings []*margitv1.AccountBinding) error {
	n := proto.Size(&margitv1.AccountDirectory{Bindings: bindings}) + len(bindings)*MaxStateSize
	if n > MaxBindingsSize {
		return fmt.Errorf("%w: bindings and their state records take %d bytes, over %d", ErrFull, n, MaxBindingsSize)
	}
	return nil
}

// ValidateStates returns ErrCorrupt unless states are valid records of accounts
// in bindings, sorted by account ID. The bindings must be valid. It sees no
// directory header and no encoding, so the caller compares the event IDs with
// the header's and refuses unknown fields.
func ValidateStates(bindings []*margitv1.AccountBinding, states []*margitv1.AccountState) error {
	accounts := make(map[string]bool, len(bindings))
	events := make(map[string]bool, len(bindings)+len(states))
	for _, b := range bindings {
		accounts[b.GetAccountId()], events[b.GetEventId()] = true, true
	}

	for i, s := range states {
		account, event := s.GetAccountId(), s.GetEventId()
		if !accounts[account] {
			return fmt.Errorf("%w: state %d is of an account without a binding", ErrCorrupt, i)
		}

		// Strictly increasing account IDs make each one unique.
		if i > 0 && states[i-1].GetAccountId() >= account {
			return fmt.Errorf("%w: state %d is out of order or a duplicate", ErrCorrupt, i)
		}
		if !ulid.Valid(event) || events[event] {
			return fmt.Errorf("%w: state %d has an invalid or repeated event ID", ErrCorrupt, i)
		}
		events[event] = true

		nb := s.GetNotBefore()
		if nb != nil && (nb.GetSeconds() < 1 || nb.GetSeconds() > maxNotBefore || nb.GetNanos() != 0) {
			return fmt.Errorf("%w: state %d has an invalid not_before", ErrCorrupt, i)
		}

		// Only a reactivation leaves an active record, and it sets a cutoff.
		if nb == nil && !s.GetSuspended() {
			return fmt.Errorf("%w: state %d is active without not_before", ErrCorrupt, i)
		}
	}
	return nil
}

// FindState returns the record of accountID in states, which ValidateStates
// accepted. It returns nil for an account that was never suspended, so the
// caller takes accountID from a binding of the same directory.
func FindState(states []*margitv1.AccountState, accountID string) *margitv1.AccountState {
	i, found := searchStates(states, accountID)
	if !found {
		return nil
	}
	return states[i]
}

// searchStates returns the index of the record of accountID in states, or the
// index where it belongs.
func searchStates(states []*margitv1.AccountState, accountID string) (int, bool) {
	return slices.BinarySearchFunc(states, accountID, func(s *margitv1.AccountState, id string) int {
		return strings.Compare(s.GetAccountId(), id)
	})
}

// CheckStateTransition returns ErrSuccessor unless next is prev after the write
// with audit intent eventID suspended or reactivated one account. bindings are
// those of both generations. States that ValidateStates refuses are ErrCorrupt.
// It has no clock, so it can't tell whether a new cutoff is late enough.
func CheckStateTransition(bindings []*margitv1.AccountBinding, prev, next []*margitv1.AccountState, eventID string) error {
	if err := ValidateStates(bindings, prev); err != nil {
		return fmt.Errorf("previous states: %w", err)
	}
	if err := ValidateStates(bindings, next); err != nil {
		return fmt.Errorf("next states: %w", err)
	}

	i := slices.IndexFunc(next, func(s *margitv1.AccountState) bool { return s.GetEventId() == eventID })
	if i < 0 {
		return fmt.Errorf("%w: no state record has the event of the write", ErrSuccessor)
	}
	changed := next[i]
	account := changed.GetAccountId()
	old := FindState(prev, account)
	if old.GetEventId() == eventID {
		return fmt.Errorf("%w: event of the state record reused", ErrSuccessor)
	}

	others := func(states []*margitv1.AccountState) []*margitv1.AccountState {
		return slices.DeleteFunc(slices.Clone(states), func(s *margitv1.AccountState) bool { return s.GetAccountId() == account })
	}
	if !slices.EqualFunc(others(prev), others(next), func(a, b *margitv1.AccountState) bool { return proto.Equal(a, b) }) {
		return fmt.Errorf("%w: more than one state record changed", ErrSuccessor)
	}

	// An account without a record is active, so its first record suspends it.
	if changed.GetSuspended() == old.GetSuspended() {
		return fmt.Errorf("%w: suspended is %t before and after", ErrSuccessor, changed.GetSuspended())
	}

	// An unset not_before reads as 0, below every valid one.
	was, is := old.GetNotBefore().GetSeconds(), changed.GetNotBefore().GetSeconds()
	if is < was {
		return fmt.Errorf("%w: not_before moved back", ErrSuccessor)
	}
	if changed.GetSuspended() && is != was {
		return fmt.Errorf("%w: suspension changes not_before", ErrSuccessor)
	}
	return nil
}
