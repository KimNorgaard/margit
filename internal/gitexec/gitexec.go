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
)

const maxStderr = 64 << 10

// Command returns a git command with args. env adds variables to an
// environment built from scratch, because the server's holds the store
// credentials.
//
// git runs in its own process group, and the whole group is killed when ctx
// ends. upload-pack starts pack-objects, which must not outlive the cache
// lock.
func Command(ctx context.Context, env []string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_NO_REPLACE_OBJECTS=1"}, env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	return cmd
}

// Run runs cmd. Its error holds the first 64 KiB of git's stderr.
func Run(cmd *exec.Cmd) error {
	var stderr capped
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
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
