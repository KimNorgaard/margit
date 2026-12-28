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
