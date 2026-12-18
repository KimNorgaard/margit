package hook

import (
	"os"
	"path/filepath"
	"testing"
)

// A file git can't execute stands in for a hook on a noexec mount, which
// access(2) and execve(2) refuse with the same EACCES.
func TestProbeRefusesNoExec(t *testing.T) {
	probe := filepath.Join(t.TempDir(), "exec-probe")
	if err := os.WriteFile(probe, []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runProbe(t.Context(), probe); err == nil {
		t.Fatal("runProbe ran a file that isn't executable")
	}
}

func TestProbeRemoved(t *testing.T) {
	dir := t.TempDir()
	if err := probeExec(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "exec-probe")); !os.IsNotExist(err) {
		t.Fatalf("probe left behind: %v", err)
	}
}

func TestProbeWriteFails(t *testing.T) {
	if err := probeExec(t.Context(), filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("probeExec succeeded without its directory")
	}
}
