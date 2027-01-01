// Package gitssh accepts Git service requests over SSH. See ADR 0136.
package gitssh

import (
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/ulid"
)

const (
	maxConnections   = 64
	maxHandshakes    = 8
	handshakeTimeout = 30 * time.Second
)

// Config supplies the pod's dedicated Ed25519 host key, enabled user signature
// formats and the checks on either side of command parsing.
type Config struct {
	HostKey        ssh.Signer
	UserSignatures []string
	Authenticator  authn.SSHAuthenticator
	// Run authorizes the command and runs the Git service. It must honor
	// cancellation and wait for its processes and hooks before returning.
	Run func(context.Context, Command) error
}

// Server accepts connections on one listener.
type Server struct {
	config Config
	closed chan struct{}
	once   sync.Once
}

// New rejects incomplete configurations and unsupported signature formats.
// An empty algorithm list would select the library's defaults, including SHA-1.
func New(c Config) (*Server, error) {
	if c.HostKey == nil || c.HostKey.PublicKey().Type() != ssh.KeyAlgoED25519 || c.Authenticator == nil || c.Run == nil {
		return nil, errors.New("gitssh: need Ed25519 host key, user signatures, authenticator and command handler")
	}
	if err := CheckUserSignatures(c.UserSignatures); err != nil {
		return nil, err
	}
	c.UserSignatures = slices.Clone(c.UserSignatures)
	return &Server{config: c, closed: make(chan struct{})}, nil
}

// CheckUserSignatures checks the operator's list before starting either
// the SSH listener or the login key page.
func CheckUserSignatures(formats []string) error {
	if len(formats) == 0 {
		return errors.New("gitssh: missing user signature formats")
	}
	supported := ssh.SupportedAlgorithms().PublicKeyAuths
	for i, format := range formats {
		switch format {
		case ssh.KeyAlgoED25519, ssh.KeyAlgoMLDSA44Ed25519, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512:
			if slices.Contains(supported, format) && !slices.Contains(formats[:i], format) {
				continue
			}
		}
		return errors.New("gitssh: unsupported or repeated user signature format")
	}
	return nil
}

// Close cancels even running commands. Serve waits for them to return.
func (s *Server) Close() {
	s.once.Do(func() { close(s.closed) })
}

// Serve owns l. Canceling ctx shuts the listener and drains active commands.
// Call Close to interrupt the drain when the termination grace period expires.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	drain, stop := context.WithCancel(ctx)
	defer stop()
	live, abort := context.WithCancel(context.WithoutCancel(ctx))
	defer abort()
	go func() {
		select {
		case <-s.closed:
			stop()
			abort()
		case <-live.Done():
		}
	}()
	closeListener := sync.OnceFunc(func() { _ = l.Close() })
	defer context.AfterFunc(drain, closeListener)()
	var delay time.Duration
	connections := make(chan struct{}, maxConnections)
	handshakes := make(chan struct{}, maxHandshakes)
	var wg sync.WaitGroup
	for {
		conn, err := l.Accept()
		if err != nil {
			// A temporary shortage of file descriptors need not interrupt
			// commands already in flight. Back off as the HTTP listener does.
			if e, ok := errors.AsType[*net.OpError](err); ok && e.Temporary() && drain.Err() == nil {
				delay = min(max(2*delay, 5*time.Millisecond), time.Second)
				select {
				case <-time.After(delay):
					continue
				case <-drain.Done():
				}
			}
			closeListener()
			if drain.Err() != nil {
				wg.Wait()
				return nil
			}
			abort()
			wg.Wait()
			return fmt.Errorf("gitssh: accept: %w", err)
		}
		delay = 0
		// Only this loop adds to either count. Never queue another socket.
		if drain.Err() != nil || len(connections) == cap(connections) || len(handshakes) == cap(handshakes) {
			_ = conn.Close()
			continue
		}
		connections <- struct{}{}
		handshakes <- struct{}{}
		wg.Go(func() {
			defer func() { <-connections }()
			s.connect(live, drain, conn, handshakes)
		})
	}
}

// login keeps only the proven key and its permanent owner. In particular the
// scopes at sign-in cannot authorize any command.
type login struct {
	algorithm, owner string
	fingerprint      [sha256.Size]byte
}

func (s *Server) connect(live, drain context.Context, conn net.Conn, handshakes <-chan struct{}) {
	ctx, cancel := context.WithCancel(live)
	defer cancel()
	defer func() { _ = conn.Close() }()
	defer context.AfterFunc(ctx, func() { _ = conn.Close() })()
	onDrain := context.AfterFunc(drain, cancel)
	defer onDrain()
	handshake, finish := context.WithTimeout(ctx, handshakeTimeout)
	expire := context.AfterFunc(handshake, cancel)
	var key login
	_, channels, requests, err := ssh.NewServerConn(conn, s.config.handshake(handshake, &key))
	<-handshakes
	timely := expire() && handshake.Err() == nil
	finish()
	if err != nil {
		return
	}
	if !timely || !onDrain() || drain.Err() != nil {
		cancel()
	}
	c := connection{config: &s.config, key: key, cancel: cancel}
	c.serve(ctx, drain, channels, requests)
}

func (c Config) handshake(ctx context.Context, accepted *login) *ssh.ServerConfig {
	// The compatibility defaults also include retired transport algorithms.
	a := ssh.SupportedAlgorithms()
	cfg := &ssh.ServerConfig{
		Config:                  ssh.Config{KeyExchanges: a.KeyExchanges, Ciphers: a.Ciphers, MACs: a.MACs},
		MaxAuthTries:            6,
		PublicKeyAuthAlgorithms: c.UserSignatures,
		PublicKeyCallback: func(m ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
			if m.User() != "git" || !allowedKey(k, c.UserSignatures) {
				return nil, authn.ErrUnauthenticated
			}
			return nil, nil
		},
		VerifiedPublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey, _ *ssh.Permissions, format string) (*ssh.Permissions, error) {
			if !slices.Contains(c.UserSignatures, format) {
				return nil, authn.ErrUnauthenticated
			}
			digest := sha256.Sum256(k.Marshal())
			p, id, err := c.Authenticator.AuthenticateSSH(ctx, k.Type(), digest)
			if err != nil || !authn.IsHuman(p.Subject) || !ulid.Valid(id) || !ulid.Valid(p.TokenID) {
				return nil, authn.ErrUnauthenticated
			}
			*accepted = login{algorithm: k.Type(), owner: id, fingerprint: digest}
			return nil, nil
		},
	}
	cfg.AddHostKey(c.HostKey)
	return cfg
}

func allowedKey(key ssh.PublicKey, formats []string) bool {
	switch key.Type() {
	case ssh.KeyAlgoED25519, ssh.KeyAlgoMLDSA44Ed25519:
		return slices.Contains(formats, key.Type())
	case ssh.KeyAlgoRSA:
		pub, ok := key.(ssh.CryptoPublicKey)
		if !ok {
			return false
		}
		rsaKey, ok := pub.CryptoPublicKey().(*rsa.PublicKey)
		return ok && (rsaKey.N.BitLen() == 3072 || rsaKey.N.BitLen() == 4096) &&
			(slices.Contains(formats, ssh.KeyAlgoRSASHA256) || slices.Contains(formats, ssh.KeyAlgoRSASHA512))
	default:
		return false
	}
}
