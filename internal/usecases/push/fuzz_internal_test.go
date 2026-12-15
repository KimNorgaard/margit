package push

import (
	"bytes"
	"cmp"
	"errors"
	"testing"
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
