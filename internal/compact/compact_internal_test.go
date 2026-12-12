package compact

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestPackMissingObjects checks that pack refuses a new pack that lacks an
// object an old index names.
func TestPackMissingObjects(t *testing.T) {
	gitDir := t.TempDir()
	if out, err := exec.CommandContext(t.Context(), "git", "init", "-q", "--bare", gitDir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}

	// An index of a blob whose pack isn't there, so pack-objects can't
	// include the blob.
	src := t.TempDir()
	cmd := exec.CommandContext(t.Context(), "sh", "-c", `git init -q . && printf x | git hash-object -w --stdin | git pack-objects -q p`)
	cmd.Dir = src
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("make pack: %v: %s", err, out)
	}
	idx, err := filepath.Glob(filepath.Join(src, "p-*.idx"))
	if err != nil || len(idx) != 1 {
		t.Fatalf("index: %v %v", idx, err)
	}
	b, err := os.ReadFile(idx[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "objects", "pack", "pack-x.idx"), b, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, _, err := pack(t.Context(), gitDir, t.TempDir()); !errors.Is(err, ErrMissingObjects) {
		t.Fatalf("pack = %v, want ErrMissingObjects", err)
	}
}
