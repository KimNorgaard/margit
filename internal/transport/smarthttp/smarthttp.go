// Package smarthttp serves clone and fetch over the git Smart HTTP protocol.
// See docs/adr/0017-clone-and-fetch.md.
package smarthttp

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
)

// Authorize decides whether the request may read org/repo. It returns
// ErrUnauthenticated when the request carries no valid credentials.
type Authorize func(r *http.Request, org, repo string) error

// ErrUnauthenticated makes the handler answer 401.
var ErrUnauthenticated = errors.New("smarthttp: unauthenticated")

// DenyAll refuses every request.
func DenyAll(*http.Request, string, string) error {
	return ErrUnauthenticated
}

const (
	maxBody         = 10 << 20
	advertisement   = "application/x-git-upload-pack-advertisement"
	requestType     = "application/x-git-upload-pack-request"
	resultType      = "application/x-git-upload-pack-result"
	serviceHeader   = "001e# service=git-upload-pack\n0000"
	v2Advertisement = "000eversion 2\n"
)

type handler struct {
	store     objectstore.Getter
	cache     *cache.Cache
	authorize Authorize
	log       *slog.Logger
}

// New returns the Smart HTTP handler. It reads name claims through s and runs
// git in c.
func New(s objectstore.Getter, c *cache.Cache, authorize Authorize, log *slog.Logger) http.Handler {
	return &handler{store: s, cache: c, authorize: authorize, log: log}
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	org, repo, advertise, ok := route(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if err := h.authorize(r, org, repo); errors.Is(err, ErrUnauthenticated) {
		w.Header().Set("WWW-Authenticate", `Basic realm="margit"`)
		http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		return
	} else if err != nil {
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return
	}
	claim, err := names.Read(r.Context(), h.store, org, repo)
	if errors.Is(err, objectstore.ErrNotFound) {
		http.NotFound(w, r)
		return
	} else if err != nil {
		h.fail(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	if advertise {
		h.advertise(w, r, claim.GetRepoId())
	} else {
		h.uploadPack(w, r, claim.GetRepoId())
	}
}

// route returns the names in the path and whether the request asks for the
// advertisement. The names have passed names.CheckOrg and names.CheckRepo.
func route(r *http.Request) (org, repo string, advertise, ok bool) {
	parts := strings.Split(r.URL.Path, "/")
	switch {
	case r.Method == http.MethodGet && len(parts) == 5 && parts[3] == "info" && parts[4] == "refs" &&
		r.URL.Query().Get("service") == "git-upload-pack":
		advertise = true
	case r.Method == http.MethodPost && len(parts) == 4 && parts[3] == "git-upload-pack":
	default:
		return "", "", false, false
	}
	org, repo = parts[1], strings.TrimSuffix(parts[2], ".git")
	if names.CheckOrg(org) != nil || names.CheckRepo(repo) != nil {
		return "", "", false, false
	}
	return org, repo, advertise, true
}

// advertise buffers the advertisement and sends it only once upload-pack has
// succeeded. Under v0 a service header with nothing after it is a valid empty
// repository, and git fetch --prune would delete every remote-tracking ref.
func (h *handler) advertise(w http.ResponseWriter, r *http.Request, repoID string) {
	var out bytes.Buffer
	err := h.cache.Read(r.Context(), repoID, func(gitDir string, _ manifest.Snapshot) error {
		return h.git(r, gitDir, nil, &out, "--advertise-refs")
	})
	if err != nil {
		h.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", advertisement)
	if !bytes.HasPrefix(out.Bytes(), []byte(v2Advertisement)) {
		_, _ = io.WriteString(w, serviceHeader)
	}
	_, _ = w.Write(out.Bytes())
}

func (h *handler) uploadPack(w http.ResponseWriter, r *http.Request, repoID string) {
	body, status := readBody(w, r)
	if status != http.StatusOK {
		http.Error(w, http.StatusText(status), status)
		return
	}
	w.Header().Set("Content-Type", resultType)
	out := &flushWriter{w: w}
	err := h.cache.Read(r.Context(), repoID, func(gitDir string, _ manifest.Snapshot) error {
		return h.git(r, gitDir, bytes.NewReader(body), out, "")
	})
	if err == nil {
		return
	}
	if !out.started {
		h.fail(w, r, err)
		return
	}

	// The status is sent, so only a broken connection tells the client the
	// response is incomplete.
	h.log.ErrorContext(r.Context(), "upload-pack failed", "path", r.URL.Path, "error", err)
	panic(http.ErrAbortHandler)
}

// readBody reads the whole request body, decompressed, and returns the status
// to answer when it is refused.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, int) {
	if r.Header.Get("Content-Type") != requestType {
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
	h.log.ErrorContext(r.Context(), "smart http request failed", "path", r.URL.Path, "error", err)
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
