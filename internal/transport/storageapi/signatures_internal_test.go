package storageapi

import (
	"bytes"
	"encoding/json/v2"
	"strings"
	"testing"
)

const (
	oidA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	oidB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func TestParseObjects(t *testing.T) {
	out := oidA + " commit 3\na\nb\n" + oidB + " tag 0\n\n"
	for n := range len(out) {
		got, err := parseObjects([]byte(out[:n]), true)
		wantA := n >= len(oidA+" commit 3\na\nb\n")
		if b, ok := got[oidA]; err != nil || ok != wantA || ok && string(b) != "a\nb" || len(got) > 1 {
			t.Errorf("cut at %d: got %q, %v", n, got, err)
		}
	}
	if got, err := parseObjects([]byte(out), false); err != nil || len(got) != 2 || len(got[oidB]) != 0 {
		t.Errorf("whole: got %q, %v", got, err)
	}
	for _, bad := range []string{
		oidA + " missing\n", oidA + " commit 3\na\nb", oidA + " commit x\n", oidA + " commit -1\n", "x commit 1\na\n", oidA, "\n",
	} {
		if got, err := parseObjects([]byte(bad), false); err == nil {
			t.Errorf("%q: got %q, want an error", bad, got)
		}
	}
}

func FuzzParseObjects(f *testing.F) {
	f.Add([]byte(oidA+" commit 3\na\nb\n"+oidB+" tag 0\n\n"), true)
	f.Add([]byte(oidA+" missing\n"), false)
	f.Fuzz(func(t *testing.T, b []byte, cut bool) {
		objects, _ := parseObjects(b, cut)
		for oid, o := range objects {
			if !isOID(oid) || !bytes.Contains(b, o) {
				t.Errorf("object %q", oid)
			}
		}
	})
}

func TestParseTag(t *testing.T) {
	head := "object " + oidA + "\ntype commit\ntag v1\n"
	for name, tc := range map[string]struct {
		tag, target, tagger string
	}{
		"whole":            {head + "tagger A B <a@b> 5 +0100\n\nobject " + oidB + "\ntagger x <y> 1 +0000\n", oidA, "A B|a@b"},
		"no tagger":        {head + "\nm\n", oidA, ""},
		"no date":          {head + "tagger A <a@b>\n\nm\n", oidA, ""},
		"no name":          {head + "tagger <a@b> 5 +0100\n\nm\n", oidA, "|a@b"},
		"malformed":        {"object x\ntagger\n\n", "", ""},
		"empty":            {"", "", ""},
		"not UTF-8":        {head + "tagger \xff <a@b> 5 +0100\n\n", oidA, "\ufffd|a@b"},
		"offset not UTF-8": {head + "x y\ntagger A <a@b> 5 \xff\n\n", oidA, ""},
		"long offset":      {head + "tagger A <a@b> 5 +01000\n\n", oidA, ""},
		"no offset":        {head + "tagger A <a@b> 5\n\n", oidA, ""},
		"date with words":  {head + "tagger A <a@b> soon\n\n", oidA, ""},
	} {
		target, tagger := parseTag([]byte(tc.tag))
		gotTarget, gotTagger := "", ""
		if target != nil {
			gotTarget = *target
		}
		if tagger != nil {
			gotTagger = strings.Join([]string{tagger.Name, tagger.Email}, "|")
		}
		if gotTarget != tc.target || gotTagger != tc.tagger {
			t.Errorf("%s: got %q, %q", name, gotTarget, gotTagger)
		}
	}
}

func FuzzParseTag(f *testing.F) {
	f.Add([]byte("object " + oidA + "\ntype commit\ntag v1\ntagger A <a@b> 5 +0100\n\nm\n"))
	f.Add([]byte("object " + oidA + "\nx y\ntagger A <a@b> 5 \xff\n\n"))
	f.Fuzz(func(t *testing.T, b []byte) {
		target, tagger := parseTag(b)
		if target != nil && !isOID(*target) {
			t.Errorf("target %q", *target)
		}

		// A pushed tag that has no JSON would fail the whole page.
		if _, err := json.Marshal(tagger); err != nil {
			t.Errorf("tagger %+v: %v", tagger, err)
		}
	})
}
