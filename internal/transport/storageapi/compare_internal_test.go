package storageapi

import (
	"slices"
	"strings"
	"testing"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/margit/storageapi/v1"
)

// TestFileListsRefused covers output git doesn't print, which fails the
// request rather than producing a wrong file.
func TestFileListsRefused(t *testing.T) {
	split := func(s string) [][]byte { return (&capped{buf: []byte(s), max: len(s)}).tokens() }
	for _, s := range []string{"\x00a\x00", "X\x00a\x00"} {
		if _, err := parseNameStatus(split(s)); err == nil {
			t.Errorf("status %q: no error", s)
		}
	}
	for _, s := range []string{"1\t2\x00", "x\t2\ta\x00", "1\tx\ta\x00"} {
		if _, err := parseNumstat(split(s)); err == nil {
			t.Errorf("count %q: no error", s)
		}
	}
}

func TestJoin(t *testing.T) {
	file := func(p string) *storageapiv1.FileChange { return &storageapiv1.FileChange{PathRaw: []byte(p)} }
	if _, _, err := join([]*storageapiv1.FileChange{file("a")}, []lineCount{{path: []byte("b")}}, false); err == nil {
		t.Error("different paths: no error")
	}
	if _, _, err := join([]*storageapiv1.FileChange{file("a"), file("b")}, []lineCount{{path: []byte("a")}}, false); err == nil {
		t.Error("different lengths: no error")
	}
	files, truncated, err := join([]*storageapiv1.FileChange{file("a"), file("b")}, []lineCount{{path: []byte("a"), additions: 3}}, true)
	if err != nil || len(files) != 1 || files[0].GetAdditions() != 3 || !truncated {
		t.Errorf("cut lists: got %v, %v, %v", files, truncated, err)
	}
}

// TestFileListsCut parses lists that the cap cut in the middle of a rename.
// Only whole entries are kept.
func TestFileListsCut(t *testing.T) {
	status := &capped{max: len("M\x00a\x00R100\x00old\x00ne")}
	_, _ = status.Write([]byte("M\x00a\x00R100\x00old\x00new\x00"))
	files, err := parseNameStatus(status.tokens())
	if err != nil || len(files) != 1 || files[0].GetPath() != "a" || !status.over {
		t.Errorf("got %v, %v, over %v", files, err, status.over)
	}
	counts, err := parseNumstat((&capped{buf: []byte("1\t0\ta\x000\t0\t\x00old\x00"), max: 99}).tokens())
	if err != nil || len(counts) != 1 || string(counts[0].path) != "a" {
		t.Errorf("got %v, %v", counts, err)
	}
	if got := (&capped{buf: []byte("abc")}).tokens(); got != nil {
		t.Errorf("tokens without a NUL = %q", got)
	}
	got := (&capped{buf: []byte("a\x00b\x00c")}).tokens()
	if !slices.EqualFunc(got, [][]byte{[]byte("a"), []byte("b")}, func(a, b []byte) bool { return strings.EqualFold(string(a), string(b)) }) {
		t.Errorf("tokens = %q", got)
	}
}
