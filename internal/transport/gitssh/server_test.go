package gitssh

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
)

const (
	owner = "01JF000000000000000000000A"
	fetch = "git-upload-pack 'acme/app'"
	push  = "git-receive-pack '/acme/app.git'"
)

type grant struct {
	algorithm        string
	fingerprint      [32]byte
	logins, commands atomic.Int32
	revoked, changed atomic.Bool
}

func (g *grant) AuthenticateSSH(_ context.Context, algorithm string, fingerprint [32]byte) (authn.Principal, string, error) {
	g.logins.Add(1)
	return g.lookup(algorithm, fingerprint, "read")
}

func (g *grant) SSHCommand(_ context.Context, algorithm string, fingerprint [32]byte) (authn.Principal, string, error) {
	g.commands.Add(1)
	return g.lookup(algorithm, fingerprint, "write")
}

func (g *grant) lookup(algorithm string, fingerprint [32]byte, scope string) (authn.Principal, string, error) {
	if g.revoked.Load() || g.algorithm != algorithm || g.fingerprint != fingerprint {
		return authn.Principal{}, "", authn.ErrUnauthenticated
	}
	id := owner
	if g.changed.Load() {
		id = "01JF000000000000000000000B"
	}
	return authn.Principal{Subject: authn.HumanSubject("test", "user"), TokenID: "01JF000000000000000000000T", Scopes: []string{"acme/app:" + scope}}, id, nil
}

func edKey(t *testing.T) ssh.Signer {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return signer(t, key)
}

func signer(t *testing.T, k any) ssh.Signer {
	t.Helper()
	s, err := ssh.NewSignerFromKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func config(t *testing.T, user ssh.Signer, formats ...string) (Config, *grant) {
	t.Helper()
	g := &grant{algorithm: user.PublicKey().Type(), fingerprint: sha256.Sum256(user.PublicKey().Marshal())}
	return Config{HostKey: edKey(t), UserSignatures: formats, Authenticator: g, Run: func(context.Context, Command) error { return nil }}, g
}

type fixture struct {
	server   *Server
	drain    context.CancelFunc
	listener net.Listener
	host     ssh.PublicKey
	stopped  chan struct{}
}

func start(t *testing.T, c Config) *fixture {
	t.Helper()
	srv, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, drain := context.WithCancel(t.Context())
	f := &fixture{srv, drain, ln, c.HostKey.PublicKey(), make(chan struct{})}
	go func() {
		defer close(f.stopped)
		if err := srv.Serve(ctx, ln); err != nil {
			t.Errorf("serve: %v", err)
		}
	}()
	t.Cleanup(func() {
		drain()
		srv.Close()
		<-f.stopped
	})
	return f
}

func (f *fixture) dial(t *testing.T) net.Conn {
	t.Helper()
	conn, err := new(net.Dialer).DialContext(t.Context(), "tcp", f.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return conn
}

func (f *fixture) login(t *testing.T, user string, keys ...ssh.Signer) (*ssh.Client, error) {
	t.Helper()
	cfg := &ssh.ClientConfig{User: user, HostKeyCallback: ssh.FixedHostKey(f.host), Auth: []ssh.AuthMethod{ssh.PublicKeys(keys...)}}
	c, ch, requests, err := ssh.NewClientConn(f.dial(t), f.listener.Addr().String(), cfg)
	if err != nil {
		return nil, err
	}
	client := ssh.NewClient(c, ch, requests)
	t.Cleanup(func() { _ = client.Close() })
	return client, nil
}

func (f *fixture) client(t *testing.T, key ssh.Signer) *ssh.Client {
	t.Helper()
	client, err := f.login(t, "git", key)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestSession(t *testing.T) {
	user := edKey(t)
	cfg, g := config(t, user, ssh.KeyAlgoED25519)
	var calls atomic.Int32
	cfg.Run = func(_ context.Context, cmd Command) error {
		n := calls.Add(1)
		if cmd.AccountID != owner || cmd.Principal.TokenID != "01JF000000000000000000000T" || !slices.Equal(cmd.Principal.Scopes, []string{"acme/app:write"}) || cmd.Org != "acme" || cmd.Repo != "app" {
			t.Error("command lacks the fresh grant or target")
		}
		if n == 1 {
			if cmd.Action != authz.Read || cmd.Protocol != "version=2" {
				t.Error("wrong fetch")
			}
			_, err := io.Copy(cmd.Stdout, cmd.Stdin)
			return err
		}
		if cmd.Action != authz.Write || cmd.Protocol != "" {
			t.Error("wrong push or environment carried over")
		}
		return errors.New("private backend failure")
	}
	f := start(t, cfg)
	client := f.client(t, user)
	s := openSession(t, client)
	if err := s.Setenv("GIT_PROTOCOL", "version=2"); err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte{0, 1, 2, 3}, 32768)
	s.Stdin = bytes.NewReader(payload)
	if out, err := s.CombinedOutput(fetch); err != nil || !bytes.Equal(out, payload) {
		t.Fatalf("fetch %d bytes: %v", len(out), err)
	}
	for _, state := range []string{"failure", "new owner", "revoked"} {
		g.changed.Store(state == "new owner")
		g.revoked.Store(state == "revoked")
		out, err := openSession(t, client).CombinedOutput(push)
		var exit *ssh.ExitError
		if !errors.As(err, &exit) || exit.ExitStatus() != 1 || len(out) != 0 {
			t.Fatalf("%s: %v, %d bytes", state, err, len(out))
		}
	}
	if g.logins.Load() != 1 || g.commands.Load() != 4 || calls.Load() != 2 {
		t.Fatal("did not check each command or ran one without a current grant")
	}
	if _, err := f.login(t, "git", user); err == nil {
		t.Fatal("revoked login succeeded")
	}
}

func openSession(t *testing.T, c *ssh.Client) *ssh.Session {
	t.Helper()
	s, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestUserSignatures(t *testing.T) {
	ed := edKey(t)
	for _, formats := range [][]string{nil, {""}, {ssh.KeyAlgoED25519, ssh.KeyAlgoED25519}, {ssh.KeyAlgoRSA}, {ssh.KeyAlgoECDSA256}, {ssh.KeyAlgoED25519, "ssh-mldsa87-p384"}} {
		cfg, _ := config(t, ed, formats...)
		if _, err := New(cfg); err == nil {
			t.Errorf("accepted %q", formats)
		}
	}
	for _, bits := range []int{2048, 3072, 4096} {
		k, err := rsa.GenerateKey(rand.Reader, bits)
		if err != nil {
			t.Fatal(err)
		}
		key := signer(t, k)
		for _, format := range []string{ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512} {
			cfg, g := config(t, key, format)
			h := cfg.handshake(t.Context(), new(login))
			if !slices.Equal(h.PublicKeyAuthAlgorithms, []string{format}) {
				t.Fatal("wrong session signature list")
			}
			other := ssh.KeyAlgoRSASHA256
			if format == other {
				other = ssh.KeyAlgoRSASHA512
			}
			if _, err := h.VerifiedPublicKeyCallback(nil, key.PublicKey(), nil, other); err == nil || g.logins.Load() != 0 {
				t.Fatal("looked up or accepted a disabled RSA format")
			}
			f := start(t, cfg)
			_, err = f.login(t, "git", key)
			if (err == nil) != (bits != 2048) {
				t.Fatalf("RSA %d %s: %v", bits, format, err)
			}
			if bits == 2048 && g.logins.Load() != 0 {
				t.Fatal("looked up a disallowed key")
			}
			cfg.HostKey = key
			if _, err := New(cfg); err == nil {
				t.Fatal("accepted RSA host key")
			}
		}
	}
	cert := &ssh.Certificate{Key: ed.PublicKey(), CertType: ssh.UserCert, ValidPrincipals: []string{"git"}, ValidBefore: ssh.CertTimeInfinity}
	if err := cert.SignCert(rand.Reader, edKey(t)); err != nil {
		t.Fatal(err)
	}
	userCert, err := ssh.NewCertSigner(cert, ed)
	if err != nil {
		t.Fatal(err)
	}
	cfg, g := config(t, userCert, ssh.KeyAlgoED25519)
	if _, err := start(t, cfg).login(t, "git", userCert); err == nil || g.logins.Load() != 0 {
		t.Fatal("accepted or looked up a certificate")
	}
	cfg, g = config(t, ed, ssh.KeyAlgoED25519)
	f := start(t, cfg)
	if _, err := f.login(t, "user", ed); err == nil || g.logins.Load() != 0 {
		t.Fatal("accepted or looked up another user")
	}
	if _, err := f.login(t, "git", edKey(t), edKey(t), edKey(t), edKey(t), edKey(t), edKey(t), ed); err == nil || g.logins.Load() != 6 {
		t.Fatalf("got %d attempts, want refusal after six", g.logins.Load())
	}
}

// Replace part of a valid session signature, keeping its public key unchanged.
type brokenSignature struct {
	ssh.Signer
	offset int
}

func (s brokenSignature) Sign(r io.Reader, b []byte) (*ssh.Signature, error) {
	sig, err := s.Signer.Sign(r, b)
	if err != nil {
		return nil, err
	}
	if s.offset == 0 {
		sig.Blob = sig.Blob[:len(sig.Blob)-64]
	} else {
		sig.Blob[len(sig.Blob)-s.offset] ^= 1
	}
	return sig, nil
}

func TestComposite(t *testing.T) {
	k, err := ssh.GenerateCompositeKey(ssh.KeyAlgoMLDSA44Ed25519)
	if err != nil {
		t.Fatal(err)
	}
	user := signer(t, k)
	cfg, g := config(t, user, ssh.KeyAlgoMLDSA44Ed25519)
	f := start(t, cfg)
	for _, key := range []ssh.Signer{brokenSignature{user, 1}, brokenSignature{user, 1000}, brokenSignature{user, 0}, edKey(t)} {
		if _, err := f.login(t, "git", key); err == nil || g.logins.Load() != 0 {
			t.Fatal("accepted or looked up a bad signature or fallback")
		}
	}
	f.client(t, user)
	if g.logins.Load() != 1 {
		t.Fatal("did not check composite key")
	}
}
