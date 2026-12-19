package compact

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/wal"
)

// TestPackMissingObjects checks that pack refuses a new pack that lacks an
// object an old index names.
func TestPackMissingObjects(t *testing.T) {
	// As in repack, the repository is under the output directory, which is
	// the one directory the sandbox lets pack-objects write.
	out := t.TempDir()
	gitDir := filepath.Join(out, "repo.git")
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

	if _, _, err := pack(t.Context(), gitexectest.Runner(), gitDir, out, 1); !errors.Is(err, ErrMissingObjects) {
		t.Fatalf("pack = %v, want ErrMissingObjects", err)
	}
}

// TestPackBadHash checks that pack refuses a pack-objects hash that would make
// a path outside its output directory.
func TestPackBadHash(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\necho ../../x\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	gitDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(gitDir, "objects", "pack"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, _, err := pack(t.Context(), gitexectest.PassThrough(t), gitDir, t.TempDir(), 0)
	if err == nil || !strings.Contains(err.Error(), "hash") {
		t.Fatalf("pack = %v, want a hash error", err)
	}
}

// A pack-objects that prints more than a hash fails pack, and nothing holds
// what it printed.
func TestPackOutputCap(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nhead -c 100000 /dev/zero\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	gitDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(gitDir, "objects", "pack"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pack(t.Context(), gitexectest.PassThrough(t), gitDir, t.TempDir(), 0); err == nil || strings.Contains(err.Error(), "hash") {
		t.Fatalf("pack = %v, want a git failure", err)
	}
}

// TestPackDamagedIndex checks that pack refuses a downloaded index that the
// disk damaged. git would copy the object under the wrong ID into the new pack.
func TestPackDamagedIndex(t *testing.T) {
	gitDir := filepath.Join(t.TempDir(), "r.git")
	cmd := exec.CommandContext(t.Context(), "sh", "-c", `git init -q --bare "$0" && cd "$0" && printf x | git hash-object -w --stdin | git pack-objects -q objects/pack/pack`, gitDir)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("make pack: %v: %s", err, out)
	}
	idx, err := filepath.Glob(filepath.Join(gitDir, "objects", "pack", "*.idx"))
	if err != nil || len(idx) != 1 {
		t.Fatalf("index: %v %v", idx, err)
	}
	b, err := os.ReadFile(idx[0])
	if err != nil {
		t.Fatal(err)
	}

	// The last byte of the only object ID, after the header and the fan-out.
	b[8+256*4+19] ^= 1
	if err := os.Remove(idx[0]); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(idx[0], b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pack(t.Context(), gitexectest.PassThrough(t), gitDir, t.TempDir(), 1); !errors.Is(err, wal.ErrDamagedPack) {
		t.Fatalf("pack = %v, want ErrDamagedPack", err)
	}
}

// TestPackMissingIndex checks that pack refuses to run when an old index is
// missing, because it couldn't tell which objects the new pack must hold.
func TestPackMissingIndex(t *testing.T) {
	out := t.TempDir()
	gitDir := filepath.Join(out, "repo.git")
	if err := os.MkdirAll(filepath.Join(gitDir, "objects", "pack"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, _, err := pack(t.Context(), gitexectest.Runner(), gitDir, out, 2)
	if err == nil || !strings.Contains(err.Error(), "0 pack indexes") {
		t.Fatalf("pack = %v, want an error about the indexes", err)
	}
}
