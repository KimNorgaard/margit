package refname_test

import (
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/refname"
)

var branches = map[string]bool{
	"main":     true,
	"a/b":      true,
	"@":        true,
	"x@":       true,
	"@x":       true,
	"a/HEAD":   true,
	"head":     true,
	"\xe9":     true, // not UTF-8, which git allows
	"":         false,
	"-":        false,
	"-x":       false,
	"HEAD":     false,
	".":        false,
	".a":       false,
	"a/.b":     false,
	"a..b":     false,
	"a.":       false,
	"a.lock":   false,
	"a.lock/b": false,
	"a/b.lock": false,
	"a/":       false,
	"/a":       false,
	"a//b":     false,
	"@{":       false,
	"a@{b":     false,
	"a@{-1}":   false,
	"a b":      false,
	"a~":       false,
	"a^":       false,
	"a:":       false,
	"a?":       false,
	"a*":       false,
	"a[":       false,
	"a\\b":     false,
	"a\x01":    false,
	"a\x7f":    false,
}

func TestCheckBranch(t *testing.T) {
	for name, ok := range branches {
		err := refname.CheckBranch([]byte("refs/heads/" + name))
		if ok && err != nil {
			t.Errorf("CheckBranch(%q) = %v, want nil", name, err)
		}
		if !ok && !errors.Is(err, refname.ErrInvalid) {
			t.Errorf("CheckBranch(%q) = %v, want ErrInvalid", name, err)
		}
	}
}

func TestCheckBranchPrefix(t *testing.T) {
	for _, ref := range []string{"main", "refs/tags/v1", "refs/heads", "HEAD", "refs/headsx/a"} {
		if err := refname.CheckBranch([]byte(ref)); !errors.Is(err, refname.ErrInvalid) {
			t.Errorf("CheckBranch(%q) = %v, want ErrInvalid", ref, err)
		}
	}
}

// gitAccepts runs git check-ref-format --branch outside any repository, so
// git can't expand names such as @ against a current branch.
func gitAccepts(t *testing.T, name string) bool {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", "check-ref-format", "--branch", name)
	cmd.Dir = t.TempDir()
	cmd.Env = append(cmd.Environ(), "GIT_CEILING_DIRECTORIES="+cmd.Dir)
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatalf("git: %v", err)
	}
	return err == nil
}

func TestAgreesWithGit(t *testing.T) {
	for name := range branches {
		want := gitAccepts(t, name)
		got := refname.CheckBranch([]byte("refs/heads/"+name)) == nil
		if got != want {
			t.Errorf("CheckBranch(%q) accepts = %v, git accepts = %v", name, got, want)
		}
	}
}

func FuzzCheckBranch(f *testing.F) {
	for name := range branches {
		f.Add(name)
	}
	f.Fuzz(func(t *testing.T, name string) {
		got := refname.CheckBranch([]byte("refs/heads/"+name)) == nil
		// argv can't carry a NUL.
		if strings.IndexByte(name, 0) >= 0 {
			if got {
				t.Fatalf("CheckBranch(%q) accepted", name)
			}
			return
		}
		if want := gitAccepts(t, name); got != want {
			t.Fatalf("CheckBranch(%q) accepts = %v, git accepts = %v", name, got, want)
		}
	})
}
