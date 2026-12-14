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
