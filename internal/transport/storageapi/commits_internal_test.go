package storageapi

import "testing"

// TestParseLogRefused covers output git doesn't print, which fails the
// request rather than producing a commit with fields from the next one.
func TestParseLogRefused(t *testing.T) {
	for _, out := range []string{
		"a\x00\x00n\x00e\x00",
		"a\x00\x00n\x00e\x00x +0000\x00c\x00e\x001 +0000\x00m\x00",
		"a\x00\x00n\x00e\x001 +0000\x00c\x00e\x00y +0000\x00m\x00",
	} {
		if _, err := parseLog([]byte(out)); err == nil {
			t.Errorf("%q: no error", out)
		}
	}
	list, err := parseLog([]byte("a\x00\x00n\x00e\x001 +0000\x00c\x00e\x002 -0100\x00m\n\x00"))
	if err != nil || len(list.GetCommits()) != 1 || list.GetCommits()[0].GetCommitter().GetTime() != 2 {
		t.Errorf("got %v, %v", list, err)
	}
}
