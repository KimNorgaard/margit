// Package writedeadline fails a response whose client stops reading it. See
// docs/adr/0050-read-and-request-limits.md.
package writedeadline

import (
	"net/http"
	"time"
)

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
	d  time.Duration
}

// chunk bounds the bytes a write sends under one deadline, so a large write
// to a slow client that keeps reading doesn't fail.
const chunk = 64 << 10

func (w *writer) Write(p []byte) (n int, err error) {
	if len(p) == 0 {
		return w.ResponseWriter.Write(p)
	}
	for len(p) > 0 {
		if err := w.rc.SetWriteDeadline(time.Now().Add(w.d)); err != nil {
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
	if err := w.rc.SetWriteDeadline(time.Now().Add(w.d)); err != nil {
		return err
	}
	return w.rc.Flush()
}

// Unwrap lets http.ResponseController reach the connection's other controls.
func (w *writer) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
