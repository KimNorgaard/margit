package accounts

import (
	"context"
	"errors"
	"fmt"
	"slices"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// maxActiveIDs bounds the account IDs in one call of Active. See
// docs/adr/0084-reviewer-search-and-assignment.md.
const maxActiveIDs = 100

// ErrTooManyIDs means a call named more accounts than it may.
var ErrTooManyIDs = errors.New("accounts: too many account IDs")

// Active returns those of ids that are accounts and aren't suspended, in the
// order of ids. Unknown and suspended accounts are both left out. It decides from
// the same copy of the directory as Accepts, and says nothing about what an
// account may access.
//
// It returns ErrTooManyIDs for more than 100 IDs. Any other error means the state
// is unknown, and the caller must not treat the accounts as suspended or active.
func (c *CredentialChecker) Active(ctx context.Context, ids []string) ([]string, error) {
	if len(ids) > maxActiveIDs {
		return nil, fmt.Errorf("%w: %d, over %d", ErrTooManyIDs, len(ids), maxActiveIDs)
	}
	d, err := c.directory(ctx)
	if err != nil {
		return nil, err
	}

	return activeIDs(d, ids), nil
}

// AllActive reports whether every ID names an active account in this
// confirmed directory. A directory without suspension state cannot prove it.
func (s Snapshot) AllActive(ids []string) bool {
	d := s.Directory()
	return len(ids) > 0 && len(ids) <= maxActiveIDs && checkHoldsStates(d) == nil &&
		len(activeIDs(d, ids)) == len(ids)
}

func activeIDs(d *margitv1.AccountDirectory, ids []string) []string {
	active := make(map[string]bool, len(ids))
	for _, id := range ids {
		active[id] = false
	}

	// Bindings are sorted by subject, so one pass finds all the accounts.
	for _, b := range d.GetBindings() {
		id := b.GetAccountId()
		if _, asked := active[id]; asked {
			active[id] = !FindState(d.GetStates(), id).GetSuspended()
		}
	}
	return slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return !active[id] })
}
