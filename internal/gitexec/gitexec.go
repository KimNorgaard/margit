// Package gitexec runs git child processes.
// See docs/adr/0017-clone-and-fetch.md and docs/adr/0019-push.md.
package gitexec

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

const maxStderr = 64 << 10

// waitDelay bounds how long Wait waits for git's pipes to close after git
// exits or ctx ends. A process that escaped the group can hold them forever.
// It is long because git can exit while a slow client still drains the last
// pipe buffer of output.
var waitDelay = time.Minute

// Command returns a git command with args. env adds variables to an
// environment built from scratch, because the server's holds the store
// credentials.
//
// git runs in its own process group, and the whole group is killed when ctx
// ends. Run also kills it after git exits. upload-pack starts pack-objects,
// which must not outlive the cache lock.
func Command(ctx context.Context, env []string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_NO_REPLACE_OBJECTS=1"}, env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = waitDelay
	return cmd
}

// Run runs cmd and kills its process group once git exits, so a child such as
// pack-objects can't outlive a parent that died on its own. Its error holds the
// first 64 KiB of git's stderr.
func Run(cmd *exec.Cmd) error {
	var stderr capped
	cmd.Stderr = &stderr
	err := cmd.Run()
	if cmd.Process != nil {
		// ESRCH means the group is already gone. Wait has reaped git, so the
		// ID is free once the group is empty, but another group can take it
		// only after the PID space wraps between the reap and this kill.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if err != nil {
		return fmt.Errorf("gitexec: %v: %w: %s", cmd.Args[1:], err, bytes.TrimSpace(stderr.Bytes()))
	}
	return nil
}

// capped keeps the first maxStderr bytes written to it.
type capped struct{ bytes.Buffer }

func (c *capped) Write(p []byte) (int, error) {
	if n := maxStderr - c.Len(); n > 0 {
		c.Buffer.Write(p[:min(len(p), n)])
	}
	return len(p), nil
}
