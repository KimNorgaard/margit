package pushcert

import (
	"bytes"
	"io"
)

// Advertise appends the challenge to receive-pack's first advertised ref,
// including the capabilities^{} sentinel. Close checks for truncation
// without closing dst. Neither Git nor its hook receives the nonce.
func Advertise(dst io.Writer, nonce string) io.WriteCloser {
	return &advertisement{dst: dst, nonce: nonce}
}

type advertisement struct {
	dst           io.Writer
	nonce         string
	buf           []byte
	version, done bool
}

func (a *advertisement) Write(p []byte) (int, error) {
	total := len(p)
	for !a.done && len(p) > 0 {
		if len(a.buf) < 4 {
			n := min(4-len(a.buf), len(p))
			a.buf = append(a.buf, p[:n]...)
			p = p[n:]
			if len(a.buf) < 4 {
				break
			}
		}
		size, err := packetSize(a.buf[:4])
		if err != nil {
			return 0, err
		}
		n := min(size-len(a.buf), len(p))
		a.buf = append(a.buf, p[:n]...)
		p = p[n:]
		if len(a.buf) == size {
			if err := a.send(); err != nil {
				return 0, err
			}
			a.buf = nil
		}
	}
	if len(p) > 0 {
		n, err := a.dst.Write(p)
		if n != len(p) && err == nil {
			err = io.ErrShortWrite
		}
		return total - len(p) + n, err
	}
	return total, nil
}

func (a *advertisement) send() error {
	line := a.buf[4:]
	if !a.version && string(line) == "version 1\n" {
		a.version = true
		return write(a.dst, a.buf)
	}
	_, caps, ok := bytes.Cut(line, []byte{0})
	if !ok || !bytes.HasSuffix(caps, []byte("\n")) || bytes.Contains(caps, []byte(certStart)) || a.nonce == "" {
		return ErrInvalid
	}
	extra := " " + certStart + "=" + a.nonce + "\n"
	size := len(a.buf) - 1 + len(extra)
	if size > maxPacket {
		return ErrInvalid
	}
	a.buf = append(a.buf[:len(a.buf)-1], extra...)
	const hex = "0123456789abcdef"
	for i := 3; i >= 0; i-- {
		a.buf[i] = hex[size&15]
		size >>= 4
	}
	if err := write(a.dst, a.buf); err != nil {
		return err
	}
	a.done = true
	return nil
}

func (a *advertisement) Close() error {
	if !a.done {
		return ErrInvalid
	}
	return nil
}
