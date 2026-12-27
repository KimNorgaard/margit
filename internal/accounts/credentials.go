package accounts

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// maxDirectoryAge bounds how long after its start a read of the directory may
// decide on credentials. See docs/adr/0083-account-suspension.md.
const maxDirectoryAge = 10 * time.Second

// ErrStale means no read of the directory is recent enough to decide on a
// credential.
var ErrStale = errors.New("accounts: directory read too old")

// CredentialChecker decides from the directory whether an account still accepts
// a credential. Its callers share one copy of the directory. It never writes to
// the live bucket, and is safe for concurrent use.
//
// Only a version 2 directory can say who is suspended, so with a Repository from
// New every check fails.
type CredentialChecker struct {
	repo *Repository
	load func() (Snapshot, error)
	now  func() time.Time

	mu sync.Mutex

	// read is the latest read, running or ended. At most one runs at a time.
	read *directoryRead
}

// directoryRead is one read of the directory. directory and err are set before
// done closes.
type directoryRead struct {
	began     time.Time
	done      chan struct{}
	directory *margitv1.AccountDirectory
	err       error

	// expired closes once either clock has shown the read to be too old, which
	// ends every wait for it. It never reopens, because the wall clock can step
	// back. Only expire closes it.
	expired chan struct{}
}

// NewCredentialChecker returns a checker that reads the directory with r, the
// Repository that the whole process shares. Every read runs on ctx, which must
// live as long as the process serves requests. The first read replays the
// history, which can take longer than any request, so a read has no deadline of
// its own. Each store request in it has one.
func NewCredentialChecker(ctx context.Context, r *Repository) *CredentialChecker {
	return &CredentialChecker{repo: r, load: func() (Snapshot, error) { return r.Load(ctx) }, now: time.Now}
}

// Accepts reports whether a credential of the human subject, issued at issued,
// is still good. subject names its issuer, as in an access token. It refuses a
// human of another issuer, a suspended account and a credential issued before
// the account's cutoff. A subject without an account is accepted, because no
// suspension can apply to it.
//
// accountID is the account in the same copy of the directory that the decision
// comes from. It is empty for a subject without an account and for a credential
// that isn't accepted.
//
// Any error means there is no decision, and the caller must not accept the
// credential.
func (c *CredentialChecker) Accepts(ctx context.Context, subject string, issued time.Time) (accountID string, accepted bool, err error) {
	if !authn.IsHuman(subject) {
		return "", false, fmt.Errorf("%w: not a human subject", ErrMismatch)
	}
	d, err := c.directory(ctx)
	if err != nil {
		return "", false, err
	}
	sub, ok := strings.CutPrefix(subject, authn.HumanSubject(d.GetIssuer(), ""))
	if !ok {
		return "", false, nil
	}
	accountID, active := accountAccepts(d, sub, issued)
	if accountID != "" && !active {
		return "", false, nil
	}
	return accountID, true, nil
}

// accountAccepts returns the ID of the account that d binds to sub, empty if there
// is none, and whether that account is active with every time in issued at or after
// its cutoff. d must have passed checkHoldsStates.
func accountAccepts(d *margitv1.AccountDirectory, sub string, issued ...time.Time) (accountID string, active bool) {
	i, bound := findBinding(d.GetBindings(), sub)
	if !bound {
		return "", false
	}
	accountID = d.GetBindings()[i].GetAccountId()
	return accountID, stateAccepts(d, accountID, issued...)
}

// stateAccepts reports whether accountID, which d must bind, is active with every
// time in issued at or after its cutoff. d must have passed checkHoldsStates.
func stateAccepts(d *margitv1.AccountDirectory, accountID string, issued ...time.Time) bool {
	s := FindState(d.GetStates(), accountID)

	// Without a record or a not_before the cutoff is the Unix epoch, which only an
	// unset time is before.
	cutoff := s.GetNotBefore().AsTime()
	early := slices.ContainsFunc(issued, func(t time.Time) bool { return t.Before(cutoff) })
	return !s.GetSuspended() && !early
}

// checkHoldsStates returns ErrSchemaVersion unless d can record a suspension.
// Version 1 can't, so deciding from it would accept everyone.
func checkHoldsStates(d *margitv1.AccountDirectory) error {
	if v := d.GetSchemaVersion(); v != schemaVersion2 {
		return fmt.Errorf("%w: %d has no account state", ErrSchemaVersion, v)
	}
	return nil
}

// directory returns a directory whose read began less than maxDirectoryAge ago,
// at or above every generation the Repository has confirmed or found in the
// archive. It returns the archive's permanent refusal even if it holds such a
// directory.
//
// ponytail: each refresh reads and verifies the whole object, up to 8 MiB every
// 10 seconds, and callers wait for it. Use a conditional GET if that shows up
// in latency.
func (c *CredentialChecker) directory(ctx context.Context) (*margitv1.AccountDirectory, error) {
	for {
		r, left, err := c.join()
		if err != nil {
			return nil, err
		}
		if err := c.wait(ctx, r, left); err != nil {
			return nil, err
		}
		if r.err != nil {
			return nil, r.err
		}
		c.mu.Lock()
		left = c.left(r)
		c.mu.Unlock()
		if left <= 0 {
			return nil, ErrStale
		}
		highest, err := c.repo.state()
		if err != nil {
			return nil, err
		}
		if r.directory.GetGeneration() >= highest {
			return r.directory, nil
		}

		// Another call confirmed or found a later generation during or after the
		// read, so the next join starts a new one.
	}
}

// join returns the current read and how much longer it may be used. It starts a
// read if the last one ended without a directory that is still good. After the
// archive's permanent refusal it returns that instead, because no read can
// succeed anymore.
func (c *CredentialChecker) join() (*directoryRead, time.Duration, error) {
	highest, err := c.repo.state()
	if err != nil {
		return nil, 0, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.read
	if r == nil || closed(r.done) && (r.err != nil || c.left(r) <= 0 || r.directory.GetGeneration() < highest) {
		r = &directoryRead{began: c.now(), done: make(chan struct{}), expired: make(chan struct{})}
		c.read = r
		go c.run(r)
	}
	return r, c.left(r), nil
}

// wait uses a monotonic timer. The caller checks both clocks again after waking.
func (c *CredentialChecker) wait(ctx context.Context, r *directoryRead, left time.Duration) error {
	t := time.NewTimer(left)
	defer t.Stop()
	select {
	case <-r.done:
		return nil
	case <-r.expired:
		return ErrStale
	case <-t.C:
		c.mu.Lock()
		r.expire()
		c.mu.Unlock()
		return ErrStale
	case <-ctx.Done():
		return fmt.Errorf("accounts: wait for directory: %w", ctx.Err())
	}
}

// left returns how much longer r may be used, by the clock that says least. Once
// that is nothing, it stays nothing. The caller holds c.mu.
func (c *CredentialChecker) left(r *directoryRead) time.Duration {
	if closed(r.expired) {
		return 0
	}
	left := maxDirectoryAge - wal.Elapsed(r.began, c.now())
	if left <= 0 {
		r.expire()
		return 0
	}
	return left
}

// run does the read r and ends it.
func (c *CredentialChecker) run(r *directoryRead) {
	defer close(r.done)
	s, err := c.load()

	// Without a waiting request, nobody else would notice that r expired before
	// the wall clock steps back.
	c.mu.Lock()
	_ = c.left(r)
	c.mu.Unlock()

	if err != nil {
		r.err = fmt.Errorf("accounts: load directory for credentials: %w", err)
		return
	}
	d := s.Directory()
	if err := checkHoldsStates(d); err != nil {
		r.err = err
		return
	}
	r.directory = d
}

// expire marks r as too old for good and wakes everyone who waits for it. The
// caller holds the checker's mu.
func (r *directoryRead) expire() {
	if !closed(r.expired) {
		close(r.expired)
	}
}

func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}
