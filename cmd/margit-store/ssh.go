package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/pem"
	"errors"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/origin"
	"github.com/KimNorgaard/margit/internal/sshlogin"
	"github.com/KimNorgaard/margit/internal/transport/gitssh"
	"github.com/KimNorgaard/margit/internal/transport/smarthttp"
)

type sshConfig struct {
	listen, hostFile, forgeURL string
	signatures                 []string
	hostKey                    ssh.Signer
}

func addSSHFlags(fs *flag.FlagSet, c *sshConfig) {
	fs.StringVar(&c.listen, "ssh-listen", "", "SSH listen `address` for Git")
	fs.StringVar(&c.hostFile, "ssh-host-key", "", "`file` with the dedicated Ed25519 OpenSSH host key shared by all pods")
	fs.StringVar(&c.forgeURL, "ssh-login-forge-url", "", "forge public `URL` https://host[:port] or none without a forge, enables SSH login keys with OIDC and accounts")
	fs.Func("ssh-user-signatures", "comma-separated session signature `formats` for SSH login keys", func(value string) error {
		if c.signatures != nil {
			return errors.New("specify the flag only once")
		}
		c.signatures = strings.Split(value, ",")
		return gitssh.CheckUserSignatures(c.signatures)
	})
}

func checkSSHFlags(fs *flag.FlagSet, c *config, forgeClients string) string {
	var enabled bool
	fs.Visit(func(f *flag.Flag) { enabled = enabled || strings.HasPrefix(f.Name, "ssh-") })
	if !enabled {
		return ""
	}
	s := &c.ssh
	if s.listen == "" || s.hostFile == "" || s.forgeURL == "" || len(s.signatures) == 0 {
		return "SSH requires -ssh-login-forge-url, -ssh-listen, -ssh-host-key and -ssh-user-signatures"
	}
	if c.oidc.issuer == "" || c.accounts.pinFile == "" {
		return "SSH requires -oidc-issuer and -account-pin-file"
	}
	public, err := origin.Parse(c.oidc.publicURL)
	if err != nil {
		return "-public-url " + err.Error() + " for SSH"
	}
	if s.forgeURL == "none" {
		if c.oidc.forgeClientID != "" || c.reviewForgeURL != "" || forgeClients != "" || c.accounts.reviewerSecretFile != "" {
			return "-ssh-login-forge-url=none requires a deployment without a forge"
		}
		return ""
	}
	forge, err := origin.Parse(s.forgeURL)
	if err != nil {
		return "-ssh-login-forge-url " + err.Error()
	}
	if forge.SameHost(public) {
		return "the host of -ssh-login-forge-url must differ from that of -public-url"
	}
	s.forgeURL = forge.String()
	return ""
}

func loadSSHHostKey(path string) (ssh.Signer, error) {
	if path == "" {
		return nil, nil
	}
	b, err := readSmallFile("-ssh-host-key", path, 16<<10)
	if err != nil {
		return nil, err
	}
	invalid := errors.New("-ssh-host-key needs one unencrypted Ed25519 OpenSSH private key")
	// ParseRawPrivateKey also accepts other PEM formats and ignores extra keys.
	b = bytes.TrimSpace(b)
	block, rest := pem.Decode(b)
	if block == nil || block.Type != "OPENSSH PRIVATE KEY" || len(block.Headers) != 0 || len(rest) != 0 ||
		!bytes.HasPrefix(b, []byte("-----BEGIN ")) || bytes.Count(b, []byte("-----BEGIN ")) != 1 {
		return nil, invalid
	}
	raw, err := ssh.ParseRawPrivateKey(b)
	key, ok := raw.(*ed25519.PrivateKey)
	if err != nil || !ok || !key.Equal(ed25519.NewKeyFromSeed(key.Seed())) {
		return nil, invalid
	}
	return ssh.NewSignerFromKey(*key)
}

// startSSH binds before readiness but does not wait for the registry.
// The two Git transports share one handler's queues, slots and hooks.
func (f authSetup) startSSH(ctx context.Context, c sshConfig, store objectstore.Getter, revs *token.RevocationCache, cfg smarthttp.Config) (http.Handler, func(), error) {
	if c.listen == "" {
		return smarthttp.New(cfg), func() {}, nil
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", c.listen)
	if err != nil {
		return nil, nil, err
	}
	if f.sshLogin == nil {
		// A mismatched account pin closes human access but service
		// accounts must keep working, as for HTTP without SSH.
		_ = ln.Close()
		return smarthttp.New(cfg), func() {}, nil
	}
	h, run := smarthttp.NewWithSSH(cfg, store)
	reader := f.sshLogin.Reader()
	server, err := gitssh.New(gitssh.Config{
		HostKey: c.hostKey, UserSignatures: f.sshSignatures, Run: run,
		Authenticator: &sshlogin.Authenticator{
			Registry: reader, Revoked: revs.Revoked, AccountAccepts: f.checker.Accepts, Now: time.Now,
			Refusals: authn.NewRefusalLog(cfg.Log, time.Now),
		},
	})
	if err != nil {
		_ = ln.Close()
		return nil, nil, err
	}
	return h, serveSSH(ctx, ln, server, reader, cfg.Log), nil
}

// Until the first verified epoch, close connections before the handshake.
// Waiting in Accept would leave clients queued during an outage.
type sshListener struct {
	net.Listener
	reader *sshlogin.Reader
}

func (l sshListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil || l.reader.Epoch() != "" {
			return c, err
		}
		_ = c.Close()
	}
}

// Cancellation drains both listeners concurrently. Join SSH before the
// pre-receive hook closes, even if HTTP finishes first.
func serveSSH(parent context.Context, ln net.Listener, server *gitssh.Server, r *sshlogin.Reader, log *slog.Logger) func() {
	ctx, cancel := context.WithCancel(parent)
	var workers sync.WaitGroup
	workers.Go(func() {
		defer cancel()
		if warmSSH(ctx, r, log) {
			log.InfoContext(ctx, "serving SSH", "addr", ln.Addr().String())
			select {
			case <-ctx.Done():
				return
			case <-r.Disabled():
			}
		}
		if ctx.Err() == nil {
			log.ErrorContext(ctx, "SSH login registry disabled until restart", "reason", r.DisabledReason())
		}
	})
	workers.Go(func() {
		defer cancel()
		if err := server.Serve(ctx, sshListener{ln, r}); err != nil {
			// Serve returns only local listener errors from Accept.
			log.ErrorContext(ctx, "SSH listener stopped", "error", err)
		}
	})
	return func() {
		cancel()
		drainSSH(parent, &workers, server.Close)
	}
}

// A failed HTTP listener has no pod termination deadline. Give SSH one
// minute before closing connections, then still join commands and hooks.
func drainSSH(parent context.Context, workers *sync.WaitGroup, interrupt func()) {
	if parent.Err() == nil {
		defer time.AfterFunc(time.Minute, interrupt).Stop()
	}
	workers.Wait()
}

func warmSSH(ctx context.Context, r *sshlogin.Reader, log *slog.Logger) bool {
	for {
		_, _, err := r.Read(ctx, sshlogin.Authentication)
		if err == nil {
			return true
		}
		if ctx.Err() != nil || errors.Is(err, sshlogin.ErrDisabled) {
			return false
		}
		log.WarnContext(ctx, "SSH login registry unavailable, retrying in one minute")
		select {
		case <-ctx.Done():
			return false
		case <-r.Disabled():
			return false
		case <-time.After(time.Minute):
		}
	}
}
