package pushcert_test

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/KimNorgaard/margit/internal/transport/pushcert"
)

const (
	caps       = " report-status-v2 side-band-64k quiet atomic object-format=sha1 agent=git/2.98.0 session-id=git"
	header     = "certificate version 0.1\npusher user 1700000000 +0100\n"
	privateURL = "pushee https://secret.invalid/x/y\n"
	nonceLine  = "nonce test_challenge\n\n"
	move       = zero + " " + oid + " refs/heads/a\n"
	del        = oid + " " + zero + " refs/heads/\xff\n"
	armor      = "-----BEGIN SSH SIGNATURE-----\nYWJjZA==\n-----END SSH SIGNATURE-----\n"
)

func envelope(fields, updates string) string {
	var b strings.Builder
	b.WriteString(pkt("push-cert\x00" + caps))
	for line := range strings.Lines(fields + updates + armor + "push-cert-end\n") {
		b.WriteString(pkt(line))
	}
	b.WriteString("0000")
	return b.String()
}

func valid(n string) bool                  { return n == "test_challenge" }
func ignore([]byte, *pushcert.Certificate) {}

func TestCopy(t *testing.T) {
	shallow := pkt("shallow " + oid)
	pack := "PACK\x00" + pkt("push-cert\x00") + "0000"
	for _, s := range []string{"", shallow} {
		for _, url := range []string{"", privateURL} {
			payload := header + url + nonceLine + move + del
			in := s + envelope(header+url+nonceLine, move+del)
			commands := s + pkt(strings.TrimSuffix(move, "\n")+"\x00"+caps) + pkt(strings.TrimSuffix(del, "\n")) + "0000"
			var out bytes.Buffer
			checked, ready := false, false
			check := func(n string) bool {
				if checked {
					t.Fatal("nonce checked twice")
				}
				checked = true
				return valid(n)
			}
			accept := func(prefix []byte, c *pushcert.Certificate) {
				if !checked || ready || out.Len() != 0 || string(prefix) != commands || c == nil || string(c.Payload) != payload || string(c.Updates) != move+del || string(c.Signature) != armor {
					t.Fatal("wrong hook bytes, translation or order")
				}
				ready = true
			}
			src := io.MultiReader(iotest.OneByteReader(strings.NewReader(in)), checkReader{t, &ready, strings.NewReader(pack)})
			if err := pushcert.Copy(&out, src, check, accept); err != nil || !ready || out.String() != commands+pack {
				t.Fatalf("copy: %v", err)
			}
		}
	}
}

// The client can wait here, including when no pack is needed.
type checkReader struct {
	t     *testing.T
	ready *bool
	io.Reader
}

func (r checkReader) Read(b []byte) (int, error) {
	if !*r.ready {
		r.t.Fatal("blocked on pack before deciding certificate")
	}
	return r.Reader.Read(b)
}

func TestUnsigned(t *testing.T) {
	for _, input := range []string{"0000", pkt(move+"\x00atomic") + "0000PACK" + pkt("push-cert"), pkt("shallow "+oid) + pkt(move) + "0000"} {
		var out bytes.Buffer
		called := false
		err := pushcert.Copy(&out, strings.NewReader(input), nil, func(prefix []byte, c *pushcert.Certificate) {
			if c != nil || called || !strings.HasPrefix(input, string(prefix)) || out.Len() != 0 {
				t.Fatal("bad prefix")
			}
			called = true
		})
		if err != nil || !called || input != out.String() {
			t.Errorf("unsigned copy: %v", err)
		}
	}
}

func TestRefuseCertificate(t *testing.T) {
	good := envelope(header+nonceLine, move)
	replace := func(a, b string) string {
		t.Helper()
		if !strings.Contains(good, pkt(a)) {
			t.Fatal("bad test setup")
		}
		return strings.Replace(good, pkt(a), pkt(b), 1)
	}
	cases := map[string]string{
		"short": "000", "invalid header": "zzzz", "too large": "fff1", "truncated": "0009x", "delimiter": "0001",
		"unsolicited": pkt(move) + good, "missing NUL": replace("push-cert\x00"+caps, "push-cert"),
		"options":         replace("push-cert\x00"+caps, "push-cert\x00push-options"),
		"control":         replace("push-cert\x00"+caps, "push-cert\x00agent=a\x00atomic"),
		"format":          replace("push-cert\x00"+caps, "push-cert\x00object-format=sha256"),
		"version":         replace("certificate version 0.1\n", "certificate version 0.2\n"),
		"empty pusher":    envelope("certificate version 0.1\npusher \n"+nonceLine, move),
		"duplicate nonce": envelope(header+"nonce abc\n"+nonceLine, move),
		"missing nonce":   envelope(header+"\n", move),
		"nonce mismatch":  envelope(header+"nonce bad\n\n", move),
		"push option":     envelope(header+"push-option a\n"+nonceLine, move),
		"no separator":    envelope(header+strings.TrimSuffix(nonceLine, "\n"), move),
		"multi-line":      replace(move, move+del), "NUL": replace(move, move[:85]+"\x00tail\n"), "CR": replace(move, "a\r\n"), "no LF": replace(move, "abc"),
		"no update":        envelope(header+nonceLine, ""),
		"sha256":           replace(move, strings.Repeat("a", 24)+move),
		"wrong oid":        replace(move, "G"+move[1:]),
		"bad name":         replace(move, move[:82]+"refs/heads/..\n"),
		"two signatures":   envelope(header+nonceLine, move+armor),
		"trailing":         replace("-----END SSH SIGNATURE-----\n", "tail\n"),
		"flush before end": strings.TrimSuffix(good, pkt("push-cert-end\n")+"0000") + "0000",
		"no flush":         strings.TrimSuffix(good, "0000"),
		"commands after":   strings.TrimSuffix(good, "0000") + pkt(del) + "0000",
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			var dst bytes.Buffer
			err := pushcert.Copy(&dst, strings.NewReader(input), valid, func([]byte, *pushcert.Certificate) { t.Fatal("reached Git") })
			if !errors.Is(err, pushcert.ErrInvalid) || dst.Len() != 0 {
				t.Errorf("got %v, %d bytes", err, dst.Len())
			}
		})
	}
	if err := pushcert.Copy(io.Discard, strings.NewReader(good), nil, ignore); !errors.Is(err, pushcert.ErrInvalid) {
		t.Error("accepted disabled push")
	}
}

func TestCopyLimits(t *testing.T) {
	const limit = 10 << 20
	// The prefix can be larger than the inspection window on unsigned pushes.
	many := strings.Repeat(pkt(strings.Repeat("a", 65516)), 161)
	for _, tail := range []string{"0000", pkt("push-cert\x00" + caps)} {
		ready := false
		err := pushcert.Copy(io.Discard, strings.NewReader(many+tail), valid, func(prefix []byte, c *pushcert.Certificate) {
			ready = c == nil && len(prefix) <= limit && len(prefix) >= limit-65520
		})
		if !ready || tail == "0000" && err != nil || tail != "0000" && !errors.Is(err, pushcert.ErrInvalid) {
			t.Errorf("overflow guard: %v", err)
		}
	}
	// Keep the command prefix within 10 MiB but go one byte past the hook bound.
	long := strings.TrimSuffix(move, "\n")
	line := long + strings.Repeat("a", 1023-len(long)) + "\n"
	updates := strings.Repeat(line, 8192)
	if err := pushcert.Copy(io.Discard, strings.NewReader(envelope(header+nonceLine, updates)), valid, ignore); err != nil {
		t.Fatal(err)
	}
	input := envelope(header+nonceLine, updates[:len(updates)-1]+"x\n")
	if err := pushcert.Copy(io.Discard, strings.NewReader(input), valid, ignore); !errors.Is(err, pushcert.ErrInvalid) {
		t.Fatal("over hook limit", err)
	}
	// Vary the pushee by one byte so the final flush just fits or just exceeds 10 MiB.
	shallow := pkt("shallow " + oid)
	space := limit - len(envelope(header+"pushee \n"+nonceLine, move))
	prefix := strings.Repeat(shallow, (space-1)/len(shallow))
	for _, extra := range []int{0, 1} {
		url := "pushee " + strings.Repeat("x", space-len(prefix)+extra) + "\n"
		input := prefix + envelope(header+url+nonceLine, move)
		err := pushcert.Copy(io.Discard, strings.NewReader(input), valid, ignore)
		if extra == 0 && err != nil || extra == 1 && !errors.Is(err, pushcert.ErrInvalid) {
			t.Errorf("signed prefix of %d bytes: %v", len(input), err)
		}
	}
}

func TestCopyErrors(t *testing.T) {
	input := envelope(header+nonceLine, move)
	fail := errors.New("source error")
	for _, i := range []int{0, 7, len(input) - 1, len(input)} {
		src := io.MultiReader(strings.NewReader(input[:i]), iotest.ErrReader(fail))
		if err := pushcert.Copy(io.Discard, src, valid, ignore); !errors.Is(err, fail) {
			t.Error(i, err)
		}
	}
	if err := pushcert.Copy(shortWriter{}, strings.NewReader(input), valid, ignore); !errors.Is(err, io.ErrShortWrite) {
		t.Error(err)
	}
}

func FuzzCopy(f *testing.F) {
	for _, s := range []string{"0000", pkt(del) + "0000", envelope(header+nonceLine, move), envelope(header+privateURL+nonceLine, move+del) + "PACK"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		var dst bytes.Buffer
		var cert *pushcert.Certificate
		err := pushcert.Copy(&dst, strings.NewReader(s), valid, func(_ []byte, c *pushcert.Certificate) { cert = c })
		if err != nil {
			return
		}
		if cert == nil {
			if s != dst.String() {
				t.Fatal("unsigned bytes changed")
			}
			return
		}
		if len(cert.Updates) == 0 || !bytes.HasSuffix(cert.Payload, cert.Updates) || !bytes.HasSuffix(cert.Signature, []byte("-----END SSH SIGNATURE-----\n")) {
			t.Fatal("bad certificate")
		}
		if err := pushcert.Copy(io.Discard, &dst, nil, ignore); err != nil {
			t.Fatal("translated command still contains a certificate")
		}
	})
}
