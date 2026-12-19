package writedeadline_test

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/writedeadline"
)

const d = 200 * time.Millisecond

// serve starts h behind Handler and returns a connection to it.
func serve(t *testing.T, h http.HandlerFunc) net.Conn {
	t.Helper()
	srv := httptest.NewServer(writedeadline.Handler(h, d))
	t.Cleanup(srv.Close)
	c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func get(t *testing.T, c net.Conn, r *bufio.Reader) *http.Response {
	t.Helper()
	if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(r, nil)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// A client that stops reading fails the handler's write, even one large
// write, after the deadline.
func TestStalledClient(t *testing.T) {
	done := make(chan error, 1)
	c := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		_, err := w.Write(make([]byte, 256<<20))
		done <- err
	})
	if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("Write = %v, want a deadline error", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Write still blocked")
	}
}

// A client that keeps reading fast enough gets a large write that takes longer
// than the deadline.
func TestSlowClient(t *testing.T) {
	body := bytes.Repeat([]byte("x"), 16<<20)
	c := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(body)
	})
	resp := get(t, c, bufio.NewReader(c))
	defer func() { _ = resp.Body.Close() }()
	start := time.Now()
	n, err := paced(io.Discard, resp.Body, 16<<20)
	if err != nil {
		t.Fatalf("read after %d bytes: %v", n, err)
	}
	if n != int64(len(body)) {
		t.Fatalf("read %d bytes, want %d", n, len(body))
	}
	if took := time.Since(start); took < d {
		t.Fatalf("read took %v, no longer than the deadline", took)
	}
}

// Time the handler spends without writing doesn't count, so a flush after a
// pause succeeds.
func TestPauseBeforeFlush(t *testing.T) {
	done := make(chan error, 1)
	c := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "a")
		time.Sleep(2 * d)
		done <- http.NewResponseController(w).Flush()
	})
	resp := get(t, c, bufio.NewReader(c))
	defer func() { _ = resp.Body.Close() }()
	if err := <-done; err != nil {
		t.Fatalf("Flush after a pause = %v", err)
	}
}

// A handler that goes quiet before it returns still completes its response,
// which net/http finishes after the handler returns.
func TestPauseBeforeReturn(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "a")
		time.Sleep(2 * d)
	})
	resp := get(t, c, bufio.NewReader(c))
	defer func() { _ = resp.Body.Close() }()
	if b, err := io.ReadAll(resp.Body); err != nil || string(b) != "a" {
		t.Fatalf("body %q, %v, want \"a\"", b, err)
	}
}

// A deadline from one response doesn't fail a later one on the same
// connection that net/http writes after its handler returns.
func TestKeepAlive(t *testing.T) {
	first := true
	c := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		if first {
			first = false
			_, _ = io.WriteString(w, "a")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	r := bufio.NewReader(c)
	resp := get(t, c, r)
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	time.Sleep(2 * d)
	second := get(t, c, r)
	_ = second.Body.Close()
	if second.StatusCode != http.StatusNoContent {
		t.Fatalf("second response %d, want %d", second.StatusCode, http.StatusNoContent)
	}
}

// The wrapped writer still reaches the connection's other controls, such as
// the read deadline Smart HTTP sets on request bodies.
func TestUnwrap(t *testing.T) {
	done := make(chan error, 1)
	c := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		done <- http.NewResponseController(w).SetReadDeadline(time.Now().Add(d))
	})
	resp := get(t, c, bufio.NewReader(c))
	_ = resp.Body.Close()
	if err := <-done; err != nil {
		t.Fatalf("SetReadDeadline through the wrapper = %v", err)
	}
}

// paced copies src to dst at about rate bytes a second. It sleeps by bytes
// copied, not by reads, so small reads don't slow it down.
func paced(dst io.Writer, src io.Reader, rate int64) (int64, error) {
	start := time.Now()
	buf := make([]byte, 32<<10)
	var n int64
	for {
		m, err := src.Read(buf)
		if _, werr := dst.Write(buf[:m]); werr != nil {
			return n, werr
		}
		n += int64(m)
		if errors.Is(err, io.EOF) {
			return n, nil
		} else if err != nil {
			return n, err
		}
		time.Sleep(time.Until(start.Add(time.Duration(n * int64(time.Second) / rate))))
	}
}

// serveLong is serve with a deadline far longer than the tests wait.
func serveLong(t *testing.T, h http.HandlerFunc) net.Conn {
	t.Helper()
	srv := httptest.NewServer(writedeadline.Handler(h, time.Minute))
	t.Cleanup(srv.Close)
	c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// TightenWhen fails a write that is already blocked on a client that
// stopped reading, once its channel closes.
func TestTightenBlockedWrite(t *testing.T) {
	done := make(chan error, 1)
	c := serveLong(t, func(w http.ResponseWriter, _ *http.Request) {
		waiting := make(chan struct{})
		defer writedeadline.TightenWhen(w, waiting)()
		time.AfterFunc(300*time.Millisecond, func() { close(waiting) })
		_, err := w.Write(make([]byte, 256<<20))
		done <- err
	})
	if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("Write = %v, want a deadline error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Write still blocked after Tighten")
	}
}

// After Tighten, time the handler spends without writing doesn't count, so a
// git process that writes nothing for 20 seconds while a push waits still
// gets its response to a client that reads fast.
func TestTightenIdleHandler(t *testing.T) {
	t.Parallel()
	body := bytes.Repeat([]byte("x"), 4<<20)
	c := serveLong(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(body[:64<<10])
		writedeadline.Tighten(w)
		time.Sleep(20 * time.Second)
		_, _ = w.Write(body[64<<10:])
	})
	resp := get(t, c, bufio.NewReader(c))
	defer func() { _ = resp.Body.Close() }()
	got, err := io.ReadAll(resp.Body)
	if err != nil || len(got) != len(body) {
		t.Fatalf("read %d bytes, %v, want %d", len(got), err, len(body))
	}
}

// After stop, a response sent once the lock is free is held to the earlier
// deadline, not to Tight.
func TestTightenWhenStop(t *testing.T) {
	body := bytes.Repeat([]byte("x"), 32<<20)
	c := serveLong(t, func(w http.ResponseWriter, _ *http.Request) {
		waiting := make(chan struct{})
		close(waiting)
		stop := writedeadline.TightenWhen(w, waiting)
		time.Sleep(50 * time.Millisecond)
		stop()
		_, _ = w.Write(body)
	})
	br := bufio.NewReader(c)
	resp := get(t, c, br)
	defer func() { _ = resp.Body.Close() }()
	// The socket fills while the client waits, so the server's write blocks
	// for longer than Tight.
	time.Sleep(time.Second)
	got, err := io.ReadAll(resp.Body)
	if err != nil || len(got) != len(body) {
		t.Fatalf("read %d bytes, %v, want %d", len(got), err, len(body))
	}
}

// Tighten reports false for a writer that Handler didn't wrap, and
// TightenWhen does nothing for it.
func TestTightenOther(t *testing.T) {
	writedeadline.TightenWhen(httptest.NewRecorder(), nil)()
	if writedeadline.Tighten(httptest.NewRecorder()) {
		t.Fatal("Tighten = true for a recorder")
	}
}
