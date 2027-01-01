package gitssh

import (
	"context"
	"io"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/ulid"
)

// Command names one Git service. Read selects upload-pack and Write selects
// receive-pack. Protocol is empty unless the client supplied GIT_PROTOCOL.
type Command struct {
	Org, Repo, Protocol string
	Action              authz.Action
	Principal           authn.Principal
	AccountID           string
	Stdin               io.Reader
	Stdout              io.Writer
	// Abort closes the connection and cancels this command, for example
	// if the client stalls during Git negotiation.
	Abort context.CancelFunc
}

func parseCommand(text string) (Command, bool) {
	service, path, ok := strings.Cut(text, " '")
	if !ok || !strings.HasSuffix(path, "'") {
		return Command{}, false
	}
	path = strings.TrimPrefix(strings.TrimSuffix(path, "'"), "/")
	org, repo, ok := strings.Cut(path, "/")
	repo = strings.TrimSuffix(repo, ".git")
	if !ok || names.CheckOrg(org) != nil || names.CheckRepo(repo) != nil {
		return Command{}, false
	}
	cmd := Command{Org: org, Repo: repo}
	switch service {
	case "git-upload-pack":
		cmd.Action = authz.Read
	case "git-receive-pack":
		cmd.Action = authz.Write
	default:
		return Command{}, false
	}
	return cmd, true
}

type connection struct {
	config *Config
	key    login
	cancel context.CancelFunc
}

type session struct {
	channel  ssh.Channel
	requests <-chan *ssh.Request
	protocol string
	done     <-chan bool
	finished bool
}

const (
	idleTimeout  = 120 * time.Second
	writeTimeout = 60 * time.Second
	writeLimit   = 64 << 10
)

// Keep serving control requests while Git runs. A channel close cancels
// the command, whereas an EOF only ends its input.
func (c *connection) serve(ctx, drain context.Context, channels <-chan ssh.NewChannel, requests <-chan *ssh.Request) {
	idle := time.AfterFunc(idleTimeout, c.cancel)
	defer idle.Stop()
	var s session
	defer func() {
		c.cancel()
		discard(channels, requests, s.requests)
		if s.done != nil {
			<-s.done
		}
	}()
	shutdown := drain.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case <-shutdown:
			if s.done == nil && !s.finished {
				return
			}
			shutdown = nil
		case req, ok := <-requests:
			if !ok || !c.reject(req) {
				return
			}
		case ch, ok := <-channels:
			if !ok || !c.open(ch, &s, drain.Err() != nil) {
				return
			}
		case req, ok := <-s.requests:
			if !ok {
				if s.done != nil || drain.Err() != nil {
					return
				}
				s = session{}
				continue
			}
			if !s.finished && !c.request(ctx, drain, &s, req, idle) {
				return
			}
		case success := <-s.done:
			s.done = nil
			s.finished = true
			if ctx.Err() != nil || !c.finish(s.channel, success) {
				return
			}
			// Even while draining, wait for the peer to acknowledge our close.
			// Closing TCP with unread window updates can discard buffered output.
			idle.Reset(idleTimeout)
		}
	}
}

// The SSH reader can be sending to any of these queues when we close
// the socket. Drain them so it can wake a command waiting for input.
func discard(channels <-chan ssh.NewChannel, global, local <-chan *ssh.Request) {
	for {
		select {
		case _, ok := <-channels:
			if !ok {
				return
			}
		case _, ok := <-global:
			if !ok {
				global = nil
			}
		case _, ok := <-local:
			if !ok {
				local = nil
			}
		}
	}
}

func (c *connection) reject(req *ssh.Request) bool {
	defer time.AfterFunc(writeTimeout, c.cancel).Stop()
	return req.Reply(false, nil) == nil
}

func (c *connection) open(ch ssh.NewChannel, s *session, draining bool) bool {
	defer time.AfterFunc(writeTimeout, c.cancel).Stop()
	// The next open can arrive before we read the close acknowledgment.
	// Discard late requests, but never wait here for the acknowledgment.
drain:
	for s.finished && !draining {
		select {
		case _, ok := <-s.requests:
			if !ok {
				*s = session{}
			}
		default:
			break drain
		}
	}
	if draining || s.channel != nil || ch.ChannelType() != "session" || len(ch.ExtraData()) != 0 {
		return ch.Reject(ssh.Prohibited, "session unavailable") == nil
	}
	var err error
	s.channel, s.requests, err = ch.Accept()
	return err == nil
}

func (c *connection) request(ctx, drain context.Context, s *session, r *ssh.Request, idle *time.Timer) bool {
	defer time.AfterFunc(writeTimeout, c.cancel).Stop()
	if s.done != nil || drain.Err() != nil {
		return r.Reply(false, nil) == nil
	}
	switch r.Type {
	case "env":
		var env struct{ Name, Value string }
		if s.protocol == "" && ssh.Unmarshal(r.Payload, &env) == nil && env.Name == "GIT_PROTOCOL" {
			switch env.Value {
			case "version=0", "version=1", "version=2":
				s.protocol = env.Value
				return r.Reply(true, nil) == nil
			}
		}
	case "exec":
		var exec struct{ Command string }
		if ssh.Unmarshal(r.Payload, &exec) == nil {
			if cmd, ok := parseCommand(exec.Command); ok {
				if !idle.Stop() || r.Reply(true, nil) != nil {
					return false
				}
				cmd.Protocol, cmd.Stdin, cmd.Stdout, cmd.Abort = s.protocol, s.channel, output{s.channel, c.cancel}, c.cancel
				done := make(chan bool, 1)
				s.done = done
				go func() { done <- c.run(ctx, drain, cmd) }()
				return true
			}
		}
	}
	return r.Reply(false, nil) == nil
}

func (c *connection) run(ctx, drain context.Context, cmd Command) bool {
	// A shutdown may interrupt a pending check. Only an admitted command drains.
	stop := context.AfterFunc(drain, c.cancel)
	p, id, err := c.config.Authenticator.SSHCommand(ctx, c.key.algorithm, c.key.fingerprint)
	if !stop() || err != nil || id != c.key.owner || !authn.IsHuman(p.Subject) || !ulid.Valid(p.TokenID) || drain.Err() != nil || ctx.Err() != nil {
		return false
	}
	cmd.Principal, cmd.AccountID = p, id
	command, cancel := context.WithCancel(ctx)
	defer cancel()
	return c.config.Run(command, cmd) == nil
}

func (c *connection) finish(ch ssh.Channel, success bool) bool {
	defer time.AfterFunc(writeTimeout, c.cancel).Stop()
	var status uint32
	if !success {
		status = 1
	}
	_, err := ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
	return err == nil && ch.Close() == nil
}

type output struct {
	channel io.Writer
	cancel  context.CancelFunc
}

// A socket deadline alone can't wake a writer waiting for SSH window credit.
func (w output) Write(p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		size := min(len(p), writeLimit)
		timer := time.AfterFunc(writeTimeout, w.cancel)
		n, err := w.channel.Write(p[:size])
		total += n
		if !timer.Stop() {
			w.cancel()
			return total, context.DeadlineExceeded
		}
		if err != nil {
			return total, err
		}
		if n != size {
			return total, io.ErrShortWrite
		}
		p = p[n:]
	}
	return total, nil
}
