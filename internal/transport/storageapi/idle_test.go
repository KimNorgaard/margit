package storageapi_test

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	neturl "net/url"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
)

// send writes req on a new connection to e's server and returns the
// response's status and the rest of the connection.
func send(t *testing.T, e *env, req string) (int, *bufio.Reader) {
	t.Helper()
	u, err := neturl.Parse(e.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", u.Host)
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

// A request body that stalls gets 408 and a closed connection.
func TestBodyIdle(t *testing.T) {
	defer storageapi.SetReadIdle(200 * time.Millisecond)()
	e := newEnv(t, builtin.New())
	for _, route := range []string{"POST /-/api/v1/orgs", "GET /-/api/v1/caller"} {
		t.Run(route, func(t *testing.T) {
			status, br := send(t, e, route+" HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer admin\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{")
			if status != http.StatusRequestTimeout {
				t.Fatalf("answer %d, want 408", status)
			}
			if _, err := io.Copy(io.Discard, br); err != nil {
				t.Fatalf("connection not closed: %v", err)
			}
		})
	}
}

// A body the handler doesn't read closes the connection at once, so net/http
// doesn't wait for it without a deadline to reuse the connection.
func TestUnreadBody(t *testing.T) {
	e := newEnv(t, builtin.New())
	for name, req := range map[string]string{
		"refused content type": "POST /-/api/v1/orgs HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer admin\r\nContent-Type: text/plain\r\nContent-Length: 100\r\n\r\n",
		"anonymous":            "POST /-/api/v1/orgs HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n",
		"GET with a body":      "GET /-/api/v1/orgs/acme HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer admin\r\nContent-Length: 100\r\n\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, br := send(t, e, req)
			if _, err := io.Copy(io.Discard, br); err != nil {
				t.Fatalf("connection not closed: %v", err)
			}
		})
	}
}
