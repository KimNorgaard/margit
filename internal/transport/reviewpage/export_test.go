package reviewpage

import "time"

// SetReadWait sets the bound on a wait for a read slot.
func SetReadWait(d time.Duration) (restore func()) {
	old := readWait
	readWait = d
	return func() { readWait = old }
}
