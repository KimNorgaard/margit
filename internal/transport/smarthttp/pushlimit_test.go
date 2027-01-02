package smarthttp_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/transport/smarthttp"
	"github.com/KimNorgaard/margit/internal/usecases/createrepo"
	"github.com/KimNorgaard/margit/internal/wal"
)

const pushType = "application/x-git-receive-pack-request"

// hold starts a push to acme/widgets whose body stalls, and returns once the
// push holds a slot. finish sends the rest of a probe body and waits for the
// answer.
func (e *env) hold(header http.Header) (finish func()) {
	e.t.Helper()
	before, _ := filepath.Glob(filepath.Join(e.run, "push-*"))
	pr, pw := io.Pipe()
	req, err := http.NewRequestWithContext(e.t.Context(), http.MethodPost, e.url+"/acme/widgets/git-receive-pack", pr)
	if err != nil {
		e.t.Fatal(err)
	}
	maps(req.Header, header)
	req.Header.Set("Content-Type", pushType)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
	}()
	_, _ = pw.Write([]byte("00"))

	// The spool file appears once the push holds its slot.
	waitFor(e.t, func() bool {
		after, _ := filepath.Glob(filepath.Join(e.run, "push-*"))
		return len(after) > len(before)
	})
	var once sync.Once
	finish = func() {
		once.Do(func() {
			_, _ = pw.Write([]byte("00"))
			_ = pw.Close()
			<-done
		})
	}
	e.t.Cleanup(finish)
	return finish
}

// pushAsync pushes a new commit on main of dir and reports the result on the
// returned channel.
// rawPush sends a push's headers, which declare a 100000-byte body, and the
// first bytes of the body, then stops sending. It returns the answer and the
// connection's reader.
func rawPush(t *testing.T, url, body string) (response, *bufio.Reader) {
	t.Helper()
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", strings.TrimPrefix(url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = fmt.Fprintf(conn, "POST /acme/widgets/git-receive-pack HTTP/1.1\r\nHost: x\r\nContent-Type: %s\r\nContent-Length: 100000\r\n\r\n%s", pushType, body)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return response{resp.StatusCode, resp.Header}, br
}

func pushAsync(t *testing.T, dir string) <-chan error {
	t.Helper()
	commitFile(t, dir, fmt.Sprint(time.Now().UnixNano()), []byte("x"))
	res := make(chan error, 1)
	go func() {
		out, err := gitErr(t, dir, "push", "-q", "origin", "main")
		if err != nil {
			err = fmt.Errorf("%w: %s", err, out)
		}
		res <- err
	}()
	return res
}

func notDone(t *testing.T, res <-chan error, what string) {
	t.Helper()
	select {
	case err := <-res:
		t.Fatalf("%s finished while it should wait: %v", what, err)
	case <-time.After(500 * time.Millisecond):
	}
}

func newWork(t *testing.T, url string) string {
	t.Helper()
	w := work(t, url)
	git(t, w, "checkout", "-q", "-b", "main")
	return w
}

func TestPushWaitsForSlot(t *testing.T) {
	e := newEnv(t, allow)
	w := newWork(t, e.url+"/acme/widgets")
	finish := e.hold(nil)
	res := pushAsync(t, w)
	notDone(t, res, "the push")
	finish()
	if err := <-res; err != nil {
		t.Fatal(err)
	}
}

func TestPushRefusedWhenFull(t *testing.T) {
	defer smarthttp.SetPushWait(100 * time.Millisecond)()
	a := allow
	a.pushes = metrics.NewRegistry().Counter("pushes_total", "Pushes.", "result")
	e := newEnv(t, a)
	w := newWork(t, e.url+"/acme/widgets")
	e.hold(nil)
	if err := <-pushAsync(t, w); err == nil || !strings.Contains(err.Error(), "HTTP 429") {
		t.Fatalf("push = %v, want HTTP 429", err)
	}
	if got := a.pushes.Value("busy"); got != 1 {
		t.Fatalf("pushes{result=busy} = %v, want 1", got)
	}

	// A refused client that never sends its body still gets its answer, and
	// the server closes the connection instead of reading the body.
	resp, br := rawPush(t, e.url, "")
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "10" {
		t.Errorf("answer %d, Retry-After %q, want 429 and 10", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if _, err := br.ReadByte(); !errors.Is(err, io.EOF) {
		t.Errorf("read after the answer = %v, want EOF", err)
	}
}

// Pushes to one repository wait for their turn without a slot, so a push to
// another repository still runs.
func TestPushTurns(t *testing.T) {
	e := newEnv(t, access{authn: allow.authn, authz: allow.authz, admit: allow.admit, maxPushes: 2})
	if _, err := createrepo.Create(t.Context(), e.s, e.w, wal.Actor{}, "acme", "gadgets", nil); err != nil {
		t.Fatal(err)
	}
	widgets := newWork(t, e.url+"/acme/widgets")
	gadgets := newWork(t, e.url+"/acme/gadgets")
	finish := e.hold(nil)
	waiting := pushAsync(t, widgets)
	notDone(t, waiting, "the second push to widgets")
	if err := <-pushAsync(t, gadgets); err != nil {
		t.Fatalf("push to gadgets: %v", err)
	}
	finish()
	if err := <-waiting; err != nil {
		t.Fatal(err)
	}
}

// A push that waits for a slot hasn't spooled its body.
func TestPushSpoolsAfterSlot(t *testing.T) {
	// The check of the POST is the handler's last step before it takes a
	// slot. The principal tells the POST from the advertisement.
	who := authnFunc(func(r *http.Request) (authn.Principal, error) {
		return authn.Principal{Subject: r.Method}, nil
	})
	arrived := make(chan struct{})
	var once sync.Once
	signal := authz.Func(func(_ context.Context, p authn.Principal, _ string, _ authz.Action, res authz.Resource) (bool, error) {
		if p.Subject == http.MethodPost && res.Repo == "gadgets" {
			once.Do(func() { close(arrived) })
		}
		return true, nil
	})
	e := newEnv(t, access{authn: who, authz: signal, admit: policy.New(allowAll), maxPushes: 1})
	if _, err := createrepo.Create(t.Context(), e.s, e.w, wal.Actor{}, "acme", "gadgets", nil); err != nil {
		t.Fatal(err)
	}
	gadgets := newWork(t, e.url+"/acme/gadgets")
	finish := e.hold(nil)
	res := pushAsync(t, gadgets)
	defer func() {
		finish()
		if res != nil {
			if err := <-res; err != nil {
				t.Logf("push to gadgets: %v", err)
			}
		}
	}()
	select {
	case <-arrived:
	case err := <-res:
		res = nil
		t.Fatalf("the push to gadgets ended before its POST: %v", err)
	}

	for deadline := time.Now().Add(200 * time.Millisecond); ; time.Sleep(10 * time.Millisecond) {
		if spools, _ := filepath.Glob(filepath.Join(e.run, "push-*")); len(spools) != 1 {
			t.Fatalf("%d spool files while one push holds the only slot, want 1", len(spools))
		}
		if time.Now().After(deadline) {
			break
		}
	}
	finish()
	if err := <-res; err != nil {
		t.Fatal(err)
	}
	res = nil
}

// A body that stalls gets 408 and frees its slot.
func TestPushBodyIdle(t *testing.T) {
	defer smarthttp.SetReadIdle(200 * time.Millisecond)()
	defer smarthttp.SetPushWait(2 * time.Second)()
	e := newEnv(t, allow)
	if resp, _ := rawPush(t, e.url, "00"); resp.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("answer %d, want 408", resp.StatusCode)
	}
	if err := <-pushAsync(t, newWork(t, e.url+"/acme/widgets")); err != nil {
		t.Fatalf("push after the stalled body: %v", err)
	}
}

// Fetches and refused pushes take no slot.
func TestPushSlotNotTaken(t *testing.T) {
	alice := authn.Principal{Subject: "alice"}
	who := authnFunc(func(r *http.Request) (authn.Principal, error) {
		if r.Header.Get("X-Test-User") == "alice" {
			return alice, nil
		}
		return authn.Principal{}, nil
	})
	writers := authz.Func(func(_ context.Context, p authn.Principal, _ string, act authz.Action, _ authz.Resource) (bool, error) {
		return act == authz.Read || p.Subject == "alice", nil
	})
	e := newEnv(t, access{authn: who, authz: writers, admit: policy.New(writers)})
	e.commit()
	e.hold(http.Header{"X-Test-User": {"alice"}})

	work(t, e.url+"/acme/widgets")
	start := time.Now()
	resp, body := e.do(http.MethodPost, "/acme/widgets/git-receive-pack", http.Header{"Content-Type": {pushType}}, strings.NewReader("0000"))
	if resp.StatusCode != http.StatusUnauthorized || time.Since(start) > 5*time.Second {
		t.Fatalf("anonymous push = %d after %v: %s, want 401 at once", resp.StatusCode, time.Since(start), body)
	}
}

func TestNewPanicsWithoutSlots(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("New with MaxPushes 0 didn't panic")
		}
	}()
	smarthttp.New(smarthttp.Config{})
}

func TestNewWithoutReadSlots(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("New without read slots didn't panic")
		}
	}()
	smarthttp.New(smarthttp.Config{MaxPushes: 1})
}
