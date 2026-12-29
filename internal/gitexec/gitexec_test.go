package gitexec_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/gitexec"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/metrics"
)

// fakeGit puts a git script first on PATH.
func fakeGit(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestEnvironment(t *testing.T) {
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	envFile := filepath.Join(t.TempDir(), "env")
	fakeGit(t, fmt.Sprintf("env > %s\n", envFile))
	if err := gitexec.Run(gitexectest.PassThrough(t).Command(t.Context(), "", gitexec.NoAccess, []string{"EXTRA=1"}, "version")); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for line := range strings.Lines(string(b)) {
		name, _, _ := strings.Cut(line, "=")
		// The shell running the script sets these itself.
		if !slices.Contains([]string{"PWD", "SHLVL", "_", "OLDPWD"}, name) {
			got = append(got, strings.TrimSpace(line))
		}
	}
	slices.Sort(got)
	want := []string{
		"EXTRA=1",
		"GIT_CONFIG_COUNT=3", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_KEY_0=core.bigFileThreshold", "GIT_CONFIG_KEY_1=pack.windowMemory", "GIT_CONFIG_KEY_2=pack.threads",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_VALUE_0=50m", "GIT_CONFIG_VALUE_1=100m", "GIT_CONFIG_VALUE_2=4",
		"GIT_NO_REPLACE_OBJECTS=1", "PATH=" + os.Getenv("PATH"),
	}
	if !slices.Equal(got, want) {
		t.Fatalf("git environment = %q, want %q", got, want)
	}
}

func TestRunError(t *testing.T) {
	fakeGit(t, "echo boom >&2\nexit 3\n")
	err := gitexec.Run(gitexectest.PassThrough(t).Command(t.Context(), "", gitexec.NoAccess, nil, "status"))
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 3 || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("Run = %v, want exit 3 with stderr", err)
	}
}

// Run's error holds only the first 64 KiB of a longer stderr, and Run reads the
// rest. The script exits 4 if a write to stderr fails, as it does when Run
// closes the pipe at the limit.
func TestRunErrorCapped(t *testing.T) {
	fakeGit(t, "{ head -c 65536 /dev/zero | tr '\\0' a && head -c 200000 /dev/zero | tr '\\0' b; } >&2 || exit 4\nexit 3\n")
	err := gitexec.Run(gitexectest.PassThrough(t).Command(t.Context(), "", gitexec.NoAccess, nil, "status"))
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 3 {
		t.Fatalf("Run failed with %T (%v), want exit status 3", err, exit)
	}
	if msg := err.Error(); !strings.HasSuffix(msg, ": "+strings.Repeat("a", 64<<10)) {
		t.Fatalf("Run's error has %d bytes and doesn't end with the first 64 KiB of stderr", len(msg))
	}
}

// A git that prints past a Buffer's limit fails Run, whether the broken pipe
// kills it or it exits 0 anyway.
func TestBuffer(t *testing.T) {
	for _, script := range []string{
		"head -c 100000 /dev/zero\n",
		"trap '' PIPE\nhead -c 100000 /dev/zero 2>/dev/null\nexit 0\n",
	} {
		fakeGit(t, script)
		out := gitexec.NewBuffer(10)
		cmd := gitexectest.PassThrough(t).Command(t.Context(), "", gitexec.NoAccess, nil, "version")
		cmd.Stdout = out
		if err := gitexec.Run(cmd); err == nil {
			t.Errorf("%q: Run succeeded with %d bytes held", script, len(out.Bytes()))
		}
		if len(out.Bytes()) > 10 {
			t.Errorf("%q: Buffer holds %d bytes, want at most 10", script, len(out.Bytes()))
		}
	}

	fakeGit(t, "printf 0123456789\n")
	out := gitexec.NewBuffer(10)
	cmd := gitexectest.PassThrough(t).Command(t.Context(), "", gitexec.NoAccess, nil, "version")
	cmd.Stdout = out
	if err := gitexec.Run(cmd); err != nil || string(out.Bytes()) != "0123456789" {
		t.Fatalf("Run = %v with %q, want the 10 bytes", err, out.Bytes())
	}
	if _, err := out.Write([]byte("x")); !errors.Is(err, gitexec.ErrTooLarge) {
		t.Fatalf("Write past the limit = %v, want ErrTooLarge", err)
	}
}

func TestCapture(t *testing.T) {
	const limit = 10
	for name, tc := range map[string]struct {
		script, stdin, out string
		over               bool
		exit               int
	}{
		"under the limit":        {script: "printf 012345678", out: "012345678"},
		"at the limit":           {script: "printf 0123456789", out: "0123456789"},
		"over the limit":         {script: "printf 0123456789x", out: "0123456789", over: true},
		"over in a later write":  {script: "printf 01234; sleep 0.1; printf 56789x", out: "0123456789", over: true},
		"over and then failing":  {script: "printf 0123456789x; exit 3", out: "0123456789", over: true},
		"failing":                {script: "printf 01234; exit 3", out: "01234", exit: 3},
		"failing at the limit":   {script: "printf 0123456789; exit 3", out: "0123456789", exit: 3},
		"stdin":                  {script: "cat", stdin: "in", out: "in"},
		"stdin and over a limit": {script: "cat", stdin: "0123456789x", out: "0123456789", over: true},
	} {
		t.Run(name, func(t *testing.T) {
			fakeGit(t, tc.script+"\n")
			r := gitexectest.PassThrough(t)
			out, over, err := gitexec.Capture(t.Context(), limit, func(ctx context.Context) *gitexec.Cmd {
				cmd := r.Command(ctx, "", gitexec.NoAccess, nil, "version")
				cmd.Stdin = strings.NewReader(tc.stdin)
				return cmd
			})
			if string(out) != tc.out || over != tc.over {
				t.Errorf("got %q, over %v, want %q, over %v", out, over, tc.out, tc.over)
			}
			exit := 0
			if ee := (*exec.ExitError)(nil); errors.As(err, &ee) {
				exit = ee.ExitCode()
			}
			if exit != tc.exit || (err != nil) != (tc.exit != 0) {
				t.Errorf("got %v, want exit status %d", err, tc.exit)
			}
		})
	}
}

// Each git prints and then hangs without another write, so no broken pipe ends it.
func TestCaptureStops(t *testing.T) {
	for name, tc := range map[string]struct {
		script string
		over   bool
	}{
		"over the limit": {"printf 0123456789x", true},
		"canceled":       {"printf 0123", false},
	} {
		t.Run(name, func(t *testing.T) {
			fakeGit(t, tc.script+"\nexec sleep 60\n")
			r := gitexectest.PassThrough(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if !tc.over {
				time.AfterFunc(time.Second, cancel)
			}
			start := time.Now()
			_, over, err := gitexec.Capture(ctx, 10, func(ctx context.Context) *gitexec.Cmd {
				return r.Command(ctx, "", gitexec.NoAccess, nil, "version")
			})
			if over != tc.over || (err == nil) != tc.over {
				t.Errorf("got over %v, %v, want over %v", over, err, tc.over)
			}
			if d := time.Since(start); d > 30*time.Second {
				t.Errorf("git ran for %v", d)
			}
		})
	}
}

func TestCancelKillsGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")

	// The background sleep stands in for pack-objects, a child of upload-pack.
	// It holds git's stderr, so Run returns in time only if Cancel kills it.
	fakeGit(t, fmt.Sprintf("sleep 300 &\necho $! > %s\nwait\n", pidFile))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	cmd := gitexectest.PassThrough(t).Command(ctx, "", gitexec.NoAccess, nil, "upload-pack")
	go func() { done <- gitexec.Run(cmd) }()

	var pid int
	waitFor(t, func() bool {
		b, err := os.ReadFile(pidFile)
		pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil && pid > 0
	})
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Run succeeded after cancel")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run still running after cancel")
	}
	waitFor(t, func() bool { return syscall.Kill(pid, 0) != nil })
}

func TestExitKillsGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	t.Cleanup(func() {
		if b, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})

	// git exits while its child keeps running, as when the OOM killer takes
	// upload-pack and leaves pack-objects behind.
	fakeGit(t, fmt.Sprintf("sleep 300 >/dev/null 2>&1 &\necho $! > %s\n", pidFile))
	r := gitexectest.PassThrough(t)

	// A histogram without the label command panics, which shows that the kill waits for
	// no metric.
	r.Seconds = metrics.NewRegistry().Histogram("git_seconds", "Git.", metrics.DefBuckets)
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the run recorded no time")
			}
		}()
		_ = gitexec.Run(r.Command(t.Context(), "", gitexec.NoAccess, nil, "upload-pack"))
	}()
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return syscall.Kill(pid, 0) != nil })
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
	}
}

// git inherits only stdin, stdout and stderr, so it can't reach the server's
// other files and sockets.
func TestInheritsOnlyStdio(t *testing.T) {
	f, err := os.Open(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	out := filepath.Join(t.TempDir(), "fds")

	// exec drops the shell's own descriptor for the script.
	fakeGit(t, fmt.Sprintf("exec ls /dev/fd/ > '%s'\n", out))
	list := func(run func() error) []int {
		t.Helper()
		if err := run(); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		// A CI runner can pass descriptors of its own to every child, and ls
		// sorts names as text, so 142 would come before 2.
		names := strings.Fields(string(b))
		fds := make([]int, 0, len(names))
		for _, f := range names {
			n, err := strconv.Atoi(f)
			if err != nil {
				t.Fatal(err)
			}
			fds = append(fds, n)
		}
		slices.Sort(fds)
		return fds
	}
	got := list(func() error {
		return gitexec.Run(gitexectest.PassThrough(t).Command(t.Context(), "", gitexec.NoAccess, nil, "version"))
	})

	// ls opens descriptors of its own to read the listing, one on Linux and
	// two on macOS, so a bare child with only stdio gives the baseline.
	want := list(exec.CommandContext(t.Context(), "git", "version").Run)
	if !slices.Equal(got, want) || len(want) < 3 || !slices.Equal(want[:3], []int{0, 1, 2}) {
		t.Fatalf("git's open descriptors = %v, want %v", got, want)
	}
}

func TestOpen(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := gitexec.Open(dir, "file")
	if err != nil {
		t.Fatalf("Open regular file: %v", err)
	}
	_ = f.Close()

	if err := os.Symlink("file", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	sockDir, err := os.MkdirTemp("", "s") //nolint:usetesting // t.TempDir is too long for sun_path.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", filepath.Join(sockDir, "sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	for _, tc := range []struct{ dir, name string }{{dir, "link"}, {dir, "fifo"}, {dir, "sub"}, {sockDir, "sock"}} {
		if _, err := gitexec.Open(tc.dir, tc.name); !errors.Is(err, gitexec.ErrNotRegular) {
			t.Errorf("Open %s = %v, want ErrNotRegular", tc.name, err)
		}
	}

	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "file"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "escape")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"escape/file", "../" + filepath.Base(outside) + "/file"} {
		if f, err := gitexec.Open(dir, name); err == nil {
			_ = f.Close()
			t.Errorf("Open %s outside dir succeeded", name)
		}
	}
	if _, err := gitexec.Open(dir, "missing"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Open missing = %v, want ErrNotExist", err)
	}
}

// TestCallerStderr checks that a caller can read git's stderr when git exits 0.
func TestCallerStderr(t *testing.T) {
	fakeGit(t, "echo warned >&2\n")
	var stderr strings.Builder
	cmd := gitexectest.PassThrough(t).Command(t.Context(), "", gitexec.NoAccess, nil, "version")
	cmd.Stderr = &stderr
	if err := gitexec.Run(cmd); err != nil || stderr.String() != "warned\n" {
		t.Fatalf("Run = %v, stderr %q", err, stderr.String())
	}
}

// Every process that started is recorded once, whether it succeeds, fails or is killed.
func TestSeconds(t *testing.T) {
	fakeGit(t, "case $1 in log) exit 1;; diff) sleep 300;; esac\n")
	r := gitexectest.PassThrough(t)
	r.Seconds = metrics.NewRegistry().Histogram("git_seconds", "Git.", metrics.DefBuckets, "command")
	if err := gitexec.Run(r.Command(t.Context(), "", gitexec.NoAccess, nil, "rev-parse")); err != nil {
		t.Fatal(err)
	}
	if err := gitexec.Run(r.Command(t.Context(), "", gitexec.NoAccess, nil, "log")); err == nil {
		t.Fatal("a failing git succeeded")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	cmd := r.Command(ctx, "", gitexec.NoAccess, nil, "diff")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := gitexec.Wait(cmd); err == nil {
		t.Fatal("a killed git succeeded")
	}
	missing := *r
	missing.Exe = filepath.Join(t.TempDir(), "missing")
	if err := gitexec.Run(missing.Command(t.Context(), "", gitexec.NoAccess, nil, "fsck")); err == nil {
		t.Fatal("a missing binary ran")
	}
	for command, want := range map[string]uint64{"rev-parse": 1, "log": 1, "diff": 1, "fsck": 0, "other": 0} {
		if got := r.Seconds.Count(command); got != want {
			t.Errorf("%d runs of %s, want %d", got, command, want)
		}
	}
}
