// Package gitexec runs git child processes.
// See docs/adr/0017-clone-and-fetch.md and docs/adr/0019-push.md.
package gitexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/tracing"
)

const maxStderr = 64 << 10

// ErrNotRegular is returned by Open for a path that isn't a regular file.
var ErrNotRegular = errors.New("gitexec: not a regular file")

// memoryConfig bounds the memory of git's delta search. Without it, a clone of
// a repository whose packs hold versions of one large compressible file takes
// gigabytes. git neither deltifies nor diffs a file above bigFileThreshold.
// windowMemory is per thread, and git starts one thread per core of the node,
// whatever the pod's CPU limit is. Gitaly sets the same three keys.
var memoryConfig = []string{
	"GIT_CONFIG_COUNT=3",
	"GIT_CONFIG_KEY_0=core.bigFileThreshold", "GIT_CONFIG_VALUE_0=50m",
	"GIT_CONFIG_KEY_1=pack.windowMemory", "GIT_CONFIG_VALUE_1=100m",
	"GIT_CONFIG_KEY_2=pack.threads", "GIT_CONFIG_VALUE_2=4",
}

// waitDelay bounds how long Wait waits for git's pipes to close after git
// exits or ctx ends. A process that escaped the group can hold them forever.
// It is long because git can exit while a slow client still drains the last
// pipe buffer of output.
var waitDelay = time.Minute

// Access is what git may do with the directory a command names.
type Access int

const (
	// NoAccess names no directory. It gets the hooks, so serve's startup
	// probe applies their rules too.
	NoAccess Access = iota
	// Read lets git read the directory.
	Read
	// Write lets git read and write the directory.
	Write
	// Push is Write plus the hooks directory and hook.sock, for receive-pack
	// only. git runs hooks from the repository's config too, so a command
	// that can write the repository could plant one for a later push. See
	// docs/adr/0071-git-read-paths-and-process-groups.md.
	Push
)

// Runner starts git through the git-sandbox subcommand of Exe. See
// docs/adr/0049-git-sandbox.md.
type Runner struct {
	// Exe is the margit-store executable.
	Exe string
	// Hooks is the hooks directory, next to hook.sock, which only Push and
	// NoAccess commands get. Empty means none.
	Hooks string
	// MaxCPU and MaxMemory are git's RLIMIT_CPU and RLIMIT_DATA.
	MaxCPU    time.Duration
	MaxMemory uint64

	// Seconds records how long each git process that started ran, with the label
	// command.
	Seconds *metrics.Histogram
}

// Cmd is a git process from Runner.Command. Run it with Run, or with its Start and
// then Wait of this package.
type Cmd struct {
	*exec.Cmd
	seconds *metrics.Histogram
	label   string
	started time.Time
	trace   tracing.Trace
	span    tracing.Span
}

// Start starts git.
func (c *Cmd) Start() error {
	c.started = time.Now()
	if err := c.Cmd.Start(); err != nil {
		return err
	}
	c.span = c.trace.Step("git." + c.label)
	return nil
}

// commands are the git commands that get a label value of their own.
var commands = []string{
	"cat-file", "diff", "for-each-ref", "fsck", "index-pack", "last-modified", "log", "ls-tree", "merge-base",
	"pack-objects", "receive-pack", "rev-list", "rev-parse", "upload-pack",
}

// commandLabel returns the git command in args as a label value, or other. It never
// returns another argument, because those can hold paths and refs.
func commandLabel(args []string) string {
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "-c":
			i++
		case slices.Contains(commands, args[i]):
			return args[i]
		case !strings.HasPrefix(args[i], "-"):
			return "other"
		}
	}
	return "other"
}

// Command returns a git command with args that may use dir with access. env
// adds variables to an environment built from scratch, because the server's
// holds the store credentials.
//
// git runs in its own process group, and the whole group is killed when ctx
// ends. Run and Wait also kill it after git exits. upload-pack starts
// pack-objects, which must not outlive the cache lock.
func (r *Runner) Command(ctx context.Context, dir string, access Access, env []string, args ...string) *Cmd {
	cpu := r.MaxCPU / time.Second
	if r.MaxCPU%time.Second != 0 {
		cpu++
	}
	sandbox := []string{
		"git-sandbox",
		"-max-cpu", strconv.FormatInt(int64(cpu), 10),
		"-max-memory", strconv.FormatUint(r.MaxMemory, 10),
	}
	if r.Hooks != "" && (access == Push || access == NoAccess) {
		sandbox = append(sandbox, "-hooks", r.Hooks)
	}
	switch access {
	case Read:
		sandbox = append(sandbox, "-read", dir)
	case Write:
		sandbox = append(sandbox, "-write", dir)
	case Push:
		sandbox = append(sandbox, "-write", dir)
	case NoAccess:
	}
	cmd := exec.CommandContext(ctx, r.Exe, append(append(sandbox, "--", "git"), args...)...) // #nosec G204 -- No shell runs here, serve sets Exe to its own executable, and the sandboxed command is always git.
	cmd.Env = slices.Concat([]string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_NO_REPLACE_OBJECTS=1"}, memoryConfig, env)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = waitDelay
	return &Cmd{Cmd: cmd, seconds: r.Seconds, label: commandLabel(args), trace: tracing.FromContext(ctx)}
}

// Run runs cmd and kills its process group once git exits, so a child such as
// pack-objects can't outlive a parent that died on its own. Its error holds the
// first 64 KiB of git's stderr, unless the caller set cmd.Stderr to read it.
func Run(cmd *Cmd) error {
	var stderr Stderr
	if cmd.Stderr == nil {
		cmd.Stderr = &stderr
	}
	err := cmd.Start()
	if err == nil {
		err = Wait(cmd)
	}
	if err != nil {
		return fmt.Errorf("gitexec: %v: %w: %s", gitArgs(cmd.Args), err, stderr.String())
	}
	return nil
}

// Wait waits for a started cmd and then kills its process group, for a caller
// that reads git's output itself.
func Wait(cmd *Cmd) error {
	err := cmd.Wait()
	ran := time.Since(cmd.started)

	// ESRCH means the group is already gone. Wait has reaped git, so the ID
	// is free once the group is empty, but another group can take it only
	// after the PID space wraps between the reap and this kill.
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	cmd.span.End()
	cmd.seconds.Observe(ran.Seconds(), cmd.label)
	return err
}

// Open opens the file name under dir for reading. git wrote it and may be
// compromised, so name may not leave dir through a symlink, and Open refuses
// anything but a regular file with ErrNotRegular. dir itself is trusted.
//
// os.Root follows a final symlink that stays under dir, so Open also requires
// the name, looked up without following, to be the file it opened. O_NONBLOCK
// keeps a FIFO from blocking the open.
func Open(dir, name string) (*os.File, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close() //nolint:errcheck // Read only.
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		// A socket fails to open with ENXIO on Linux and EOPNOTSUPP on
		// macOS, and a path that leaves dir fails with a plain error.
		if errors.Is(err, syscall.ENXIO) || errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("%w: %s", ErrNotRegular, name)
		}
		return nil, err
	}
	fi, err := f.Stat()
	if err == nil {
		var li os.FileInfo
		if li, err = root.Lstat(name); err == nil && (!fi.Mode().IsRegular() || !os.SameFile(fi, li)) {
			err = fmt.Errorf("%w: %s", ErrNotRegular, name)
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// gitArgs returns git's arguments from a command line Command built.
func gitArgs(args []string) []string {
	if i := slices.Index(args, "--"); i >= 0 && i+2 <= len(args) {
		return args[i+2:]
	}
	return args[1:]
}

// ErrTooLarge is returned by a Buffer's Write past its limit.
var ErrTooLarge = errors.New("gitexec: output too large")

// Buffer holds git's stdout up to a limit. A write past it fails, which ends
// git with a broken pipe and fails Run, so a compromised git can't make the
// server hold all it prints.
type Buffer struct {
	buf   bytes.Buffer
	limit int
}

// NewBuffer returns a Buffer that holds at most limit bytes.
func NewBuffer(limit int) *Buffer {
	return &Buffer{limit: limit}
}

func (b *Buffer) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.buf.Len() {
		return 0, ErrTooLarge
	}
	return b.buf.Write(p)
}

// Bytes returns what was written.
func (b *Buffer) Bytes() []byte {
	return b.buf.Bytes()
}

// Capture runs the git that command returns and keeps at most limit bytes of its
// stdout. command must start git with the context it gets, because Capture ends
// that context to stop git once the output passes limit. over is then true and err
// is nil. With an error, out is the output before it.
func Capture(ctx context.Context, limit int, command func(context.Context) *Cmd) (out []byte, over bool, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	p := &prefix{max: limit, stop: cancel}
	cmd := command(ctx)
	cmd.Stdout = p
	if err := Run(cmd); err != nil && !p.over {
		return p.buf, false, err
	}
	return p.buf, p.over, nil
}

// prefix keeps the first max bytes written to it and discards the rest. It calls
// stop once the rest begins.
type prefix struct {
	buf  []byte
	max  int
	over bool
	stop func()
}

func (p *prefix) Write(b []byte) (int, error) {
	n := min(len(b), p.max-len(p.buf))
	p.buf = append(p.buf, b[:n]...)
	if n < len(b) && !p.over {
		p.over = true
		p.stop()
	}
	return len(b), nil
}

// Stderr keeps the first 64 KiB of diagnostics while draining the rest. It doesn't embed the
// buffer, because io.Copy would then call the buffer's ReadFrom, not Write.
type Stderr struct{ buf bytes.Buffer }

func (c *Stderr) String() string { return string(bytes.TrimSpace(c.buf.Bytes())) }

func (c *Stderr) Write(p []byte) (int, error) {
	if n := maxStderr - c.buf.Len(); n > 0 {
		c.buf.Write(p[:min(len(p), n)])
	}
	return len(p), nil
}
