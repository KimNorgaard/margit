package storageapi_test

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
)

// A blob's git process group is killed once git exits, so nothing it started
// reads the repository after the cache lock is released (Spec 8, section
// 4.3).
func TestBlobKillsGroup(t *testing.T) {
	b := newBrowseEnvWith(t, func(c *storageapi.Config) { c.Git = gitexectest.PassThrough(t) })
	pidFile := filepath.Join(t.TempDir(), "pid")
	t.Cleanup(func() {
		if pid, err := readPID(pidFile); err == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})

	// cat-file leaves a child behind, as a compromised git could.
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	script := "#!/bin/sh\ncase \"$*\" in *cat-file*blob*) sleep 300 >/dev/null 2>&1 & echo $! >" + pidFile + ";; esac\nexec " + gitPath + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	if r := b.do("GET", "/-/api/v1/repos/acme/app/blob/README.md", "appreader", ""); r.status != http.StatusOK {
		t.Fatalf("status %d, body %q", r.status, r.body)
	}
	pid, err := readPID(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("cat-file's child outlived the request")
		}
	}
}

func readPID(name string) (int, error) {
	b, err := os.ReadFile(name)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(b)))
}
