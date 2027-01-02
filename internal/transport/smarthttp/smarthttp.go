// Package smarthttp serves clone, fetch and push over the git Smart HTTP
// protocol. See docs/adr/0017-clone-and-fetch.md, docs/adr/0019-push.md and
// docs/adr/0030-push-concurrency-limit.md.
package smarthttp

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/failpoint"
	"github.com/KimNorgaard/margit/internal/gitexec"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/tracing"
	"github.com/KimNorgaard/margit/internal/transport/hook"
	"github.com/KimNorgaard/margit/internal/transport/pushcert"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/usecases/push"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/writedeadline"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	maxBody    = 10 << 20
	maxPktLine = 65520

	// maxAdvertisement bounds a buffered advertisement. A manifest holds at
	// most 2 MiB of refs, and each ref and its peeled tag take about twice
	// their size in it.
	maxAdvertisement = 16 << 20

	v2Advertisement = "000eversion 2\n"

	// lsRefs follows the length of the first pkt-line in a protocol v2 request that
	// only lists refs.
	lsRefs      = "command=ls-refs"
	uploadPack  = "upload-pack"
	receivePack = "receive-pack"
)

// Variables, so tests can lower them.
var (
	// maxPush bounds a spooled push body.
	maxPush int64 = 2 << 30

	// pushWait bounds the wait for a repository's turn and a push slot.
	pushWait = 30 * time.Second

	// readIdle bounds the time a fetch or push body may make no progress.
	readIdle = 60 * time.Second

	// readWait bounds the wait for a read slot.
	readWait = 30 * time.Second
)

// errBusy means no read slot came free within readWait.
var errBusy = errors.New("smarthttp: no free read slot")

// Config holds what the handler needs.
type Config struct {
	// Guard reads the manifests.
	Guard *wal.Guard
	Names *names.Cache
	Cache *cache.Cache
	WAL   *wal.Writer
	Hooks *hook.Server
	// Git runs git with Hooks as its hooks directory.
	Git *gitexec.Runner

	// SpoolDir holds push bodies until receive-pack reads them.
	SpoolDir string
	Authn    authn.Authenticator
	Authz    authz.Authorizer
	Admit    admission.Admitter
	Refs     admission.RefChecker
	Log      *slog.Logger

	// Push certificates need all four settings. SignersReady checks the
	// registry before advertisement. OwnsSigner rechecks at commit.
	PushCertSeed    []byte
	PushCertFormats []string
	SignersReady    func(context.Context) bool
	OwnsSigner      func(context.Context, string, sshsig.Key) bool

	// MaxPushes is the number of pushes that may run at once.
	MaxPushes int

	// ReadSlots bounds the git processes that fetches run at once. main
	// shares it with the Storage API. See
	// docs/adr/0050-read-and-request-limits.md.
	ReadSlots chan struct{}

	// Committed, if set, is called after a push commits. It must not block,
	// because git is still waiting for the hook.
	Committed func(repoID, org, repo string)

	// Pushes, if set, counts pushes by result, with one label: committed,
	// conflict, denied, busy, unknown_outcome or error.
	Pushes *metrics.Counter

	// Retries, if set, counts pushes that lost the manifest CAS to a write
	// on other refs and were checked again on the newer manifest. Retries
	// hide contention from Pushes until they run out.
	Retries *metrics.Counter

	// PushSeconds records each push request that passed authorization, except git's
	// probes, with the label result: those of Pushes, rejected or canceled.
	PushSeconds *metrics.Histogram

	// FetchSeconds records each upload-pack request that passed authorization, with
	// the labels request (ls_refs or fetch) and result (ok, busy, rejected, canceled
	// or error).
	FetchSeconds *metrics.Histogram

	// PushTurns, PushSlots and ReadQueue record the waits for a repository's push
	// turn, a push slot and a read slot.
	PushTurns, PushSlots, ReadQueue *metrics.Queue

	// Tracing, if set, samples authorized Git requests and advertisements.
	Tracing *tracing.Recorder
}

// Results of PushSeconds and FetchSeconds. They are label values.
const (
	resultCommitted = "committed"
	resultConflict  = "conflict"
	resultDenied    = "denied"
	resultBusy      = "busy"
	resultUnknown   = "unknown_outcome"
	resultError     = "error"
	resultOK        = "ok"

	// resultRejected is a request that margit or git refused before the commit step.
	resultRejected = "rejected"

	// resultCanceled is a client that left or stalled.
	resultCanceled = "canceled"

	// resultProbe is a push request without commands, which isn't recorded.
	resultProbe = ""
)

// pushResults are the values of the Pushes label.
var pushResults = []string{resultCommitted, resultConflict, resultDenied, resultBusy, resultUnknown, resultError}

type handler struct {
	Config
	slots    chan struct{}
	refusals *authn.RefusalLog

	mu sync.Mutex
	// turns lets one push per repository wait for or hold a slot. It only
	// grows, as the cache's locks do.
	turns map[string]chan struct{}
}

// New returns the Smart HTTP handler. It panics if c.MaxPushes is below 1 or
// c.ReadSlots has no capacity, because no push or fetch could run.
func New(c Config) http.Handler {
	return newHandler(c)
}

func newHandler(c Config) *handler {
	if c.MaxPushes < 1 {
		panic("smarthttp: MaxPushes below 1")
	}
	if cap(c.ReadSlots) < 1 {
		panic("smarthttp: ReadSlots without capacity")
	}
	for _, r := range pushResults {
		c.Pushes.Add(0, r)
	}
	c.Retries.Add(0)
	return &handler{Config: c, refusals: authn.NewRefusalLog(c.Log, time.Now), slots: make(chan struct{}, c.MaxPushes), turns: map[string]chan struct{}{}}
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength != 0 {
		body := &eofBody{ReadCloser: r.Body}
		r.Body = body
		defer h.closeUnread(w, r, body)
	}
	org, repo, service, advertise, ok := route(r)
	if !ok {
		http.NotFound(w, r)
		return
	}

	// The log gets the pattern, as if a ServeMux had set it, and never the path,
	// which the client chooses.
	r.Pattern = "POST /{org}/{repo}/git-" + service
	if advertise {
		r.Pattern = "GET /{org}/{repo}/info/refs"
	}

	// The copy keeps the pattern, and closeUnread logs the one of the original.
	workload := metrics.WorkloadFetch
	if service == receivePack {
		workload = metrics.WorkloadPush
	}
	r = r.WithContext(metrics.WithWorkload(r.Context(), workload))
	p, accountID, err := h.Authn.Authenticate(r)
	if errors.Is(err, authn.ErrUnauthenticated) {
		h.refusals.Unauthenticated(r.Context(), r.Pattern, err)
		unauthorized(w)
		return
	} else if err != nil {
		h.fail(w, r, err)
		return
	}

	// A repository that can't be read is checked as private, so the answer
	// depends on what p may do with the name, not on whether it exists.
	repoID, snap, missing, lookupErr := h.lookup(r.Context(), org, repo)
	act := authz.Read
	if service == receivePack {
		act = authz.Write
	}
	res := authz.Resource{Org: org, Repo: repo, RepoID: repoID, Public: manifest.Public(snap.Manifest.GetVisibility())}
	if !h.authorize(w, r, p, accountID, act, res) {
		return
	}
	if missing {
		http.NotFound(w, r)
		return
	} else if lookupErr != nil {
		h.fail(w, r, lookupErr)
		return
	}

	w.Header().Set("Cache-Control", "no-cache")
	switch {
	case advertise:
		var signingAccount string
		if service == receivePack && h.certificates(p, accountID) && h.SignersReady(r.Context()) {
			signingAccount = accountID
		}
		h.advertise(w, r, h.recheck(r, p, accountID, act, res), service, repoID, snap, signingAccount)
	case service == uploadPack:
		h.uploadPack(w, r, h.recheck(r, p, accountID, act, res), repoID)
	default:
		h.receivePack(w, r, p, accountID, org, repo, repoID)
	}
}

// closeUnread fails the read of a body the handler didn't finish, so net/http
// closes the connection instead of draining the rest from a client that may
// never send it.
func (h *handler) closeUnread(w http.ResponseWriter, r *http.Request, body *eofBody) {
	if body.eof {
		return
	}
	if err := http.NewResponseController(w).SetReadDeadline(time.Now()); err != nil {
		h.Log.ErrorContext(r.Context(), "set read deadline", "route", cmp.Or(r.Pattern, "unmatched"), "error", err)
	}
}

// eofBody records whether the request body was read to its end.
type eofBody struct {
	io.ReadCloser
	eof bool
}

func (b *eofBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		b.eof = true
	}
	return n, err
}

// lookup resolves org/repo to its ID and manifest. missing is true only for a
// name without a claim. A claim without a manifest is an error, because the
// claim is written last. On an error, snap is zero, which reads as private, and
// repoID is set if the name resolved.
func (h *handler) lookup(ctx context.Context, org, repo string) (repoID string, snap manifest.Snapshot, missing bool, err error) {
	repoID, err = h.Names.Resolve(ctx, org, repo)
	if err != nil {
		return "", manifest.Snapshot{}, errors.Is(err, objectstore.ErrNotFound), err
	}
	snap, err = h.Guard.Read(ctx, repoID)
	if err != nil {
		return repoID, manifest.Snapshot{}, false, err
	}
	return repoID, snap, false, nil
}

// authorize checks p's access to res. It answers the request and returns
// false when the request may not go on.
func (h *handler) authorize(w http.ResponseWriter, r *http.Request, p authn.Principal, accountID string, act authz.Action, res authz.Resource) bool { //nolint:revive // argument-limit: the request plus the check
	allowed, err := h.Authz.Check(r.Context(), p, accountID, act, res)
	switch {
	case err != nil:
		h.fail(w, r, err)
	case allowed:
		return true
	case p.Anonymous():
		unauthorized(w)
	default:
		h.refusals.Denied(r.Context(), r.Pattern, res.RepoID, p)
		forbidden(w)
	}
	return false
}

// Errors from a recheck, all wrapping errRecheck.
var (
	errRecheck      = errors.New("authorize the served snapshot")
	errUnauthorized = fmt.Errorf("%w: anonymous, repository turned private", errRecheck)
	errForbidden    = fmt.Errorf("%w: forbidden, repository turned private", errRecheck)
)

// recheck returns a check of the snapshot that git will serve. A repository
// that turned private after authorize read it as public is authorized again,
// so a client can't be served private state on the authorization of the
// public state.
func (h *handler) recheck(r *http.Request, p authn.Principal, accountID string, act authz.Action, res authz.Resource) func(manifest.Snapshot) error {
	return func(snap manifest.Snapshot) error {
		if !res.Public || manifest.Public(snap.Manifest.GetVisibility()) {
			return nil
		}
		res.Public = false
		allowed, err := h.Authz.Check(r.Context(), p, accountID, act, res)
		switch {
		case err != nil:
			return fmt.Errorf("%w: %w", errRecheck, err)
		case allowed:
			return nil
		case p.Anonymous():
			return errUnauthorized
		default:
			h.refusals.Denied(r.Context(), r.Pattern, res.RepoID, p)
			return errForbidden
		}
	}
}

// refused answers a request whose recheck failed, as authorize would have,
// and reports whether it did.
func (h *handler) refused(w http.ResponseWriter, r *http.Request, err error) bool {
	if !errors.Is(err, errRecheck) {
		return false
	}
	w.Header().Del("Cache-Control")
	switch {
	case errors.Is(err, errUnauthorized):
		unauthorized(w)
	case errors.Is(err, errForbidden):
		forbidden(w)
	default:
		h.fail(w, r, err)
	}
	return true
}

func forbidden(w http.ResponseWriter) {
	http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Basic realm="margit"`)
	http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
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

func (h *handler) startTrace(r *http.Request, root string) (*http.Request, tracing.Trace) {
	tr := h.Tracing.Start(root)
	if tr != (tracing.Trace{}) {
		r = r.WithContext(tracing.WithTrace(r.Context(), tr))
	}
	return r, tr
}

func (h *handler) certificates(p authn.Principal, accountID string) bool {
	return len(h.PushCertSeed) == 48 && len(h.PushCertFormats) != 0 && h.SignersReady != nil && h.OwnsSigner != nil &&
		authn.IsHuman(p.Subject) && ulid.Valid(accountID)
}

// advertise buffers the advertisement and sends it only once git has
// succeeded. Under v0 a service header with nothing after it is a valid empty
// repository, and git fetch --prune would delete every remote-tracking ref.
// receive-pack speaks only v0 and v1.
func (h *handler) advertise(w http.ResponseWriter, r *http.Request, check func(manifest.Snapshot) error, service, repoID string, snap manifest.Snapshot, signingAccount string) { //nolint:revive // argument-limit: the request plus the check, the service and the repository's ID and snapshot
	root := "fetch.advertise"
	if service == receivePack {
		root = "push.advertise"
	}
	r, tr := h.startTrace(r, root)
	failed := true
	defer func() { tr.End("", failed) }()

	// The advertisement is buffered, so a slow client doesn't hold the lock.
	out := gitexec.NewBuffer(maxAdvertisement)
	err := h.Cache.Read(r.Context(), repoID, snap, func(_ context.Context, gitDir string, snap manifest.Snapshot) error {
		if err := check(snap); err != nil {
			return err
		}
		var nonce string
		if signingAccount != "" {
			nonce = pushcert.HTTPNonce(h.PushCertSeed, repoID, signingAccount, time.Now())
		}
		if nonce != "" {
			ad := pushcert.Advertise(out, nonce)
			if err := h.git(r, gitDir, nil, ad, service, true, nil); err != nil {
				return err
			}
			return ad.Close()
		}
		if service == receivePack {
			return h.git(r, gitDir, nil, out, service, true, nil)
		}
		return h.read(r.Context(), func() error { return h.git(r, gitDir, nil, out, service, true, nil) })
	})
	if h.refused(w, r, err) || h.busy(w, r, repoID, err) {
		return
	} else if err != nil {
		h.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/x-git-"+service+"-advertisement")
	var headerErr error
	if !bytes.HasPrefix(out.Bytes(), []byte(v2Advertisement)) {
		_, headerErr = io.WriteString(w, pktLine("# service=git-"+service+"\n")+"0000")
	}
	_, err = w.Write(out.Bytes())
	failed = headerErr != nil || err != nil
}

// queueWait ends the span on the same path that records the wait result.
func queueWait(ctx context.Context, q *metrics.Queue, name string) func(metrics.WaitResult) {
	tr := tracing.FromContext(ctx)
	if tr == (tracing.Trace{}) {
		return q.Wait()
	}
	span := tr.Step(name)
	waited := q.Wait()
	return func(result metrics.WaitResult) {
		waited(result)
		span.End()
	}
}

// read runs fn while it holds a read slot, and returns errBusy if none came
// free within readWait. The caller holds the repository's shared lock, so
// waiting for the lock and reconciling take no slot.
func (h *handler) read(ctx context.Context, fn func() error) error {
	waited := queueWait(ctx, h.ReadQueue, "queue.read_slot")
	select {
	case h.ReadSlots <- struct{}{}:
		waited(metrics.Acquired)
	default:
		timer := time.NewTimer(readWait)
		defer timer.Stop()
		select {
		case h.ReadSlots <- struct{}{}:
			waited(metrics.Acquired)
		case <-timer.C:
			waited(metrics.TimedOut)
			return errBusy
		case <-ctx.Done():
			waited(metrics.Canceled)
			return ctx.Err()
		}
	}
	defer func() { <-h.ReadSlots }()
	return fn()
}

// busy answers 429 when err is errBusy, as a refused push does.
func (h *handler) busy(w http.ResponseWriter, r *http.Request, repoID string, err error) bool {
	if !errors.Is(err, errBusy) {
		return false
	}
	h.Log.WarnContext(r.Context(), "fetch refused, no free read slot", "route", r.Pattern, "repo", repoID)
	w.Header().Set("Connection", "close")
	w.Header().Set("Retry-After", "10")
	http.Error(w, "too many reads on this server, try again later", http.StatusTooManyRequests)
	return true
}

func pktLine(s string) string {
	return fmt.Sprintf("%04x%s", len(s)+4, s)
}

func (h *handler) uploadPack(w http.ResponseWriter, r *http.Request, check func(manifest.Snapshot) error, repoID string) {
	request, result := "fetch", resultError
	r, tr := h.startTrace(r, request)
	defer func(start time.Time) {
		h.FetchSeconds.Observe(time.Since(start).Seconds(), request, result)
		tr.End(result, result != resultOK)
	}(time.Now())
	rc := http.NewResponseController(w)
	src := &idleReader{r: http.MaxBytesReader(w, r.Body, maxBody), rc: rc}
	body, status, err := readBody(r, src)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if status != http.StatusOK {
		result = src.result()
		http.Error(w, http.StatusText(status), status)
		return
	}
	if len(body) > 4 && bytes.HasPrefix(body[4:], []byte(lsRefs)) {
		request = "ls_refs"
		tr.Rename(request)
	}
	if err := rc.SetReadDeadline(time.Time{}); err != nil {
		h.fail(w, r, err)
		return
	}

	// The client decides when the body ends, so the snapshot lookup read may
	// be old by now. The recheck must see the visibility after the body.
	target, err := h.Guard.Read(r.Context(), repoID)
	if err != nil {
		if r.Context().Err() != nil {
			result = resultCanceled
		}
		h.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	out := &flushWriter{w: w, cancel: cancel}
	err = h.Cache.Read(r.Context(), repoID, target, func(rctx context.Context, gitDir string, snap manifest.Snapshot) error {
		if err := check(snap); err != nil {
			return err
		}

		// The response is written under the shared lock, so a client that
		// reads slowly while a writer waits for the lock loses it.
		defer writedeadline.TightenWhen(w, cache.Waiting(rctx))()
		return h.read(r.Context(), func() error {
			return h.git(r.WithContext(ctx), gitDir, bytes.NewReader(body), out, uploadPack, false, nil)
		})
	})
	switch {
	case err == nil:
		result = resultOK
	case errors.Is(err, errBusy):
		result = resultBusy
	case errors.Is(err, errUnauthorized), errors.Is(err, errForbidden):
		result = resultRejected
	default:
		result = failedTransfer(r.Context(), ctx)
	}
	if h.refused(w, r, err) || h.busy(w, r, repoID, err) {
		return
	}
	h.finish(w, r, out, repoID, err)
}

func (h *handler) receivePack(w http.ResponseWriter, r *http.Request, p authn.Principal, accountID, org, repo, repoID string) { //nolint:revive // argument-limit: the request plus the account and the repository's names and ID
	if r.Header.Get("Content-Type") != "application/x-git-receive-pack-request" || r.Header.Get("Content-Encoding") != "" {
		http.Error(w, http.StatusText(http.StatusUnsupportedMediaType), http.StatusUnsupportedMediaType)
		return
	}
	r, tr := h.startTrace(r, "push")
	result, delivered := resultError, false
	defer func(start time.Time) {
		if result != resultProbe {
			h.PushSeconds.Observe(time.Since(start).Seconds(), result)
		}
		// The push can commit before the response stream fails.
		tr.End(result, !delivered || result != resultCommitted && result != resultProbe)
	}(time.Now())
	delivered = h.runPush(w, r, p, accountID, org, repo, repoID, &result)
}

// runPush spools the body before it takes the exclusive lock, so a slow client doesn't
// block fetches of the repository. It reports whether the transfer succeeded.
// It sets result before answering because finish can panic to cut the connection.
func (h *handler) runPush(w http.ResponseWriter, r *http.Request, p authn.Principal, accountID, org, repo, repoID string, result *string) bool { //nolint:revive // argument-limit: those of receivePack plus the result
	release, ok := h.acquire(r.Context(), r.Pattern, repoID)
	if !ok {
		*result = resultBusy
		w.Header().Set("Connection", "close")
		w.Header().Set("Retry-After", "10")
		http.Error(w, "too many pushes on this server, try again later", http.StatusTooManyRequests)
		return false
	}
	defer release()

	spool, err := os.CreateTemp(h.SpoolDir, "push-")
	if err != nil {
		h.fail(w, r, err)
		return false
	}
	defer func() { _ = spool.Close(); _ = os.Remove(spool.Name()) }()
	rc := http.NewResponseController(w)
	src := &idleReader{r: http.MaxBytesReader(w, r.Body, maxPush), rc: rc}
	req := push.Request{Principal: p, AccountID: accountID, Org: org, Repo: repo, RepoID: repoID}
	commands, err := h.spool(spool, src, &req)
	if err != nil {
		// A spool write fails with a *fs.PathError, and a body read never
		// does. A writer without a read deadline is a server fault too.
		if _, ok := errors.AsType[*fs.PathError](err); ok || errors.Is(err, http.ErrNotSupported) {
			h.fail(w, r, err)
			return false
		}
		status := bodyStatus(err)
		// An invalid command prefix can stop the read before the body limit.
		if errors.Is(err, pushcert.ErrInvalid) && r.ContentLength > maxPush {
			status = http.StatusRequestEntityTooLarge
		}
		*result = src.result()
		w.Header().Set("Connection", "close")
		http.Error(w, http.StatusText(status), status)
		return false
	}

	// The deadline covers only the body. net/http clears it too when it starts
	// watching an HTTP/1.1 connection for a disconnect.
	if err := rc.SetReadDeadline(time.Time{}); err != nil {
		h.fail(w, r, err)
		return false
	}
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		h.fail(w, r, err)
		return false
	}
	w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	out := &flushWriter{w: w, cancel: cancel}
	var committed string
	err = h.Cache.Write(r.Context(), repoID, func(gitDir string, snap manifest.Snapshot) error {
		env, done := h.Hooks.Register(gitDir, func(quarantine string, updates []byte) hook.Response {
			req.Snapshot, req.GitDir, req.Quarantine, req.Lines = snap, gitDir, quarantine, updates
			resp, res := h.commit(r.Context(), h.Cache, req, func(message string, err error) {
				h.Log.ErrorContext(r.Context(), message, "repo", repoID, "error", err)
			})
			h.Pushes.Inc(res)

			// done waits for this function, so nothing reads committed before it.
			committed = res
			return resp
		})
		err := h.git(r.WithContext(ctx), gitDir, spool, out, receivePack, false, env)
		failpoint.Hit("push-received")

		// git treats a hook it can't run as missing and updates the refs
		// without it. receive-pack also skips the hook when it refuses every
		// command first, as on an unpack error, which the client sees.
		if called := done(); err == nil && commands && !called {
			if moved, rerr := h.refsMoved(r.Context(), gitDir, snap); rerr != nil || moved {
				err = errors.Join(errHookNotCalled, rerr)
			}
		}
		return err
	})
	*result = pushResult(r.Context(), ctx, committed, commands, err)
	return h.finish(w, r, out, repoID, err)
}

// spool inspects commands before the pack arrives. The nonce decision
// stays with this request through pack upload and any CAS retries.
func (h *handler) spool(dst io.Writer, src *idleReader, req *push.Request) (bool, error) {
	var check func(string) bool
	if h.certificates(req.Principal, req.AccountID) {
		check = func(nonce string) bool {
			return pushcert.CheckHTTP(h.PushCertSeed, req.RepoID, req.AccountID, nonce, time.Now())
		}
	}
	var commands bool
	err := pushcert.Copy(dst, src, check, func(prefix []byte, c *pushcert.Certificate) {
		req.Atomic = atomicPush(bytes.NewReader(prefix))
		req.Certificate = (*push.Certificate)(c)
		// Git probes with a bare flush before a large push.
		commands = !bytes.HasPrefix(prefix, []byte("0000"))
	})
	// Framing can fail while processing the last bytes of a limited read.
	if src.err != nil && errors.Is(err, pushcert.ErrInvalid) {
		return false, src.err
	}
	return commands, err
}

// pushResult returns the result of a push that git ran with err. committed is what
// commit returned. It is empty if git didn't call the hook.
func pushResult(request, git context.Context, committed string, commands bool, err error) string {
	switch {
	case committed != "":
		return committed
	case err == nil && commands:
		return resultRejected
	case err == nil:
		return resultProbe
	}
	return failedTransfer(request, git)
}

// A cache or slot wait can see the request end before cancellation reaches
// the git context. A failed response write cancels only the git context.
func failedTransfer(request, git context.Context) string {
	if request.Err() != nil || git.Err() != nil {
		return resultCanceled
	}
	return resultError
}

var errHookNotCalled = errors.New("receive-pack exited without calling the pre-receive hook")

// refsMoved reports whether gitDir's refs differ from snap's.
func (h *handler) refsMoved(ctx context.Context, gitDir string, snap manifest.Snapshot) (bool, error) {
	// The refs take about as much as the advertisement does.
	got := gitexec.NewBuffer(maxAdvertisement)
	cmd := h.Git.Command(ctx, gitDir, gitexec.Read, nil, "--git-dir="+gitDir, "for-each-ref", "--format=%(objectname) %(refname)")
	cmd.Stdout = got
	if err := gitexec.Run(cmd); err != nil {
		return false, err
	}
	var want bytes.Buffer
	for _, ref := range snap.Manifest.GetRefs() {
		fmt.Fprintf(&want, "%s %s\n", ref.GetOid(), ref.GetName())
	}
	return !bytes.Equal(got.Bytes(), want.Bytes()), nil
}

// atomicPush reports whether a receive-pack request body asks for the atomic
// capability. receive-pack reads capabilities after the NUL of every command
// line before the flush, and so does this. A body it can't read within
// maxBody counts as atomic, which only refuses more.
func atomicPush(r io.Reader) bool {
	br := bufio.NewReader(io.LimitReader(r, maxBody))
	buf := make([]byte, maxPktLine)
	for {
		var head [4]byte
		if _, err := io.ReadFull(br, head[:]); err != nil {
			return true
		}
		n, err := strconv.ParseUint(string(head[:]), 16, 16)
		switch {
		case err != nil || (n > 0 && n < 4) || n > maxPktLine:
			return true
		case n == 0:
			return false
		}
		line := buf[:n-4]
		if _, err := io.ReadFull(br, line); err != nil {
			return true
		}
		_, caps, ok := bytes.Cut(line, []byte{0})
		if !ok {
			continue
		}

		// git reads the capabilities as a C string, split on its isspace.
		caps, _, _ = bytes.Cut(caps, []byte{0})
		for _, c := range bytes.FieldsFunc(caps, func(r rune) bool { return strings.ContainsRune(" \t\n\r", r) }) {
			if string(c) == "atomic" || bytes.HasPrefix(c, []byte("atomic=")) {
				return true
			}
		}
	}
}

// acquire waits up to pushWait for repoID's turn and then for a slot. Holding
// the turn while waiting for the slot keeps pushes queued on one repository's
// lock from holding every slot. release returns both.
func (h *handler) acquire(ctx context.Context, route, repoID string) (release func(), ok bool) {
	h.mu.Lock()
	turn := h.turns[repoID]
	if turn == nil {
		turn = make(chan struct{}, 1)
		h.turns[repoID] = turn
	}
	h.mu.Unlock()

	refuse := func() (func(), bool) {
		h.Pushes.Inc(resultBusy)
		h.Log.WarnContext(ctx, "push refused, no free slot", "route", route, "repo", repoID)
		return nil, false
	}
	timer := time.NewTimer(pushWait)
	defer timer.Stop()
	waited := queueWait(ctx, h.PushTurns, "queue.push_turn")
	select {
	case turn <- struct{}{}:
		waited(metrics.Acquired)
	case <-timer.C:
		waited(metrics.TimedOut)
		return refuse()
	case <-ctx.Done():
		waited(metrics.Canceled)
		return refuse()
	}
	waited = queueWait(ctx, h.PushSlots, "queue.push_slot")
	select {
	case h.slots <- struct{}{}:
		waited(metrics.Acquired)
		return func() { <-h.slots; <-turn }, true
	case <-timer.C:
		waited(metrics.TimedOut)
	case <-ctx.Done():
		waited(metrics.Canceled)
	}
	<-turn
	return refuse()
}

// idleReader moves the connection's read deadline readIdle ahead before each
// read, so a body that stops arriving fails.
type idleReader struct {
	r  io.Reader
	rc *http.ResponseController

	// err is the last read error except io.EOF.
	err error
}

func (i *idleReader) Read(p []byte) (int, error) {
	if err := i.rc.SetReadDeadline(time.Now().Add(readIdle)); err != nil {
		return 0, err
	}
	n, err := i.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		i.err = err
	}
	return n, err
}

// result returns the result of a request whose body was refused. A client that left or
// stalled makes a read fail, and a body that is only malformed doesn't.
func (i *idleReader) result() string {
	if _, tooLarge := errors.AsType[*http.MaxBytesError](i.err); i.err == nil || tooLarge {
		return resultRejected
	}
	return resultCanceled
}

const (
	pushChanged = "margit: the repository changed, so fetch and push again"
	pushFailed  = "margit: the push failed"
)

// commit runs from the pre-receive hook. git shows the message as remote:
// lines. result is one of pushResults.
func (h *handler) commit(ctx context.Context, c *cache.Cache, req push.Request, logFailure func(string, error)) (resp hook.Response, result string) {
	req.Git, req.WAL, req.Admit, req.Refs = h.Git, h.WAL, h.Admit, h.Refs
	req.CertificateFormats, req.OwnsSigner = h.PushCertFormats, h.OwnsSigner
	repoID := req.RepoID
	req.Retried = func() { h.Retries.Inc() }
	req.AddPacks = func(ctx context.Context, m *margitv1.Manifest) error { return c.AddPacks(ctx, repoID, m) }
	err := push.Commit(ctx, req)
	switch {
	case err == nil:
		failpoint.Hit("push-committed")
		if h.Committed != nil {
			h.Committed(repoID, req.Org, req.Repo)
		}
		return hook.Response{}, resultCommitted
	case errors.Is(err, push.ErrCertificate):
		return hook.Response{Exit: 1, Message: "margit: " + push.ErrCertificate.Error()}, resultDenied
	case errors.Is(err, push.ErrRefused), errors.Is(err, admission.ErrDenied):
		return hook.Response{Exit: 1, Message: "margit: " + err.Error()}, resultDenied
	case errors.Is(err, wal.ErrManifestTooLarge):
		return hook.Response{Exit: 1, Message: "margit: the push would grow the repository's manifest past 2 MiB"}, resultDenied
	case errors.Is(err, wal.ErrStale), errors.Is(err, wal.ErrConflict):
		return hook.Response{Exit: 1, Message: pushChanged}, resultConflict
	case errors.Is(err, wal.ErrUnknownOutcome):
		logFailure("push outcome unknown", err)
		return hook.Response{Exit: 1, Message: "margit: the push may have succeeded, so fetch to check"}, resultUnknown
	default:
		logFailure("push failed", err)
		return hook.Response{Exit: 1, Message: pushFailed}, resultError
	}
}

// finish reports whether the transfer succeeded. An error before the response
// starts gets a 500. After that, only a broken connection tells the client
// the response is incomplete.
func (h *handler) finish(w http.ResponseWriter, r *http.Request, out *flushWriter, repoID string, err error) bool {
	if err == nil {
		return true
	}
	if !out.started {
		h.Log.ErrorContext(r.Context(), "smart http request failed", "route", r.Pattern, "repo", repoID, "error", err)
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return false
	}
	h.Log.ErrorContext(r.Context(), "git failed", "route", r.Pattern, "repo", repoID, "error", err)
	panic(http.ErrAbortHandler)
}

// readBody reads the whole request body, decompressed, and returns the status
// to answer when it is refused. err is set only for a server fault. src reads r.Body.
func readBody(r *http.Request, src *idleReader) (b []byte, status int, err error) {
	if r.Header.Get("Content-Type") != "application/x-git-upload-pack-request" {
		return nil, http.StatusUnsupportedMediaType, nil
	}

	// The deadline sits under the decompressor, so it measures network
	// progress.
	var body io.Reader = src
	switch r.Header.Get("Content-Encoding") {
	case "":
	case "gzip":
		zr, err := gzip.NewReader(body)
		if err != nil {
			return readFailed(err)
		}
		body = zr
	default:
		return nil, http.StatusUnsupportedMediaType, nil
	}
	b, err = io.ReadAll(io.LimitReader(body, maxBody+1))
	switch {
	case err != nil:
		return readFailed(err)
	case len(b) > maxBody:
		return nil, http.StatusRequestEntityTooLarge, nil
	}
	return b, http.StatusOK, nil
}

// readFailed maps a body read error to readBody's results. A writer without a
// read deadline is a server fault.
func readFailed(err error) ([]byte, int, error) {
	if errors.Is(err, http.ErrNotSupported) {
		return nil, 0, err
	}
	return nil, bodyStatus(err), nil
}

func bodyStatus(err error) int {
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return http.StatusRequestEntityTooLarge
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return http.StatusRequestTimeout
	}
	return http.StatusBadRequest
}

// fail logs err and answers 500. It escapes line breaks in the error's text,
// which can hold client input, so the record stays on one line whatever the
// log handler does.
func (h *handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	msg := strings.ReplaceAll(strings.ReplaceAll(err.Error(), "\r", `\r`), "\n", `\n`)
	h.Log.ErrorContext(r.Context(), "smart http request failed", "route", r.Pattern, "error", msg)
	http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
}

// flushWriter sends each write to the client at once, so git's progress
// messages arrive while the pack is built. A failed write cancels git, which
// would otherwise run on, holding the repository's lock, until its next write
// fails.
type flushWriter struct {
	w       http.ResponseWriter
	cancel  context.CancelFunc
	started bool
}

func (f *flushWriter) Write(p []byte) (int, error) {
	f.started = true
	n, err := f.w.Write(p)
	if err == nil {
		err = http.NewResponseController(f.w).Flush()
	}
	if err != nil {
		f.cancel()
	}
	return n, err
}
