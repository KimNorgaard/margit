package pushcert

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"

	"github.com/KimNorgaard/margit/internal/refname"
)

const (
	maxPacket  = 65520
	maxPrefix  = 10 << 20 // atomic capability inspection limit
	maxUpdates = 8 << 20  // pre-receive hook input limit
	flush      = "0000"
	certStart  = "push-cert"
	certEnd    = "push-cert-end\n"
)

// ErrInvalid is safe for the transport to report. Certificate headers can
// include the pusher's identity and private URLs.
var ErrInvalid = errors.New("pushcert: invalid push certificate or framing")

// Certificate retains the exact signed bytes and armor. Updates is the
// suffix of Payload to compare with pre-receive stdin, including all LFs.
type Certificate struct {
	Payload, Updates, Signature []byte
}

// Copy writes a receive-pack request to the HTTP spool or Git's stdin.
// A nil check disables certificates. Otherwise check tests the nonce once,
// on receipt of the flush. Before writing anything, Copy calls ready with
// the translated command prefix for atomic inspection and the certificate
// (nil for an unsigned push). An incomplete prefix counts as atomic.
// The caller must abort on error, including errors after ready.
func Copy(dst io.Writer, src io.Reader, check func(string) bool, ready func([]byte, *Certificate)) error {
	r := bufio.NewReader(src)
	buf := make([]byte, maxPacket)
	var prefix bytes.Buffer
	var cert *Certificate
	var out io.Writer = &prefix
	shallow := true
	for {
		pkt, err := packet(r, buf)
		if err != nil {
			return err
		}
		line := pkt[4:]
		if bytes.HasPrefix(line, []byte(certStart)) {
			caps, ok := bytes.CutPrefix(line, []byte(certStart+"\x00"))
			if !shallow || !ok || check == nil || prefix.Len()+len(pkt) > maxPrefix || !validCaps(caps) {
				return ErrInvalid
			}
			caps = bytes.Clone(caps)
			cert, err = readCertificate(r, buf, maxPrefix-prefix.Len()-len(pkt), check)
			if err != nil {
				return err
			}
			if err := translate(&prefix, caps, cert.Updates); err != nil {
				return err
			}
			break
		}
		shallow = shallow && isShallow(line)
		// Preserve ordinary pushes larger than the inspection window. Keep
		// checking each packet for a misplaced certificate up to the flush.
		if out == &prefix && prefix.Len()+len(pkt) > maxPrefix {
			ready(prefix.Bytes(), nil)
			if err := write(dst, prefix.Bytes()); err != nil {
				return err
			}
			out = dst
			shallow = false
		}
		if err := write(out, pkt); err != nil {
			return err
		}
		if string(pkt) == flush {
			break
		}
	}
	if out == &prefix {
		ready(prefix.Bytes(), cert)
		if err := write(dst, prefix.Bytes()); err != nil {
			return err
		}
	}
	_, err := io.Copy(dst, r)
	return err
}

func packet(r io.Reader, buf []byte) ([]byte, error) {
	if err := read(r, buf[:4]); err != nil {
		return nil, err
	}
	if string(buf[:4]) == flush {
		return buf[:4], nil
	}
	n, err := packetSize(buf[:4])
	if err != nil {
		return nil, err
	}
	if err := read(r, buf[4:n]); err != nil {
		return nil, err
	}
	return buf[:n], nil
}

func packetSize(header []byte) (int, error) {
	n, err := strconv.ParseUint(string(header), 16, 16)
	if err != nil || n < 4 || n > maxPacket {
		return 0, ErrInvalid
	}
	return int(n), nil
}

func read(src io.Reader, p []byte) error {
	_, err := io.ReadFull(src, p)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		// SSH distinguishes an interrupted transfer from a malformed packet.
		return fmt.Errorf("%w: %w", ErrInvalid, io.ErrUnexpectedEOF)
	}
	return err
}

func write(dst io.Writer, p []byte) error {
	n, err := dst.Write(p)
	if err == nil && n != len(p) {
		return io.ErrShortWrite
	}
	return err
}

func isShallow(line []byte) bool {
	oid, ok := bytes.CutPrefix(line, []byte("shallow "))
	return ok && isOID(bytes.TrimSuffix(oid, []byte("\n")))
}

func isOID(b []byte) bool {
	return len(b) == 40 && len(bytes.Trim(b, "0123456789abcdef")) == 0
}

func validCaps(caps []byte) bool {
	for c := range bytes.SplitSeq(caps, []byte(" ")) {
		if bytes.IndexFunc(c, func(r rune) bool { return r < 0x21 || r > 0x7e }) >= 0 {
			return false
		}
		switch string(c) {
		case "", "report-status", "report-status-v2", "side-band-64k", "quiet", "atomic", "object-format=sha1":
		default:
			if !bytes.HasPrefix(c, []byte("agent=")) && !bytes.HasPrefix(c, []byte("session-id=")) {
				return false
			}
		}
	}
	return true
}

// Read through the flush, without requesting a byte of the pack. In
// particular, the SSH client may be waiting for Git's report.
func readCertificate(r io.Reader, buf []byte, left int, check func(string) bool) (*Certificate, error) {
	var raw bytes.Buffer
	for {
		pkt, err := packet(r, buf)
		if err != nil {
			return nil, err
		}
		left -= len(pkt)
		if left < 4 {
			return nil, ErrInvalid
		}
		line := pkt[4:]
		if string(line) == certEnd {
			break
		}
		if len(line) == 0 || line[len(line)-1] != '\n' || bytes.ContainsAny(line[:len(line)-1], "\n\r\x00") {
			return nil, ErrInvalid
		}
		raw.Write(line)
	}
	if err := read(r, buf[:4]); err != nil {
		return nil, err
	}
	if string(buf[:4]) != flush {
		return nil, ErrInvalid
	}
	cert, nonce := parse(raw.Bytes())
	if cert == nil || !check(nonce) {
		return nil, ErrInvalid
	}
	return cert, nil
}

func translate(out *bytes.Buffer, caps, updates []byte) error {
	for update := range bytes.Lines(updates) {
		line := update[:len(update)-1]
		if !validUpdate(line) {
			return ErrInvalid
		}
		n := len(line) + 4
		if caps != nil {
			n += len(caps) + 1
		}
		if n > maxPacket {
			return ErrInvalid
		}
		fmt.Fprintf(out, "%04x", n)
		out.Write(line)
		if caps != nil {
			out.WriteByte(0)
			out.Write(caps)
			caps = nil
		}
	}
	out.WriteString(flush)
	return nil
}

func validUpdate(line []byte) bool {
	return len(line) > 82 && line[40] == ' ' && line[81] == ' ' && isOID(line[:40]) && isOID(line[41:81]) && refname.Valid(line[82:])
}

func parse(raw []byte) (*Certificate, string) {
	const begin = "-----BEGIN SSH SIGNATURE-----\n"
	const end = "-----END SSH SIGNATURE-----\n"
	headers, rest, ok := bytes.Cut(raw, []byte("\n\n"))
	if !ok {
		return nil, ""
	}
	fields := bytes.SplitN(headers, []byte("\n"), 5)
	if len(fields) != 3 && len(fields) != 4 {
		return nil, ""
	}
	if string(fields[0]) != "certificate version 0.1" || !field(fields[1], "pusher ") || len(fields) == 4 && !field(fields[2], "pushee ") {
		return nil, ""
	}
	nonce, ok := bytes.CutPrefix(fields[len(fields)-1], []byte("nonce "))
	if !ok || len(nonce) == 0 {
		return nil, ""
	}
	i := bytes.Index(rest, []byte("\n"+begin)) + 1
	if i == 0 || i > maxUpdates {
		return nil, ""
	}
	sig := rest[i:]
	if !bytes.HasSuffix(sig, []byte(end)) || bytes.Count(sig, []byte(begin)) != 1 || bytes.Count(sig, []byte(end)) != 1 {
		return nil, ""
	}
	return &Certificate{Payload: raw[:len(raw)-len(sig)], Updates: rest[:i], Signature: sig}, string(nonce)
}

func field(line []byte, prefix string) bool {
	return len(line) > len(prefix) && bytes.HasPrefix(line, []byte(prefix))
}
