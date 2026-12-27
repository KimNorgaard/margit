package reviewpage

import "time"

// SetReadWait sets the bound on a wait for a read slot.
func SetReadWait(d time.Duration) (restore func()) {
	old := readWait
	readWait = d
	return func() { readWait = old }
}

// SetFormWait sets the bound on the wait for a form.
func SetFormWait(d time.Duration) (restore func()) {
	old := formWait
	formWait = d
	return func() { formWait = old }
}

// SetCheckWait sets the bound on the form and the first access check together.
func SetCheckWait(d time.Duration) (restore func()) {
	old := checkWait
	checkWait = d
	return func() { checkWait = old }
}
