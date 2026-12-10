package fake

import (
	"context"
	"errors"
	"fmt"
	"path"
	"time"
)

// Op is the store operation a Rule matches.
type Op int

// Operations. OpAny is the zero value and matches every operation in a Rule.
const (
	OpAny Op = iota
	OpGet
	OpPut
	OpList
	OpDelete
)

// Cond is the precondition a Put carries. Get, List and Delete carry CondNone.
type Cond int

// Conditions. CondAny is the zero value and matches every call in a Rule.
const (
	CondAny Cond = iota
	CondNone
	CondCreateOnly
	CondIfMatch
)

// Rule injects Fault into calls that match Op, Key and Cond, as the rules of
// internal/faultproxy do. A zero field matches anything, and Key is a
// path.Match pattern, so * doesn't cross /. For List, Key matches the prefix.
type Rule struct {
	Op   Op
	Key  string
	Cond Cond

	// Skip lets the first Skip matching calls through unchanged.
	Skip int

	// Times limits how often the rule fires. Zero means no limit.
	Times int

	Fault Fault
}

type kind int

const (
	pass kind = iota
	dropResponse
	delayReply
	failAfter
	fail
	delay
	truncate
	corrupt
)

// Fault is what a rule does to a call. It produces the outcome that
// internal/objectstore/s3 reports for the matching fault proxy fault.
// DropResponse, DelayReply, FailAfter, Truncate and Corrupt act only when the
// call succeeded.
type Fault struct {
	kind kind
	err  error
	d    time.Duration
	n    int
}

// DropResponse applies the call, then loses the reply. Put returns
// ErrUnknownOutcome, and the other calls return an error.
func DropResponse() Fault { return Fault{kind: dropResponse} }

// DelayReply applies the call, then holds the reply for d. If the context ends
// first, the call fails as with DropResponse.
func DelayReply(d time.Duration) Fault { return Fault{kind: delayReply, d: d} }

// FailAfter applies the call, then returns err.
func FailAfter(err error) Fault { return Fault{kind: failAfter, err: err} }

// Fail returns err without applying the call.
func Fail(err error) Fault { return Fault{kind: fail, err: err} }

// Delay waits d, then applies the call only if the context is still live.
func Delay(d time.Duration) Fault { return Fault{kind: delay, d: d} }

// Truncate returns the first n bytes of a Get body, with Size n.
func Truncate(n int) Fault { return Fault{kind: truncate, n: n} }

// Corrupt flips one byte of a Get body and keeps its size.
func Corrupt() Fault { return Fault{kind: corrupt} }

// errLost is the error for a call whose reply never arrived.
var errLost = errors.New("fake: reply lost")

type rule struct {
	Rule
	seen, fired int
}

// Add appends a rule. The first matching rule decides what happens to a call.
// It panics on a bad Key pattern, a negative Truncate, or Truncate or Corrupt
// on an operation other than Get, because such a rule would never fire.
func (s *Store) Add(r Rule) {
	if _, err := path.Match(r.Key, ""); err != nil {
		panic(fmt.Sprintf("fake: rule key %q: %v", r.Key, err))
	}
	if r.Fault.kind == truncate && r.Fault.n < 0 {
		panic(fmt.Sprintf("fake: Truncate(%d): n must not be negative", r.Fault.n))
	}
	if (r.Fault.kind == truncate || r.Fault.kind == corrupt) && r.Op != OpAny && r.Op != OpGet {
		panic(fmt.Sprintf("fake: Truncate and Corrupt act on Get only, not on Op %d", r.Op))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rules = append(s.rules, &rule{Rule: r})
}

// matches reports whether the rule applies to a call. Truncate and Corrupt
// match only Get, so they don't use up Skip or shadow later rules.
func (r *rule) matches(op Op, key string, cond Cond) bool {
	if r.Op != OpAny && r.Op != op || r.Cond != CondAny && r.Cond != cond {
		return false
	}
	if (r.Fault.kind == truncate || r.Fault.kind == corrupt) && op != OpGet {
		return false
	}
	if r.Key == "" {
		return true
	}
	ok, err := path.Match(r.Key, key)
	return err == nil && ok
}

// pick returns the rule for a call, or nil. It counts the rule as fired up
// front, so concurrent calls can't exceed Times. A fault that turns out not to
// apply calls release.
func (s *Store) pick(op Op, key string, cond Cond) *rule {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.rules {
		if !r.matches(op, key, cond) || r.Times > 0 && r.fired >= r.Times {
			continue
		}
		r.seen++
		if r.seen <= r.Skip {
			return nil
		}
		r.fired++
		return r
	}
	return nil
}

func (s *Store) release(r *rule) {
	s.mu.Lock()
	r.fired--
	s.mu.Unlock()
}

// before runs the faults that act before the call reaches the store.
func before(ctx context.Context, r *rule) error {
	if r == nil {
		return nil
	}
	switch r.Fault.kind {
	case fail:
		return r.Fault.err
	case delay:
		return wait(ctx, r.Fault.d)
	case pass, dropResponse, delayReply, failAfter, truncate, corrupt:
	}
	return nil
}

// after runs the faults that act on the reply. ok reports whether the call
// succeeded. Get applies Truncate and Corrupt itself.
func (s *Store) after(ctx context.Context, r *rule, ok bool) error {
	if r == nil {
		return nil
	}
	switch r.Fault.kind {
	case dropResponse, delayReply, failAfter:
		if !ok {
			s.release(r)
			return nil
		}
	case truncate, corrupt:
		if !ok {
			s.release(r)
		}
		return nil
	case pass, fail, delay:
		return nil
	}
	switch r.Fault.kind {
	case dropResponse:
		return errLost
	case delayReply:
		return wait(ctx, r.Fault.d)
	case failAfter:
		return r.Fault.err
	case pass, fail, delay, truncate, corrupt:
	}
	return nil
}

func wait(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("%w: %w", errLost, ctx.Err())
	}
}
