package storageapi_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// A browse takes a read slot. With every slot held it waits, then gets 429
// with Retry-After, and it succeeds once a slot is free.
func TestBrowseTakesReadSlot(t *testing.T) {
	defer storageapi.SetReadWait(200 * time.Millisecond)()
	reads := make(chan struct{}, 1)
	reg := metrics.NewRegistry()
	wait, depth := reg.Histogram("wait", "Wait.", metrics.DefBuckets, "queue", "result"), reg.Gauge("depth", "Depth.", "queue")
	b := newBrowseEnvWith(t, func(c *storageapi.Config) {
		c.ReadSlots, c.ReadQueue = reads, metrics.NewQueue("read_slot", wait, depth)
	})
	const path = "/-/api/v1/repos/acme/app/tree"

	reads <- struct{}{}
	r := b.do("GET", path, "appreader", "")
	if r.status != http.StatusTooManyRequests || r.header.Get("Retry-After") != "10" || !r.close {
		t.Fatalf("browse with every slot held = %d, Retry-After %q, close %v, want 429, 10 and a closed connection: %s",
			r.status, r.header.Get("Retry-After"), r.close, r.body)
	}
	var e storageapiv1.Error
	if err := json.Unmarshal(r.body, &e); err != nil || e.Message == "" {
		t.Fatalf("429 body %s isn't an error: %v", r.body, err)
	}

	defer storageapi.SetReadWait(10 * time.Second)()
	done := make(chan int, 1)
	go func() { done <- b.do("GET", path, "appreader", "").status }()
	select {
	case s := <-done:
		t.Fatalf("browse finished with %d while every slot was held", s)
	case <-time.After(300 * time.Millisecond):
	}
	<-reads
	if s := <-done; s != http.StatusOK {
		t.Fatalf("browse after a slot freed = %d, want 200", s)
	}
	if n := len(reads); n != 0 {
		t.Fatalf("%d read slots held after the browse finished", n)
	}
	if v, _ := depth.Value("read_slot"); v != 0 || wait.Count("read_slot", "timeout") != 1 || wait.Count("read_slot", "acquired") != 1 {
		t.Errorf("depth %v after %d timeouts and %d acquired slots, want 0 after 1 and 1",
			v, wait.Count("read_slot", "timeout"), wait.Count("read_slot", "acquired"))
	}
}

func TestNewWithoutReadSlots(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("New without read slots didn't panic")
		}
	}()
	storageapi.New(storageapi.Config{})
}

// awaitReadWait waits until a read waits for a slot.
func awaitReadWait(t *testing.T, waits <-chan struct{}) {
	t.Helper()
	select {
	case <-waits:
	case <-time.After(10 * time.Second):
		t.Fatal("no read waited for a slot within 10 seconds")
	}
}

// A client that leaves while its read waits for a slot is no failure of the
// server.
func TestBrowseClientLeft(t *testing.T) {
	waits := storageapi.ReadWaits(t)
	reads := make(chan struct{}, 1)
	var log lockedBuffer
	reg := metrics.NewRegistry()
	wait, depth := reg.Histogram("wait", "Wait.", metrics.DefBuckets, "queue", "result"), reg.Gauge("depth", "Depth.", "queue")
	b := newBrowseEnvWith(t, func(c *storageapi.Config) {
		c.ReadSlots, c.ReadQueue = reads, metrics.NewQueue("read_slot", wait, depth)
		c.Log = slog.New(slog.NewTextHandler(&log, nil))
	})
	reads <- struct{}{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.srv.URL+"/-/api/v1/repos/acme/app/last-commits", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer appreader")
	done := make(chan error, 1)
	go func() {
		res, err := http.DefaultClient.Do(req)
		if err == nil {
			_ = res.Body.Close()
			err = fmt.Errorf("status %d", res.StatusCode)
		}
		done <- err
	}()
	awaitReadWait(t, waits)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled while every slot was held: %v, want context.Canceled", err)
	}
	for end := time.Now().Add(5 * time.Second); !strings.Contains(log.String(), "client left"); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("no log line for the client that left: %s", log.String())
		}
	}
	if strings.Contains(log.String(), "level=ERROR") {
		t.Errorf("logged as an error: %s", log.String())
	}
	if v, _ := depth.Value("read_slot"); v != 0 || wait.Count("read_slot", "canceled") != 1 {
		t.Errorf("depth %v after %d canceled waits, want 0 after 1", v, wait.Count("read_slot", "canceled"))
	}

	// A client that closes only its sending side gets an error, not an empty
	// success.
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", b.srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.Write([]byte("GET /-/api/v1/repos/acme/app/blob/README.md HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer appreader\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	awaitReadWait(t, waits)
	half, ok := conn.(*net.TCPConn)
	if !ok {
		t.Fatalf("connection is a %T", conn)
	}
	if err := half.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var e storageapiv1.Error
	if err := json.NewDecoder(res.Body).Decode(&e); err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusServiceUnavailable || e.Message != "the read was interrupted, try again" {
		t.Errorf("half-closed: status %d, message %q, want 503 for an interrupted read", res.StatusCode, e.Message)
	}
}
