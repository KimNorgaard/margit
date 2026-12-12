// Package smarthttp serves clone, fetch and push over the git Smart HTTP
// protocol. See docs/adr/0017-clone-and-fetch.md and docs/adr/0019-push.md.
package smarthttp

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/transport/hook"
	"github.com/KimNorgaard/margit/internal/usecases/push"
	"github.com/KimNorgaard/margit/internal/wal"
)

// Access is what a request does to a repository.
type Access int

// The accesses a request can ask for.
const (
	Read Access = iota
	Write
)

// Authorize decides whether the request may access org/repo. It returns
// ErrUnauthenticated when the request carries no valid credentials.
type Authorize func(r *http.Request, org, repo string, a Access) error

// ErrUnauthenticated makes the handler answer 401.
var ErrUnauthenticated = errors.New("smarthttp: unauthenticated")

// DenyAll refuses every request.
func DenyAll(*http.Request, string, string, Access) error {
	return ErrUnauthenticated
}

const (
	maxBody         = 10 << 20
	v2Advertisement = "000eversion 2\n"
	uploadPack      = "upload-pack"
	receivePack     = "receive-pack"
)

// maxPush bounds a spooled push body. A variable, so tests can lower it.
var maxPush int64 = 2 << 30

// Config holds what the handler needs.
type Config struct {
	// Store holds the name claims.
	Store objectstore.Getter
	Cache *cache.Cache
	WAL   *wal.Writer
	Hooks *hook.Server

	// SpoolDir holds push bodies until receive-pack reads them.
	SpoolDir  string
	Authorize Authorize
	Log       *slog.Logger
}

type handler struct {
	Config
}

// New returns the Smart HTTP handler.
func New(c Config) http.Handler {
	return &handler{c}
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	org, repo, service, advertise, ok := route(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	access := Read
	if service == receivePack {
		access = Write
	}
	if err := h.Authorize(r, org, repo, access); errors.Is(err, ErrUnauthenticated) {
		w.Header().Set("WWW-Authenticate", `Basic realm="margit"`)
		http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		return
	} else if err != nil {
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return
	}
	claim, err := names.Read(r.Context(), h.Store, org, repo)
	if errors.Is(err, objectstore.ErrNotFound) {
		http.NotFound(w, r)
		return
	} else if err != nil {
		h.fail(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	switch {
	case advertise:
		h.advertise(w, r, service, claim.GetRepoId())
	case service == uploadPack:
		h.uploadPack(w, r, claim.GetRepoId())
	default:
		h.receivePack(w, r, claim.GetRepoId())
	}
}

// route returns the names in the path, the service and whether the request
// asks for the advertisement. The names have passed names.CheckOrg and
// names.CheckRepo.
func route(r *http.Request) (org, repo, service string, advertise, ok bool) {
	parts := strings.Split(r.URL.Path, "/")
	var name string
	switch {
	case r.Method == http.MethodGet && len(parts) == 5 && parts[3] == "info" && parts[4] == "refs":
		name, advertise = r.URL.Query().Get("service"), true
	case r.Method == http.MethodPost && len(parts) == 4:
		name = parts[3]
	}
	switch name {
	case "git-" + uploadPack:
		service = uploadPack
	case "git-" + receivePack:
		service = receivePack
	default:
		return "", "", "", false, false
	}
	org, repo = parts[1], strings.TrimSuffix(parts[2], ".git")
	if names.CheckOrg(org) != nil || names.CheckRepo(repo) != nil {
		return "", "", "", false, false
	}
	return org, repo, service, advertise, true
}

// advertise buffers the advertisement and sends it only once git has
// succeeded. Under v0 a service header with nothing after it is a valid empty
// repository, and git fetch --prune would delete every remote-tracking ref.
// receive-pack speaks only v0 and v1.
func (h *handler) advertise(w http.ResponseWriter, r *http.Request, service, repoID string) {
	var out bytes.Buffer
	err := h.Cache.Read(r.Context(), repoID, func(gitDir string, _ manifest.Snapshot) error {
		return h.git(r, gitDir, nil, &out, service, true, nil)
	})
	if err != nil {
		h.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/x-git-"+service+"-advertisement")
	if !bytes.HasPrefix(out.Bytes(), []byte(v2Advertisement)) {
		_, _ = io.WriteString(w, pktLine("# service=git-"+service+"\n")+"0000")
	}
	_, _ = w.Write(out.Bytes())
}

func pktLine(s string) string {
	return fmt.Sprintf("%04x%s", len(s)+4, s)
}

func (h *handler) uploadPack(w http.ResponseWriter, r *http.Request, repoID string) {
	body, status := readBody(w, r)
	if status != http.StatusOK {
		http.Error(w, http.StatusText(status), status)
		return
	}
	w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
	out := &flushWriter{w: w}
	err := h.Cache.Read(r.Context(), repoID, func(gitDir string, _ manifest.Snapshot) error {
		return h.git(r, gitDir, bytes.NewReader(body), out, uploadPack, false, nil)
	})
	h.finish(w, r, out, err)
}

// receivePack spools the body before it takes the exclusive lock, so a slow
// client doesn't block fetches of the repository.
func (h *handler) receivePack(w http.ResponseWriter, r *http.Request, repoID string) {
	if r.Header.Get("Content-Type") != "application/x-git-receive-pack-request" || r.Header.Get("Content-Encoding") != "" {
		http.Error(w, http.StatusText(http.StatusUnsupportedMediaType), http.StatusUnsupportedMediaType)
		return
	}
	spool, err := os.CreateTemp(h.SpoolDir, "push-")
	if err != nil {
		h.fail(w, r, err)
		return
	}
	defer func() { _ = spool.Close(); _ = os.Remove(spool.Name()) }()
	if _, err := io.Copy(spool, http.MaxBytesReader(w, r.Body, maxPush)); err != nil {
		// A spool write fails with a *fs.PathError, and a body read never
		// does.
		if _, ok := errors.AsType[*fs.PathError](err); ok {
			h.fail(w, r, err)
			return
		}
		status := bodyStatus(err)
		http.Error(w, http.StatusText(status), status)
		return
	}
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		h.fail(w, r, err)
		return
	}

	w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
	out := &flushWriter{w: w}
	err = h.Cache.Write(r.Context(), repoID, func(gitDir string, snap manifest.Snapshot) error {
		env, done := h.Hooks.Register(gitDir, func(quarantine string, updates []byte) hook.Response {
			return h.commit(r, repoID, snap, gitDir, quarantine, updates)
		})
		defer done()
		return h.git(r, gitDir, spool, out, receivePack, false, env)
	})
	h.finish(w, r, out, err)
}

// commit runs from the pre-receive hook. git shows the message as remote:
// lines.
func (h *handler) commit(r *http.Request, repoID string, snap manifest.Snapshot, gitDir, quarantine string, updates []byte) hook.Response { //nolint:revive // argument-limit: the hook's arguments plus the push's
	err := push.Commit(r.Context(), h.WAL, repoID, snap, gitDir, quarantine, updates)
	switch {
	case err == nil:
		return hook.Response{}
	case errors.Is(err, push.ErrRefused):
		return hook.Response{Exit: 1, Message: "margit: " + err.Error()}
	case errors.Is(err, wal.ErrStale), errors.Is(err, wal.ErrConflict):
		return hook.Response{Exit: 1, Message: "margit: the repository changed, so fetch and push again"}
	case errors.Is(err, wal.ErrUnknownOutcome):
		h.Log.ErrorContext(r.Context(), "push outcome unknown", "repo", repoID, "error", err)
		return hook.Response{Exit: 1, Message: "margit: the push may have succeeded, so fetch to check"}
	default:
		h.Log.ErrorContext(r.Context(), "push failed", "repo", repoID, "error", err)
		return hook.Response{Exit: 1, Message: "margit: the push failed"}
	}
}

// finish answers 500 for an error before the response started. After that,
// only a broken connection tells the client the response is incomplete.
func (h *handler) finish(w http.ResponseWriter, r *http.Request, out *flushWriter, err error) {
	if err == nil {
		return
	}
	if !out.started {
		h.fail(w, r, err)
		return
	}
	h.Log.ErrorContext(r.Context(), "git failed", "path", r.URL.Path, "error", err)
	panic(http.ErrAbortHandler)
}

// readBody reads the whole request body, decompressed, and returns the status
// to answer when it is refused.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, int) {
	if r.Header.Get("Content-Type") != "application/x-git-upload-pack-request" {
		return nil, http.StatusUnsupportedMediaType
	}
	var body io.Reader = http.MaxBytesReader(w, r.Body, maxBody)
	switch r.Header.Get("Content-Encoding") {
	case "":
	case "gzip":
		zr, err := gzip.NewReader(body)
		if err != nil {
			return nil, bodyStatus(err)
		}
		body = zr
	default:
		return nil, http.StatusUnsupportedMediaType
	}
	b, err := io.ReadAll(io.LimitReader(body, maxBody+1))
	switch {
	case err != nil:
		return nil, bodyStatus(err)
	case len(b) > maxBody:
		return nil, http.StatusRequestEntityTooLarge
	}
	return b, http.StatusOK
}

func bodyStatus(err error) int {
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return http.StatusRequestEntityTooLarge
	}
	return http.StatusBadRequest
}

func (h *handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	h.Log.ErrorContext(r.Context(), "smart http request failed", "path", r.URL.Path, "error", err)
	http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
}

// flushWriter sends each write to the client at once, so git's progress
// messages arrive while the pack is built.
type flushWriter struct {
	w       http.ResponseWriter
	started bool
}

func (f *flushWriter) Write(p []byte) (int, error) {
	f.started = true
	n, err := f.w.Write(p)
	if err == nil {
		err = http.NewResponseController(f.w).Flush()
	}
	return n, err
}
