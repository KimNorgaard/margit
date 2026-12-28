package push

import (
	"bytes"
	"cmp"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/wal"
)

// FuzzParse checks that the updates parsed from the hook's lines say exactly
// what the lines said. A difference would commit another ref than git updates.
func FuzzParse(f *testing.F) {
	f.Add([]byte(zeroOID + " " + testOID + " refs/heads/main\n"))
	f.Add([]byte(testOID + " " + zeroOID + " refs/heads/a b\r\n" + testOID + " " + testOID + " refs/x"))
	f.Add([]byte(testOID + " refs/heads/main\n"))
	f.Add([]byte("\n"))
	f.Fuzz(func(t *testing.T, b []byte) {
		updates, err := parse(b)
		if err != nil {
			if !errors.Is(err, ErrRefused) {
				t.Fatalf("error %v isn't a refusal", err)
			}
			return
		}
		var out []byte
		for _, u := range updates {
			out = append(out, cmp.Or(u.GetOldOid(), zeroOID)+" "+cmp.Or(u.GetNewOid(), zeroOID)+" "...)
			out = append(append(out, u.GetRef()...), '\n')
		}
		if !bytes.Equal(bytes.TrimSuffix(out, []byte("\n")), bytes.TrimSuffix(b, []byte("\n"))) {
			t.Fatalf("%q parsed as %q", b, out)
		}
	})
}

// FuzzOIDLines checks that rev-list output is taken only if it is whole lines of
// object IDs, wherever the reads from the pipe split it. A dropped or altered
// commit would lose its introducer.
func FuzzOIDLines(f *testing.F) {
	f.Add([]byte(testOID+"\n"+zeroOID+"\n"), uint8(7))
	f.Add([]byte(testOID+"\n"+testOID), uint8(41))
	f.Add([]byte(testOID+"\r\n"), uint8(1))
	f.Add([]byte("\n"), uint8(0))
	f.Add([]byte{}, uint8(0))
	f.Fuzz(func(t *testing.T, b []byte, size uint8) {
		valid := true
		for l := range bytes.Lines(b) {
			id, ok := bytes.CutSuffix(l, []byte("\n"))
			valid = valid && ok && isOID(id)
		}

		var got []byte
		o := oidLines{each: func(id string) error {
			got = append(got, id+"\n"...)
			return nil
		}}
		var err error
		for c := range slices.Chunk(b, int(size)+1) {
			if _, err = o.Write(c); err != nil {
				break
			}
		}
		if err == nil {
			err = o.end()
		}
		if (err == nil) != valid || valid && !bytes.Equal(got, b) {
			t.Fatalf("%q read as %q, %v", b, got, err)
		}
	})
}

// FuzzParseLookUp checks that cat-file's answer is taken only if it says for
// every commit, in order, whether the repository held it. A wrong answer could
// hide that an earlier introducer is unknown.
func FuzzParseLookUp(f *testing.F) {
	commits := []string{testOID, strings.Repeat("2", 40), strings.Repeat("3", 40)}
	f.Add([]byte(commits[0]+" commit\n"+commits[1]+" missing\n"+commits[2]+" commit\n"), uint8(3))
	f.Add([]byte(commits[1]+" missing\n"+commits[0]+" commit\n"), uint8(2))
	f.Add([]byte(commits[0]+" commit\n"), uint8(2))
	f.Add([]byte(commits[0]+" commit\n"+commits[1]+" missing\n"), uint8(1))
	f.Add([]byte(commits[0]+" tree\n"), uint8(1))
	f.Add([]byte(commits[0]+" missing"), uint8(1))
	f.Add([]byte(commits[0]+" missing\r\n"), uint8(1))
	f.Add([]byte{}, uint8(0))
	f.Fuzz(func(t *testing.T, b []byte, n uint8) {
		asked := commits[:int(n)%(len(commits)+1)]

		// Every valid answer, as each commit is either held or missing.
		var want []wal.IntroducedCommit
		valid := false
		for set := range 1 << len(asked) {
			var answer string
			found := make([]wal.IntroducedCommit, 0, len(asked))
			for i, c := range asked {
				held := set>>i&1 == 1
				if held {
					answer += c + " commit\n"
				} else {
					answer += c + " missing\n"
				}
				found = append(found, wal.IntroducedCommit{OID: c, Held: held})
			}
			if answer == string(b) {
				want, valid = found, true
			}
		}

		got, err := parseLookUp(b, asked)
		if (err == nil) != valid || !slices.Equal(got, want) {
			t.Fatalf("%q for %d commits read as %v, %v, want %v", b, len(asked), got, err, want)
		}
	})
}

// FuzzParseHasCommit checks that cat-file's answer about one object is taken only if it is
// one whole line about that object. Another answer read as absent would refuse a report,
// and one read as present would record a result for a commit that the repository lacks.
func FuzzParseHasCommit(f *testing.F) {
	for _, answer := range []string{
		testOID + " commit\n", testOID + " missing\n", testOID + " tree\n", testOID + " blob\n", testOID + " tag\n",
		testOID + " commit", testOID + " commit\r\n", testOID + " commit\n\n", testOID + " commit 42\n",
		testOID + " commit\n" + testOID + " commit\n", testOID + " ambiguous\n",
		strings.Repeat("2", 40) + " commit\n", " commit\n", "\n", "",
	} {
		f.Add([]byte(answer))
	}
	line := regexp.MustCompile(`\A` + testOID + ` (commit|missing|tree|blob|tag)\n\z`)
	f.Fuzz(func(t *testing.T, b []byte) {
		m := line.FindSubmatch(b)
		want := m != nil && string(m[1]) == "commit"
		if got, err := parseHasCommit(b, testOID); got != want || (err == nil) != (m != nil) {
			t.Fatalf("%q read as %t, %v, want %t and an error %t", b, got, err, want, m == nil)
		}
	})
}

// FuzzParseMergeBase checks that merge-base's answer is taken only if it is one
// whole commit ID with status 0, or silence with status 1. A wrong answer would
// give a merge base that git didn't find, or hide that git failed.
func FuzzParseMergeBase(f *testing.F) {
	f.Add(0, []byte(testOID+"\n"), []byte{})
	f.Add(1, []byte{}, []byte{})
	f.Add(0, []byte{}, []byte{})
	f.Add(0, []byte("\n"), []byte{})
	f.Add(0, []byte(testOID), []byte{})
	f.Add(0, []byte(testOID[1:]+"\n"), []byte{})
	f.Add(0, []byte(testOID+"1\n"), []byte{})
	f.Add(0, []byte(testOID+"\r\n"), []byte{})
	f.Add(0, []byte(testOID+"\n\n"), []byte{})
	f.Add(0, []byte(testOID+"\n"+testOID+"\n"), []byte{})
	f.Add(0, []byte(strings.Repeat("A", 40)+"\n"), []byte{})
	f.Add(0, []byte(zeroOID+"\n"), []byte{})
	f.Add(0, []byte(testOID+"\n"), []byte("error: unreadable\n"))
	f.Add(1, []byte(testOID+"\n"), []byte{})
	f.Add(1, []byte("\n"), []byte{})
	f.Add(1, []byte{}, []byte("error: unreadable\n"))
	f.Add(128, []byte{}, []byte("fatal: Not a valid commit name\n"))
	f.Add(128, []byte(testOID+"\n"), []byte{})
	f.Add(-1, []byte(testOID+"\n"), []byte{})
	f.Add(-1, []byte{}, []byte{})

	line := regexp.MustCompile(`\A[0-9a-f]{40}\n\z`)
	f.Fuzz(func(t *testing.T, status int, stdout, stderr []byte) {
		found := status == 0 && line.Match(stdout) && string(stdout) != zeroOID+"\n" && len(stderr) == 0
		none := status == 1 && len(stdout)+len(stderr) == 0
		want := ""
		if found {
			want = string(stdout[:40])
		}

		got, ok := parseMergeBase(status, stdout, stderr)
		if ok != (found || none) || got != want {
			t.Fatalf("status %d, %q, stderr %q read as %q, %v, want %q, %v", status, stdout, stderr, got, ok, want, found || none)
		}
	})
}
