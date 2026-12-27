package pulls

import "time"

var (
	CommitNotSent = commitNotSent
	StoredReceipt = MergeOperation.receipt
)

const SelectPending = selectPending

// SetEvery shortens the wait between rounds and the first backoff.
func (r *MergeRecovery) SetEvery(d time.Duration) { r.every = d }
