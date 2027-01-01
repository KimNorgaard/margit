package gitssh

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/KimNorgaard/margit/internal/authz"
)

func TestRequests(t *testing.T) {
	user := edKey(t)
	cfg, g := config(t, user, ssh.KeyAlgoED25519)
	started := make(chan struct{})
	release := make(chan struct{})
	cfg.Run = func(ctx context.Context, cmd Command) error {
		if cmd.Protocol != "version=1" {
			t.Error("wrong protocol")
		}
		close(started)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	client := start(t, cfg).client(t, user)
	if ok, _, err := client.SendRequest("tcpip-forward", true, nil); err != nil || ok {
		t.Fatalf("global forwarding: %v, %v", ok, err)
	}
	for _, kind := range []string{"direct-tcpip", "forwarded-tcpip", "auth-agent@openssh.com", "session"} {
		if _, _, err := client.OpenChannel(kind, []byte{1}); err == nil {
			t.Fatalf("accepted %q channel", kind)
		}
	}
	s := openSession(t, client)
	if _, err := client.NewSession(); err == nil {
		t.Fatal("accepted simultaneous session")
	}
	refuse := func(kind string, payload []byte) {
		t.Helper()
		if ok, err := s.SendRequest(kind, true, payload); err != nil || ok {
			t.Fatalf("%s = %v, %v", kind, ok, err)
		}
	}
	for _, kind := range []string{"pty-req", "shell", "subsystem", "auth-agent-req@openssh.com", "x11-req", "env", "exec"} {
		refuse(kind, nil)
	}
	for _, text := range []string{"git-upload-archive 'a/b'", "git upload-pack 'a/b'", "git-receive-pack a/b", fetch + " extra", fetch + "\n", fetch + "\x00", "git-upload-pack 'a/b/c'", "git-upload-pack '//a/b'", "git-upload-pack 'a/b.git.git'", "git-upload-pack 'a/../b'", "git-upload-pack 'api/v1'", "git-upload-pack 'Acme/app'"} {
		refuse("exec", ssh.Marshal(struct{ Command string }{text}))
	}
	if s.Setenv("HOME", "x") == nil || s.Setenv("GIT_PROTOCOL", "version=3") == nil || s.Setenv("GIT_PROTOCOL", "version=1") != nil || s.Setenv("GIT_PROTOCOL", "version=2") == nil {
		t.Fatal("wrong environment acceptance")
	}
	if err := s.Start(fetch); err != nil {
		t.Fatal(err)
	}
	<-started
	refuse("exec", ssh.Marshal(struct{ Command string }{push}))
	if s.Setenv("GIT_PROTOCOL", "version=0") == nil {
		t.Fatal("accepted env after exec")
	}
	close(release)
	if err := s.Wait(); err != nil || g.commands.Load() != 1 {
		t.Fatalf("command ran %d times: %v", g.commands.Load(), err)
	}
}

func FuzzCommand(f *testing.F) {
	for _, seed := range []string{fetch, push, "git-upload-pack '/a/b'", "git-receive-pack 'a/b.git'", fetch + ";", "git-upload-pack '/a/b/c'"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, text string) {
		cmd, ok := parseCommand(text)
		if !ok {
			return
		}
		service := "git-upload-pack"
		if cmd.Action == authz.Write {
			service = "git-receive-pack"
		} else if cmd.Action != authz.Read {
			t.Fatal("wrong action")
		}
		for _, slash := range []string{"", "/"} {
			for _, suffix := range []string{"", ".git"} {
				if text == service+" '"+slash+cmd.Org+"/"+cmd.Repo+suffix+"'" {
					return
				}
			}
		}
		t.Error("accepted a different spelling")
	})
}

func TestConnectionLimits(t *testing.T) {
	user := edKey(t)
	cfg, _ := config(t, user, ssh.KeyAlgoED25519)
	f := start(t, cfg)
	hold := func(n int) {
		t.Helper()
		for range n {
			var b [1]byte
			if _, err := io.ReadFull(f.dial(t), b[:]); err != nil {
				t.Fatal(err)
			}
		}
		var b [1]byte
		if n, err := f.dial(t).Read(b[:]); n != 0 || !errors.Is(err, io.EOF) {
			t.Fatalf("excess connection read %d: %v", n, err)
		}
	}
	hold(8)
	f = start(t, cfg)
	for range 64 {
		f.client(t, user)
	}
	hold(0)
}

func TestShutdown(t *testing.T) {
	payload := bytes.Repeat([]byte{1, 2, 3, 4}, 1<<20) // More than one SSH window.
	for _, mode := range []string{"drain", "close", "disconnect", "abort"} {
		t.Run(mode, func(t *testing.T) {
			key := edKey(t)
			cfg, _ := config(t, key, ssh.KeyAlgoED25519)
			started, release, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})
			cfg.Run = func(ctx context.Context, c Command) error {
				defer close(returned)
				close(started)
				if mode == "abort" {
					c.Abort()
				}
				if mode != "drain" {
					<-ctx.Done()
					return ctx.Err()
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-release:
					_, err := c.Stdout.Write(payload)
					return err
				}
			}
			f := start(t, cfg)
			client := f.client(t, key)
			s := openSession(t, client)
			var out bytes.Buffer
			s.Stdout = &out
			if err := s.Start(push); err != nil {
				t.Fatal(err)
			}
			<-started
			switch mode {
			case "drain":
				f.drain()
				if _, err := client.NewSession(); err == nil {
					t.Fatal("accepted another session while draining")
				}
				close(release)
			case "close":
				f.server.Close()
			case "disconnect":
				_ = client.Close()
			}
			if err := s.Wait(); (err == nil) != (mode == "drain") {
				t.Fatalf("wait: %v", err)
			}
			if mode == "drain" && !bytes.Equal(out.Bytes(), payload) {
				t.Fatalf("got %d of %d bytes while draining", out.Len(), len(payload))
			}
			select {
			case <-returned:
			case <-time.After(5 * time.Second):
				t.Fatal("running command did not finish")
			}
			f.drain()
			<-f.stopped
		})
	}
}

func TestDeadlines(t *testing.T) {
	cfg, _ := config(t, edKey(t), ssh.KeyAlgoED25519)
	synctest.Test(t, func(t *testing.T) {
		srv, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		server, client := net.Pipe()
		defer func() { _ = client.Close() }()
		slots := make(chan struct{}, 1)
		slots <- struct{}{}
		start := time.Now()
		srv.connect(t.Context(), t.Context(), server, slots)
		if time.Since(start) != 30*time.Second || len(slots) != 0 {
			t.Fatal("handshake timeout or slot release")
		}
	})
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		channels := make(chan ssh.NewChannel)
		go func() { <-ctx.Done(); close(channels) }()
		start := time.Now()
		(&connection{cancel: cancel}).serve(ctx, t.Context(), channels, nil)
		if time.Since(start) != 120*time.Second {
			t.Fatal("idle command timeout")
		}
	})
	synctest.Test(t, func(t *testing.T) {
		r, w := io.Pipe()
		out := output{w, func() { _ = r.Close() }}
		start := time.Now()
		if _, err := out.Write([]byte{1}); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 60*time.Second {
			t.Fatalf("write timeout: %v", err)
		}
	})
}

type chunks struct{ sizes []int }

func (w *chunks) Write(p []byte) (int, error) {
	w.sizes = append(w.sizes, len(p))
	return len(p), nil
}

func TestWriteLimit(t *testing.T) {
	sink := new(chunks)
	w := output{sink, func() { t.Error("unexpected timeout") }}
	data := bytes.Repeat([]byte{1}, 64<<10+1)
	if n, err := w.Write(data); n != len(data) || err != nil || len(sink.sizes) != 2 || sink.sizes[0] != 64<<10 || sink.sizes[1] != 1 {
		t.Fatalf("chunks %v: %v", sink.sizes, err)
	}
}

// A client can acknowledge our close well after we send the exit status.
type testChannel struct {
	ssh.Channel
	requests chan *ssh.Request
	sent     chan struct{}
}

func (c *testChannel) ChannelType() string                               { return "session" }
func (c *testChannel) ExtraData() []byte                                 { return nil }
func (c *testChannel) Accept() (ssh.Channel, <-chan *ssh.Request, error) { return c, c.requests, nil }
func (c *testChannel) Reject(ssh.RejectionReason, string) error          { return io.ErrClosedPipe }
func (c *testChannel) SendRequest(string, bool, []byte) (bool, error)    { return true, nil }
func (c *testChannel) Close() error                                      { close(c.sent); return nil }

func TestNextSession(t *testing.T) {
	old := &testChannel{requests: make(chan *ssh.Request, 2)}
	old.requests <- &ssh.Request{Type: "signal"}
	old.requests <- &ssh.Request{Type: "eow@openssh.com"}
	close(old.requests)
	s := session{channel: old, requests: old.requests, protocol: "version=2", finished: true}
	next := &testChannel{requests: make(chan *ssh.Request)}
	c := connection{cancel: func() { t.Error("unexpected timeout") }}
	if !c.open(next, &s, false) || s.channel != next || s.requests != next.requests || s.protocol != "" || s.finished {
		t.Error("queued requests prevented a fresh session")
	}
}

func TestSessionEnd(t *testing.T) {
	for _, mode := range []string{"drain during command", "drain after status", "no acknowledgment", "next command", "disconnect"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg, g := config(t, edKey(t), ssh.KeyAlgoED25519)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				drain, shutdown := context.WithCancel(t.Context())
				defer shutdown()
				started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
				cfg.Run = func(context.Context, Command) error { close(started); <-release; return nil }
				c := connection{config: &cfg, key: login{g.algorithm, owner, g.fingerprint}, cancel: cancel}
				ch := &testChannel{requests: make(chan *ssh.Request), sent: make(chan struct{})}
				channels := make(chan ssh.NewChannel)
				go func() { <-ctx.Done(); close(channels) }()
				go func() { c.serve(ctx, drain, channels, nil); close(done) }()
				channels <- ch
				ch.requests <- &ssh.Request{Type: "exec", Payload: ssh.Marshal(struct{ Command string }{fetch})}
				<-started
				if mode == "disconnect" {
					close(ch.requests)
					<-ctx.Done()
					synctest.Wait()
					select {
					case <-done:
						t.Error("released slot while command was still cleaning up")
					default:
					}
					close(release)
					<-done
					return
				}
				if mode == "drain during command" {
					shutdown()
				}
				close(release)
				<-ch.sent
				if mode == "drain after status" || mode == "no acknowledgment" {
					shutdown()
				}
				synctest.Wait()
				if ctx.Err() != nil {
					t.Fatal("did not wait for client close")
				}
				if mode != "no acknowledgment" {
					close(ch.requests)
				}
				var want time.Duration
				if mode == "next command" || mode == "no acknowledgment" {
					want = 120 * time.Second
				}
				start := time.Now()
				select {
				case <-done:
					if elapsed := time.Since(start); elapsed != want {
						t.Fatalf("connection closed after %s, want %s", elapsed, want)
					}
				case <-time.After(121 * time.Second):
					t.Fatal("connection never closed")
				}
			})
		})
	}
}

type failingListener struct {
	net.Listener
	n      int
	closed bool
}

func (l *failingListener) Accept() (net.Conn, error) {
	l.n++
	if l.n <= 10 {
		return nil, &net.OpError{Op: "accept", Err: syscall.EMFILE}
	}
	return nil, io.ErrUnexpectedEOF
}
func (l *failingListener) Close() error { l.closed = true; return nil }

func TestListenerFailure(t *testing.T) {
	cfg, _ := config(t, edKey(t), ssh.KeyAlgoED25519)
	synctest.Test(t, func(t *testing.T) {
		s, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		l := new(failingListener)
		start := time.Now()
		err = s.Serve(t.Context(), l)
		if !l.closed || !errors.Is(err, io.ErrUnexpectedEOF) || time.Since(start) != 3275*time.Millisecond {
			t.Fatalf("closed %v after %d attempts in %v: %v", l.closed, l.n, time.Since(start), err)
		}
	})
}
