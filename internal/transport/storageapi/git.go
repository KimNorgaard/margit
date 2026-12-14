package storageapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/gitexec"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/refname"
)

// gitTimeout bounds a request's git work, the cache's reconcile included.
var gitTimeout = 30 * time.Second

// statusError is an answer a function running under the cache lock gives the
// handler, which writes it once the lock is released.
type statusError struct {
	status int
	msg    string
}

func (e *statusError) Error() string { return e.msg }

func notFound(msg string) error { return &statusError{http.StatusNotFound, msg} }

// Errors from a recheck. errRecheck wraps an authorizer error, so it answers
// 500 even when the git timeout has passed.
var (
	errRecheck       = errors.New("authorize the served snapshot")
	errTurnedPrivate = errors.New("anonymous, repository turned private")
)

// browse runs fn against the repository's cache under its shared lock. It
// answers any error fn returns and returns false, and returns true when fn
// succeeds.
func (h *handler) browse(w http.ResponseWriter, r *http.Request, c *call, fn func(ctx context.Context, g *git) error) bool {
	ctx, cancel := context.WithTimeout(r.Context(), gitTimeout)
	defer cancel()
	err := h.Cache.Read(ctx, c.repoID, c.snap, func(gitDir string, snap manifest.Snapshot) error {
		if err := h.recheck(ctx, c, snap); err != nil {
			return err
		}
		return fn(ctx, &git{run: h.Git, dir: gitDir, snap: snap})
	})
	var se *statusError
	switch {
	case err == nil:
		return true
	case errors.Is(err, errTurnedPrivate):
		h.unauthorized(w, r)
	case errors.As(err, &se):
		h.error(w, r, se.status, se.Error())
	case errors.Is(err, errRecheck):
		h.fail(w, r, err)
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		h.Log.WarnContext(r.Context(), "storage api: git timed out", "path", r.URL.Path, "error", err)
		h.error(w, r, http.StatusServiceUnavailable, "the repository took too long to read, try again")
	default:
		h.fail(w, r, err)
	}
	return false
}

// recheck authorizes the read again, as private, when the cache serves a
// snapshot that isn't public and check read the repository as public. The
// cache may serve a newer snapshot than the one check authorized, and a
// client must not get what was pushed after the repository turned private.
func (h *handler) recheck(ctx context.Context, c *call, snap manifest.Snapshot) error {
	if !manifest.Public(c.snap.Manifest.GetVisibility()) || manifest.Public(snap.Manifest.GetVisibility()) {
		return nil
	}
	allowed, err := h.Authz.Check(ctx, c.principal, authz.Read, authz.Resource{Org: c.org, Repo: c.repo})
	switch {
	case err != nil:
		return fmt.Errorf("%w: %w", errRecheck, err)
	case allowed:
		return nil
	case c.principal.Anonymous():
		return errTurnedPrivate
	default:
		return &statusError{http.StatusForbidden, "forbidden"}
	}
}

// git runs git against one repository in the cache, at the snapshot the cache
// holds it at.
type git struct {
	run  *gitexec.Runner
	dir  string
	snap manifest.Snapshot
}

// command returns git with args, which may only read the repository. Paths in
// args are never patterns.
func (g *git) command(ctx context.Context, args ...string) *exec.Cmd {
	return g.run.Command(ctx, g.dir, gitexec.Read, []string{"GIT_DIR=" + g.dir, "GIT_LITERAL_PATHSPECS=1"}, args...)
}

// output runs git with args and returns its stdout.
func (g *git) output(ctx context.Context, args ...string) ([]byte, error) {
	var out strings.Builder
	cmd := g.command(ctx, args...)
	cmd.Stdout = &out
	err := gitexec.Run(cmd)
	return []byte(out.String()), err
}

const badRevision = "a revision must be a full ref name or a 40-character object ID"

// validRevision checks the syntax of a revision parameter, so git's own
// revision syntax and options never reach git. Empty means the default
// branch.
func validRevision(rev string) bool {
	return rev == "" || isOID(rev) || refname.Check([]byte(rev)) == nil
}

func isOID(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, c := range []byte(s) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// commit resolves rev, which validRevision accepted, to a commit OID. A ref
// comes from the snapshot the cache holds, and a tag peels to its commit.
func (g *git) commit(ctx context.Context, rev string) (string, error) {
	oid := rev
	if !isOID(rev) {
		name := []byte(rev)
		if rev == "" {
			name = g.snap.Manifest.GetDefaultBranch()
		}
		ref := findRef(g.snap, name)
		if ref == nil {
			return "", notFound("ref not found")
		}
		oid = ref.GetOid()
	}
	out, err := g.output(ctx, "rev-parse", "--verify", "--quiet", "--end-of-options", oid+"^{commit}")
	if ee := (*exec.ExitError)(nil); errors.As(err, &ee) && ee.ExitCode() == 1 {
		return "", notFound("commit not found")
	} else if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
