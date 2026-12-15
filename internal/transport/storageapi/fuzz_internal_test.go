package storageapi

import (
	"bytes"
	"testing"
)

// FuzzLog cuts git log output at any byte, as maxPage does. What is left must
// be whole commits from the start of the output.
func FuzzLog(f *testing.F) {
	one := []byte("a\x00\x00n\x00e\x001 +0000\x00c\x00e\x002 -0100\x00m\n\x00")
	f.Add(one)
	f.Add(bytes.Repeat(one, 2))
	f.Add(append(bytes.Clone(one), one[:12]...))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, b []byte) {
		got := wholeCommits(b)
		if !bytes.HasPrefix(b, got) {
			t.Fatalf("%q isn't a prefix of %q", got, b)
		}
		n, all := bytes.Count(got, []byte{0}), bytes.Count(b, []byte{0})
		if n != all-all%logFields || (n > 0 && got[len(got)-1] != 0) {
			t.Fatalf("kept %d fields of %d in %q", n, all, b)
		}
		if list, err := parseLog(got); err == nil && len(list.Commits) != n/logFields {
			t.Fatalf("%d commits from %d fields", len(list.Commits), n)
		}
		_, _ = parseLog(b)
	})
}

// FuzzEntries splits ls-tree output at any byte, as a pipe does. The split
// must not change the records kept, and no record may panic the parser.
func FuzzEntries(f *testing.F) {
	rec := "100644 blob 1111111111111111111111111111111111111111       1\tname\x00"
	f.Add([]byte(rec), 10)
	f.Add([]byte(rec+rec), len(rec))
	f.Add([]byte(rec+"040000 tree"), 70)
	f.Add([]byte("\t\x00"), 0)
	f.Fuzz(func(t *testing.T, b []byte, at int) {
		at = min(max(at, 0), len(b))
		var whole, split entries
		_, _ = whole.Write(b)
		_, _ = split.Write(b[:at])
		_, _ = split.Write(b[at:])
		if !bytes.Equal(whole.buf, split.buf) || whole.n != split.n || whole.truncated != split.truncated {
			t.Fatalf("split at %d keeps %d records, whole keeps %d", at, split.n, whole.n)
		}
		for r := range bytes.SplitSeq(whole.buf, []byte{0}) {
			_, _ = parseEntry(r)
		}
	})
}
