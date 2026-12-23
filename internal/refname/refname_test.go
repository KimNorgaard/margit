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

var refs = map[string]bool{
	"refs/heads/main": true,
	"refs/tags/v1":    true,
	"refs/x":          true,
	"refs/heads/HEAD": true,
	"refs/heads/-x":   true,
	"refs/a/\xe9":     true,
	"refs":            false,
	"refs/":           false,
	"refs//a":         false,
	"refs/a.lock":     false,
	"refs/a..b":       false,
	"refs/a\nb":       false,
	"refs/a b":        false,
	"refs/.a":         false,
	"refs/a/":         false,
	"refs/@{x}":       false,
	"HEAD":            false,
	"heads/main":      false,
	"refsx/a":         false,
	"":                false,
}

func TestCheck(t *testing.T) {
	for ref, ok := range refs {
		err := refname.Check([]byte(ref))
		if ok && err != nil {
			t.Errorf("Check(%q) = %v, want nil", ref, err)
		}
		if !ok && !errors.Is(err, refname.ErrInvalid) {
			t.Errorf("Check(%q) = %v, want ErrInvalid", ref, err)
		}
		if got := refname.Valid([]byte(ref)); got != ok {
			t.Errorf("Valid(%q) = %v, want %v", ref, got, ok)
		}
	}
}

// gitAcceptsRef runs git check-ref-format on a full ref name.
func gitAcceptsRef(t *testing.T, ref string) bool {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", "check-ref-format", ref)
	cmd.Dir = t.TempDir()
	cmd.Env = append(cmd.Environ(), "GIT_CEILING_DIRECTORIES="+cmd.Dir)
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatalf("git: %v", err)
	}
	return err == nil
}

// Check also requires refs/, which git doesn't, so the names compared with git
// all start with it.
func TestCheckAgreesWithGit(t *testing.T) {
	for ref := range refs {
		if !strings.HasPrefix(ref, "refs/") {
			continue
		}
		want := gitAcceptsRef(t, ref)
		if got := refname.Check([]byte(ref)) == nil; got != want {
			t.Errorf("Check(%q) accepts = %v, git accepts = %v", ref, got, want)
		}
	}
}

func FuzzCheck(f *testing.F) {
	for ref := range refs {
		if name, ok := strings.CutPrefix(ref, "refs/"); ok {
			f.Add(name)
		}
	}
	f.Fuzz(func(t *testing.T, name string) {
		ref := "refs/" + name
		got := refname.Check([]byte(ref)) == nil
		// argv can't carry a NUL.
		if strings.IndexByte(name, 0) >= 0 {
			if got {
				t.Fatalf("Check(%q) accepted", ref)
			}
			return
		}
		if want := gitAcceptsRef(t, ref); got != want {
			t.Fatalf("Check(%q) accepts = %v, git accepts = %v", ref, got, want)
		}
	})
}
