package markup

import "syscall"

// maxCPU is in seconds. It ends a child whose parent is gone.
const maxCPU = 2

// limitProcess sets the hard limits too, because Go ignores the signal that the
// soft limit on CPU time sends.
func limitProcess() error {
	if err := syscall.Setrlimit(syscall.RLIMIT_CPU, &syscall.Rlimit{Cur: maxCPU, Max: maxCPU}); err != nil {
		return err
	}
	return syscall.Setrlimit(syscall.RLIMIT_DATA, &syscall.Rlimit{Cur: maxData, Max: maxData})
}
