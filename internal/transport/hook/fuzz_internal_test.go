package hook

import (
	"path/filepath"
	"strings"
	"testing"
)

// FuzzQuarantine checks that git can name no directory but an incoming one
// directly under the repository's objects.
func FuzzQuarantine(f *testing.F) {
	const objects = "/cache/r.git/objects"
	f.Add("")
	f.Add(objects + "/./tmp_objdir-incoming-a")
	f.Add(objects + "/tmp_objdir-incoming-a/../../../x.git/objects")
	f.Add(objects + "/pack")
	f.Add("tmp_objdir-incoming-a")
	f.Fuzz(func(t *testing.T, q string) {
		got, ok := (&push{objects: objects}).quarantine(q)
		if !ok || q == "" {
			return
		}
		name, under := strings.CutPrefix(got, objects+"/")
		if !under || name != filepath.Base(name) || !strings.HasPrefix(name, "tmp_objdir-incoming-") {
			t.Fatalf("%q gives %q", q, got)
		}
	})
}
