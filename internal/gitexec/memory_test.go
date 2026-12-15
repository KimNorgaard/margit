package gitexec_test

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/KimNorgaard/margit/internal/gitexec"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
)

// as reads as an endless run of the letter a. Linux counts the parent's memory
// in a child's peak, so the tests never hold a whole file.
type as struct{}

func (as) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'a'
	}
	return len(p), nil
}

// versions writes a bare repository whose history is n versions of one
// repetitive file of size bytes, each version in its own pack as a push leaves
// it, and returns its directory and the newest commit.
func versions(t *testing.T, n, size int) (dir, head string) {
	t.Helper()
	dir = t.TempDir()
	r := gitexectest.Runner()
	git := func(stdin io.Reader, args ...string) string {
		t.Helper()
		var out bytes.Buffer
		cmd := r.Command(t.Context(), dir, gitexec.Write, []string{
			"GIT_DIR=" + dir, "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
		}, args...)
		cmd.Stdin, cmd.Stdout = stdin, &out
		if err := gitexec.Run(cmd); err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out.String())
	}
	git(nil, "init", "-q", "--bare")
	for i := range n {
		blob := git(io.MultiReader(strings.NewReader(fmt.Sprint(i, "\n")), io.LimitReader(as{}, int64(size))), "hash-object", "-w", "--stdin")
		tree := git(strings.NewReader("100644 blob "+blob+"\tf\n"), "mktree")
		args := []string{"commit-tree", tree, "-m", "c"}
		revs := ""
		if head != "" {
			args = append(args, "-p", head)
			revs = "^" + head + "\n"
		}
		head = git(nil, args...)
		git(strings.NewReader(head+"\n"+revs), "pack-objects", "-q", "--revs", filepath.Join(dir, "objects", "pack", "pack"))
		git(nil, "prune-packed", "-q")
	}
	// upload-pack serves only advertised commits.
	git(nil, "update-ref", "refs/heads/main", head)
	return dir, head
}

// A clone of a repository built to make git's delta search hold many large
// objects stays within a bound. upload-pack's peak includes the pack-objects
// it starts.
func TestDeltaMemory(t *testing.T) {
	for _, tc := range []struct {
		name  string
		size  int
		limit int64
	}{
		// The window would hold every version whole.
		{"above bigFileThreshold", 60 << 20, 200 << 20},
		// Versions are deltified, so windowMemory is the bound.
		{"below bigFileThreshold", 40 << 20, 300 << 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, head := versions(t, 8, tc.size)
			cmd := gitexectest.Runner().Command(t.Context(), dir, gitexec.Read, nil, "upload-pack", "--stateless-rpc", dir)
			var out bytes.Buffer
			cmd.Stdin, cmd.Stdout = strings.NewReader("0032want "+head+"\n00000009done\n"), &out
			if err := gitexec.Run(cmd); err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(out.Bytes(), []byte("PACK")) {
				t.Fatalf("upload-pack sent no pack: %q", out.Bytes()[:min(out.Len(), 200)])
			}
			if rss := maxRSS(t, cmd.ProcessState); rss > tc.limit {
				t.Errorf("clone used %d MiB, want at most %d", rss>>20, tc.limit>>20)
			} else {
				t.Logf("clone used %d MiB", rss>>20)
			}
		})
	}
}

// maxRSS returns the process's peak resident memory in bytes. Linux counts it
// in KiB and macOS in bytes.
func maxRSS(t *testing.T, s *os.ProcessState) int64 {
	t.Helper()
	ru, ok := s.SysUsage().(*syscall.Rusage)
	if !ok {
		t.Fatalf("SysUsage is %T", s.SysUsage())
	}
	if runtime.GOOS == "linux" {
		return ru.Maxrss << 10
	}
	return ru.Maxrss
}
