package storageapi

import (
	"context"
	"testing"
	"time"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// VerifyChain runs the WAL and review index checks of verify on m, and returns
// how many entries it read and what it found.
func VerifyChain(ctx context.Context, c Config, repoID string, m *margitv1.Manifest) (entries uint64, problems []storageapiv1.Problem, err error) {
	v := &check{h: &handler{Config: c}, repoID: repoID, replay: newReplay(m)}
	err = v.chain(ctx, m)
	return v.entries, v.problems, err
}

// SetGitTimeout sets the bound on a request's git work.
func SetGitTimeout(d time.Duration) (restore func()) {
	old := gitTimeout
	gitTimeout = d
	return func() { gitTimeout = old }
}

// SetReceiptTimeout sets the bound on each read of a request for merge receipts.
func SetReceiptTimeout(d time.Duration) (restore func()) {
	old := receiptTimeout
	receiptTimeout = d
	return func() { receiptTimeout = old }
}

// SetMissingTime sets the bound on the slow search for last commits.
func SetMissingTime(d time.Duration) (restore func()) {
	old := missingTime
	missingTime = d
	return func() { missingTime = old }
}

// SetReadIdle changes the request body's idle deadline until the returned
// function runs.
func SetReadIdle(d time.Duration) (restore func()) {
	old := readIdle
	readIdle = d
	return func() { readIdle = old }
}

// MaxLookups is the number of account lookups that run at once.
const MaxLookups = maxLookups

// MaxAccountChanges is the number of suspensions and reactivations that run at
// once.
const MaxAccountChanges = maxAccountChanges

// MaxSignerRequests is the number of requests about signer keys that run at once.
const MaxSignerRequests = maxSignerRequests

// MaxListed is the number of names that a list of all repositories looks up, and
// MaxLists the number of those lists that run at once.
const (
	MaxListed = maxListed
	MaxLists  = maxLists

	// ListLookups is the number of lookups that one list runs at once, and
	// MaxListedBranch the longest default branch in it.
	ListLookups     = listLookups
	MaxListedBranch = maxListedBranch
)

// SetListWait changes the wait for a turn to list all repositories until the
// returned function runs.
func SetListWait(d time.Duration) (restore func()) {
	old := listWait
	listWait = d
	return func() { listWait = old }
}

// SetReadWait changes the wait for a read slot, an account lookup slot or an
// account change slot until the returned function runs.
func SetReadWait(d time.Duration) (restore func()) {
	old := readWait
	readWait = d
	return func() { readWait = old }
}

// ReadWaits returns a channel that gets a value whenever a read finds no free
// slot and starts to wait. Call it before starting the test's server, because
// cleanups run in reverse order and the server must close before the timer is
// restored.
func ReadWaits(t *testing.T) <-chan struct{} {
	t.Helper()
	waits := make(chan struct{}, 1)
	old := newReadTimer
	newReadTimer = func(d time.Duration) *time.Timer {
		timer := old(d)
		select {
		case waits <- struct{}{}:
		default:
		}
		return timer
	}
	t.Cleanup(func() { newReadTimer = old })
	return waits
}

// SetMaxWaiting changes the bound on the responses that wait for their clients
// until the returned function runs.
func SetMaxWaiting(n int64) (restore func()) {
	old := maxWaiting
	maxWaiting = n
	return func() { maxWaiting = old }
}
