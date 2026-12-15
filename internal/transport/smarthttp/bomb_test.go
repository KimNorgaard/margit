package smarthttp_test

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
)

// pushRefused pushes commit from w, expects a refusal for reason that leaves
// the refs alone, and checks that the repository still takes a push and a clone.
func (e *env) pushRefused(w, commit, reason string) {
	e.t.Helper()
	before := e.refs()
	// The client must not stop at its own tree depth limit.
	out, err := gitErr(e.t, w, "-c", "core.maxTreeDepth=1000000", "push", "origin", commit+":refs/heads/bomb")
	if err == nil || !strings.Contains(out, "[remote rejected]") || !strings.Contains(out, reason) {
		// The client warns about every path that is too long for a file, so
		// only the end of its output helps.
		e.t.Fatalf("push: %v, want a refusal by the server with %q: %s", err, reason, out[max(0, len(out)-500):])
	}
	if got := e.refs(); !equal(got, before) {
		e.t.Fatalf("refs = %v, want %v", got, before)
	}

	git(e.t, w, "checkout", "-q", "--orphan", "after")
	git(e.t, w, "rm", "-q", "-r", "-f", ".")
	commitFile(e.t, w, "after", []byte("after"))
	git(e.t, w, "push", "-q", "origin", "after")
	git(e.t, work(e.t, e.url+"/acme/widgets", "-b", "after"), "fsck", "--full", "--strict")
}

// A small pack that inflates past git's memory limit must fail the push
// alone.
func TestPushCompressionBomb(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("git has a memory limit on Linux only")
	}
	a := allow
	a.git = gitexectest.Runner()
	// The hook inherits the limit, and the race detector needs a few 100 MiB.
	a.git.MaxMemory = 512 << 20
	e := newEnv(t, a)
	w := work(t, e.url+"/acme/widgets")
	git(t, w, "checkout", "-q", "-b", "main")
	commitFile(t, w, "a", []byte("a"))

	// git streams a large file but holds a commit whole.
	p := filepath.Join(t.TempDir(), "message")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	line := []byte(strings.Repeat("a", 1<<20-1) + "\n")
	for range 600 {
		if _, err := f.Write(line); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	e.pushRefused(w, git(t, w, "commit-tree", "-F", p, "HEAD^{tree}"), "Out of memory")
}

// A tree nested past git's depth limit must fail the push, because no later
// clone could walk it.
func TestPushDeepTree(t *testing.T) {
	e := newEnv(t, allow)
	w := work(t, e.url+"/acme/widgets")
	git(t, w, "checkout", "-q", "-b", "main")
	commitFile(t, w, "a", []byte("a"))
	blob, err := hex.DecodeString(git(t, w, "rev-parse", "HEAD:a"))
	if err != nil {
		t.Fatal(err)
	}

	// So many loose objects start a background repack, which would still write
	// while the test removes the directory.
	git(t, w, "config", "maintenance.auto", "false")

	// A git process per level would take a minute.
	oid := writeTree(t, w, "100644 b\x00"+string(blob))
	for range 5000 {
		oid = writeTree(t, w, "40000 d\x00"+string(oid))
	}
	e.pushRefused(w, git(t, w, "commit-tree", "-m", "deep", hex.EncodeToString(oid)), "exceeded maximum allowed tree depth")
}

// writeTree writes a tree as a loose object of the repository in dir and
// returns its object ID.
func writeTree(t *testing.T, dir, content string) []byte {
	t.Helper()
	obj := fmt.Appendf(nil, "tree %d\x00%s", len(content), content)
	sum := sha1.Sum(obj)
	name := hex.EncodeToString(sum[:])
	var b bytes.Buffer
	z := zlib.NewWriter(&b)
	if _, err := z.Write(obj); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, ".git", "objects", name[:2], name[2:])
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return sum[:]
}
