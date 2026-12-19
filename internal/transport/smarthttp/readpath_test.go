package smarthttp_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/gitexec"
)

// Only a push may write the repository or run hooks. git runs a hook.<name>
// from the repository's config, so a fetch that could write it could plant a
// hook that runs in a later push with that push's ID. See
// docs/adr/0071-git-read-paths-and-process-groups.md.
func TestOnlyPushWritesOrRunsHooks(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	exe := filepath.Join(dir, "sandbox")
	// The stand-in logs its flags and the git service, then runs git.
	script := `#!/bin/sh
flags=
while [ "$1" != -- ]; do flags="$flags $1"; shift; done
shift
svc=
for a; do case "$a" in upload-pack|receive-pack|for-each-ref|cat-file|rev-list) svc=$a;; --advertise-refs) svc="$svc-advertise";; esac; done
echo "$svc:$flags" >>` + log + `
exec "$@"
`
	if err := os.WriteFile(exe, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	a := allow
	a.git = &gitexec.Runner{Exe: exe, MaxCPU: time.Hour, MaxMemory: 4 << 30}
	e := newEnv(t, a)
	e.commit()
	w := work(t, e.url+"/acme/widgets.git")
	commitFile(t, w, "a", []byte("a"))
	git(t, w, "push", "-q", "origin", "HEAD:refs/heads/topic")

	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for line := range strings.Lines(string(b)) {
		svc, flags, _ := strings.Cut(strings.TrimSpace(line), ":")
		seen[svc] = true
		push := svc == "receive-pack"
		if hooks := strings.Contains(flags, " -hooks "); hooks != push {
			t.Errorf("%s: -hooks %v, want %v (flags%s)", svc, hooks, push, flags)
		}
		if write := strings.Contains(flags, " -write "); write != push {
			t.Errorf("%s: -write %v, want %v (flags%s)", svc, write, push, flags)
		}
		if read := strings.Contains(flags, " -read "); read == push {
			t.Errorf("%s: -read %v, want %v (flags%s)", svc, read, !push, flags)
		}
	}
	for _, svc := range []string{"upload-pack-advertise", "upload-pack", "receive-pack-advertise", "receive-pack"} {
		if !seen[svc] {
			t.Errorf("no %s ran, log:\n%s", svc, b)
		}
	}
}
