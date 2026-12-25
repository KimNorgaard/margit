package push

import (
	"bytes"
	"cmp"
	"errors"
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
