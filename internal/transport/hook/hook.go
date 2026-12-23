// Package hook connects git's pre-receive hook to the server over a Unix
// socket. See docs/adr/0019-push.md.
package hook

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// The hook reads these variables, which the server sets for receive-pack.
const (
	EnvSocket = "MARGIT_HOOK_SOCKET"
	EnvPushID = "MARGIT_PUSH_ID"
)

const (
	maxRequest = 16 << 20

	// maxUpdates bounds the ref update lines, which base64 makes 4/3 as
	// long in the request.
	maxUpdates = 8 << 20
)

// requestWait bounds the read of a request, which the hook sends as soon as it
// connects.
var requestWait = 10 * time.Second

// Request is what the hook sends. The byte fields hold the quarantine path
// and the ref update lines as git gave them, because ref names need not be
// UTF-8.
type Request struct {
	PushID     string `json:"push_id"`
	Quarantine []byte `json:"quarantine"`
	Updates    []byte `json:"updates"`
}

// Response is what the hook prints to stderr and exits with.
type Response struct {
	Exit    int    `json:"exit"`
	Message string `json:"message"`
}

// Commit commits a push. quarantine is empty for a push without objects.
type Commit func(quarantine string, updates []byte) Response

// Server answers the hooks of registered pushes.
type Server struct {
	dir  string
	ln   net.Listener
	log  *slog.Logger
	wait time.Duration

	mu     sync.Mutex
	pushes map[string]*push
}

type push struct {
	objects string
	commit  Commit

	// mu is held while commit runs, so ending the registration waits for it.
	mu   sync.Mutex
	used bool
}

// Listen writes dir/hooks/pre-receive, which runs command with the arguments
// hook pre-receive, and serves hooks on dir/hook.sock. dir must exist and be
// private to the server.
func Listen(ctx context.Context, dir, command string, log *slog.Logger) (*Server, error) {
	hooks := filepath.Join(dir, "hooks")
	if err := os.MkdirAll(hooks, 0o700); err != nil {
		return nil, fmt.Errorf("hook: %w", err)
	}
	script := "#!/bin/sh\nexec " + shellQuote(command) + " hook pre-receive\n"
	if err := os.WriteFile(filepath.Join(hooks, "pre-receive"), []byte(script), 0o700); /* #nosec G306 -- git runs the hook, so it must be executable, and only its owner gets access. */ err != nil {
		return nil, fmt.Errorf("hook: %w", err)
	}
	if err := probeExec(ctx, hooks); err != nil {
		return nil, err
	}
	sock := filepath.Join(dir, "hook.sock")
	_ = os.Remove(sock)
	ln, err := (&net.ListenConfig{}).Listen(ctx, "unix", sock)
	if err != nil {
		return nil, fmt.Errorf("hook: %w", err)
	}
	s := &Server{dir: dir, ln: ln, log: log, wait: requestWait, pushes: map[string]*push{}}
	go s.serve()
	return s, nil
}

// probeExec runs a script from dir. git treats a hook it can't execute, such
// as one on a noexec mount, as missing and accepts the push, which margit then
// never commits.
func probeExec(ctx context.Context, dir string) error {
	probe := filepath.Join(dir, "exec-probe")
	if err := os.WriteFile(probe, []byte("#!/bin/sh\nexit 0\n"), 0o700); /* #nosec G306 -- The probe must be executable, and only its owner gets access. */ err != nil {
		return fmt.Errorf("hook: %w", err)
	}
	defer func() { _ = os.Remove(probe) }()
	return runProbe(ctx, probe)
}

func runProbe(ctx context.Context, probe string) error {
	if err := exec.CommandContext(ctx, probe).Run(); err != nil {
		return fmt.Errorf("hook: %s can't run hooks, mount it with exec: %w", filepath.Dir(probe), err)
	}
	return nil
}

// HooksDir is the directory for core.hooksPath.
func (s *Server) HooksDir() string {
	return filepath.Join(s.dir, "hooks")
}

// Close stops accepting hook connections.
func (s *Server) Close() error {
	return s.ln.Close()
}

// Register registers a push to the repository at gitDir. It returns the
// variables receive-pack needs and a function that ends the registration once
// any running commit has returned, and reports whether the hook called. The
// hook of a push can call commit once.
func (s *Server) Register(gitDir string, commit Commit) (env []string, done func() (called bool)) {
	b := make([]byte, 16)
	// crypto/rand.Read never returns an error.
	_, _ = rand.Read(b)
	id := hex.EncodeToString(b)
	p := &push{objects: filepath.Join(gitDir, "objects"), commit: commit}
	s.mu.Lock()
	s.pushes[id] = p
	s.mu.Unlock()
	env = []string{EnvSocket + "=" + s.ln.Addr().String(), EnvPushID + "=" + id}
	return env, func() bool {
		s.mu.Lock()
		delete(s.pushes, id)
		s.mu.Unlock()
		p.mu.Lock()
		defer p.mu.Unlock()
		called := p.used
		p.used = true
		return called
	}
}

// serve retries Accept errors other than a closed listener, such as running
// out of file descriptors, because an open socket that nobody accepts on
// leaves every hook waiting.
func (s *Server) serve() {
	var delay time.Duration
	for {
		conn, err := s.ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		} else if err != nil {
			delay = min(max(2*delay, 5*time.Millisecond), time.Second)
			s.log.Error("hook accept", "error", err)
			time.Sleep(delay)
			continue
		}
		delay = 0
		go s.handle(conn)
	}
}

func (s *Server) handle(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	if err := conn.SetReadDeadline(time.Now().Add(s.wait)); err != nil {
		s.log.Error("hook request", "error", err)
		return
	}
	var req Request
	if err := json.NewDecoder(io.LimitReader(conn, maxRequest)).Decode(&req); err != nil {
		s.log.Error("hook request", "error", err)
		return
	}
	resp := s.answer(&req)
	if err := json.NewEncoder(conn).Encode(resp); err != nil {
		s.log.Error("hook response", "error", err)
	}
}

var refused = Response{Exit: 1, Message: "margit: push refused"}

func (s *Server) answer(req *Request) Response {
	s.mu.Lock()
	p := s.pushes[req.PushID]
	s.mu.Unlock()
	if p == nil {
		s.log.Error("hook for an unknown push")
		return refused
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.used {
		s.log.Error("second hook call for a push")
		return refused
	}
	p.used = true
	quarantine, ok := p.quarantine(string(req.Quarantine))
	if !ok {
		s.log.Error("hook quarantine outside the repository", "quarantine", string(req.Quarantine))
		return refused
	}
	return p.commit(quarantine, req.Updates)
}

// quarantine returns the cleaned quarantine path, which must be a
// tmp_objdir-incoming-* directory directly under the repository's objects.
// git reports it with a /./ in it.
func (p *push) quarantine(q string) (string, bool) {
	if q == "" {
		return "", true
	}
	q = filepath.Clean(q)
	ok := filepath.Dir(q) == p.objects && strings.HasPrefix(filepath.Base(q), "tmp_objdir-incoming-")
	return q, ok
}

// Run is the pre-receive hook. It sends the push to the server and returns
// the exit code. Any failure refuses the push.
func Run(ctx context.Context, stdin io.Reader, stderr io.Writer, getenv func(string) string) int {
	resp, err := call(ctx, stdin, getenv)
	if err != nil {
		// git sends stderr to the client, so the error's details, such as
		// the socket path, stay out of it.
		_, _ = fmt.Fprintln(stderr, "margit: push refused, pre-receive couldn't reach the server")
		return 1
	}
	if resp.Message != "" {
		_, _ = fmt.Fprintln(stderr, resp.Message)
	}
	return resp.Exit
}

func call(ctx context.Context, stdin io.Reader, getenv func(string) string) (Response, error) {
	sock, id := getenv(EnvSocket), getenv(EnvPushID)
	if sock == "" || id == "" {
		return Response{}, errors.New("not run by margit")
	}
	updates, err := io.ReadAll(io.LimitReader(stdin, maxUpdates+1))
	if err != nil {
		return Response{}, err
	}
	if len(updates) > maxUpdates {
		return Response{}, errors.New("too many ref updates")
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", sock)
	if err != nil {
		return Response{}, err
	}
	defer func() { _ = conn.Close() }()
	req := Request{PushID: id, Quarantine: []byte(getenv("GIT_QUARANTINE_PATH")), Updates: updates}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return Response{}, err
	}
	var resp Response
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		return Response{}, err
	}
	return resp, nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
