package gitexec_test

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/KimNorgaard/margit/internal/gitexec"
)

// TestMain lets the test binary run as the git-sandbox subcommand and as the
// probe that the sandbox runs in place of git.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "git-sandbox":
			_, _ = fmt.Fprintln(os.Stderr, gitexec.Sandbox(os.Args[2:]))
			os.Exit(1) //nolint:forbidigo // the test binary is the subcommand here
		case "probe":
			os.Exit(probe(os.Args[2], os.Args[3:])) //nolint:forbidigo // the test binary is the probe here
		}
	}
	m.Run()
}

// probe does one action that the sandbox may deny. It exits 0 when the action
// succeeds.
func probe(action string, args []string) int {
	var err error
	switch action {
	case "read":
		_, err = os.ReadFile(args[0])
	case "write":
		err = os.WriteFile(args[0], []byte("x"), 0o600)
	case "symlink":
		err = os.Symlink("target", args[0])
	case "exec":
		err = exec.Command(args[0]).Run() //nolint:noctx // A probe has no context.
	case "environ":
		_, err = os.ReadFile(fmt.Sprintf("/proc/%d/environ", os.Getppid()))
	case "dial":
		var c net.Conn
		if c, err = net.Dial("unix", args[0]); err == nil { //nolint:noctx // A probe has no context.
			_ = c.Close()
		}
	case "socket":
		family := map[string]int{"inet": syscall.AF_INET, "unix": syscall.AF_UNIX}[args[0]]
		var fd int
		if fd, err = syscall.Socket(family, syscall.SOCK_STREAM, 0); err == nil {
			_ = syscall.Close(fd)
		}
	case "rlimits":
		for _, r := range []int{syscall.RLIMIT_CPU, syscall.RLIMIT_DATA, syscall.RLIMIT_NOFILE} {
			var l syscall.Rlimit
			if err = syscall.Getrlimit(r, &l); err != nil {
				break
			}
			_, _ = fmt.Fprintln(os.Stdout, l.Cur, l.Max)
		}
	default:
		err = fmt.Errorf("unknown probe %q", action)
	}
	if err != nil {
		_, _ = fmt.Fprintln(os.Stdout, err)
		return 1
	}
	return 0
}

const (
	testCPU    = 60
	testMemory = 1 << 30
)

// sandboxed runs the probe action through the git-sandbox subcommand with
// flags and returns its output.
func sandboxed(t *testing.T, flags []string, action ...string) (string, error) {
	t.Helper()
	args := append([]string{"git-sandbox", "-max-cpu", strconv.Itoa(testCPU), "-max-memory", strconv.Itoa(testMemory)}, flags...)
	args = append(append(args, "--", os.Args[0], "probe"), action...)
	out, err := exec.CommandContext(t.Context(), os.Args[0], args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func TestSandboxLimits(t *testing.T) {
	out, err := sandboxed(t, nil, "rlimits")
	if err != nil {
		t.Fatalf("probe: %v: %s", err, out)
	}
	var cpu, data, files [2]uint64
	if _, err := fmt.Sscan(out, &cpu[0], &cpu[1], &data[0], &data[1], &files[0], &files[1]); err != nil {
		t.Fatalf("parse %q: %v", out, err)
	}
	if cpu[1] != testCPU || files[1] > 4096 {
		t.Fatalf("hard limits cpu %d, nofile %d, want %d, at most 4096", cpu[1], files[1], testCPU)
	}
	if runtime.GOOS == "linux" && data[1] != testMemory {
		t.Fatalf("hard limit data %d, want %d", data[1], testMemory)
	}
	for _, l := range [][2]uint64{cpu, data, files} {
		if l[0] > l[1] {
			t.Fatalf("soft limit %d above hard limit %d", l[0], l[1])
		}
	}
}

func TestSandboxArgs(t *testing.T) {
	dir := t.TempDir()
	limits := []string{"-max-cpu", "1", "-max-memory", "1"}
	for _, args := range [][]string{
		append([]string{"-read", dir, "-write", dir}, append(limits, "--", "git")...),
		{"-max-cpu", "1", "--", "git"},
		{"-max-memory", "1", "--", "git"},
		limits,
		append([]string{"-unknown"}, append(limits, "--", "git")...),
		append(limits, "--", filepath.Join(dir, "missing")),
	} {
		if err := gitexec.Sandbox(args); err == nil || !strings.HasPrefix(err.Error(), "git-sandbox: ") {
			t.Errorf("Sandbox %q = %v, want a git-sandbox error", args, err)
		}
	}
}

// TestSandboxExitsOnError checks that the subcommand runs nothing when it
// can't start the command.
func TestSandboxExitsOnError(t *testing.T) {
	out, err := sandboxed(t, []string{"-read", t.TempDir(), "-write", t.TempDir()}, "rlimits")
	if err == nil || !strings.Contains(out, "exclusive") {
		t.Fatalf("sandbox = %v: %s, want an error", err, out)
	}
}
