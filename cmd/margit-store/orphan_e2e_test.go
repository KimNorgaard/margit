//go:build e2e

package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/faultproxy"
)

// repoKeys returns the keys of every repository's objects.
func (e *crashEnv) repoKeys() []string {
	e.Helper()
	var keys []string
	for o, err := range e.store.List(e.Context(), "repos/", "") {
		if err != nil {
			e.Fatal(err)
		}
		keys = append(keys, o.Key)
	}
	return keys
}

// TestOrphanedUploads fails pushes again and again at each step, and checks
// that GC removes everything they leave. No other client pushes, so no push
// uploads a second entry after a lost race.
func TestOrphanedUploads(t *testing.T) {
	isolate(t)
	seed := newCrashSeed(t)
	e := newCrashEnv(t, seed, "")
	e.command("crash-gc")
	before := e.repoKeys()
	e.startFilled()

	// A client that leaves before its pack is complete makes no upload.
	for range 5 {
		e.abortPush()
	}
	if got := e.repoKeys(); !slices.Equal(got, before) {
		t.Fatalf("incomplete requests left %d objects, want %d", len(got), len(before))
	}

	for _, c := range []struct {
		name string
		key  string
		// left is how many objects each failed push leaves.
		left int
	}{
		{"pack index", "repos/*/packs/*.idx", 1},
		{"entry", "repos/*/wal/*", 2},
		{"manifest", "repos/*/manifest", 3},
	} {
		const pushes = 2
		start := len(e.repoKeys())
		p := e.newProxy(c.name)
		p.Add(faultproxy.Rule{Op: faultproxy.OpPut, Key: c.key, Fault: faultproxy.Fail(http.StatusServiceUnavailable, "SlowDown")})
		pod, addr := e.serve("", p.URL(), shortDir(t))
		for range pushes {
			if out, err := git(t, seed.work, "push", "-q", seed.url(addr), seed.next+":refs/heads/main"); err == nil {
				t.Fatalf("%s: the push succeeded:\n%s", c.name, out)
			}
		}
		pod.kill(t)
		if n := len(e.repoKeys()) - start; n != pushes*c.left {
			t.Errorf("%s: %d failed pushes left %d objects, want %d", c.name, pushes, n, pushes*c.left)
		}
	}

	e.command("crash-gc")
	if got := e.repoKeys(); !slices.Equal(got, before) {
		t.Fatalf("after GC the repository has the objects\n%q\nwant\n%q", got, before)
	}
	e.clone(e.addr, seed.base)
	mustGit(t, seed.work, "push", "-q", seed.url(e.addr), seed.next+":refs/heads/main")
	e.verify(seed.next)
}

// abortPush sends the start of a push, and closes its side of the connection
// in the middle of the pack.
func (e *crashEnv) abortPush() {
	e.Helper()
	line := strings.Repeat("0", 40) + " " + e.seed.next + " refs/heads/new\x00report-status"
	body := fmt.Sprintf("%04x%s0000PACK", len(line)+4, line)
	req, err := http.NewRequestWithContext(e.Context(), http.MethodPost, "http://"+e.addr+"/acme/widgets.git/git-receive-pack", http.NoBody)
	if err != nil {
		e.Fatal(err)
	}
	req.SetBasicAuth("ci", e.seed.token)
	req.Header.Set("Content-Type", "application/x-git-receive-pack-request")
	req.Header.Set("Content-Length", strconv.Itoa(1<<20))

	c, err := net.Dial("tcp", e.addr) //nolint:noctx // The test closes it.
	if err != nil {
		e.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_, _ = fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: %s\r\n", req.URL.Path, e.addr)
	_ = req.Header.Write(c)
	if _, err := io.WriteString(c, "\r\n"+body); err != nil {
		e.Fatal(err)
	}
	tcp, ok := c.(*net.TCPConn)
	if !ok {
		e.Fatalf("got a %T", c)
	}
	if err := tcp.CloseWrite(); err != nil {
		e.Fatal(err)
	}
	res, err := http.ReadResponse(bufio.NewReader(c), req)
	if err != nil {
		e.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		e.Fatalf("a push cut off in its pack: status %d, want 400", res.StatusCode)
	}
}
