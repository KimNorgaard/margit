// Package writedeadline fails a response whose client stops reading it, or
// reads it too slowly. See docs/adr/0050-read-and-request-limits.md and
// docs/adr/0069-slow-readers-under-the-stall-deadline.md.
package writedeadline

import (
	"context"
	"net"
	"net/http"
	"sync"
	"syscall"
	"time"
)

// Tight is the shortest time a write may take once a response is tightened.
// See docs/adr/0065-cache-lock-waits.md.
const Tight = 250 * time.Millisecond

// tightRate is the rate a client must read at to keep a tightened response.
// A blocked write on Linux wakes only after a third of the send buffer has
// drained, so each write gets the time to send that and a chunk at this rate.
// See docs/adr/0067-tight-deadline-and-send-buffer.md.
const tightRate = 256 << 10

type connKey struct{}

// ConnContext is for http.Server.ConnContext. It lets Handler read the
// connection's send buffer size.
func ConnContext(ctx context.Context, c net.Conn) context.Context {
	return context.WithValue(ctx, connKey{}, c)
}

// Handler runs h with a response writer that moves the connection's write
// deadline d ahead before each write, each 64 KiB of a write, and each flush.
// A write that doesn't complete within d fails, and time the handler spends
// without writing doesn't count. Once the send buffer is full, a client that
// doesn't free a third of it within d fails too.
//
// When h returns, the deadline moves d ahead once more, so the rest of the
// response that net/http writes afterwards is bounded too. net/http clears
// the deadline after the response, so it never fails a later one on the
// connection.
func Handler(h http.Handler, d time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		defer func() { _ = rc.SetWriteDeadline(time.Now().Add(d)) }()
		x := &writer{ResponseWriter: w, rc: rc, d: d}
		if c, ok := r.Context().Value(connKey{}).(syscall.Conn); ok {
			x.raw, _ = c.SyscallConn()
		}
		h.ServeHTTP(x, r)
	})
}

type writer struct {
	http.ResponseWriter
	rc *http.ResponseController

	// raw reads the send buffer size, and is nil without ConnContext.
	raw syscall.RawConn

	// mu keeps Tighten from setting its deadline between a write's choice of
	// deadline and the deadline that write sets.
	mu    sync.Mutex
	d     time.Duration
	tight bool
}

// extend moves the write deadline ahead.
func (w *writer) extend() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.rc.SetWriteDeadline(time.Now().Add(w.deadline()))
}

// deadline returns the time the next write may take. w.mu is held.
func (w *writer) deadline() time.Duration {
	if !w.tight {
		return w.d
	}
	return min(w.d, max(Tight, tightFor(w.sendBuffer())))
}

// tightFor returns the time to send a third of a send buffer of n bytes and a
// chunk at tightRate.
func tightFor(n int) time.Duration {
	return time.Duration(int64(n/3+chunk) * int64(time.Second) / tightRate)
}

// sendBuffer returns the connection's send buffer size, or 0 if it can't be
// read. Linux changes it while the connection runs, so it is read each time.
func (w *writer) sendBuffer() int {
	if w.raw == nil {
		return 0
	}
	var n int
	var serr error
	if err := w.raw.Control(func(fd uintptr) {
		n, serr = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_SNDBUF)
	}); err != nil || serr != nil {
		return 0
	}
	return n
}

// Tighten makes each later write of the response, and one that is already
// blocked, fail when the client reads more slowly than about 256 KiB per
// second. It reports whether w came from Handler.
func Tighten(w http.ResponseWriter) bool {
	x := find(w)
	if x == nil {
		return false
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	x.tight = true
	_ = x.rc.SetWriteDeadline(time.Now().Add(x.deadline()))
	return true
}

// find returns the writer from Handler that w wraps, or nil.
func find(w http.ResponseWriter) *writer {
	for {
		switch x := w.(type) {
		case *writer:
			return x
		case interface{ Unwrap() http.ResponseWriter }:
			w = x.Unwrap()
		default:
			return nil
		}
	}
}

// TightenWhen tightens w once ch closes. stop returns w to its earlier
// deadline, so a response buffered under a lock and sent after it isn't held
// to the tight one, and no deadline changes after stop returns.
func TightenWhen(w http.ResponseWriter, ch <-chan struct{}) (stop func()) {
	x := find(w)
	if x == nil {
		return func() {}
	}
	done, exited := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(exited)
		select {
		case <-ch:
			Tighten(w)
		case <-done:
		}
	}()
	return func() {
		close(done)
		<-exited
		x.mu.Lock()
		defer x.mu.Unlock()
		x.tight = false
	}
}

// chunk bounds the bytes a write sends under one deadline, so a large write
// to a client that keeps reading fast enough doesn't fail.
const chunk = 64 << 10

func (w *writer) Write(p []byte) (n int, err error) {
	if len(p) == 0 {
		return w.ResponseWriter.Write(p)
	}
	for len(p) > 0 {
		if err := w.extend(); err != nil {
			return n, err
		}
		m, err := w.ResponseWriter.Write(p[:min(len(p), chunk)])
		n += m
		if err != nil {
			return n, err
		}
		p = p[m:]
	}
	return n, nil
}

// FlushError is what http.ResponseController.Flush calls.
func (w *writer) FlushError() error {
	if err := w.extend(); err != nil {
		return err
	}
	return w.rc.Flush()
}

// Unwrap lets http.ResponseController reach the connection's other controls.
func (w *writer) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
