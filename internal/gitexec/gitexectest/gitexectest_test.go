package gitexectest_test

import (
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
