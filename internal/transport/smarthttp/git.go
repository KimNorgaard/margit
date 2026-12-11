package smarthttp

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"syscall"
)

const maxStderr = 64 << 10

var gitProtocol = regexp.MustCompile(`^[A-Za-z0-9=:._-]{1,256}$`)

// git runs git upload-pack --stateless-rpc on gitDir, with extra as an
// additional flag when it isn't empty.
func (h *handler) git(r *http.Request, gitDir string, stdin io.Reader, stdout io.Writer, extra string) error {
	args := []string{"upload-pack", "--stateless-rpc"}
	if extra != "" {
		args = append(args, extra)
	}
	cmd := exec.CommandContext(r.Context(), "git", append(args, gitDir)...) //nolint:gosec // fixed arguments, and gitDir comes from the cache

	// git gets none of the server's environment, which holds the store
	// credentials.
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
	if p := r.Header.Get("Git-Protocol"); gitProtocol.MatchString(p) {
		cmd.Env = append(cmd.Env, "GIT_PROTOCOL="+p)
	}

	// upload-pack starts pack-objects, which must not outlive the cache lock,
	// so a canceled request kills the whole process group.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }

	var stderr capped
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("smarthttp: git %v: %w: %s", args, err, bytes.TrimSpace(stderr.Bytes()))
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
