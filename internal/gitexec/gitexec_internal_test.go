package gitexec

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestCappedStderr(t *testing.T) {
	var c Stderr
	p := bytes.Repeat([]byte("x"), 40<<10)
	for range 3 {
		if n, err := c.Write(p); n != len(p) || err != nil {
			t.Fatalf("Write = %d, %v", n, err)
		}
	}
	if len(c.String()) != maxStderr {
		t.Fatalf("kept %d bytes, want %d", len(c.String()), maxStderr)
	}
}

func TestWaitDelay(t *testing.T) {
	defer func(d time.Duration) { waitDelay = d }(waitDelay)
	waitDelay = 100 * time.Millisecond

	// The background sleep keeps stderr open after git exits.
	pidFile := filepath.Join(t.TempDir(), "pid")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\nsleep 300 &\necho $! > "+pidFile+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Cleanup(func() {
		if b, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})

	done := make(chan error, 1)
	r := &Runner{Exe: "/bin/sh", MaxCPU: time.Minute, MaxMemory: 1 << 30}
	cmd := r.Command(t.Context(), "", NoAccess, nil, "version")
	// sh runs the git on PATH as a script, given the sandbox's arguments.
	cmd.Args = []string{"/bin/sh", "-c", "exec git version"}
	go func() { done <- Run(cmd) }()
	select {
	case err := <-done:
		if !errors.Is(err, exec.ErrWaitDelay) {
			t.Fatalf("Run = %v, want ErrWaitDelay", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run blocked on a pipe held by a surviving child")
	}
}
