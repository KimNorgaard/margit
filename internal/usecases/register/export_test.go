package register

import "time"

// SetPrepareTimeout sets the bound on what an attempt does before its commit.
func SetPrepareTimeout(d time.Duration) (restore func()) {
	old := prepareTimeout
	prepareTimeout = d
	return func() { prepareTimeout = old }
}
