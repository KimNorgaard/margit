package oidc

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// sendRaw writes req on a new connection to srv and returns the response's
// status and the rest of the connection.
func sendRaw(t *testing.T, srv *httptest.Server, req string) (int, *bufio.Reader) {
	t.Helper()
	c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := c.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprint(c, req); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("response: %v", err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode, br
}

// An exchange body that stalls is refused, and the connection is closed.
func TestExchangeBodyIdle(t *testing.T) {
	old := readIdle
	readIdle = 200 * time.Millisecond
	defer func() { readIdle = old }()
	srv := httptest.NewServer(newExchange(t, nil).handler)
	t.Cleanup(srv.Close)
	status, br := sendRaw(t, srv, "POST /-/auth/token HTTP/1.1\r\nHost: x\r\nContent-Type: "+urlencoded+"\r\nContent-Length: 100\r\n\r\ngrant_type=")
	if status != http.StatusBadRequest {
		t.Fatalf("answer %d, want 400", status)
	}
	if _, err := io.Copy(io.Discard, br); err != nil {
		t.Fatalf("connection not closed: %v", err)
	}
}

// A body the handler doesn't read closes the connection at once, so net/http
// doesn't wait for it without a deadline to reuse the connection.
func TestExchangeUnreadBody(t *testing.T) {
	srv := httptest.NewServer(newExchange(t, nil).handler)
	t.Cleanup(srv.Close)
	for name, req := range map[string]string{
		"query string":    "POST /-/auth/token?x=1 HTTP/1.1\r\nHost: x\r\nContent-Type: " + urlencoded + "\r\nContent-Length: 100\r\n\r\n",
		"content type":    "POST /-/auth/token HTTP/1.1\r\nHost: x\r\nContent-Type: text/plain\r\nContent-Length: 100\r\n\r\n",
		"GET with a body": "GET /-/auth/config HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, br := sendRaw(t, srv, req)
			if _, err := io.Copy(io.Discard, br); err != nil {
				t.Fatalf("connection not closed: %v", err)
			}
		})
	}
}
