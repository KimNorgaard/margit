// Package gitexectest runs git through the git-sandbox subcommand in tests.
// The test binary stands in for margit-store.
package gitexectest

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/gitexec"
)

// Main runs the git-sandbox subcommand when a Runner started the test binary
// as one, and the tests otherwise. A package's TestMain calls it.
func Main(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "git-sandbox" {
		_, _ = fmt.Fprintln(os.Stderr, gitexec.Sandbox(os.Args[2:]))
		os.Exit(gitexec.SandboxFailed) //nolint:forbidigo,revive // the test binary is the subcommand here
	}
	m.Run()
}

// Runner returns a Runner that starts the test binary as git-sandbox, with
// serve's default limits. The package's TestMain must call Main.
func Runner() *gitexec.Runner {
	return &gitexec.Runner{Exe: os.Args[0], MaxCPU: time.Hour, MaxMemory: 4 << 30}
}

// PassThrough returns a Runner whose stand-in for the sandbox runs git
// unrestricted, so a test can put a fake git on PATH in a temporary
// directory, which the sandbox wouldn't run.
func PassThrough(t *testing.T) *gitexec.Runner {
	t.Helper()
	exe := filepath.Join(t.TempDir(), "sandbox")
	script := "#!/bin/sh\nwhile [ \"$1\" != -- ]; do shift; done\nshift\nexec \"$@\"\n"
	if err := os.WriteFile(exe, []byte(script), 0o700); /* #nosec G306 -- The stand-in must be executable, and only its owner gets access. */ err != nil {
		t.Fatal(err)
	}
	return &gitexec.Runner{Exe: exe, MaxCPU: time.Hour, MaxMemory: 4 << 30}
}

// FailLaunch returns a Runner like that of Runner(), except that the sandbox
// can't start git for commands with the argument arg, because git isn't on its
// PATH. The package's TestMain must call Main.
func FailLaunch(t *testing.T, arg string) *gitexec.Runner {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(t.TempDir(), "sandbox")
	script := fmt.Sprintf("#!/bin/sh\nfor a; do if [ \"$a\" = %q ]; then PATH=/nonexistent; fi; done\nexport PATH\nexec %q \"$@\"\n", arg, self)
	if err := os.WriteFile(exe, []byte(script), 0o700); /* #nosec G306 -- The stand-in must be executable, and only its owner gets access. */ err != nil {
		t.Fatal(err)
	}
	r := Runner()
	r.Exe = exe
	return r
}
