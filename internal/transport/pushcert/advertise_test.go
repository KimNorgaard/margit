package pushcert_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/transport/pushcert"
)

func pkt(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }

const (
	zero = "0000000000000000000000000000000000000000"
	oid  = "0123456789abcdef0123456789abcdef01234567"
)

func TestAdvertise(t *testing.T) {
	for _, ref := range []string{zero + " capabilities^{}", oid + " refs/heads/main"} {
		for _, version := range []string{"", pkt("version 1\n")} {
			nonce := pushcert.SSHNonce()
			line := ref + "\x00report-status atomic"
			rest := pkt(oid+" refs/heads/dev\n") + "0000" + "report"
			input := version + pkt(line+"\n") + rest
			want := version + pkt(line+" push-cert="+nonce+"\n") + rest
			for split := range len(input) + 1 {
				var dst bytes.Buffer
				out := pushcert.Advertise(&dst, nonce)
				for _, s := range []string{input[:split], input[split:]} {
					if n, err := out.Write([]byte(s)); n != len(s) || err != nil {
						t.Fatalf("split %d: %d, %v", split, n, err)
					}
				}
				if err := out.Close(); err != nil || dst.String() != want {
					t.Fatalf("split %d: %q, %v", split, dst.String(), err)
				}
			}
		}
	}
}

func TestAdvertisementErrors(t *testing.T) {
	for _, input := range []string{"", "00", "0000", "fff1", "xxxx", pkt("version 1\n"), pkt("no capabilities\n"), pkt("x\x00push-cert=y\n"), pkt("x\x00" + strings.Repeat("x", 65513) + "\n")} {
		out := pushcert.Advertise(io.Discard, pushcert.SSHNonce())
		_, err := out.Write([]byte(input))
		if err == nil {
			err = out.Close()
		}
		if !errors.Is(err, pushcert.ErrInvalid) {
			t.Errorf("bad advertisement (%d bytes): %v", len(input), err)
		}
	}
	for _, s := range []string{pkt("version 1\n"), pkt(oid + " refs/heads/a\x00atomic\n")} {
		out := pushcert.Advertise(shortWriter{}, pushcert.SSHNonce())
		if _, err := out.Write([]byte(s)); !errors.Is(err, io.ErrShortWrite) {
			t.Fatal(err)
		}
	}
}

type shortWriter struct{}

func (shortWriter) Write([]byte) (int, error) { return 0, nil }

func FuzzAdvertise(f *testing.F) {
	f.Add(pkt("version 1\n")+pkt(zero+" capabilities^{}\x00atomic\n")+"0000", 5)
	f.Add("0000", 3)
	f.Fuzz(func(t *testing.T, s string, at int) {
		if at < 0 || at > len(s) {
			return
		}
		run := func(split int) (string, error) {
			var dst bytes.Buffer
			w := pushcert.Advertise(&dst, "AAAA")
			for _, p := range []string{s[:split], s[split:]} {
				if _, err := w.Write([]byte(p)); err != nil {
					return "", err
				}
			}
			return dst.String(), w.Close()
		}
		a, x := run(0)
		b, y := run(at)
		if a != b || !errors.Is(x, y) {
			t.Fatalf("split %d changed result", at)
		}
	})
}
