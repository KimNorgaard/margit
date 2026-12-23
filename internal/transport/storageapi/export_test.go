package storageapi

import "time"

// SetGitTimeout sets the bound on a request's git work.
func SetGitTimeout(d time.Duration) (restore func()) {
	old := gitTimeout
	gitTimeout = d
	return func() { gitTimeout = old }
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

// SetReadWait changes the wait for a read slot, an account lookup slot or an
// account change slot until the returned function runs.
func SetReadWait(d time.Duration) (restore func()) {
	old := readWait
	readWait = d
	return func() { readWait = old }
}

// SetMaxWaiting changes the bound on the responses that wait for their clients
// until the returned function runs.
func SetMaxWaiting(n int64) (restore func()) {
	old := maxWaiting
	maxWaiting = n
	return func() { maxWaiting = old }
}
