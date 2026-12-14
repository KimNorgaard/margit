//go:build !linux

package gitexec

// limitData is false because macOS counts the Go runtime's address space
// reservations as data and refuses an RLIMIT_DATA below about 1 TiB.
const limitData = false

// restrict does nothing outside Linux, which has neither seccomp nor Landlock.
// margit-store ships for Linux only, so this serves tests on other systems.
func (s *sandbox) restrict() error { return nil }
