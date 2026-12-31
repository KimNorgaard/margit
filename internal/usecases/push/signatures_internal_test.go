package push

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"

	"github.com/KimNorgaard/margit/internal/admission"
)

func TestVerifyBatch(t *testing.T) {
	commit, err := os.ReadFile(filepath.Join("..", "..", "sshsig", "testdata", "ed25519.commit"))
	if err != nil {
		t.Fatal(err)
	}
	record := fmt.Sprintf("%s commit %d\n%s\n", testOID, len(commit), commit)
	for _, b := range []string{"", record, record + record, record + record + "\n", record + record + record} {
		result := []admission.CommitSignature{{OID: testOID}, {OID: testOID}}
		if got := verifyBatch(t.Context(), []byte(b), result); got != (b == record+record) {
			t.Errorf("%d bytes: verified = %t", len(b), got)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if verifyBatch(ctx, []byte(record), []admission.CommitSignature{{OID: testOID}}) {
		t.Error("verified after cancellation")
	}
}

func FuzzBatchCommit(f *testing.F) {
	const prefix = testOID + " commit "
	for _, body := range []string{"1\nx\n", "2\nx\n\nnext", "1\nx", "+1\nx\n", "01\nx\n", "-1\n", "0\n\n", "9223372036854775807\n"} {
		f.Add([]byte(prefix + body))
	}
	f.Add([]byte(testOID + " tree 1\nx\n"))
	f.Add([]byte(testOID + " missing\n"))
	f.Add([]byte(zeroOID + " commit 1\nx\n"))
	head := regexp.MustCompile(`^` + prefix + `([1-9][0-9]{0,6})\n`)
	f.Fuzz(func(t *testing.T, b []byte) {
		raw, rest, ok := batchCommit(b, testOID)
		m := head.FindSubmatch(b)
		if m == nil {
			if ok {
				t.Fatalf("accepted malformed header %.100q", b)
			}
			return
		}
		size, _ := strconv.Atoi(string(m[1]))
		body := b[len(m[0]):]
		want := len(body) > size && body[size] == '\n'
		if ok != want || ok && (!bytes.Equal(raw, body[:size]) || !bytes.Equal(rest, body[size+1:])) {
			t.Fatalf("batch %.100q: got %d bytes, %d left, ok %t", b, len(raw), len(rest), ok)
		}
	})
}
