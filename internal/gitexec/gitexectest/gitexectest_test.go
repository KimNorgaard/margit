package gitexectest_test

import (
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/gitexec"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
)

func TestMain(m *testing.M) { gitexectest.Main(m) }

// Coverage is counted per package, so the helpers need a test of their own.
func TestRunner(t *testing.T) {
	if err := gitexec.Run(gitexectest.Runner().Command(t.Context(), "", gitexec.NoAccess, nil, "--version")); err != nil {
		t.Fatal(err)
	}
}

func TestPassThrough(t *testing.T) {
	var out strings.Builder
	cmd := gitexectest.PassThrough(t).Command(t.Context(), "", gitexec.NoAccess, nil, "--version")
	cmd.Stdout = &out
	if err := gitexec.Run(cmd); err != nil || !strings.HasPrefix(out.String(), "git version") {
		t.Fatalf("git --version = %q, %v", out.String(), err)
	}
}

func TestShellQuote(t *testing.T) {
	for _, want := range []string{"", "a b", "/opt/$HOME/`id`/$(id)", `it's "a\b"`} {
		out, err := exec.CommandContext(t.Context(), "sh", "-c", "printf %s "+gitexectest.ShellQuote(want)).Output()
		if err != nil || string(out) != want {
			t.Errorf("sh printed %q, %v, want %q", out, err, want)
		}
	}
}

func TestFailLaunch(t *testing.T) {
	r := gitexectest.FailLaunch(t, "merge-base")
	if err := gitexec.Run(r.Command(t.Context(), "", gitexec.NoAccess, nil, "--version")); err != nil {
		t.Errorf("git --version = %v, want success", err)
	}
	err := gitexec.Run(r.Command(t.Context(), "", gitexec.NoAccess, nil, "merge-base"))
	if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != gitexec.SandboxFailed || !strings.Contains(err.Error(), "git-sandbox: ") {
		t.Errorf("git merge-base = %v, want status %d from the sandbox", err, gitexec.SandboxFailed)
	}
}
