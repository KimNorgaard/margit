// Package clocktest builds time readings for tests of clock-dependent code.
package clocktest

import (
	"time"
	"unsafe"
)

// Suspend returns t with its wall reading moved by d and its monotonic reading
// kept, as a reading taken after a VM suspend of d would be. t must carry a
// monotonic reading, and d is truncated to whole seconds.
//
// The time package offers no way to build such a reading, so Suspend edits
// time.Time's unexported layout. Its test fails if that layout changes.
func Suspend(t time.Time, d time.Duration) time.Time {
	p := (*struct {
		wall uint64
		ext  int64
		loc  *time.Location
	})(unsafe.Pointer(&t)) //nolint:gosec // G103: Only tests use this, and its own test fails if the layout changes.

	// With a monotonic reading, wall holds the seconds since 1885 in bits 30
	// to 62.
	p.wall += uint64(d/time.Second) << 30 //nolint:gosec // G115: a negative d wraps, which subtracts.
	return t
}
