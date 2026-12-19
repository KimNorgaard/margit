package hook

import "time"

// SetRequestWait changes the wait for a request until the returned function
// runs.
func SetRequestWait(d time.Duration) (restore func()) {
	old := requestWait
	requestWait = d
	return func() { requestWait = old }
}
