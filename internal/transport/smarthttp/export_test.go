package smarthttp

import "time"

// SetMaxPush lowers the push body limit until the returned function runs.
func SetMaxPush(n int64) (restore func()) {
	old := maxPush
	maxPush = n
	return func() { maxPush = old }
}

// SetPushWait changes the wait for a push slot until the returned function
// runs.
func SetPushWait(d time.Duration) (restore func()) {
	old := pushWait
	pushWait = d
	return func() { pushWait = old }
}

// SetReadIdle changes the request body's idle deadline until the returned
// function runs.
func SetReadIdle(d time.Duration) (restore func()) {
	old := readIdle
	readIdle = d
	return func() { readIdle = old }
}

// AtomicPush exposes atomicPush to the fuzz target.
var AtomicPush = atomicPush

// SetReadWait changes the wait for a read slot until the returned function
// runs.
func SetReadWait(d time.Duration) (restore func()) {
	old := readWait
	readWait = d
	return func() { readWait = old }
}
