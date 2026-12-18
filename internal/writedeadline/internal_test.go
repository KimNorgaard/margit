package writedeadline

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A tightened write gets the time to send a third of the send buffer and a
// chunk at 256 KiB per second, at least Tight and at most the deadline before
// tightening.
func TestTightDeadline(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	tc, ok := c.(*net.TCPConn)
	if !ok {
		t.Fatalf("connection is %T", c)
	}
	// Linux caps the size at net.core.wmem_max and reports it doubled.
	if err := tc.SetWriteBuffer(128 << 10); err != nil {
		t.Fatal(err)
	}
	raw, err := tc.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}

	w := &writer{raw: raw, d: time.Minute, tight: true}
	n := w.sendBuffer()
	if n < 128<<10 {
		t.Fatalf("send buffer %d, want at least 128 KiB", n)
	}
	if got, want := w.deadline(), tightFor(n); got != want || got <= Tight {
		t.Fatalf("deadline %v, want %v, more than %v", got, want, Tight)
	}
	w.d = 300 * time.Millisecond
	if got := w.deadline(); got != w.d {
		t.Fatalf("deadline %v, want the earlier %v", got, w.d)
	}
	w.raw = nil
	if got := w.deadline(); got != Tight {
		t.Fatalf("deadline without a connection %v, want %v", got, Tight)
	}
	w.tight = false
	if got := w.deadline(); got != w.d {
		t.Fatalf("untightened deadline %v, want %v", got, w.d)
	}
	if got, want := tightFor(0), 250*time.Millisecond; got != want {
		t.Fatalf("tightFor(0) = %v, want %v", got, want)
	}
}

// With ConnContext, Handler's writer can read the connection's send buffer.
func TestHandlerFindsConn(t *testing.T) {
	got := make(chan bool, 1)
	srv := httptest.NewUnstartedServer(Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		x := find(w)
		got <- x != nil && x.sendBuffer() > 0
	}), time.Minute))
	srv.Config.ConnContext = ConnContext
	srv.Start()
	defer srv.Close()
	req, err := http.NewRequestWithContext(t.Context(), "GET", srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if !<-got {
		t.Fatal("the writer can't read the send buffer")
	}
}
