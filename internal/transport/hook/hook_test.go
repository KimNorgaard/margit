package hook_test

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/transport/hook"
)

// TestMain makes the test binary the hook command.
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == "hook" && os.Args[2] == "pre-receive" {
		os.Exit(hook.Run(context.Background(), os.Stdin, os.Stderr, os.Getenv)) //nolint:forbidigo // the test binary is the hook process here
	}
	m.Run()
}

type env struct {
	t      *testing.T
	s      *hook.Server
	gitDir string
}

// newEnv serves hooks with the test binary as the command, through a path
// that needs shell quoting.
func newEnv(t *testing.T) *env {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	command := filepath.Join(dir, "it's a bin")
	if err := os.Symlink(exe, command); err != nil {
		t.Fatal(err)
	}
	run := filepath.Join(dir, "run")
	if err := os.Mkdir(run, 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := hook.Listen(t.Context(), run, command, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return &env{t: t, s: s, gitDir: filepath.Join(dir, "repo.git")}
}

// hook runs the pre-receive script as git would, and returns its exit code
// and stderr.
func (e *env) hook(vars []string, quarantine string, updates []byte) (int, string) {
	e.t.Helper()
	cmd := exec.CommandContext(e.t.Context(), filepath.Join(e.s.HooksDir(), "pre-receive"))
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, vars...)
	if quarantine != "" {
		cmd.Env = append(cmd.Env, "GIT_QUARANTINE_PATH="+quarantine)
	}
	cmd.Stdin = bytes.NewReader(updates)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if exit, ok := err.(*exec.ExitError); ok { //nolint:errorlint // Run returns it unwrapped
		return exit.ExitCode(), stderr.String()
	} else if err != nil {
		e.t.Fatal(err)
	}
	return 0, stderr.String()
}

type call struct {
	quarantine string
	updates    []byte
}

func recorder(resp hook.Response) (*[]call, hook.Commit) {
	var calls []call
	return &calls, func(q string, u []byte) hook.Response {
		calls = append(calls, call{q, u})
		return resp
	}
}

func TestCommit(t *testing.T) {
	e := newEnv(t)
	for _, resp := range []hook.Response{{Exit: 0, Message: "committed"}, {Exit: 1, Message: "the repository changed"}} {
		calls, commit := recorder(resp)
		vars, done := e.s.Register(e.gitDir, commit)

		// Ref names need not be UTF-8, and git puts a /./ in the path.
		updates := []byte("0000000000000000000000000000000000000000 1111111111111111111111111111111111111111 refs/heads/caf\xe9\n")
		code, stderr := e.hook(vars, e.gitDir+"/./objects/tmp_objdir-incoming-abc", updates)
		done()
		if code != resp.Exit || !strings.Contains(stderr, resp.Message) {
			t.Errorf("hook = %d, %q, want %d with %q", code, stderr, resp.Exit, resp.Message)
		}
		want := call{filepath.Join(e.gitDir, "objects", "tmp_objdir-incoming-abc"), updates}
		if len(*calls) != 1 || (*calls)[0].quarantine != want.quarantine || !bytes.Equal((*calls)[0].updates, want.updates) {
			t.Errorf("commit calls = %q, want %q", *calls, want)
		}
	}
}

func TestNoQuarantine(t *testing.T) {
	e := newEnv(t)
	calls, commit := recorder(hook.Response{})
	vars, done := e.s.Register(e.gitDir, commit)
	defer done()
	if code, stderr := e.hook(vars, "", []byte("x\n")); code != 0 {
		t.Fatalf("hook = %d, %q", code, stderr)
	}
	if len(*calls) != 1 || (*calls)[0].quarantine != "" {
		t.Fatalf("commit calls = %q", *calls)
	}
}

func TestRefused(t *testing.T) {
	e := newEnv(t)
	objects := filepath.Join(e.gitDir, "objects")
	for _, tc := range []struct {
		name       string
		vars       func(registered []string) []string
		quarantine string
	}{
		{"unknown push", func(v []string) []string {
			return []string{v[0], hook.EnvPushID + "=00000000000000000000000000000000"}
		}, filepath.Join(objects, "tmp_objdir-incoming-a")},
		{"no variables", func([]string) []string { return nil }, filepath.Join(objects, "tmp_objdir-incoming-a")},
		{"other repository", nil, filepath.Join(filepath.Dir(e.gitDir), "other.git", "objects", "tmp_objdir-incoming-a")},
		{"escapes objects", nil, filepath.Join(objects, "tmp_objdir-incoming-a", "..", "..", "tmp_objdir-incoming-b")},
		{"nested", nil, filepath.Join(objects, "pack", "tmp_objdir-incoming-a")},
		{"other name", nil, filepath.Join(objects, "pack")},
	} {
		calls, commit := recorder(hook.Response{})
		vars, done := e.s.Register(e.gitDir, commit)
		if tc.vars != nil {
			vars = tc.vars(vars)
		}
		if code, _ := e.hook(vars, tc.quarantine, []byte("x\n")); code != 1 {
			t.Errorf("%s: hook exit %d, want 1", tc.name, code)
		}
		done()
		if len(*calls) != 0 {
			t.Errorf("%s: commit ran for a refused hook", tc.name)
		}
	}
}

func TestOneCallPerPush(t *testing.T) {
	e := newEnv(t)
	calls, commit := recorder(hook.Response{})
	vars, done := e.s.Register(e.gitDir, commit)
	if code, _ := e.hook(vars, "", nil); code != 0 {
		t.Fatalf("first hook exit %d", code)
	}
	if code, _ := e.hook(vars, "", nil); code != 1 {
		t.Fatalf("second hook exit %d, want 1", code)
	}
	done()
	if code, _ := e.hook(vars, "", nil); code != 1 {
		t.Fatalf("hook after done exit %d, want 1", code)
	}
	if len(*calls) != 1 {
		t.Fatalf("commit ran %d times", len(*calls))
	}
}

func TestDoneWaitsForCommit(t *testing.T) {
	e := newEnv(t)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	vars, done := e.s.Register(e.gitDir, func(string, []byte) hook.Response {
		close(started)
		<-release
		return hook.Response{}
	})

	// The hook process outlives done, and the test's context ends when the
	// test returns, so every exit waits for the hook first.
	hooked := make(chan struct{})
	go func() {
		defer close(hooked)
		_, _ = e.hook(vars, "", nil)
	}()
	defer func() { <-hooked }()
	defer unblock()

	select {
	case <-started:
	case <-hooked:
		t.Fatal("the hook exited before the commit started")
	}
	finished := make(chan struct{})
	go func() {
		done()
		close(finished)
	}()
	select {
	case <-finished:
		t.Fatal("done returned while the commit runs")
	case <-time.After(200 * time.Millisecond):
	}
	unblock()
	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("done didn't return after the commit")
	}
}

func TestServerGone(t *testing.T) {
	e := newEnv(t)
	vars, done := e.s.Register(e.gitDir, func(string, []byte) hook.Response { return hook.Response{} })
	defer done()
	if err := e.s.Close(); err != nil {
		t.Fatal(err)
	}
	code, stderr := e.hook(vars, "", nil)
	if code != 1 || !strings.Contains(stderr, "push refused") || strings.Contains(stderr, "hook.sock") {
		t.Fatalf("hook = %d, %q, want 1 without the socket path", code, stderr)
	}
}

func TestSocketPathTooLong(t *testing.T) {
	dir := filepath.Join(t.TempDir(), strings.Repeat("d", 100))
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := hook.Listen(t.Context(), dir, "margit-store", slog.New(slog.DiscardHandler)); err == nil {
		t.Fatal("Listen accepted a socket path over the limit")
	}
}

// TestRun calls Run in the test process, where coverage counts it.
func TestRun(t *testing.T) {
	e := newEnv(t)
	calls, commit := recorder(hook.Response{Exit: 3, Message: "refused here"})
	vars, done := e.s.Register(e.gitDir, commit)
	defer done()
	getenv := func(name string) string {
		for _, v := range vars {
			if k, val, _ := strings.Cut(v, "="); k == name {
				return val
			}
		}
		return ""
	}
	var stderr bytes.Buffer
	if code := hook.Run(t.Context(), strings.NewReader("line\n"), &stderr, getenv); code != 3 || stderr.String() != "refused here\n" {
		t.Fatalf("Run = %d, %q", code, stderr.String())
	}
	if len(*calls) != 1 || string((*calls)[0].updates) != "line\n" {
		t.Fatalf("commit calls = %q", *calls)
	}

	for name, stdin := range map[string]string{"no variables": "", "too many updates": strings.Repeat("x", 8<<20+1)} {
		env := getenv
		if name == "no variables" {
			env = func(string) string { return "" }
		}
		stderr.Reset()
		if code := hook.Run(t.Context(), strings.NewReader(stdin), &stderr, env); code != 1 || !strings.Contains(stderr.String(), "push refused") {
			t.Errorf("%s: Run = %d, %q", name, code, stderr.String())
		}
	}
	if len(*calls) != 1 {
		t.Fatalf("commit ran for a refused hook: %d calls", len(*calls))
	}
}
