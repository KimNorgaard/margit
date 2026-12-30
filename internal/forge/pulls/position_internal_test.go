package pulls

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

func TestPositionPath(t *testing.T) {
	const old = "dir/\xff"
	rename := storageapiv1.FileChange{PathRaw: []byte("after"), OldPathRaw: []byte(old), Status: storageapiv1.Renamed}
	recreated := storageapiv1.FileChange{PathRaw: []byte(old), Status: storageapiv1.Added}
	deleted := storageapiv1.FileChange{PathRaw: []byte("gone"), Status: storageapiv1.Deleted}
	binary := storageapiv1.FileChange{PathRaw: []byte("bin"), Status: storageapiv1.Modified, Additions: -1, Deletions: -1}
	cmp := &storageapiv1.Comparison{Files: []storageapiv1.FileChange{recreated, rename, deleted, binary}}
	for _, tt := range []struct {
		side, path string
		want       storageapiv1.FileChange
	}{
		{"old", old, rename}, {"new", "after", rename}, {"new", old, recreated}, {"old", "gone", deleted},
	} {
		cmp.Truncated = true // The listed files are still usable.
		f, err := (Position{Path: tt.path, Side: tt.side}).file(cmp)
		if err != nil || string(f.PathRaw) != string(tt.want.PathRaw) || string(f.OldPathRaw) != string(tt.want.OldPathRaw) {
			t.Errorf("%s %q: got %+v, %v, want %+v", tt.side, tt.path, f, err, tt.want)
		}
	}
	for _, tt := range []struct{ side, path, reason string }{
		{"old", "dir/\ufffd", "truncated"},
		{"old", "after", "missing"},
		{"new", "gone", "missing"},
		{"new", "bin", "binary"},
		{"old", old, "ambiguous"},
	} {
		cmp.Truncated = tt.reason == "truncated"
		if tt.reason == "ambiguous" {
			cmp.Files = append(cmp.Files, rename)
		}
		_, err := (Position{Path: tt.path, Side: tt.side}).file(cmp)
		if ref, ok := errors.AsType[*refusal](err); !ok || ref.status != http.StatusUnprocessableEntity || !strings.Contains(ref.message, tt.reason) {
			t.Errorf("%s %q: got %v, want 422 (%s)", tt.side, tt.path, err, tt.reason)
		}
	}
}

// From git diff --find-renames. A regular file became a symlink.
const typePatch = `diff --git a/type b/type
deleted file mode 100644
index 94954ab..0000000
--- a/type
+++ /dev/null
@@ -1,2 +0,0 @@
-hello
-world
diff --git a/type b/type
new file mode 120000
index 0000000..04fea06
--- /dev/null
+++ b/type
@@ -0,0 +1 @@
+world
\ No newline at end of file
`

const renamePatch = `diff --git a/before b/after
similarity index 84%
rename from before
rename to after
index ef17856..de629f0 100644
--- a/before
+++ b/after
@@ -4,4 +4,4 @@ three
 four
 five
 six
-seven
\ No newline at end of file
+eight
\ No newline at end of file
`

func TestPositionLine(t *testing.T) {
	const header = "diff --git a/f b/f\n"
	// With the same blob on both sides, --numstat says 0 0 for a type
	// change, but Git still shows the entire deletion and creation.
	same := strings.Replace(typePatch, "@@ -1,2 +0,0 @@\n-hello\n-world\n", "@@ -1 +0,0 @@\n-world\n\\ No newline at end of file\n", 1)
	same = strings.Replace(same, "94954ab", "04fea06", 1)
	for name, tt := range map[string]struct {
		status        storageapiv1.FileChangeStatus
		add, del      int64
		patch         string
		old, newLines string // 'x' at each line a comment can name
	}{
		"rename":    {storageapiv1.Renamed, 1, 1, renamePatch, "...xxxx.", "...xxxx."},
		"type":      {storageapiv1.TypeChanged, 1, 2, typePatch, "xx.", "x.."},
		"same blob": {storageapiv1.TypeChanged, 0, 0, same, "x.", "x."},
		"submodule": {storageapiv1.Added, 1, 0, header + "@@ -0,0 +1 @@\n+Subproject commit " + strings.Repeat("a", 40) + "\n", ".", "x."},
		"two hunks": {storageapiv1.Modified, 3, 1, header + "@@ -1 +1,2 @@\n--- a/f\n+++ b/f\n+@@\n@@ -10,0 +12 @@\n+\xff\n", "x..........", "xx.........x."},
		"mode only": {storageapiv1.Modified, 0, 0, header + "old mode 100644\nnew mode 100755\n", ".", "."},
	} {
		f := storageapiv1.FileChange{Status: tt.status, Additions: tt.add, Deletions: tt.del}
		for side, lines := range map[string]string{"old": tt.old, "new": tt.newLines} {
			for i, want := range lines {
				p := Position{Side: side, Line: i + 1}
				err := p.checkPatch(f, tt.patch)
				if want == 'x' && err != nil {
					t.Errorf("%s %v: %v", name, p, err)
				}
				if ref, ok := errors.AsType[*refusal](err); want == '.' && (!ok || ref.status != http.StatusUnprocessableEntity) {
					t.Errorf("%s %v: got %v, want 422", name, p, err)
				}
			}
		}
	}
}

func TestPositionMalformed(t *testing.T) {
	cut, _, _ := strings.Cut(typePatch, "@@ -0,0 +1 @@")
	if err := (Position{Side: "old", Line: 1}).checkPatch(storageapiv1.FileChange{Status: storageapiv1.TypeChanged}, cut); !errors.Is(err, errInvalidPatch) {
		t.Errorf("type change cut after the second file header: got %v, want malformed patch", err)
	}

	p := Position{Side: "new", Line: 1}
	f := storageapiv1.FileChange{Status: storageapiv1.Modified, Additions: 1, Deletions: 1}
	for _, body := range []string{
		"@@ -1 +1 @@\n-x\n+y",
		"@@ -1,2 +1,2 @@\n-x\n+y\n",
		"@@ -1 +1 @@\n-x\n+y\n-z\n",
		"@@ -1 +1 @@\n-x\n+y\n@@ -0,0 +0,0 @@\n",
		"@@ -1 +1 @@\n-x\n+y\n@@ -1 +1 @@\n z\n",
		"@@ -1 +1 @@\n-x\n+y\n\\ wrong\n",
		"@@ -1 +1 @@\n-x\n+y\ndiff --git a/x b/x\n",
		"@@ -1 +1 @@\n-x\n+y\n@@ -9 +9 @@\n",
		"@@ -1 +1 @@\n-x\n\n+y\n",
		"@@ -0 +1 @@\n-x\n+y\n",
		"@@ -1 +2 @@\n-x\n+y\n",
		"@@ -1 +2147483648 @@\n-x\n+y\n",
		"@@ -1 +1,2147483648 @@\n-x\n+y\n",
		"@@ -1 +1 @@\n-x\n?y\n",
		"@@ -1 +1 @@\n-x\n y\n",
		"@@ -1 +1 @@\n z\n",
		"@@ broken\n",
	} {
		if err := p.checkPatch(f, "diff --git a/x b/x\n"+body); !errors.Is(err, errInvalidPatch) {
			t.Errorf("got %v for %q, want malformed patch", err, body)
		}
	}
}

func FuzzPositionLine(f *testing.F) {
	f.Add(renamePatch, false, 7)
	f.Add(typePatch, true, 1)
	f.Fuzz(func(t *testing.T, patch string, changeType bool, n int) {
		file := storageapiv1.FileChange{Status: storageapiv1.Renamed, Additions: 1, Deletions: 1}
		if changeType {
			file.Status, file.Deletions = storageapiv1.TypeChanged, 2
		}
		p := Position{Side: "new", Line: n}
		if p.checkPatch(file, patch) == nil && (n < 1 || p.checkPatch(file, patch+"\n") == nil) {
			t.Errorf("accepted line %d outside the file or a malformed patch", n)
		}
	})
}
