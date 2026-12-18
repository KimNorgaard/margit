package gitexec

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// onRestrictedThread runs f on a thread that s restricts, in the test process,
// where coverage and mutation testing see restrict. TestSandboxLayers runs the
// same checks through the subcommand. The goroutine exits still locked, so
// the runtime ends the thread instead of reusing it.
func onRestrictedThread(t *testing.T, s *sandbox, f func() error) error {
	t.Helper()
	errc := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		if err := s.restrict(); err != nil {
			t.Errorf("restrict: %v", err)
			errc <- nil
			return
		}
		errc <- f()
	}()
	return <-errc
}

func TestRestrict(t *testing.T) {
	readDir, writeDir, outside := t.TempDir(), t.TempDir(), t.TempDir()
	for _, dir := range []string{readDir, writeDir, outside} {
		if err := os.WriteFile(filepath.Join(dir, "file"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := &sandbox{read: readDir}
	write := &sandbox{write: writeDir}
	socket := func(family int) func() error {
		return func() error {
			fd, err := syscall.Socket(family, syscall.SOCK_STREAM, 0)
			if err == nil {
				_ = syscall.Close(fd)
			}
			return err
		}
	}
	for _, tc := range []struct {
		name string
		s    *sandbox
		f    func() error
		want error
	}{
		{"read under -read", read, func() error { _, err := os.ReadFile(filepath.Join(readDir, "file")); return err }, nil},
		{"read outside", read, func() error { _, err := os.ReadFile(filepath.Join(outside, "file")); return err }, syscall.EACCES},
		{"write under -read", read, func() error { return os.WriteFile(filepath.Join(readDir, "new"), nil, 0o600) }, syscall.EACCES},
		{"write under -write", write, func() error { return os.WriteFile(filepath.Join(writeDir, "new"), nil, 0o600) }, nil},
		{"rename under -write", write, func() error { return os.Rename(filepath.Join(writeDir, "file"), filepath.Join(writeDir, "moved")) }, nil},
		{"write outside", write, func() error { return os.WriteFile(filepath.Join(outside, "new"), nil, 0o600) }, syscall.EACCES},
		{"symlink under -write", write, func() error { return os.Symlink("target", filepath.Join(writeDir, "link")) }, syscall.EACCES},
		{"FIFO under -write", write, func() error { return syscall.Mkfifo(filepath.Join(writeDir, "fifo"), 0o600) }, syscall.EACCES},
		{"read /usr", read, func() error { _, err := os.ReadDir("/usr"); return err }, nil},
		{"read /etc", read, func() error { _, err := os.ReadDir("/etc"); return err }, syscall.EACCES},
		{"AF_UNIX socket", read, socket(syscall.AF_UNIX), nil},
		{"AF_INET socket", read, socket(syscall.AF_INET), syscall.EPERM},
		{"AF_INET6 socket", read, socket(syscall.AF_INET6), syscall.EPERM},
		{"io_uring_setup", read, func() error {
			if _, _, errno := unix.Syscall(unix.SYS_IO_URING_SETUP, 1, 0, 0); errno != 0 {
				return errno
			}
			return nil
		}, syscall.EPERM},
	} {
		// The kernel or a container's own filter may refuse io_uring_setup
		// with EPERM, which would hide a missing rule. Unrestricted, a NULL
		// params pointer gets EFAULT.
		if tc.name == "io_uring_setup" {
			if _, _, errno := unix.Syscall(unix.SYS_IO_URING_SETUP, 1, 0, 0); errno != unix.EFAULT {
				t.Logf("io_uring_setup: %v without the sandbox, so its case is skipped", errno)
				continue
			}
		}
		if err := onRestrictedThread(t, tc.s, tc.f); !errors.Is(err, tc.want) && (tc.want != nil || err != nil) {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
	}
}

func TestHandledFS(t *testing.T) {
	for _, tc := range []struct {
		abi  int
		want uint64
	}{
		{1, fsABI1},
		{2, fsABI1 | unix.LANDLOCK_ACCESS_FS_REFER},
		{4, fsABI1 | unix.LANDLOCK_ACCESS_FS_REFER | unix.LANDLOCK_ACCESS_FS_TRUNCATE},
		{5, fsABI1 | unix.LANDLOCK_ACCESS_FS_REFER | unix.LANDLOCK_ACCESS_FS_TRUNCATE | unix.LANDLOCK_ACCESS_FS_IOCTL_DEV},
		{9, fsABI1 | unix.LANDLOCK_ACCESS_FS_REFER | unix.LANDLOCK_ACCESS_FS_TRUNCATE | unix.LANDLOCK_ACCESS_FS_IOCTL_DEV | unix.LANDLOCK_ACCESS_FS_RESOLVE_UNIX},
	} {
		if got := handledFS(tc.abi); got != tc.want {
			t.Errorf("handledFS(%d) = %#x, want %#x", tc.abi, got, tc.want)
		}
	}
}

// TestAddRuleMissingPath checks that a path that doesn't exist gets no rule,
// which leaves it denied, instead of failing the sandbox.
func TestAddRuleMissingPath(t *testing.T) {
	if err := addRule(-1, filepath.Join(t.TempDir(), "missing"), readRights); err != nil {
		t.Fatal(err)
	}
	if err := addRule(-1, t.TempDir(), readRights); err == nil {
		t.Fatal("addRule added a rule to a ruleset that isn't open")
	}
}
