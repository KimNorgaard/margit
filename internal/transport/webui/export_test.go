package webui

import "time"

// MaxHomes is the number of front pages that hold a page slot at once.
const MaxHomes = maxHomes

// SetHomeWait changes the wait for the list on the front page until the returned
// function runs.
func SetHomeWait(d time.Duration) (restore func()) {
	old := homeWait
	homeWait = d
	return func() { homeWait = old }
}

// SetWaitingWait does the same for the pull requests that wait for the visitor.
func SetWaitingWait(d time.Duration) (restore func()) {
	old := waitingWait
	waitingWait = d
	return func() { waitingWait = old }
}
