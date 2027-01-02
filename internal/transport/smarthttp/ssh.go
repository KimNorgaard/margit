package smarthttp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/gitexec"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/tracing"
	"github.com/KimNorgaard/margit/internal/transport/gitssh"
	"github.com/KimNorgaard/margit/internal/transport/hook"
	"github.com/KimNorgaard/margit/internal/transport/pushcert"
	"github.com/KimNorgaard/margit/internal/usecases/push"
	"github.com/KimNorgaard/margit/internal/wal"
)

// NewWithSSH returns the HTTP handler and the Run function for gitssh.Config.
// They share repository turns and process limits. Each SSH command needs its
// own cache because Git may wait for input after advertising refs. SpoolDir
// must be the pod's resolved .run directory.
func NewWithSSH(c Config, store objectstore.Getter) (http.Handler, func(context.Context, gitssh.Command) error) {
	if c.SpoolDir == "" {
		panic("smarthttp: missing SSH spool directory")
	}
	h := newHandler(c)
	dirs := make(chan struct{}, cap(c.ReadSlots))
	return h, func(ctx context.Context, cmd gitssh.Command) error {
		s := sshCommand{handler: h, Command: cmd}
		return s.run(ctx, store, dirs)
	}
}

type sshCommand struct {
	*handler
	gitssh.Command
	repoID  string
	private *cache.Cache

	// Read only after unregistering the hook, even if Git failed.
	committed string
	commands  bool
}

var errSSHAccess = errors.New("ssh: repository access denied")

func (s *sshCommand) authorize(ctx context.Context, snap manifest.Snapshot) error {
	res := authz.Resource{Org: s.Org, Repo: s.Repo, RepoID: s.repoID, Public: manifest.Public(snap.Manifest.GetVisibility())}
	allowed, err := s.Authz.Check(ctx, s.Principal, s.AccountID, s.Action, res)
	if err != nil {
		return err
	}
	if !allowed {
		s.refusals.Denied(ctx, "SSH", s.repoID, s.Principal)
		return errSSHAccess
	}
	return nil
}

func (s *sshCommand) run(ctx context.Context, store objectstore.Getter, dirs chan struct{}) (err error) {
	const authorize = "authorize"
	workload := metrics.WorkloadFetch
	if s.Action == authz.Write {
		workload = metrics.WorkloadPush
	} else if s.Action != authz.Read {
		return errSSHAccess
	}
	ctx = metrics.WithWorkload(ctx, workload)
	var step string
	defer func() {
		if step != "" && err != nil && ctx.Err() == nil && !errors.Is(err, errBusy) && !errors.Is(err, errSSHAccess) && !errors.Is(err, gitssh.ErrInputTooLarge) && !errors.Is(err, pushcert.ErrInvalid) {
			s.logFailure(ctx, step, err)
		}
	}()
	id, target, missing, lookupErr := s.lookup(ctx, s.Org, s.Repo)
	s.repoID = id
	if err := s.authorize(ctx, target); err != nil {
		step = authorize
		return err
	}
	if lookupErr != nil {
		if !missing {
			step = "lookup"
		}
		return lookupErr
	}

	tr := s.Tracing.Start(string(workload))
	ctx = tracing.WithTrace(ctx, tr)
	defer func(start time.Time) { s.finish(ctx, tr, start, err) }(time.Now())

	release, err := s.reserve(ctx, dirs)
	if err != nil {
		return err
	}
	defer release()
	step = "create private cache"
	dir, err := os.MkdirTemp(s.SpoolDir, "ssh-")
	if err != nil {
		return err
	}
	defer func() {
		if removeErr := os.RemoveAll(dir); removeErr != nil {
			// A disconnected client can leave a whole repository on disk.
			s.logFailure(context.WithoutCancel(ctx), "remove private cache", removeErr)
			if err == nil {
				step = ""
			}
			err = errors.Join(err, removeErr)
		}
	}()
	step = "reconcile"
	s.private = cache.New(dir, store, s.Guard, cache.Options{})
	if s.Action == authz.Write {
		return s.private.Write(ctx, id, func(gitDir string, snap manifest.Snapshot) error {
			step = authorize
			if err := s.authorize(ctx, snap); err != nil {
				return err
			}
			step = receivePack
			return s.receive(ctx, gitDir, snap)
		})
	}
	return s.private.Read(ctx, id, target, func(ctx context.Context, gitDir string, snap manifest.Snapshot) error {
		step = authorize
		if err := s.authorize(ctx, snap); err != nil {
			return err
		}
		step = uploadPack
		err := s.read(ctx, func() error {
			git := s.Git.Command(ctx, gitDir, gitexec.Read, s.env(nil), uploadPack, gitDir)
			_, _, err := s.Stream().Run(git, nil)
			return err
		})
		if errors.Is(err, errBusy) {
			s.Log.WarnContext(ctx, "SSH fetch refused, no free read slot", "repo", id)
		}
		return err
	})
}

func (s *sshCommand) reserve(ctx context.Context, dirs chan struct{}) (func(), error) {
	if s.Action == authz.Write {
		release, ok := s.acquire(ctx, "SSH", s.repoID)
		if !ok {
			return nil, errBusy
		}
		return release, nil
	}
	select {
	case dirs <- struct{}{}:
		return func() { <-dirs }, nil
	case <-time.After(readWait):
		s.Log.WarnContext(ctx, "SSH fetch refused, no free private directory", "repo", s.repoID)
		return nil, errBusy
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *sshCommand) env(env []string) []string {
	if s.Protocol != "" {
		return append(env, "GIT_PROTOCOL="+s.Protocol)
	}
	return env
}

func (s *sshCommand) receive(ctx context.Context, gitDir string, snap manifest.Snapshot) error {
	stream := s.Stream()
	stream.Certificates = s.certificates(s.Principal, s.AccountID) && s.SignersReady(ctx)
	env, done := s.Hooks.Register(gitDir, func(quarantine string, updates []byte) hook.Response {
		atomic, cert := stream.PreReceive()
		resp, result := s.preReceive(ctx, push.Request{
			Principal: s.Principal, AccountID: s.AccountID,
			Org: s.Org, Repo: s.Repo, RepoID: s.repoID,
			Snapshot: snap, GitDir: gitDir, Quarantine: quarantine, Lines: updates, Atomic: atomic,
			Certificate: (*push.Certificate)(cert),
		})
		s.Pushes.Inc(result)
		s.committed = result
		return resp
	})
	git := s.Git.Command(ctx, gitDir, gitexec.Push, s.env(env), append(s.receiveConfig(), receivePack, gitDir)...)
	report, commands, err := stream.Run(git, atomicPush)
	called := done()
	s.commands = commands
	if err != nil {
		return err
	}
	if commands && !called {
		if moved, err := s.refsMoved(ctx, gitDir, snap); err != nil || moved {
			return errors.Join(errHookNotCalled, err)
		}
	}
	if n, err := s.Stdout.Write(report); err != nil {
		return err
	} else if n != len(report) {
		return io.ErrShortWrite
	}
	return nil
}

// The advertisement can be minutes old. Reject even disjoint changes here.
// Only races after this check qualify for the ordinary CAS retry.
func (s *sshCommand) preReceive(ctx context.Context, req push.Request) (hook.Response, string) {
	current, err := s.Guard.Read(ctx, s.repoID)
	if err != nil {
		s.logFailure(ctx, "check push snapshot", err)
		return hook.Response{Exit: 1, Message: pushFailed}, resultError
	}
	if current.Version != req.Snapshot.Version {
		return hook.Response{Exit: 1, Message: pushChanged}, resultConflict
	}
	return s.commit(ctx, s.private, req, func(message string, err error) {
		s.logFailure(ctx, message, err)
	})
}

// Errors may contain Git stderr, including client input, or backend details.
// Only the operation and fixed causes belong in the log.
func (s *sshCommand) logFailure(ctx context.Context, step string, err error) {
	cause := "internal error"
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		cause = exit.String()
	} else if errno, ok := errors.AsType[syscall.Errno](err); ok {
		cause = errno.Error()
	}
	for _, known := range []error{errHookNotCalled, cache.ErrCorrupt, wal.ErrStateRefused, objectstore.ErrNotFound, context.DeadlineExceeded, io.ErrClosedPipe, io.ErrUnexpectedEOF} {
		if errors.Is(err, known) {
			cause = known.Error()
			break
		}
	}
	s.Log.ErrorContext(ctx, "SSH command failed", "step", step, "repo", s.repoID, "cause", cause)
}

func (s *sshCommand) finish(ctx context.Context, tr tracing.Trace, start time.Time, err error) {
	result := resultOK
	switch {
	case s.committed != "":
		result = s.committed
	case errors.Is(err, errBusy):
		result = resultBusy
	case errors.Is(err, errSSHAccess), errors.Is(err, gitssh.ErrInputTooLarge), errors.Is(err, pushcert.ErrInvalid):
		result = resultRejected
	case s.Action == authz.Write:
		result = pushResult(ctx, ctx, "", s.commands, err)
	case err != nil:
		result = failedTransfer(ctx, ctx)
	}
	if s.Action == authz.Read {
		s.FetchSeconds.Observe(time.Since(start).Seconds(), "fetch", result)
	} else if result != resultProbe {
		s.PushSeconds.Observe(time.Since(start).Seconds(), result)
	}
	tr.End(result, err != nil || result != resultOK && result != resultCommitted && result != resultProbe)
}
