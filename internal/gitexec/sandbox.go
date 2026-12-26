package gitexec

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"syscall"
)

// maxFiles is git's RLIMIT_NOFILE.
const maxFiles = 4096

// SandboxFailed is the exit status of the git-sandbox subcommand when it can't
// start git. git doesn't use it, and callers read git's status 1 as an answer.
const SandboxFailed = 125

// sandbox is the parsed command line of the git-sandbox subcommand.
type sandbox struct {
	read, write, hooks string
	maxCPU, maxMemory  uint64
	argv               []string
}

// Sandbox runs the git-sandbox subcommand with args, the arguments after its
// name. It restricts the process and replaces it with the command after "--",
// so Sandbox returns only an error. See docs/adr/0049-git-sandbox.md.
//
// On Linux it applies rlimits, then a seccomp filter, then a Landlock domain.
// Elsewhere it applies only the rlimits.
func Sandbox(args []string) error {
	s, err := parseSandbox(args)
	if err != nil {
		return err
	}
	path, err := exec.LookPath(s.argv[0])
	if err != nil {
		return fmt.Errorf("git-sandbox: %w", err)
	}

	// no_new_privs, the seccomp filter and the Landlock domain apply to the
	// calling thread only, so the thread that applies them must call execve.
	runtime.LockOSThread()
	if err := s.limit(); err != nil {
		return err
	}
	if err := s.restrict(); err != nil {
		return err
	}
	return fmt.Errorf("git-sandbox: exec %s: %w", path, syscall.Exec(path, s.argv, os.Environ())) // #nosec G204 -- Runner.Command always runs git. A manual git-sandbox call runs its command with the caller's privileges, without elevation.
}

func parseSandbox(args []string) (*sandbox, error) {
	var s sandbox
	fs := flag.NewFlagSet("git-sandbox", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&s.read, "read", "", "directory git may read")
	fs.StringVar(&s.write, "write", "", "directory git may read and write")
	fs.StringVar(&s.hooks, "hooks", "", "directory of git's hooks, next to hook.sock")
	fs.Uint64Var(&s.maxCPU, "max-cpu", 0, "RLIMIT_CPU in seconds")
	fs.Uint64Var(&s.maxMemory, "max-memory", 0, "RLIMIT_DATA in bytes")
	if err := fs.Parse(args); err != nil {
		return nil, fmt.Errorf("git-sandbox: %w", err)
	}
	switch {
	case s.read != "" && s.write != "":
		return nil, errors.New("git-sandbox: -read and -write are exclusive")
	case s.maxCPU == 0 || s.maxMemory == 0:
		return nil, errors.New("git-sandbox: -max-cpu and -max-memory are required")
	case fs.NArg() == 0:
		return nil, errors.New("git-sandbox: no command after the flags")
	}
	s.argv = fs.Args()
	return &s, nil
}

// limit lowers git's rlimits. It never raises one, which would fail without
// privileges.
func (s *sandbox) limit() error {
	type rlimit struct {
		name     string
		resource int
		max      uint64
	}
	limits := []rlimit{{"RLIMIT_CPU", syscall.RLIMIT_CPU, s.maxCPU}, {"RLIMIT_NOFILE", syscall.RLIMIT_NOFILE, maxFiles}}
	if limitData {
		limits = append(limits, rlimit{"RLIMIT_DATA", syscall.RLIMIT_DATA, s.maxMemory})
	}
	for _, l := range limits {
		var r syscall.Rlimit
		if err := syscall.Getrlimit(l.resource, &r); err != nil {
			return fmt.Errorf("git-sandbox: get %s: %w", l.name, err)
		}
		r.Max = min(r.Max, l.max)
		r.Cur = min(r.Cur, r.Max)
		if err := syscall.Setrlimit(l.resource, &r); err != nil {
			return fmt.Errorf("git-sandbox: set %s: %w", l.name, err)
		}
	}
	return nil
}
