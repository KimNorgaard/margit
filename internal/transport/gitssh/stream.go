package gitssh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"time"

	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/gitexec"
	"github.com/KimNorgaard/margit/internal/transport/pushcert"
)

const (
	maxFetch  = 10 << 20
	maxPush   = 2 << 30
	maxReport = 10 << 20
	inputIdle = 5 * time.Minute
)

// ErrInputTooLarge means the client exceeded the Git service's input limit.
var ErrInputTooLarge = errors.New("gitssh: too much Git input")

// Stream connects one Git process to an SSH channel.
type Stream struct {
	// Certificates enables a fresh push challenge for this command only.
	Certificates bool
	cmd          Command
	nonce        string
	cert         *pushcert.Certificate

	mu                            sync.Mutex
	timer                         *time.Timer
	advertised, reading, disarmed bool
	atomic, commands              bool
	done                          bool
	inputErr                      error
}

// Stream prepares the channel before the caller registers a pre-receive hook.
func (c Command) Stream() *Stream {
	return &Stream{cmd: c}
}

// PreReceive stops the input deadline before any commit work and returns
// the atomic capability and the certificate to verify, if supplied.
func (s *Stream) PreReceive() (bool, *pushcert.Certificate) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.disarmed = true
	s.watch()
	return s.atomic, s.cert
}

// Run starts a stateful service prepared with the command context.
// For a push, inspect must check the command pkt-lines for atomic before
// Git reads them. Send the returned report only after waiting for the
// hook and checking the refs if commands skipped it.
func (s *Stream) Run(git *gitexec.Cmd, inspect func(io.Reader) bool) (report []byte, commands bool, err error) {
	out := &gitOutput{stream: s}
	var ad io.WriteCloser
	if s.cmd.Action == authz.Write {
		if inspect == nil {
			return nil, false, errors.New("gitssh: missing push inspection")
		}
		out.report = gitexec.NewBuffer(maxReport)
		if s.Certificates {
			s.nonce = pushcert.SSHNonce()
			ad = pushcert.Advertise(s.cmd.Stdout, s.nonce)
			s.cmd.Stdout = ad
		}
	} else if s.cmd.Action != authz.Read {
		return nil, false, errors.New("gitssh: unknown Git service")
	}
	git.Stdout = out
	var stderr gitexec.Stderr
	if git.Stderr == nil {
		git.Stderr = &stderr
	}
	stdin, err := git.StdinPipe()
	if err != nil {
		return nil, false, fmt.Errorf("gitssh: open Git input: %w", err)
	}
	if err := git.Start(); err != nil {
		return nil, false, fmt.Errorf("gitssh: start Git: %w", err)
	}
	// The client may wait for the result before closing its input. Passing
	// the channel as Cmd.Stdin would make Wait depend on that EOF.
	go s.input().feed(stdin, inspect)
	err = gitexec.Wait(git)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.done, s.disarmed = true, true
	s.watch()
	if s.inputErr != nil {
		return nil, s.commands, s.inputErr
	}
	if err != nil {
		return nil, s.commands, fmt.Errorf("gitssh: wait for Git: %w: %s", err, stderr.String())
	}
	if out.report == nil {
		return nil, false, nil
	}
	if ad != nil {
		if err := ad.Close(); err != nil {
			return nil, s.commands, err
		}
	}
	if !out.flushed {
		return nil, s.commands, io.ErrUnexpectedEOF
	}
	if out.overflow {
		return nil, s.commands, gitexec.ErrTooLarge
	}
	return out.report.Bytes(), s.commands, nil
}

// watch runs under mu. A timer that already fired may be waiting for
// the lock when Git makes progress or the command finishes.
func (s *Stream) watch() {
	armed := s.advertised && s.reading && !s.disarmed
	if s.timer != nil {
		if s.timer.Stop() && armed {
			s.timer.Reset(inputIdle)
			return
		}
		s.timer = nil
	}
	if armed {
		var t *time.Timer
		t = time.AfterFunc(inputIdle, func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.timer == t {
				s.inputErr = context.DeadlineExceeded
				s.cmd.Abort()
			}
		})
		s.timer = t
	}
}

type gitInput struct {
	stream *Stream
	left   int64
}

func (s *Stream) input() *gitInput {
	if s.cmd.Action == authz.Write {
		return &gitInput{stream: s, left: maxPush}
	}
	return &gitInput{stream: s, left: maxFetch}
}

func (in *gitInput) feed(dst io.WriteCloser, inspect func(io.Reader) bool) {
	defer func() { _ = dst.Close() }()
	s := in.stream
	// Git can exit before the next write. Wait reports its status and Read
	// records channel errors even if Git exits successfully.
	if s.cmd.Action != authz.Write {
		_, _ = io.Copy(dst, in)
		return
	}
	var check func(string) bool
	if s.nonce != "" {
		check = func(nonce string) bool { return nonce == s.nonce }
	}
	err := pushcert.Copy(dst, in, check, func(prefix []byte, cert *pushcert.Certificate) {
		atomic := inspect(bytes.NewReader(prefix))
		s.mu.Lock()
		s.atomic, s.cert = atomic, cert
		s.commands = !bytes.HasPrefix(prefix, []byte("0000"))
		s.mu.Unlock()
	})
	if errors.Is(err, pushcert.ErrInvalid) {
		// EOF before flush is a transfer failure, even if Git exits zero.
		if errors.Is(err, io.ErrUnexpectedEOF) {
			err = io.ErrUnexpectedEOF
		}
		// Close Git's stdin but leave the channel open to deliver exit 1.
		s.mu.Lock()
		if s.inputErr == nil {
			s.inputErr = err
		}
		s.mu.Unlock()
	}
}

func (in *gitInput) Read(p []byte) (int, error) {
	s := in.stream
	s.mu.Lock()
	if s.done || s.inputErr != nil {
		s.mu.Unlock()
		return 0, io.EOF
	}
	s.reading = true
	s.watch()
	s.mu.Unlock()

	p = p[:min(int64(len(p)), in.left+1)]
	n, err := s.cmd.Stdin.Read(p)
	for n == 0 && err == nil && len(p) > 0 {
		n, err = s.cmd.Stdin.Read(p)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reading = false
	s.watch()
	// A pending read wakes on the client's acknowledgment of channel close.
	// It must never abort the next session on the same connection.
	if s.done {
		return 0, io.EOF
	}
	in.left -= int64(n)
	if in.left < 0 {
		err = ErrInputTooLarge
	}
	if errors.Is(err, io.EOF) {
		s.disarmed = true
	} else if err != nil {
		s.inputErr = err
		s.cmd.Abort()
		return 0, err
	}
	return n, err
}

type gitOutput struct {
	stream            *Stream
	report            *gitexec.Buffer
	header            [4]byte
	used, left        int
	flushed, overflow bool
}

func (out *gitOutput) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	s := out.stream
	s.mu.Lock()
	s.advertised = true
	s.watch()
	s.mu.Unlock()
	n := len(p)
	if out.report != nil {
		var err error
		n, err = out.advertisement(p)
		if err != nil {
			s.cmd.Abort()
			return 0, err
		}
	}
	if n > 0 {
		sent, err := s.cmd.Stdout.Write(p[:n])
		if err == nil && sent != n {
			err = io.ErrShortWrite
		}
		if err != nil {
			s.cmd.Abort()
			return sent, err
		}
	}
	// Continue draining even after overflow so Git can finish the hook.
	if n < len(p) && !out.overflow {
		_, err := out.report.Write(p[n:])
		out.overflow = err != nil
	}
	return len(p), nil
}

// advertisement counts bytes through the first flush packet. A length
// header can straddle writes and a ref or object ID can contain "0000".
func (out *gitOutput) advertisement(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 && !out.flushed {
		if out.left > 0 {
			n := min(out.left, len(p))
			p, out.left = p[n:], out.left-n
			continue
		}
		n := copy(out.header[out.used:], p)
		p, out.used = p[n:], out.used+n
		if out.used < 4 {
			break
		}
		out.used = 0
		size, err := strconv.ParseUint(string(out.header[:]), 16, 16)
		switch {
		case err != nil || size > 65520 || size > 0 && size < 4:
			return 0, errors.New("gitssh: invalid receive advertisement")
		case size == 0:
			out.flushed = true
		default:
			out.left = int(size) - 4
		}
	}
	return total - len(p), nil
}
