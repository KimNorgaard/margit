package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/sshlogin"
	"github.com/KimNorgaard/margit/internal/transport/smarthttp"
	"github.com/KimNorgaard/margit/internal/wal"
)

func TestSSHFlags(t *testing.T) {
	const endpoint = "http://127.0.0.1:1"
	base := accountServeArgs(t, endpoint)
	if c, err := parseFlags(base, io.Discard); err != nil || c.ssh.listen != "" {
		t.Fatalf("default SSH listener %q: %v", c.ssh.listen, err)
	}
	flags := []string{"-ssh-login-forge-url=https://Forge.example.com:443/", "-ssh-listen=127.0.0.1:0", "-ssh-host-key=host", "-ssh-user-signatures=ssh-ed25519,rsa-sha2-256,rsa-sha2-512,ssh-mldsa44-ed25519"}
	all := slices.Concat(base, flags)
	if c, err := parseFlags(all, io.Discard); err != nil || c.ssh.forgeURL != "https://forge.example.com" || len(c.ssh.signatures) != 4 {
		t.Fatalf("SSH flags: %+v, %v", c.ssh, err)
	}
	standalone := set(set(set(all, "oidc-forge-client-id", ""), "session-secret-file", ""), "ssh-login-forge-url", "none")
	if _, err := parseFlags(standalone, io.Discard); err != nil {
		t.Fatalf("without a forge: %v", err)
	}
	reject := func(args []string) {
		t.Helper()
		if _, err := parseFlags(args, io.Discard); !errors.Is(err, errUsage) {
			t.Errorf("parse %v: got %v, want usage error", args, err)
		}
	}
	reject(append(base, "-ssh-listen="))
	reject(append(oidcArgs(t, endpoint), flags...))
	reject(set(all, "oidc-issuer", ""))
	for _, name := range []string{"ssh-listen", "ssh-host-key", "ssh-user-signatures", "ssh-login-forge-url"} {
		reject(set(all, name, ""))
	}
	for _, url := range []string{"none", "https://GIT.example.com.:8443", "https://git.example.com", "http://forge.example.com", "https://forge.example.com/a", "https://u@forge.example.com"} {
		reject(set(all, "ssh-login-forge-url", url))
	}
	reject(set(all, "public-url", "https://127.1"))
	for _, sig := range []string{"ssh-rsa", "ssh-mldsa87-p384", "ssh-ed25519,ssh-ed25519", "ssh-ed25519,"} {
		reject(set(all, "ssh-user-signatures", sig))
	}
	reject(append(all, "-ssh-user-signatures=ssh-ed25519"))
}

func sshTestSigner(t *testing.T) (ssh.Signer, string) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(key, "test")
	if err != nil {
		t.Fatal(err)
	}
	return signer, string(pem.EncodeToMemory(block))
}

func TestSSHHostKey(t *testing.T) {
	want, encoded := sshTestSigner(t)
	got, err := loadSSHHostKey(writeFile(t, "host", encoded))
	if err != nil || !bytes.Equal(got.PublicKey().Marshal(), want.PublicKey().Marshal()) {
		t.Fatalf("Ed25519 host key: %v", err)
	}
	other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(other, "test")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := x509.MarshalPKCS8PrivateKey(ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)))
	if err != nil {
		t.Fatal(err)
	}
	pkcs8 := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: raw}))
	for name, key := range map[string]string{
		"oversize": encoded + strings.Repeat("\n", 16<<10), "prefix": "bad\n" + encoded, "suffix": encoded + "other", "two": encoded + encoded,
		"pkcs8": pkcs8, "wrong algorithm": string(pem.EncodeToMemory(block)),
	} {
		if _, err := loadSSHHostKey(writeFile(t, "host", key)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestSSHWarmUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		live := fake.New(nil)
		b, _ := newBootstrap(t, live)
		w := sshlogin.NewWriter(live, b.signer, b.verifier, b.config.DirectoryID)
		if err := w.Initialize(t.Context(), true); err != nil {
			t.Fatal(err)
		}
		r := sshlogin.NewReader(live, b.verifier, b.config.DirectoryID)
		log := slog.New(slog.DiscardHandler)
		live.Add(fake.Rule{Op: fake.OpGet, Key: sshlogin.Key, Times: 2, Fault: fake.Fail(errors.New("down"))})
		start := time.Now()
		if !warmSSH(t.Context(), r, log) || time.Since(start) != 2*time.Minute || r.Epoch() == "" {
			t.Fatalf("warm-up after %s", time.Since(start))
		}
		if err := live.Delete(t.Context(), sshlogin.Key); err != nil {
			t.Fatal(err)
		}
		if warmSSH(t.Context(), r, log) || r.Epoch() != "" {
			t.Fatal("missing registry did not disable SSH")
		}
		if err := sshlogin.NewWriter(live, b.signer, b.verifier, b.config.DirectoryID).Initialize(t.Context(), true); err != nil {
			t.Fatal(err)
		}
		if warmSSH(t.Context(), r, log) || !warmSSH(t.Context(), sshlogin.NewReader(live, b.verifier, b.config.DirectoryID), log) {
			t.Fatal("registry replacement should require a restart")
		}
	})
}

func TestSSHStartup(t *testing.T) {
	var f authSetup
	cfg := smarthttp.Config{ReadSlots: make(chan struct{}, 1), MaxPushes: 1, Log: slog.New(slog.DiscardHandler)}
	if _, _, err := f.startSSH(t.Context(), sshConfig{listen: "invalid"}, nil, nil, cfg); err == nil {
		t.Fatal("invalid address ignored with account pin mismatch")
	}
	for _, addr := range []string{"", "127.0.0.1:0"} {
		h, stop, err := f.startSSH(t.Context(), sshConfig{listen: addr}, nil, nil, cfg)
		if err != nil || h == nil {
			t.Fatalf("HTTP disabled with SSH listener %q: %v", addr, err)
		}
		stop()
	}
}

func TestSSHRegistryUnavailable(t *testing.T) {
	live := newSessionStore(t)
	b, _ := newBootstrap(t, live)
	f := authSetup{sshSignatures: []string{ssh.KeyAlgoED25519}}
	if err := f.useAccounts(t.Context(), b, accounts.ModeRestricted); err != nil {
		t.Fatal(err)
	}
	live.Add(fake.Rule{Op: fake.OpGet, Key: sshlogin.Key, Fault: fake.Fail(errors.New("down"))})
	lines := make(logLines, 4)
	cfg := smarthttp.Config{
		ReadSlots: make(chan struct{}, 1), MaxPushes: 1, SpoolDir: t.TempDir(),
		Log: slog.New(slog.NewJSONHandler(lines, nil)),
	}
	host, _ := sshTestSigner(t)
	c := sshConfig{listen: "127.0.0.1:0", hostKey: host}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	h, stop, err := f.startSSH(ctx, c, live, token.NewRevocationCache(live, time.Now), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	select {
	case line := <-lines:
		if !strings.Contains(line, "retrying in one minute") {
			t.Fatal(line)
		}
	case <-ctx.Done():
		t.Fatal("registry warm-up did not start")
	}
	checkGitHTTPStop(t, h, false)
	if ctx.Err() != nil || f.sshLogin.Reader().Epoch() != "" {
		t.Fatal("HTTP did not serve during the registry outage")
	}
}

func TestSSHBeforeWarmUp(t *testing.T) {
	live := fake.New(nil)
	b, _ := newBootstrap(t, live)
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	l := sshListener{ln, sshlogin.NewReader(live, b.verifier, b.config.DirectoryID)}
	done := make(chan error, 1)
	go func() {
		c, err := l.Accept()
		if c != nil {
			_ = c.Close()
		}
		done <- err
	}()
	c, err := (&net.Dialer{Timeout: time.Second}).DialContext(t.Context(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if err := c.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("unverified reader: got %v, want closed connection", err)
	}
	_ = ln.Close()
	if err := <-done; !errors.Is(err, net.ErrClosed) {
		t.Fatalf("connection reached handshake: %v", err)
	}
}

func TestSSHServe(t *testing.T) {
	live := newSessionStore(t)
	b, _ := newBootstrap(t, live)
	f := authSetup{sshSignatures: []string{ssh.KeyAlgoED25519}}
	if err := f.useAccounts(t.Context(), b, accounts.ModeRestricted); err != nil {
		t.Fatal(err)
	}
	if _, err := f.repo.Initialize(t.Context(), wal.Actor{Subject: operator}); err != nil {
		t.Fatal(err)
	}
	host, _ := sshTestSigner(t)
	user, _ := sshTestSigner(t)
	existingSSHKey(t, b, bindAlice(t, b), sha256.Sum256(user.PublicKey().Marshal()))

	// Hold a real command at authorization while the pod stops.
	lines := make(logLines, 16)
	entered := make(chan context.Context, 1)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	cfg := smarthttp.Config{
		ReadSlots: make(chan struct{}, 1), MaxPushes: 1, SpoolDir: t.TempDir(),
		Log: slog.New(slog.NewJSONHandler(lines, nil)), Names: names.NewCache(live),
		Authz: authz.Func(func(ctx context.Context, p authn.Principal, _ string, a authz.Action, r authz.Resource) (bool, error) {
			if p.Subject != authn.HumanSubject(b.config.Issuer, "alice") || a != authz.Read || r.Org != "acme" || r.Repo != "app" {
				t.Error("wrong principal, action or repository")
			}
			entered <- ctx
			<-release
			return false, nil
		}),
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := sshConfig{listen: "127.0.0.1:0", hostKey: host}
	h, stop, err := f.startSSH(ctx, c, live, token.NewRevocationCache(live, time.Now), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	defer unblock()
	var start struct{ Addr string }
	if err := json.Unmarshal([]byte(<-lines), &start); err != nil || start.Addr == "" || f.sshLogin.Reader().Epoch() == "" {
		t.Fatalf("SSH startup: %v", err)
	}
	client, err := ssh.Dial("tcp", start.Addr, &ssh.ClientConfig{User: "git", HostKeyCallback: ssh.FixedHostKey(host.PublicKey()), Auth: []ssh.AuthMethod{ssh.PublicKeys(user)}, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := session.Start("git-upload-pack 'acme/app'"); err != nil {
		t.Fatal(err)
	}
	select {
	case command := <-entered:
		if err := live.Delete(t.Context(), sshlogin.Key); err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.sshLogin.Reader().Read(t.Context(), sshlogin.Browser); !errors.Is(err, sshlogin.ErrDisabled) {
			t.Fatalf("removed registry: %v", err)
		}
		if line := <-lines; !strings.Contains(line, "disabled until restart") || !strings.Contains(line, "missing registry") {
			t.Fatal(line)
		}
		t.Run("listener failure", func(t *testing.T) { checkGitHTTPStop(t, h, false) })
		t.Run("SIGTERM", func(t *testing.T) { checkGitHTTPStop(t, h, true) })
		cancel()
		if command.Err() != nil {
			t.Error("canceled active command during drain")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no command reached authorization")
	}
	unblock()
	stop()
	if _, ok := errors.AsType[*ssh.ExitError](session.Wait()); !ok {
		t.Error("command lost its exit status during drain")
	}
}

func TestSSHDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		for _, terminate := range []bool{false, true} {
			if terminate {
				cancel()
			}
			start := time.Now()
			var workers sync.WaitGroup
			workers.Go(func() { time.Sleep(2 * time.Minute) })
			closed := make(chan time.Duration, 1)
			drainSSH(ctx, &workers, func() { closed <- time.Since(start) })
			if time.Since(start) != 2*time.Minute {
				t.Fatal("returned before workers finished")
			}
			select {
			case after := <-closed:
				if terminate || after != time.Minute {
					t.Fatalf("interrupted after %s, SIGTERM=%t", after, terminate)
				}
			default:
				if !terminate {
					t.Fatal("did not interrupt stalled commands after HTTP listener failure")
				}
			}
		}
	})
}

// Reach the shared Git handler, then exercise the readiness transition
// on listener failure or SIGTERM.
func checkGitHTTPStop(t *testing.T, h http.Handler, terminate bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var ready atomic.Bool
	done := make(chan error, 1)
	go func() { done <- serveGitHTTP(ctx, ln, h, &ready) }()
	if err := get(t, &http.Client{Timeout: 5 * time.Second}, "http://"+ln.Addr().String()+"/"); err != nil || !ready.Load() {
		t.Fatalf("Git HTTP startup: ready=%t, err=%v", ready.Load(), err)
	}
	if terminate {
		cancel()
	} else if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; (err == nil) != terminate || ready.Load() != terminate {
		t.Fatalf("Git HTTP stopped: ready=%t, err=%v", ready.Load(), err)
	}
}
