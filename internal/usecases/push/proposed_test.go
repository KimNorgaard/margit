package push_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/usecases/push"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func TestProposed(t *testing.T) {
	e := newEnv(t)

	// target forks at the base and is dated years before it, so a walk that
	// trusts dates would list commits that target reaches.
	history := e.chain("", days(1700000000, 1003)...)
	base := history[1002]
	target := e.chain(base, days(1000000000, 8)...)[7]
	source := e.chain(base, 1700002000, 1700002001)
	other := e.chain("", 1600000000)[0]
	e.mustPush(line(zero, target, "refs/heads/main")+line(zero, source[1], "refs/heads/dev")+line(zero, other, "refs/heads/other"), []string{target, source[1], other})

	for name, tc := range map[string]struct {
		source, target, base string
		want                 []string
	}{
		"fork":              {source[1], target, base, source},
		"nothing proposed":  {base, target, base, nil},
		"same commit":       {target, target, target, nil},
		"unrelated history": {other, target, "", []string{other}},
	} {
		e.inCache(func(gitDir string, snap manifest.Snapshot) {
			mergeBase, got, err := push.Proposed(e.ctx, e.runner(), gitDir, snap.Manifest, tc.source, tc.target)
			slices.Sort(got)
			slices.Sort(tc.want)
			if err != nil || mergeBase != tc.base || !slices.Equal(got, tc.want) {
				t.Errorf("%s: %q, %v, %v, want %q and %v", name, mergeBase, got, err, tc.base, tc.want)
			}
		})
	}

	e.inCache(func(gitDir string, snap manifest.Snapshot) {
		if _, got, err := push.Proposed(e.ctx, e.runner(), gitDir, snap.Manifest, history[1000], other); !errors.Is(err, push.ErrRefused) || got != nil {
			t.Errorf("1,001 commits: %d, %v, want ErrRefused", len(got), err)
		}
		if _, got, err := push.Proposed(e.ctx, e.runner(), gitDir, snap.Manifest, history[999], other); err != nil || len(got) != 1000 {
			t.Errorf("1,000 commits: %d, %v", len(got), err)
		}

		// Git would only say that the objects are missing.
		snap.Manifest.Packs[0].Index.Sha384[0]++
		if _, _, err := push.Proposed(e.ctx, e.runner(), gitDir, snap.Manifest, source[1], target); err == nil {
			t.Error("damaged index: no error")
		}
	})
}

// Git lists a commit and then doesn't find it. A push can bring such a commit, but
// here every commit comes from the repository.
func TestProposedMissingCommit(t *testing.T) {
	source, target := strings.Repeat("1", 40), strings.Repeat("2", 40)
	for state, ok := range map[string]bool{"commit": true, "missing": false} {
		fakeGit(t, fmt.Sprintf(`in=$(cat)
case "$*" in
*cat-file*) echo "%[1]s %[3]s" ;;
*--max-count*) echo %[1]s ;;
*) echo %[2]s ;;
esac
`, source, target, state))
		mergeBase, got, err := push.Proposed(t.Context(), gitexectest.PassThrough(t), t.TempDir(), &margitv1.Manifest{}, source, target)
		if ok && (err != nil || mergeBase != target || !slices.Equal(got, []string{source})) {
			t.Errorf("%s: %q, %v, %v, want the commit", state, mergeBase, got, err)
		}
		if !ok && (err == nil || errors.Is(err, push.ErrRefused) || got != nil) {
			t.Errorf("%s: %v, %v, want an error that isn't a refusal", state, got, err)
		}
	}
}

// A missing commit is a fault of the repository or of git, even if the limit or
// target's history would otherwise decide what happens to it.
func TestProposedMissingCommitFirst(t *testing.T) {
	source, target := strings.Repeat("1", 40), strings.Repeat("2", 40)
	var page strings.Builder
	for i := range 1001 {
		fmt.Fprintf(&page, "%040x\n", i+1)
	}
	file := filepath.Join(t.TempDir(), "page")
	if err := os.WriteFile(file, []byte(page.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	last := fmt.Sprintf("%040x", 1001)
	for name, tc := range map[string]struct {
		list, reached string
		missing       bool
	}{
		"over the limit":             {"cat", target, true},
		"at the limit":               {"head -n 1000", target, true},
		"target reaches it":          {"tail -n 2", last, true},
		"over the limit, none lacks": {"cat", target, false},
	} {
		t.Run(name, func(t *testing.T) {
			state := "s/$/ commit/"
			if tc.missing {
				state = "$s/$/ missing/;$!s/$/ commit/"
			}
			fakeGit(t, fmt.Sprintf(`case "$*" in *cat-file*) exec sed '%[1]s' ;; esac
cat >/dev/null
case "$*" in
*--max-count*) %[2]s %[3]s ;;
*) echo %[4]s ;;
esac
`, state, tc.list, gitexectest.ShellQuote(file), tc.reached))
			_, got, err := push.Proposed(t.Context(), gitexectest.PassThrough(t), t.TempDir(), &margitv1.Manifest{}, source, target)
			if err == nil || errors.Is(err, push.ErrRefused) == tc.missing || got != nil {
				t.Errorf("%d commits, %v, want a refusal only if none is missing", len(got), err)
			}
		})
	}
}

// Only one whole OID is a merge base, and only silence with status 1 means that
// there is none.
func TestProposedMergeBaseAnswer(t *testing.T) {
	source, target := strings.Repeat("1", 40), strings.Repeat("2", 40)
	for name, tc := range map[string]struct {
		script, base string
		ok           bool
	}{
		"one commit":            {"echo " + target, target, true},
		"none":                  {"exit 1", "", true},
		"empty":                 {"exit 0", "", false},
		"empty line":            {"echo", "", false},
		"truncated":             {"echo " + target[1:], "", false},
		"no newline":            {"printf %s " + target, "", false},
		"too long":              {"echo " + target + "2", "", false},
		"upper case":            {"echo " + strings.Repeat("A", 40), "", false},
		"zero":                  {"echo " + zero, "", false},
		"leading space":         {"echo ' " + target[1:] + "'", "", false},
		"two commits":           {"echo " + target + "; echo " + source, "", false},
		"blank line after":      {"echo " + target + "; echo", "", false},
		"message":               {"echo " + target + "; echo unreadable >&2", "", false},
		"none, message":         {"echo unreadable >&2; exit 1", "", false},
		"none, commit":          {"echo " + target + "; exit 1", "", false},
		"none, empty line":      {"echo; exit 1", "", false},
		"none, too much output": {"trap '' PIPE; head -c 100000 /dev/zero; exit 1", "", false},
		"failed":                {"exit 128", "", false},
	} {
		t.Run(name, func(t *testing.T) {
			fakeGit(t, fmt.Sprintf(`case "$*" in *merge-base*) %[3]s; exit ;; esac
cat >/dev/null
case "$*" in
*cat-file*) echo "%[1]s commit" ;;
*--max-count*) echo %[1]s ;;
*) echo %[2]s ;;
esac
`, source, target, tc.script))
			base, got, err := push.Proposed(t.Context(), gitexectest.PassThrough(t), t.TempDir(), &margitv1.Manifest{}, source, target)
			if tc.ok && (err != nil || base != tc.base || !slices.Equal(got, []string{source})) {
				t.Errorf("%q, %v, %v, want %q and the commit", base, got, err, tc.base)
			}
			if !tc.ok && (err == nil || errors.Is(err, push.ErrRefused) || base != "" || got != nil) {
				t.Errorf("%q, %v, %v, want an error that isn't a refusal", base, got, err)
			}
			if strings.Contains(tc.script, "unreadable") && (err == nil || !strings.Contains(err.Error(), "unreadable")) {
				t.Errorf("%v, want git's message", err)
			}
		})
	}
}

// The walk of target's whole history ends with the context.
func TestProposedCanceled(t *testing.T) {
	source, target := strings.Repeat("1", 40), strings.Repeat("2", 40)
	started := filepath.Join(t.TempDir(), "started")
	fakeGit(t, fmt.Sprintf(`cat >/dev/null
case "$*" in
*cat-file*) echo "%[1]s commit" ;;
*--max-count*) echo %[1]s ;;
*) touch %[2]s; exec sleep 60 ;;
esac
`, source, gitexectest.ShellQuote(started)))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(started); err == nil {
				cancel()
			}
			time.Sleep(time.Millisecond)
		}
	}()
	start := time.Now()
	if _, got, err := push.Proposed(ctx, gitexectest.PassThrough(t), t.TempDir(), &margitv1.Manifest{}, source, target); err == nil || ctx.Err() == nil {
		t.Errorf("%v, %v, want the walk canceled", got, err)
	}
	if took := time.Since(start); took > 30*time.Second {
		t.Errorf("took %v", took)
	}
}
