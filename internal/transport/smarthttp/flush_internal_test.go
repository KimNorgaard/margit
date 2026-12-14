package smarthttp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

type brokenWriter struct{ http.ResponseWriter }

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

// A failed write cancels git at once. os/exec closes git's stdout too, but git
// notices that only at its next write, and pack-objects can go long without
// one.
func TestFlushWriterCancels(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f := &flushWriter{w: brokenWriter{httptest.NewRecorder()}, cancel: cancel}
	if _, err := f.Write([]byte("x")); err == nil {
		t.Fatal("Write to a broken connection succeeded")
	}
	if ctx.Err() == nil {
		t.Fatal("a failed write left git running")
	}
}
