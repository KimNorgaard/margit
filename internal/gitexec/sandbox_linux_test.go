package gitexec_test

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// landlockABI returns the kernel's Landlock ABI version. A kernel without
// Landlock fails the test, as it fails the subcommand.
func landlockABI(t *testing.T) int {
	t.Helper()
	abi, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	if errno != 0 {
		t.Fatalf("Landlock unavailable: %v", errno)
	}
	return int(abi)
}

func TestSandboxLayers(t *testing.T) {
	abi := landlockABI(t)
	readDir, writeDir, outside := t.TempDir(), t.TempDir(), t.TempDir()
	for _, dir := range []string{readDir, writeDir, outside} {
		if err := os.WriteFile(filepath.Join(dir, "file"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	run := t.TempDir()
	hooks := filepath.Join(run, "hooks")
	if err := os.Mkdir(hooks, 0o700); err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(hooks, "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	listen := func(path string) {
		ln, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
	}
	sock, otherSock := filepath.Join(run, "hook.sock"), filepath.Join(outside, "other.sock")
	listen(sock)
	listen(otherSock)

	read := []string{"-read", readDir, "-hooks", hooks}
	write := []string{"-write", writeDir, "-hooks", hooks}
	for _, tc := range []struct {
		name   string
		flags  []string
		action []string
		ok     bool
	}{
		{"read under -read", read, []string{"read", filepath.Join(readDir, "file")}, true},
		{"read outside", read, []string{"read", filepath.Join(outside, "file")}, false},
		{"write under -read", read, []string{"write", filepath.Join(readDir, "new")}, false},
		{"overwrite under -read", read, []string{"write", filepath.Join(readDir, "file")}, false},
		{"write under -write", write, []string{"write", filepath.Join(writeDir, "new")}, true},
		{"overwrite under -write", write, []string{"write", filepath.Join(writeDir, "file")}, true},
		{"write outside", write, []string{"write", filepath.Join(outside, "new")}, false},
		{"symlink under -write", write, []string{"symlink", filepath.Join(writeDir, "link")}, false},
		{"run a hook", read, []string{"exec", hook}, true},
		{"dial hook.sock", read, []string{"dial", sock}, true},
		{"dial hook.sock, -hooks with a slash", []string{"-read", readDir, "-hooks", hooks + "/"}, []string{"dial", sock}, true},
		{"AF_UNIX socket", read, []string{"socket", "unix"}, true},
		{"AF_INET socket", read, []string{"socket", "inet"}, false},
		{"parent's environ", read, []string{"environ"}, false},
	} {
		out, err := sandboxed(t, tc.flags, tc.action...)
		if ok := err == nil; ok != tc.ok {
			t.Errorf("%s: succeeded %v, want %v: %s", tc.name, ok, tc.ok, out)
		}
	}

	// Landlock scopes abstract sockets from ABI 6 on.
	abstract := "@margit-test-" + filepath.Base(run)
	listen(abstract)
	out, err := sandboxed(t, read, "dial", abstract)
	if want := abi < 6; (err == nil) != want {
		t.Errorf("dial an abstract socket with ABI %d: succeeded %v, want %v: %s", abi, err == nil, want, out)
	}

	// Landlock restricts connecting to pathname sockets from ABI 9 on.
	out, err = sandboxed(t, read, "dial", otherSock)
	if want := abi < 9; (err == nil) != want {
		t.Errorf("dial another socket with ABI %d: succeeded %v, want %v: %s", abi, err == nil, want, out)
	}
}

// TestSandboxKeepsGroup checks that git can't leave the process group that
// Run and Cancel kill. The probe isn't a group leader, so both calls would
// succeed without the filter.
func TestSandboxKeepsGroup(t *testing.T) {
	for _, action := range []string{"setsid", "setpgid"} {
		out, err := sandboxed(t, []string{"-read", t.TempDir()}, action)
		if err == nil || !strings.Contains(out, syscall.EPERM.Error()) {
			t.Errorf("%s: %v: %s, want %v", action, err, out, syscall.EPERM)
		}
	}
}

// TestSandboxKillsX32 checks that an x32 syscall kills the process, instead
// of reaching the kernel past the filter's checks on x86-64 numbers.
func TestSandboxKillsX32(t *testing.T) {
	if runtime.GOARCH != "amd64" {
		t.Skip("x32 exists only on amd64")
	}
	out, err := sandboxed(t, []string{"-read", t.TempDir()}, "x32")
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("x32 syscall: %v, want the process killed: %s", err, out)
	}
	if ws, ok := exit.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGSYS {
		t.Fatalf("x32 syscall: %v, want SIGSYS: %s", err, out)
	}
}
