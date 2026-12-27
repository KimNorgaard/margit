package decide

import (
	"regexp"
	"slices"
	"testing"
)

func TestBinaryFiles(t *testing.T) {
	for in, want := range map[string][]BinaryFile{
		"":                             nil,
		"1\t2\ta\x00-\t-\tb\x00":       {{Path: "b"}},
		"1\t0\t\x00a\x00b\x00":         nil,
		"-\t-\t\x00a and b\x00c\x00":   {{Path: "c", OldPath: "a and b"}},
		"-\t-\ttab\tæ\x00":             {{Path: `"tab\t\u00e6"`}},
		"-\t-\ta\u202eb\x00":           {{Path: `"a\u202eb"`}},
		"-\t-\ta\ufe0f\x00":            {{Path: `"a\ufe0f"`}},
		"-\t-\tא/1\x00-\t-\t1/א\x00":   {{Path: `"\u05d0/1"`}, {Path: `"1/\u05d0"`}},
		"-\t-\t\xff\x00-\t-\t�\x00":    {{Path: `"\xff"`}, {Path: `"\ufffd"`}},
		"-\t-\t\"a\"\x00-\t-\ta\x00":   {{Path: `"\"a\""`}, {Path: "a"}},
		"-\t-\ta\x00-\t-\t-\t-\tb\x00": {{Path: "a"}, {Path: `"-\t-\tb"`}},
		"-\t-\ta \x00-\t-\t a\x00":     {{Path: `"a "`}, {Path: `" a"`}},
		"-\t-\t\x00 \x00a b\x00":       {{Path: "a b", OldPath: `" "`}},
	} {
		if got, err := binaryFiles([]byte(in)); err != nil || !slices.Equal(got, want) {
			t.Errorf("%q: %+v, %v, want %+v", in, got, err, want)
		}
	}
	for _, in := range []string{
		"x\t2\ta\x00", "2\tx\ta\x00", "-\t1\ta\x00", "1\t-\ta\x00", "\t1\ta\x00", "1\t\ta\x00", "-1\t1\ta\x00", "1\t+1\ta\x00", "--\t--\ta\x00",
		"1\t1\ta\x00-\t1\tb\x00", "-\t1\t\x00a\x00b\x00",
		"-\t-\ta", "\x00", "-\ta\x00", "-\t-\t\x00", "-\t-\t\x00a\x00", "-\t-\t\x00a\x00b", "-\t-\t\x00\x00b\x00", "-\t-\t\x00a\x00\x00",
	} {
		if got, err := binaryFiles([]byte(in)); err == nil || got != nil {
			t.Errorf("%q: %+v, %v, want an error", in, got, err)
		}
	}
}

var (
	numstatRecord = `(?s:([0-9]+\t[0-9]+|-\t-)\t(?:([^\x00]+)|\x00([^\x00]+)\x00([^\x00]+))\x00)`
	numstatRE     = regexp.MustCompile(numstatRecord)
	numstatAllRE  = regexp.MustCompile(`\A(?:` + numstatRecord + `)*\z`)
)

// FuzzBinaryFiles checks that binaryFiles accepts only whole records with valid counts,
// and names exactly the files whose counts are both "-".
func FuzzBinaryFiles(f *testing.F) {
	for _, in := range []string{
		"", "1\t2\ta\x00-\t-\tb\x00", "0\t0\t\x00a\x00b\x00", "-\t-\t\x00a and b\x00c\x00",
		"-\t-\ta\u202e\n\xff\x00", "x\t2\ta\x00", "-\t1\ta\x00", "1\t-\ta\x00", "-\t-\ta", "-\t-\t\x00a\x00",
	} {
		f.Add([]byte(in))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		got, err := binaryFiles(b)
		if err != nil {
			if got != nil {
				t.Fatalf("%q: %+v with the error %v", b, got, err)
			}
			return
		}
		if !numstatAllRE.Match(b) {
			t.Fatalf("%q: accepted malformed output as %+v", b, got)
		}
		var want []BinaryFile
		for _, m := range numstatRE.FindAllSubmatch(b, -1) {
			if string(m[1]) == "-\t-" {
				want = append(want, BinaryFile{Path: displayPath(slices.Concat(m[2], m[4])), OldPath: displayPath(m[3])})
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%q: %+v, want %+v", b, got, want)
		}
	})
}
