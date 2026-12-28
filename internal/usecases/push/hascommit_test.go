package push_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/usecases/push"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Only a commit counts, whether or not a ref reaches it.
func TestHasCommit(t *testing.T) {
	e := newEnv(t)
	first := e.commit()
	dropped := e.commit()
	git(t, e.src, "", "tag", "-a", "-m", "v1", "v1", first)
	tag := git(t, e.src, "", "rev-parse", "v1")
	e.mustPush(line(zero, dropped, "refs/heads/main")+line(zero, tag, "refs/tags/v1"), []string{dropped, tag})
	e.mustPush(line(dropped, first, "refs/heads/main"), []string{})
	unpushed := e.commit()

	e.inCache(func(gitDir string, snap manifest.Snapshot) {
		for name, tc := range map[string]struct {
			oid  string
			want bool
		}{
			"branch":      {first, true},
			"unreachable": {dropped, true},
			"unpushed":    {unpushed, false},
			"absent":      {strings.Repeat("1", 40), false},
			"zero":        {strings.Repeat("0", 40), false},
			"tree":        {git(t, e.src, "", "rev-parse", first+"^{tree}"), false},
			"blob":        {git(t, e.src, "", "rev-parse", first+":f1"), false},
			"tag":         {tag, false},
		} {
			if got, err := push.HasCommit(t.Context(), e.runner(), gitDir, snap.Manifest, tc.oid); err != nil || got != tc.want {
				t.Errorf("%s: %t, %v, want %t", name, got, err, tc.want)
			}
		}

		// A damaged index is an error, not an absent commit.
		indexes, err := filepath.Glob(filepath.Join(gitDir, "objects", "pack", "*.idx"))
		if err != nil || len(indexes) == 0 {
			t.Fatalf("indexes %v, %v", indexes, err)
		}
		if err := damage(indexes[0], 1); err != nil {
			t.Fatal(err)
		}
		if got, err := push.HasCommit(t.Context(), e.runner(), gitDir, snap.Manifest, first); err == nil || got {
			t.Errorf("damaged index: %t, %v, want an error", got, err)
		}
	})
}

// Any other answer of git is an error.
func TestHasCommitAnswer(t *testing.T) {
	oid, other := strings.Repeat("1", 40), strings.Repeat("2", 40)
	for name, script := range map[string]string{
		"nothing":       "",
		"other object":  "echo " + other + " commit",
		"other type":    "echo " + oid + " ambiguous",
		"no newline":    "printf '%s commit' " + oid,
		"two answers":   fmt.Sprintf("echo %[1]s commit; echo %[1]s commit", oid),
		"failure":       "echo " + oid + " commit; exit 1",
		"error message": "echo " + oid + " commit; echo 'error: index unavailable' >&2",
	} {
		t.Run(name, func(t *testing.T) {
			fakeGit(t, "cat >/dev/null\n"+script+"\n")
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, "objects", "pack"), 0o700); err != nil {
				t.Fatal(err)
			}
			if got, err := push.HasCommit(t.Context(), gitexectest.PassThrough(t), dir, &margitv1.Manifest{}, oid); err == nil || got {
				t.Errorf("got %t, %v, want an error", got, err)
			}
		})
	}
}
