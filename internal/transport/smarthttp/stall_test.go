package smarthttp_test

import (
	"bufio"
	"context"
	"crypto/rand"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/writedeadline"
)

const writeIdle = 500 * time.Millisecond

// proxy forwards connections to target and passes the server's bytes to the
// client through relay. It returns the proxy's URL in place of target's.
func proxy(t *testing.T, target string, relay func(dst io.Writer, src io.Reader)) string {
	t.Helper()
	u, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	host := u.Host
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", host)
			if err != nil {
				_ = c.Close()
				return
			}
			mu.Lock()
			conns = append(conns, c, s)
			mu.Unlock()
			go func() { _, _ = io.Copy(s, c) }()
			go func() {
				// A failed relay ends the client's connection too, so the
				// client fails instead of waiting.
				relay(c, s)
				_ = c.Close()
				_ = s.Close()
			}()
		}
	}()
	u.Host = ln.Addr().String()
	return u.String()
}

// bigRepo pushes main with a 16 MiB random file, more than the connection
// buffers hold, and returns a working repository on it.
func bigRepo(t *testing.T, e *env) string {
	t.Helper()
	w := newWork(t, e.url+"/acme/widgets")
	big := make([]byte, 16<<20)
	_, _ = rand.Read(big)
	commitFile(t, w, "big", big)
	git(t, w, "push", "-q", "origin", "main")
	return w
}

// A client that stops reading a clone fails the server's write after the
// deadline. git upload-pack exits and the shared lock and the read slot are
// released, so a push to the repository goes through.
func TestStalledClone(t *testing.T) {
	reads := make(chan struct{}, 16)
	e := newEnv(t, access{
		authn: allow.authn, authz: allow.authz, admit: allow.admit, reads: reads,
		wrap: func(h http.Handler) http.Handler { return writedeadline.Handler(h, writeIdle) },
	})
	w := bigRepo(t, e)

	stalled := make(chan struct{})
	var once sync.Once
	u := proxy(t, e.url, func(dst io.Writer, src io.Reader) {
		// Pass the advertisement and the start of the pack, then stop.
		if _, err := io.CopyN(dst, src, 64<<10); err == nil {
			once.Do(func() { close(stalled) })
		}
		<-t.Context().Done()
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	clone := exec.CommandContext(ctx, "git", "clone", "-q", u+"/acme/widgets", filepath.Join(t.TempDir(), "c"))
	clone.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	if err := clone.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = clone.Wait() }()
	select {
	case <-stalled:
	case <-time.After(30 * time.Second):
		t.Fatal("the clone never started")
	}

	commitFile(t, w, "b", []byte("b"))
	done := make(chan error, 1)
	go func() { _, err := gitErr(t, w, "push", "-q", "origin", "main"); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("push after a stalled clone: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("a push waits behind a stalled clone")
	}
	if n := len(reads); n != 0 {
		t.Fatalf("%d read slots held after the stalled clone failed", n)
	}
}

// A client that keeps reading fast enough completes a clone that lasts longer
// than the write deadline.
func TestSlowClone(t *testing.T) {
	e := newEnv(t, access{
		authn: allow.authn, authz: allow.authz, admit: allow.admit,
		wrap: func(h http.Handler) http.Handler { return writedeadline.Handler(h, writeIdle) },
	})
	bigRepo(t, e)
	u := proxy(t, e.url, func(dst io.Writer, src io.Reader) {
		// 16 MiB at 8 MiB a second takes longer than the deadline, and each
		// 64 KiB takes 8 ms.
		start := time.Now()
		buf := make([]byte, 32<<10)
		var n int64
		for {
			m, err := src.Read(buf)
			if _, werr := dst.Write(buf[:m]); werr != nil || err != nil {
				return
			}
			n += int64(m)
			time.Sleep(time.Until(start.Add(time.Duration(n * int64(time.Second) / (8 << 20)))))
		}
	})
	start := time.Now()
	if out, err := gitErr(t, "", "clone", "-q", u+"/acme/widgets", filepath.Join(t.TempDir(), "c")); err != nil {
		t.Fatalf("slow clone: %v\n%s", err, out)
	}
	if took := time.Since(start); took < writeIdle {
		t.Fatalf("clone took %v, no longer than the deadline", took)
	}
}

// A GET with a body the handler never reads closes the connection at once,
// so net/http doesn't wait for the body without a deadline.
func TestUnreadGETBody(t *testing.T) {
	e := newEnv(t, allow)
	c := e.dial()
	if _, err := io.WriteString(c, "GET /acme/widgets/info/refs?service=git-upload-pack HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("response: %v", err)
	}
	_ = resp.Body.Close()
	if _, err := io.Copy(io.Discard, br); err != nil {
		t.Fatalf("connection not closed: %v", err)
	}
}

// paced relays at most rate bytes a second and closes started after the first
// 64 KiB.
func paced(rate int64, started chan struct{}) func(dst io.Writer, src io.Reader) {
	var once sync.Once
	return func(dst io.Writer, src io.Reader) {
		start := time.Now()
		buf := make([]byte, 16<<10)
		var n int64
		for {
			m, err := src.Read(buf)
			if _, werr := dst.Write(buf[:m]); werr != nil || err != nil {
				return
			}
			if n += int64(m); n >= 64<<10 {
				once.Do(func() { close(started) })
			}
			time.Sleep(time.Until(start.Add(time.Duration(n * int64(time.Second) / rate))))
		}
	}
}

// While a push waits for the repository's lock, a clone that reads 64 KiB a
// second loses its connection, so the push goes through. Without a waiting
// push, the same clone keeps going. A clone at 4 MiB a second finishes. See
// docs/adr/0065-cache-lock-waits.md.
func TestSlowCloneWhilePushWaits(t *testing.T) {
	for name, tc := range map[string]struct {
		rate     int64
		finishes bool
	}{
		"slow": {64 << 10, false},
		"fast": {4 << 20, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, access{
				authn: allow.authn, authz: allow.authz, admit: allow.admit,
				// Longer than a tightened deadline, so only tightening cuts
				// the slow clone in time.
				wrap: func(h http.Handler) http.Handler { return writedeadline.Handler(h, time.Minute) },
			})
			w := bigRepo(t, e)
			started := make(chan struct{})
			u := proxy(t, e.url, paced(tc.rate, started))
			ctx, cancel := context.WithCancel(t.Context())
			clone := exec.CommandContext(ctx, "git", "clone", "-q", u+"/acme/widgets", filepath.Join(t.TempDir(), "c"))
			clone.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
			if err := clone.Start(); err != nil {
				t.Fatal(err)
			}
			var cloneErr error
			waited := make(chan struct{})
			go func() { cloneErr = clone.Wait(); close(waited) }()
			defer func() { cancel(); <-waited }()
			select {
			case <-started:
			case <-time.After(30 * time.Second):
				t.Fatal("the clone never started")
			}
			if !tc.finishes {
				select {
				case <-waited:
					t.Fatalf("the clone ended with nobody waiting: %v", cloneErr)
				case <-time.After(2 * time.Second):
				}
			}

			commitFile(t, w, "b", []byte("b"))
			start := time.Now()
			if out, err := gitErr(t, w, "push", "-q", "origin", "main"); err != nil {
				t.Fatalf("push: %v\n%s", err, out)
			}
			// The push takes about 1.5 seconds with its own upload, and the
			// clone loses the lock within one tightened deadline, about 5.5
			// seconds with a 4 MiB send buffer on Linux.
			if !tc.finishes && time.Since(start) > 12*time.Second {
				t.Fatalf("the push waited %v behind a slow clone", time.Since(start))
			}
			if !tc.finishes {
				// The push landing shows the clone lost the lock. The proxy
				// still holds what the server sent before, which on Linux
				// takes it more than a minute to relay at 64 KiB a second.
				return
			}
			select {
			case <-waited:
				if cloneErr != nil {
					t.Fatalf("clone: %v", cloneErr)
				}
			case <-time.After(60 * time.Second):
				t.Fatal("the clone never ended")
			}
		})
	}
}
