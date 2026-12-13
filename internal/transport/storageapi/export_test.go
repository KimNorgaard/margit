package storageapi

import "time"

// SetGitTimeout sets the bound on a request's git work.
func SetGitTimeout(d time.Duration) (restore func()) {
	old := gitTimeout
	gitTimeout = d
	return func() { gitTimeout = old }
}
