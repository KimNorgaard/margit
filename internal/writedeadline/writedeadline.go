// Package writedeadline fails a response whose client stops reading it. See
// docs/adr/0050-read-and-request-limits.md.
package writedeadline

import (
	"net/http"
	"sync"
	"time"
)

// Tight is the time each 64 KiB may take once a response is tightened, so a
// client must read at least 256 KiB per second. See
// docs/adr/0065-cache-lock-waits.md.
const Tight = 250 * time.Millisecond

// Handler runs h with a response writer that moves the connection's write
// deadline d ahead before each write, each 64 KiB of a write, and each flush.
// A client that accepts no bytes for d fails the write, and time the handler
// spends without writing doesn't count.
//
// When h returns, the deadline moves d ahead once more, so the rest of the
// response that net/http writes afterwards is bounded too. net/http clears
// the deadline after the response, so it never fails a later one on the
// connection.
func Handler(h http.Handler, d time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		defer func() { _ = rc.SetWriteDeadline(time.Now().Add(d)) }()
		h.ServeHTTP(&writer{ResponseWriter: w, rc: rc, d: d}, r)
	})
}

type writer struct {
	http.ResponseWriter
	rc *http.ResponseController

	// mu keeps Tighten from setting its deadline between a write's read of d
	// and the deadline that write sets.
	mu sync.Mutex
	d  time.Duration
}

// extend moves the write deadline d ahead.
func (w *writer) extend() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.rc.SetWriteDeadline(time.Now().Add(w.d))
}

// Tighten makes each later 64 KiB of the response, and a write that is
// already blocked, fail when it takes longer than Tight. It reports whether w
// came from Handler.
func Tighten(w http.ResponseWriter) bool {
	x := find(w)
	if x == nil {
		return false
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	x.d = min(x.d, Tight)
	_ = x.rc.SetWriteDeadline(time.Now().Add(x.d))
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
// to Tight, and no deadline changes after stop returns.
func TightenWhen(w http.ResponseWriter, ch <-chan struct{}) (stop func()) {
	x := find(w)
	if x == nil {
		return func() {}
	}
	x.mu.Lock()
	d := x.d
	x.mu.Unlock()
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
		x.d = d
	}
}

// chunk bounds the bytes a write sends under one deadline, so a large write
// to a slow client that keeps reading doesn't fail.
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
