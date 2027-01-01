package pulls

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// PathPrefix starts the path of every route of the handler.
const PathPrefix = "/-/forge/v1/"

const (
	// requestTimeout bounds the storage and database work of one request. A
	// comparison alone can wait 30 seconds in storage for a read slot. Only the
	// transaction that recordTimeout bounds can run past it.
	requestTimeout = 90 * time.Second

	// maxRequests bounds the requests that run at once, because each one can
	// hold a comparison of 16 MiB.
	maxRequests = 16

	// maxBody fits the longest title and refs with every character escaped. It
	// is the only limit on the length of a comment.
	maxBody  = 16 << 10
	maxTitle = 256 // characters

	// maxRef is the longest ref name that a push can create (Spec 8).
	maxRef = 1000

	// The page sizes of a list, as in the Storage API.
	defaultLimit = 30
	maxLimit     = 100
)

var (
	bearerToken = regexp.MustCompile(`^(?i:bearer) ([A-Za-z0-9._~+/-]+=*)$`)
	ulid        = regexp.MustCompile(`^[0-7][0-9A-HJKMNP-TV-Z]{25}$`)
	commitID    = regexp.MustCompile(`^[0-9a-f]{40}$`)

	errTwoRepositories = errors.New("pulls: the repository's name led to two repositories")
)

type handler struct {
	db         *sql.DB
	storage    *client.Client
	credential string
	csrfKey    [32]byte
	log        *slog.Logger
	mux        *http.ServeMux
	slots      chan struct{}

	forgeCredential string // "" never starts a registration

	moved MovedFunc
}

// NewHandler returns the handler for the paths under PathPrefix. It calls
// storage only with the bearer token of each request and never reads a cookie.
// credential is the forge's secret for client.ActiveAccounts, which checks the
// caller's write access. csrfKey makes the intent values, so every pod needs the
// same one.
//
// forgeCredential is the forge's own, as for client.GetRegistration. With it, a new
// pull request and the versions of a registered one are registered in storage before
// they are published, wherever storage names a review marker. With "" none is.
//
// merges adds the merge route, which needs forgeCredential. Only MergeRecovery ends a
// merge whose receipt a request doesn't get, so the caller must run it too.
//
// automatic adds storage's record of branch moves to the GET of an open, registered pull
// request. It needs forgeCredential, whose client needs the permission for automatic
// versions (docs/adr/0132-matched-branch-movement.md).
func NewHandler(db *sql.DB, storage *client.Client, credential, forgeCredential string, csrfKey [32]byte, merges, automatic bool, log *slog.Logger) http.Handler { //nolint:revive // argument-limit: both credentials of the forge and its key.
	h := &handler{
		db: db, storage: storage, credential: credential, forgeCredential: forgeCredential, csrfKey: csrfKey, log: log,
		mux: http.NewServeMux(), slots: make(chan struct{}, maxRequests),
	}
	if automatic {
		h.moved = AskMoved(storage, forgeCredential)
	}
	h.mux.HandleFunc("GET "+PathPrefix+"repos/{org}/{repo}/write-intent", h.route(h.getIntent))
	h.mux.HandleFunc("GET "+PathPrefix+"repos/{org}/{repo}/write-intent/checked", h.route(h.getCheckedIntent))
	h.mux.HandleFunc("POST "+PathPrefix+"repos/{org}/{repo}/pulls", h.route(h.openPull))
	h.mux.HandleFunc("GET "+PathPrefix+"repos/{org}/{repo}/pulls", h.route(h.listPulls))
	h.mux.HandleFunc("GET "+PathPrefix+"repos/{org}/{repo}/pulls/{id}", h.route(h.getPull))
	h.mux.HandleFunc("POST "+PathPrefix+"repos/{org}/{repo}/pulls/{id}/close", h.route(h.closePull))
	h.mux.HandleFunc("POST "+PathPrefix+"repos/{org}/{repo}/pulls/{id}/versions", h.route(h.refreshPull))
	h.mux.HandleFunc("GET "+PathPrefix+"repos/{org}/{repo}/pulls/{id}/versions", h.route(h.listVersions))
	h.mux.HandleFunc("POST "+PathPrefix+"repos/{org}/{repo}/pulls/{id}/description", h.route(h.editDescription))
	h.mux.HandleFunc("GET "+PathPrefix+"repos/{org}/{repo}/pulls/{id}/versions/{version}/diff", h.route(h.getDiff))
	h.mux.HandleFunc("GET "+PathPrefix+"repos/{org}/{repo}/pulls/{id}/versions/{version}/diff/file", h.route(h.getFilePatch))
	h.mux.HandleFunc("POST "+PathPrefix+"repos/{org}/{repo}/pulls/{id}/comments", h.route(h.addComment))
	h.mux.HandleFunc("GET "+PathPrefix+"repos/{org}/{repo}/pulls/{id}/versions/{version}/comments", h.route(h.listComments))
	h.mux.HandleFunc("POST "+PathPrefix+"repos/{org}/{repo}/pulls/{id}/approvals", h.route(h.approvePull))
	if merges {
		h.mux.HandleFunc("POST "+PathPrefix+"repos/{org}/{repo}/pulls/{id}/merge", h.route(h.mergePull))
	}
	return h
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "sandbox")

	// ServeMux redirects a path that isn't clean, and answers what it doesn't
	// match with a text error.
	if _, pattern := h.mux.Handler(r); pattern == "" || path.Clean(r.URL.Path) != r.URL.Path {
		h.fail(w, r, &refusal{http.StatusNotFound, "not found"})
		return
	}
	h.mux.ServeHTTP(w, r)
}

// refusal is an error whose message the client may see. Every other error is a
// 503, and its text goes only to the log.
type refusal struct {
	status  int
	message string
}

func (r *refusal) Error() string { return r.message }

// HTTPStatus lets the web UI choose a page for a refusal, without its message.
func (r *refusal) HTTPStatus() int { return r.status }

// call is one request, with a client that acts as its caller.
type call struct {
	client    *client.Client
	org, repo string
	header    http.Header // of the response
	moved     MovedFunc
}

// route adapts fn, which returns the body of a response with status. A []byte
// is sent as plain text, and any other body as JSON.
func (h *handler) route(fn func(*http.Request, call) (status int, body any, err error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := bearer(r)
		if tok == "" {
			h.fail(w, r, &refusal{http.StatusUnauthorized, "a bearer token is required"})
			return
		}
		select {
		case h.slots <- struct{}{}:
			defer func() { <-h.slots }()
		default:
			h.fail(w, r, &refusal{http.StatusServiceUnavailable, "the server is busy, try again later"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()

		status, v, err := fn(r.WithContext(ctx), call{h.storage.WithToken(tok), r.PathValue("org"), r.PathValue("repo"), w.Header(), h.moved})
		switch {
		case r.Context().Err() != nil: // The client is gone.
		case err != nil:
			h.fail(w, r, err)
		default:
			h.write(w, r, status, v)
		}
	}
}

// bearer returns the request's token, or "" unless it has exactly one
// well-formed Bearer header.
func bearer(r *http.Request) string {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return ""
	}
	m := bearerToken.FindStringSubmatch(values[0])
	if m == nil {
		return ""
	}
	return m[1]
}

func (h *handler) openPull(r *http.Request, c call) (int, any, error) {
	// The body comes first, because the server's read timeout can pass while
	// storage answers.
	req, err := readOpen(r)
	if err != nil {
		return 0, nil, err
	}

	ctx := r.Context()
	req.Opener, req.RepositoryID, err = h.intentWriter(ctx, c, r.Header)
	if err != nil {
		return 0, nil, err
	}

	pr, err := c.open(ctx, h.db, req, h.dispatcher(c, req.RepositoryID))
	return http.StatusCreated, body(pr), err
}

// dispatcher returns the Dispatcher for a caller with an access token.
func (h *handler) dispatcher(c call, repositoryID string) Dispatcher {
	return Dispatcher{
		Storage: c.client, Credential: h.forgeCredential, Org: c.org, Repo: c.repo,
		CheckWrite: func(ctx context.Context) error { return h.checkWrite(ctx, c, repositoryID) },
	}
}

// open opens the pull request of req, or returns what an earlier request with its
// key opened. It does everything that doesn't depend on how the caller proved
// write access. req comes from newOpen, and the caller has set its opener and
// repository ID after the write check for this request. d acts for the same
// person, and its CheckWrite returns errors that the caller may see.
//
// With d.Sessions it never opens a pull request without registration, and returns
// ErrUnregistrable where storage can't register one.
func (c call) open(ctx context.Context, db *sql.DB, req OpenRequest, d Dispatcher) (PullRequest, error) {
	// Every lookup and write below can find that the key has started a registration.
	answer := func(pr PullRequest, err error) (PullRequest, error) {
		if !errors.Is(err, ErrUnpublished) {
			return c.created(ctx, req.RepositoryID, pr, err)
		}
		return c.register(ctx, req.RepositoryID, d, func(d Dispatcher) (PullRequest, error) { return d.Open(ctx, db, req) })
	}

	// The lookup comes before the comparison, so a retry works after a branch
	// was deleted.
	pr, err := Replay(ctx, db, req)
	if !errors.Is(err, ErrNotFound) {
		return answer(pr, err)
	}

	_, marker, cmpErr := c.compare(ctx, &req, d.Credential != "")
	if cmpErr == nil {
		cmpErr = d.checkMarker(marker)
	}
	ref, refused := errors.AsType[*refusal](cmpErr)
	refused = refused && ref.status == http.StatusUnprocessableEntity
	if cmpErr != nil && !refused {
		return PullRequest{}, cmpErr
	}

	// A comparison doesn't say which repository it read, and it can take long
	// enough for the caller to lose access.
	if err := d.CheckWrite(ctx); err != nil {
		return PullRequest{}, err
	}
	if refused {
		// Another attempt with the key can have committed since the first
		// lookup, before a branch was deleted.
		pr, err = Replay(ctx, db, req)
		if errors.Is(err, ErrNotFound) {
			return PullRequest{}, cmpErr
		}
		return answer(pr, err)
	}
	if marker == "" {
		return answer(Open(ctx, db, req))
	}
	if _, err := StartOpenRegistration(ctx, db, req, marker); err != nil && !errors.Is(err, ErrPublished) {
		return answer(PullRequest{}, err)
	}
	return answer(Replay(ctx, db, req))
}

// listPulls returns what the database records. It leaves outdated out, because
// that takes a comparison in storage for each pull request.
func (h *handler) listPulls(r *http.Request, c call) (int, any, error) {
	before, limit, err := readPage(r)
	if err != nil {
		return 0, nil, err
	}
	prs, more, err := c.list(r.Context(), h.db, before, limit)
	if err != nil {
		return 0, nil, err
	}
	list := listBody{PullRequests: make([]pullBody, len(prs))}
	for i, pr := range prs {
		list.PullRequests[i] = body(pr)

		// List doesn't read it, and an empty one would look like the real text.
		list.PullRequests[i].Description = nil
	}
	if more {
		c.linkNext(r, limit, prs[limit-1].ID)
	}
	return http.StatusOK, list, nil
}

func (h *handler) getPull(r *http.Request, c call) (int, any, error) {
	ctx := r.Context()
	pr, err := c.current(ctx, h.db, r.PathValue("id"))
	if err != nil {
		return 0, nil, err
	}
	var match func(context.Context, Movement) Movement
	var matchErr error

	// The mux also sends HEAD here.
	if r.Method == http.MethodGet {
		match = c.matching(h.db, pr, &matchErr)
	}
	m, compareErr, err := c.movement(ctx, pr.Version, reviewTimeout, accessReserve, match)
	if err != nil {
		return 0, nil, err
	}
	if err := c.checkRead(ctx, pr.RepositoryID); err != nil {
		return 0, nil, err
	}
	if compareErr != nil {
		h.log.WarnContext(ctx, "forge api: fast_forward unknown", "route", r.Pattern, "error", compareErr)
	}
	if matchErr != nil {
		h.log.WarnContext(ctx, "forge api: branch moves unknown", "route", r.Pattern, "error", matchErr)
	}
	b := body(pr)
	b.Version.movementBody = &movementBody{m.Outdated, m.SourceMoved, m.TargetMoved, m.FastForward, m.Reason}
	return http.StatusOK, b, nil
}

func (h *handler) closePull(r *http.Request, c call) (int, any, error) {
	// The body comes first, as in openPull.
	req, err := readClose(r)
	if err != nil {
		return 0, nil, err
	}
	ctx := r.Context()
	req.Closer, req.Version.RepositoryID, err = h.intentWriter(ctx, c, r.Header)
	if err != nil {
		return 0, nil, err
	}
	req.Version.PullRequestID = r.PathValue("id")
	pr, err := c.close(ctx, h.db, req)
	return http.StatusOK, body(pr), err
}

// close is Close with the checks that don't depend on how the caller proved
// write access. req comes from newClose, and the caller has set the rest of it
// as for comment.
func (c call) close(ctx context.Context, db *sql.DB, req CloseRequest) (PullRequest, error) {
	if !ulid.MatchString(req.Version.PullRequestID) {
		return PullRequest{}, databaseError(ErrNotFound)
	}
	pr, closeErr := Close(ctx, db, req)

	// The close stays after a refusal, as in created.
	if closeErr == nil || tellsState(closeErr) {
		if err := c.checkRead(ctx, req.Version.RepositoryID); err != nil {
			return PullRequest{}, err
		}
	}
	if closeErr != nil {
		return PullRequest{}, databaseError(closeErr)
	}
	return pr, nil
}

func (h *handler) editDescription(r *http.Request, c call) (int, any, error) {
	// The body comes first, as in openPull.
	req, err := readEdit(r)
	if err != nil {
		return 0, nil, err
	}
	ctx := r.Context()
	req.Editor, req.RepositoryID, err = h.intentWriter(ctx, c, r.Header)
	if err != nil {
		return 0, nil, err
	}
	req.PullRequestID = r.PathValue("id")
	pr, _, err := c.editDescription(ctx, h.db, req)
	return http.StatusOK, body(pr), err
}

// editDescription is EditDescription with the checks that don't depend on how
// the caller proved write access, as close is for Close. With an error,
// maybeStored reports whether this request can have stored the text.
func (c call) editDescription(ctx context.Context, db *sql.DB, req EditRequest) (pr PullRequest, maybeStored bool, err error) {
	if !ulid.MatchString(req.PullRequestID) {
		return PullRequest{}, false, databaseError(ErrNotFound)
	}
	pr, editErr := EditDescription(ctx, db, req)
	maybeStored = editErr == nil || errors.Is(editErr, errUnconfirmed)

	// Each of these tells the caller about the pull request or an earlier request.
	if editErr == nil || errors.Is(editErr, ErrConflict) || errors.Is(editErr, ErrNotFound) ||
		errors.Is(editErr, ErrNotOpener) || errors.Is(editErr, ErrDescriptionChanged) {
		if err := c.checkRead(ctx, req.RepositoryID); err != nil {
			return PullRequest{}, maybeStored, err
		}
	}
	if editErr != nil {
		return PullRequest{}, maybeStored, databaseError(editErr)
	}
	return pr, true, nil
}

func (h *handler) refreshPull(r *http.Request, c call) (int, any, error) {
	// The body comes first, as in openPull. It is the same as that of a close.
	in, err := readClose(r)
	if err != nil {
		return 0, nil, err
	}
	req := RefreshRequest{Version: in.Version, IdempotencyKey: in.IdempotencyKey}
	ctx := r.Context()
	req.Author, req.Version.RepositoryID, err = h.intentWriter(ctx, c, r.Header)
	if err != nil {
		return 0, nil, err
	}
	req.Version.PullRequestID = r.PathValue("id")
	pr, err := c.refresh(ctx, h.db, req, h.dispatcher(c, req.Version.RepositoryID))
	return http.StatusCreated, body(pr), err
}

// refresh is open for a new version, with the commits that the branches of the
// current one point at now. The version and the key of req come from newClose.
//
// With d.Sessions it also returns the refusals of Movement.checkRefresh.
func (c call) refresh(ctx context.Context, db *sql.DB, req RefreshRequest, d Dispatcher) (PullRequest, error) {
	if !ulid.MatchString(req.Version.PullRequestID) {
		return PullRequest{}, databaseError(ErrNotFound)
	}

	answer := func(pr PullRequest, err error) (PullRequest, error) {
		if !errors.Is(err, ErrUnpublished) {
			return c.refreshed(ctx, req.Version.RepositoryID, pr, err)
		}
		return c.register(ctx, req.Version.RepositoryID, d, func(d Dispatcher) (PullRequest, error) { return d.Refresh(ctx, db, req) })
	}

	// The lookup comes before the comparison, as in open.
	pr, done, err := StartRefresh(ctx, db, req)
	if err != nil || done {
		return answer(pr, err)
	}

	// A pull request opened without registration never gets one.
	registers := false
	if d.Credential != "" {
		if registers, err = openedRegistered(ctx, db, pr.RepositoryID, pr.ID); err != nil {
			return PullRequest{}, databaseError(err)
		}
	}
	branches := OpenRequest{SourceRef: pr.Version.SourceRef, TargetRef: pr.Version.TargetRef}
	cmp, marker, cmpErr := c.compare(ctx, &branches, registers)
	if cmpErr == nil {
		cmpErr = d.checkMarker(marker)
	}
	if cmpErr == nil {
		cmpErr = d.checkMoved(pr.Version, branches)
	}
	if c.moved != nil && movable(cmpErr, cmp) {
		// The marker stays, because a later comparison is used only with the same one.
		cmp, cmpErr = c.matchRefresh(ctx, db, pr, cmp, cmpErr)
		branches.SourceOID, branches.TargetOID, branches.MergeBaseOID = cmp.HeadOid, cmp.BaseOid, cmp.MergeBase
	}
	ref, refused := errors.AsType[*refusal](cmpErr)
	refused = refused && ref.status == http.StatusUnprocessableEntity
	if cmpErr != nil && !refused {
		return PullRequest{}, cmpErr
	}

	// The caller can have lost access during the comparison, as in open.
	if err := d.CheckWrite(ctx); err != nil {
		return PullRequest{}, err
	}
	if refused {
		// Another request can have refreshed or closed the pull request since the
		// first lookup, before a branch was deleted.
		pr, done, err = StartRefresh(ctx, db, req)
		if err != nil || done {
			return answer(pr, err)
		}

		// The refusal tells the caller about the branches of the pull request.
		if err := c.checkRead(ctx, req.Version.RepositoryID); err != nil {
			return PullRequest{}, err
		}
		return PullRequest{}, cmpErr
	}
	req.SourceOID, req.TargetOID, req.MergeBaseOID = branches.SourceOID, branches.TargetOID, branches.MergeBaseOID
	if marker == "" {
		return answer(Refresh(ctx, db, req))
	}
	if _, err := StartRefreshRegistration(ctx, db, req, marker); err != nil && !errors.Is(err, ErrPublished) {
		return answer(PullRequest{}, err)
	}
	pr, _, err = StartRefresh(ctx, db, req)
	return answer(pr, err)
}

// tellsState reports whether err tells the caller about the pull request, as a
// success does. The answer then needs the same last check of read access.
func tellsState(err error) bool {
	for _, state := range []error{ErrClosed, ErrMerging, ErrMerged, ErrStale, ErrSuperseded} {
		if errors.Is(err, state) {
			return true
		}
	}
	return false
}

// refreshed is created for a refresh.
func (c call) refreshed(ctx context.Context, repositoryID string, pr PullRequest, err error) (PullRequest, error) {
	if tellsState(err) {
		if err := c.checkRead(ctx, repositoryID); err != nil {
			return PullRequest{}, err
		}
	}
	return c.created(ctx, repositoryID, pr, err)
}

func (h *handler) listVersions(r *http.Request, c call) (int, any, error) {
	before, limit, err := readPage(r)
	if err != nil {
		return 0, nil, err
	}
	ctx := r.Context()
	_, repo, err := c.access(ctx)
	if err != nil {
		return 0, nil, err
	}
	id := r.PathValue("id")
	if !ulid.MatchString(id) {
		return 0, nil, databaseError(ErrNotFound)
	}
	versions, current, more, err := ListVersions(ctx, h.db, repo.Id, id, before, limit)
	if err != nil {
		return 0, nil, databaseError(err)
	}
	if err := c.checkRead(ctx, repo.Id); err != nil {
		return 0, nil, err
	}
	list := versionListBody{CurrentVersionID: current, Versions: make([]versionBody, len(versions))}
	for i, v := range versions {
		list.Versions[i] = newVersionBody(v)
	}
	if more {
		c.linkNext(r, limit, versions[limit-1].ID)
	}
	return http.StatusOK, list, nil
}

// getDiff compares the recorded commits of a version, as JSON or, for Accept:
// text/plain, as a patch.
func (h *handler) getDiff(r *http.Request, c call) (int, any, error) {
	ctx := r.Context()
	pr, err := c.version(ctx, h.db, r.PathValue("id"), r.PathValue("version"))
	if err != nil {
		return 0, nil, err
	}
	if acceptsText(r) {
		patch, err := c.patch(ctx, pr.Version)
		return c.answerDiff(ctx, pr, patch, err)
	}
	cmp, err := c.changes(ctx, pr.Version, c.client.Compare)
	return c.answerDiff(ctx, pr, cmp, err)
}

func (h *handler) addComment(r *http.Request, c call) (int, any, error) {
	// The body comes first, as in openPull.
	req, err := readComment(r)
	if err != nil {
		return 0, nil, err
	}
	ctx := r.Context()
	req.Author, req.Version.RepositoryID, err = h.intentWriter(ctx, c, r.Header)
	if err != nil {
		return 0, nil, err
	}
	req.Version.PullRequestID = r.PathValue("id")
	var comment Comment
	if req.Position != (Position{}) {
		comment, err = h.lineComment(ctx, c, req)
	} else {
		comment, err = c.comment(ctx, h.db, req)
	}
	return http.StatusCreated, newCommentBody(comment), err
}

// A retry needs no diff, even if the commits are gone. Only the API accepts a
// position, so this second write check always uses the caller's access token.
func (h *handler) lineComment(ctx context.Context, c call, req CommentRequest) (Comment, error) {
	v := req.Version
	if !ulid.MatchString(v.PullRequestID) {
		return Comment{}, databaseError(ErrNotFound)
	}
	comment, err := replayComment(ctx, h.db, req)
	if !errors.Is(err, ErrNotFound) {
		return comment, c.recheck(ctx, v.RepositoryID, databaseError(err))
	}
	pr, err := GetVersion(ctx, h.db, v.RepositoryID, v.PullRequestID, v.VersionID)
	if err != nil {
		return Comment{}, databaseError(err)
	}
	diffErr := c.checkPosition(ctx, pr.Version, req.Position)
	if ref, ok := errors.AsType[*refusal](diffErr); diffErr != nil && (!ok || ref.status != http.StatusUnprocessableEntity) {
		return Comment{}, diffErr
	}
	if err := h.checkWrite(ctx, c, v.RepositoryID); err != nil {
		return Comment{}, err
	}
	if diffErr == nil {
		return c.comment(ctx, h.db, req)
	}

	// Another attempt could have committed while storage answered. Even a
	// refusal can disclose which lines or files the version changed.
	comment, err = replayComment(ctx, h.db, req)
	if errors.Is(err, ErrNotFound) {
		return Comment{}, c.recheck(ctx, v.RepositoryID, diffErr)
	}
	return comment, c.recheck(ctx, v.RepositoryID, databaseError(err))
}

// comment is AddComment with the checks that don't depend on how the caller
// proved write access. req comes from newComment. The caller has set its
// pull request ID from the path, and its author and repository ID after the
// write check for this request. As in created, a refusal can follow the commit.
func (c call) comment(ctx context.Context, db *sql.DB, req CommentRequest) (Comment, error) {
	if !ulid.MatchString(req.Version.PullRequestID) {
		return Comment{}, databaseError(ErrNotFound)
	}
	comment, err := AddComment(ctx, db, req)
	if req.ParentID != "" && errors.Is(err, ErrNotFound) {
		return Comment{}, &refusal{http.StatusNotFound, "pull request, version or parent comment not found"}
	}
	if err != nil {
		return Comment{}, databaseError(err)
	}
	if err := c.checkRead(ctx, req.Version.RepositoryID); err != nil {
		return Comment{}, err
	}
	return comment, nil
}

func (h *handler) listComments(r *http.Request, c call) (int, any, error) {
	after, limit, err := readPage(r)
	if err != nil {
		return 0, nil, err
	}
	ctx := r.Context()
	_, repo, err := c.access(ctx)
	if err != nil {
		return 0, nil, err
	}
	v := VersionRef{RepositoryID: repo.Id, PullRequestID: r.PathValue("id"), VersionID: r.PathValue("version")}
	if !ulid.MatchString(v.PullRequestID) || !ulid.MatchString(v.VersionID) {
		return 0, nil, databaseError(ErrNotFound)
	}
	comments, more, err := ListComments(ctx, h.db, v, after, limit)
	if err != nil {
		return 0, nil, databaseError(err)
	}
	if err := c.checkRead(ctx, repo.Id); err != nil {
		return 0, nil, err
	}
	list := commentListBody{Comments: make([]commentBody, len(comments))}
	for i, comment := range comments {
		list.Comments[i] = newCommentBody(comment)
	}
	if more {
		c.linkNext(r, limit, comments[limit-1].ID)
	}
	return http.StatusOK, list, nil
}

// diffError maps an error from comparing the recorded commits of a version. It
// returns nil for nil.
func diffError(err error) error {
	switch {
	case err == nil:
		return nil
	case status(err) == http.StatusNotFound:
		return &refusal{http.StatusUnprocessableEntity, "storage doesn't have the commits of this version"}
	case status(err) == http.StatusUnprocessableEntity, errors.Is(err, client.ErrTooLarge):
		return &refusal{http.StatusUnprocessableEntity, "the commits of this version can't be compared, or the result is too large"}
	}
	return storageError("comparison", err)
}

// acceptsText reports whether the request has one Accept header and it names
// only text/plain, without parameters.
func acceptsText(r *http.Request) bool {
	values := r.Header.Values("Accept")
	return len(values) == 1 && strings.EqualFold(strings.Trim(values[0], " \t"), "text/plain")
}

// access returns who the caller is and the repository, which storage lets them
// read. Asking for the caller refuses an anonymous one on a public repository.
func (c call) access(ctx context.Context) (*storageapiv1.Caller, *storageapiv1.Repository, error) {
	caller, err := c.client.VerifiedCaller(ctx)
	if err != nil {
		return nil, nil, storageError("caller", err)
	}
	repo, err := c.repository(ctx)
	if err != nil {
		return nil, nil, err
	}
	return caller, repo, nil
}

func (c call) repository(ctx context.Context) (*storageapiv1.Repository, error) {
	repo, err := c.client.GetRepo(ctx, c.org, c.repo)
	if errors.Is(err, client.ErrName) || status(err) == http.StatusNotFound {
		return nil, &refusal{http.StatusNotFound, "repository not found"}
	}
	if err != nil {
		return nil, storageError("repository", err)
	}
	if !ulid.MatchString(repo.Id) {
		return nil, errors.New("pulls: storage sent a missing or malformed repository ID")
	}
	return repo, nil
}

// checkRead asks storage again whether the caller may read the repository, and
// that its name still leads to repositoryID. Access can end while the database
// or a comparison answers, for example when the repository turns private.
func (c call) checkRead(ctx context.Context, repositoryID string) error {
	repo, err := c.repository(ctx)
	if err != nil {
		return err
	}
	if repo.Id != repositoryID {
		return errTwoRepositories
	}
	return nil
}

// created returns pr, unless the database failed with err or the caller can't read
// the repository anymore. The record stays after a refusal, so a retry returns it
// once the caller has access again.
func (c call) created(ctx context.Context, repositoryID string, pr PullRequest, err error) (PullRequest, error) {
	if err != nil {
		return PullRequest{}, databaseError(err)
	}
	if err := c.checkRead(ctx, repositoryID); err != nil {
		return PullRequest{}, err
	}
	return pr, nil
}

// writer returns the caller and the ID of the repository. It refuses anyone but
// a person with an account and write access.
func (h *handler) writer(ctx context.Context, c call) (Actor, string, error) {
	return c.writer(ctx, func(_, repositoryID string) error { return h.checkWrite(ctx, c, repositoryID) })
}

// writer returns the caller and the ID of the repository if the caller is a
// person with an account and checkWrite returns nil for the two IDs.
func (c call) writer(ctx context.Context, checkWrite func(accountID, repositoryID string) error) (Actor, string, error) {
	caller, repo, err := c.access(ctx)
	if err != nil {
		return Actor{}, "", err
	}
	if caller.Kind != "human" || caller.AccountId == nil {
		return Actor{}, "", &refusal{http.StatusForbidden, "only a person with an account can do this"}
	}
	if err := checkWrite(*caller.AccountId, repo.Id); err != nil {
		return Actor{}, "", err
	}
	return Actor{AccountID: *caller.AccountId, Subject: caller.Subject}, repo.Id, nil
}

// checkWrite asks storage whether the caller may write to the repository, and
// that its name still leads to repositoryID.
func (h *handler) checkWrite(ctx context.Context, c call, repositoryID string) error {
	active, err := c.client.ActiveAccounts(ctx, c.org, c.repo, h.credential, []string{})
	if err != nil {
		return storageError("write access", err)
	}
	if active.RepositoryId != repositoryID {
		return errTwoRepositories
	}
	return nil
}

// compare sets the OIDs of req from one comparison of its branches, and returns that.
// Branches that can't be compared are a 422 refusal.
//
// With register it also returns the review marker of the same manifest, or "" if
// storage says that it can't register in the repository. An answer that doesn't say
// so, as from a storage pod that predates the marker, is an error, because a pull
// request opened without registration can never get one.
func (c call) compare(ctx context.Context, req *OpenRequest, register bool) (cmp *storageapiv1.Comparison, marker string, err error) {
	compare := c.client.Compare
	if register {
		compare = c.client.CompareForRegistration
	}
	cmp, err = compare(ctx, c.org, c.repo, req.TargetRef, req.SourceRef)
	switch {
	case status(err) == http.StatusNotFound:
		return nil, "", &refusal{http.StatusUnprocessableEntity, "a branch doesn't exist, or the branches have no common history"}
	case status(err) == http.StatusUnprocessableEntity, errors.Is(err, client.ErrTooLarge):
		return nil, "", &refusal{http.StatusUnprocessableEntity, "these branches can't be compared"}
	case err != nil:
		return nil, "", storageError("comparison", err)
	}
	req.SourceOID, req.TargetOID, req.MergeBaseOID = cmp.HeadOid, cmp.BaseOid, cmp.MergeBase
	if cmp.Review != nil && cmp.Review.Marker != nil {
		marker = *cmp.Review.Marker
	}
	return cmp, marker, nil
}

// outdated is the field Outdated of Movement. It compares the branches only if the
// first page of them doesn't have the answer.
func (c call) outdated(ctx context.Context, v Version) (bool, error) {
	source, target, err := c.tips(ctx, v)
	if err != nil {
		return false, err
	}
	m := newMovement(v, source, target)
	if !m.Outdated && (!source.known || !target.known) {
		m, err = c.compareMovement(ctx, v)
	}
	return m.Outdated, err
}

// validOID reports whether oid is a full object ID. The one with only zeros names no
// object.
func validOID(oid string) bool {
	return commitID.MatchString(oid) && strings.Trim(oid, "0") != ""
}

// tips returns where the first page of branches has those of v, which takes no git.
// Storage lets a branch point only at a commit, so its OID needs no peeling.
//
// A branch that isn't known can be on a later page, which could be of another
// manifest. A comparison has both tips from one.
func (c call) tips(ctx context.Context, v Version) (source, target tip, err error) {
	const prefix = "refs/heads/"
	page, err := c.client.ListRefs(ctx, c.org, c.repo, client.RefQuery{Prefix: prefix})
	if status(err) == http.StatusNotFound {
		return tip{}, tip{}, &refusal{http.StatusNotFound, "repository not found"}
	}
	if err != nil {
		return tip{}, tip{}, storageError("branches", err)
	}

	// A malformed page could hide a branch, which would then look deleted.
	malformed := errors.New("pulls: storage sent a malformed list of branches")
	if page.Refs == nil || len(page.Refs) > maxLimit {
		return tip{}, tip{}, malformed
	}
	last := prefix
	for _, ref := range page.Refs {
		name := string(ref.NameRaw)
		if !strings.HasPrefix(name, prefix) || name <= last || !validOID(ref.Oid) {
			return tip{}, tip{}, malformed
		}
		switch name {
		case v.SourceRef:
			source.oid = ref.Oid
		case v.TargetRef:
			target.oid = ref.Oid
		}
		last = name
	}

	// A missing branch is gone unless its name comes after last, because later pages
	// have only such names.
	source.known = source.oid != "" || page.Next == "" || v.SourceRef < last
	target.known = target.oid != "" || page.Next == "" || v.TargetRef < last
	return source, target, nil
}

// readPost reads the JSON body of a POST into the struct that in points to, and
// returns the idempotency key, which it doesn't check.
func readPost(r *http.Request, in any) (key string, err error) {
	keys := r.Header.Values("Idempotency-Key")
	if len(keys) != 1 {
		return "", &refusal{http.StatusBadRequest, "exactly one Idempotency-Key header is required"}
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return "", &refusal{http.StatusUnsupportedMediaType, "Content-Type must be application/json"}
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		return "", &refusal{http.StatusBadRequest, "can't read body"}
	}
	if len(b) > maxBody {
		return "", &refusal{http.StatusRequestEntityTooLarge, "body too large"}
	}

	// Unmarshal takes null for an object and leaves in unchanged.
	if jsontext.Value(bytes.TrimLeft(b, " \t\r\n")).Kind() != '{' {
		return "", &refusal{http.StatusBadRequest, "invalid JSON: the body must be an object"}
	}
	if err := json.Unmarshal(b, in, json.RejectUnknownMembers(true)); err != nil {
		return "", &refusal{http.StatusBadRequest, "invalid JSON: " + strings.ToValidUTF8(err.Error(), "\uFFFD")}
	}
	return keys[0], nil
}

// invalid is the refusal for err, which wraps ErrInvalid.
func invalid(err error) error {
	return &refusal{http.StatusUnprocessableEntity, strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": ")}
}

// readOpen reads and checks what the client sends to open a pull request.
func readOpen(r *http.Request) (OpenRequest, error) {
	// ponytail: refs are JSON strings, so a branch whose name isn't UTF-8 can't
	// be used. Add raw fields, as in the Storage API, if somebody needs one.
	var in struct {
		Title       string `json:"title"`
		Description string `json:"description"`
		SourceRef   string `json:"source_ref"`
		TargetRef   string `json:"target_ref"`
	}
	key, err := readPost(r, &in)
	if err != nil {
		return OpenRequest{}, err
	}
	return newOpen(OpenRequest{IdempotencyKey: key, Title: in.Title, Description: in.Description, SourceRef: in.SourceRef, TargetRef: in.TargetRef})
}

// newOpen checks what the client sends to open a pull request, whatever encoding
// it came in, and returns it. The caller has checked the size of the request.
func newOpen(req OpenRequest) (OpenRequest, error) {
	if err := req.check(); err != nil {
		return OpenRequest{}, invalid(err)
	}
	if utf8.RuneCountInString(req.Title) > maxTitle {
		return OpenRequest{}, &refusal{http.StatusUnprocessableEntity, fmt.Sprintf("the title is longer than %d characters", maxTitle)}
	}
	if max(len(req.SourceRef), len(req.TargetRef)) > maxRef {
		return OpenRequest{}, &refusal{http.StatusUnprocessableEntity, fmt.Sprintf("a branch name is longer than %d bytes", maxRef)}
	}
	return req, nil
}

// readComment reads and checks what the client sends to comment on a version.
// The pull request ID is in the path, and the caller checks it.
func readComment(r *http.Request) (CommentRequest, error) {
	var in struct {
		VersionID string         `json:"version_id"`
		ParentID  *string        `json:"parent_id"`
		Position  jsontext.Value `json:"position"`
		Body      string         `json:"body"`
	}
	key, err := readPost(r, &in)
	if err != nil {
		return CommentRequest{}, err
	}
	p, err := readPosition(in.Position)
	if err != nil {
		return CommentRequest{}, err
	}
	return newComment(key, in.VersionID, in.ParentID, in.Body, p)
}

// A malformed or null position must never become a comment on the whole version.
func readPosition(raw jsontext.Value) (Position, error) {
	if len(raw) == 0 {
		return Position{}, nil
	}
	var in struct {
		PathRaw string         `json:"path_raw"`
		Side    string         `json:"side"`
		Line    jsontext.Value `json:"line"`
	}
	if raw.Kind() != jsontext.KindBeginObject || json.Unmarshal(raw, &in, json.RejectUnknownMembers(true)) != nil {
		return Position{}, &refusal{http.StatusBadRequest, "invalid position object"}
	}
	if len(in.Line) == 0 || in.Line.Kind() == jsontext.KindNull {
		return Position{}, &refusal{http.StatusUnprocessableEntity, "position.line is required"}
	}
	if in.Line.Kind() != jsontext.KindNumber || bytes.ContainsAny(in.Line, ".eE") {
		return Position{}, &refusal{http.StatusBadRequest, "position.line must be an integer"}
	}
	line, err := strconv.ParseInt(string(in.Line), 10, 32)
	if err != nil || line < 1 {
		return Position{}, &refusal{http.StatusUnprocessableEntity, "position.line must be between 1 and 2147483647"}
	}
	path, err := base64.StdEncoding.DecodeString(in.PathRaw)
	if err != nil || base64.StdEncoding.EncodeToString(path) != in.PathRaw || !cleanPath(string(path)) {
		return Position{}, &refusal{http.StatusUnprocessableEntity, "position.path_raw must be a clean path in standard base64"}
	}
	return Position{Path: string(path), Side: in.Side, Line: int(line)}, nil
}

// newComment checks what the client sends to comment on a version, whatever
// encoding it came in. parentID is nil unless the comment is a reply. The caller
// has checked the size of the request.
func newComment(key, versionID string, parentID *string, text string, position Position) (CommentRequest, error) {
	if !ulid.MatchString(versionID) {
		return CommentRequest{}, &refusal{http.StatusUnprocessableEntity, "version_id must be the ID of a version"}
	}
	req := CommentRequest{Version: VersionRef{VersionID: versionID}, IdempotencyKey: key, Body: text, Position: position}
	if parentID != nil {
		// An empty ID would make the reply a comment of its own.
		if !ulid.MatchString(*parentID) {
			return CommentRequest{}, &refusal{http.StatusUnprocessableEntity, "parent_id must be the ID of a comment"}
		}
		req.ParentID = *parentID
	}
	if err := req.check(); err != nil {
		return CommentRequest{}, invalid(err)
	}
	return req, nil
}

// readClose reads and checks what the client sends to close or refresh a pull
// request. The pull request ID is in the path, and the caller checks it.
func readClose(r *http.Request) (CloseRequest, error) {
	var in struct {
		VersionID string `json:"version_id"`
	}
	key, err := readPost(r, &in)
	if err != nil {
		return CloseRequest{}, err
	}
	return newClose(key, in.VersionID)
}

// newClose checks what the client sends to close or refresh a pull request,
// whatever encoding it came in.
func newClose(key, versionID string) (CloseRequest, error) {
	if !ulid.MatchString(versionID) {
		return CloseRequest{}, &refusal{http.StatusUnprocessableEntity, "version_id must be the ID of a version"}
	}
	if err := checkKey(key); err != nil {
		return CloseRequest{}, invalid(err)
	}
	return CloseRequest{Version: VersionRef{VersionID: versionID}, IdempotencyKey: key}, nil
}

// readEdit reads and checks what the client sends to edit a description. The
// pull request ID is in the path, and the caller checks it.
func readEdit(r *http.Request) (EditRequest, error) {
	var in struct {
		Description *string        `json:"description"`
		Revision    jsontext.Value `json:"description_revision"`
	}
	key, err := readPost(r, &in)
	if err != nil {
		return EditRequest{}, err
	}
	if k := in.Revision.Kind(); k == jsontext.KindInvalid { // A missing field has no kind, but null has one.
		return EditRequest{}, &refusal{http.StatusUnprocessableEntity, "description_revision is required"}
	} else if k != jsontext.KindNumber {
		return EditRequest{}, &refusal{http.StatusBadRequest, "invalid JSON: description_revision must be a number"}
	}
	if in.Description == nil {
		return EditRequest{}, &refusal{http.StatusUnprocessableEntity, "description is required, and can be empty"}
	}
	return newEdit(key, *in.Description, string(in.Revision))
}

// newEdit checks what the client sends to edit a description, whatever encoding
// it came in. The caller has checked the size of the request.
func newEdit(key, description, revision string) (EditRequest, error) {
	// Zero is refused below.
	n, err := strconv.ParseInt(revision, 10, 64)
	if err != nil {
		n = 0
	}
	req := EditRequest{Description: description, Revision: n, IdempotencyKey: key}
	if err := req.check(); err != nil {
		return EditRequest{}, invalid(err)
	}
	return req, nil
}

// readPage reads the query of a list. cursor is "" for the first page.
func readPage(r *http.Request) (cursor string, limit int, err error) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return "", 0, &refusal{http.StatusBadRequest, "malformed query string"}
	}
	limit = defaultLimit

	// Every value must be valid. The first one counts, so it is read last.
	for _, v := range slices.Backward(q["limit"]) {
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 || limit > maxLimit {
			return "", 0, &refusal{http.StatusUnprocessableEntity, fmt.Sprintf("limit must be an integer from 1 to %d", maxLimit)}
		}
	}
	cursor = q.Get("cursor")
	return cursor, limit, checkCursor(cursor)
}

// linkNext names the page after the one that ends with the ID last.
func (c call) linkNext(r *http.Request, limit int, last string) {
	q := url.Values{"limit": {strconv.Itoa(limit)}, "cursor": {last}}
	c.header.Set("Link", "<"+r.URL.EscapedPath()+"?"+q.Encode()+`>; rel="next"`)
}

func checkCursor(cursor string) error {
	if cursor != "" && !ulid.MatchString(cursor) {
		return &refusal{http.StatusUnprocessableEntity, "invalid cursor"}
	}
	return nil
}

// status returns the status of an error response from storage, and 0 for any
// other error.
func status(err error) int {
	if e, ok := errors.AsType[*client.Error](err); ok {
		return e.StatusCode
	}
	return 0
}

// storageError passes on what storage decided about the caller. Any other
// error keeps only the step and the status, because err can hold text from a
// response.
func storageError(step string, err error) error {
	if e, ok := errors.AsType[*client.Error](err); ok && e.Code == client.CodeInvalidReviewerClient {
		return errors.New("pulls: storage refused the reviewer secret")
	}
	switch code := status(err); code {
	case http.StatusUnauthorized:
		return &refusal{code, "storage refused the access token"}
	case http.StatusForbidden:
		return &refusal{code, "forbidden"}
	case http.StatusTooManyRequests:
		return &refusal{code, "storage is busy, try again later"}
	case 0:
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("pulls: storage took too long on the %s request", step)
		}
		return fmt.Errorf("pulls: no valid answer from storage on the %s request", step)
	default:
		return fmt.Errorf("pulls: storage answered the %s request with status %d", step, code)
	}
}

// databaseError drops the text of err, which can name the database's host and
// user, or quote a record. It returns nil for nil. The refusal for ErrMerging wraps
// it, because of all conflicts only that one can end without a new key.
func databaseError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrNotFound):
		return &refusal{http.StatusNotFound, "pull request or version not found"}
	case errors.Is(err, ErrConflict):
		return &refusal{http.StatusConflict, "the Idempotency-Key was used for another request"}
	case errors.Is(err, ErrClosed):
		return &refusal{http.StatusConflict, "the pull request is already closed"}
	case errors.Is(err, ErrMerging):
		return fmt.Errorf("%w: %w", ErrMerging, &refusal{http.StatusConflict, "a merge of the pull request is pending"})
	case errors.Is(err, ErrMerged):
		return &refusal{http.StatusConflict, "the pull request is already merged"}
	case errors.Is(err, ErrStale):
		return &refusal{http.StatusConflict, "version_id is not the current version of the pull request"}
	case errors.Is(err, ErrSuperseded):
		return &refusal{http.StatusConflict, "the pull request was closed, merged or refreshed before the new version was published"}
	case errors.Is(err, ErrNotOpener):
		return &refusal{http.StatusForbidden, "only the person who opened the pull request can edit its description"}
	case errors.Is(err, ErrDescriptionChanged):
		return &refusal{http.StatusConflict, "the description has changed"}
	case errors.Is(err, context.DeadlineExceeded):
		return errors.New("pulls: the database took too long")
	}
	for _, state := range []error{
		collabdb.ErrMissing, collabdb.ErrOutdated, collabdb.ErrIncompatible, collabdb.ErrUnavailable, ErrUnregistered, ErrBindingTooLarge, errInconsistent,
	} {
		if errors.Is(err, state) {
			return state
		}
	}
	return errors.New("pulls: the database failed")
}

type listBody struct {
	PullRequests []pullBody `json:"pull_requests"`
}

type pullBody struct {
	ID           string    `json:"id"`
	RepositoryID string    `json:"repository_id"`
	Title        string    `json:"title"`
	State        string    `json:"state"`
	CreatedAt    time.Time `json:"created_at"`

	// Description is nil in a list. DescriptionEditedAt is nil before the first
	// edit.
	Description         *string    `json:"description,omitzero"`
	DescriptionRevision int64      `json:"description_revision"`
	DescriptionEditedAt *time.Time `json:"description_edited_at,omitzero"`

	// IndependentReviewEligible is about Version. A registered pull request gets a
	// version without registration if review has ended in the repository, or if the
	// forge has no credential.
	IndependentReviewEligible bool `json:"independent_review_eligible"`

	Version versionBody `json:"version"`
}

type versionListBody struct {
	CurrentVersionID string        `json:"current_version_id"`
	Versions         []versionBody `json:"versions"`
}

type versionBody struct {
	ID           string    `json:"id"`
	SourceRef    string    `json:"source_ref"`
	TargetRef    string    `json:"target_ref"`
	SourceOID    string    `json:"source_oid"`
	TargetOID    string    `json:"target_oid"`
	MergeBaseOID string    `json:"merge_base_oid"`
	CreatedAt    time.Time `json:"created_at"`

	// It is nil in a list, which compares no branches, and in the response to a
	// POST, because a retry repeats the first response. Its fields are then left out.
	*movementBody
}

// movementBody is a Movement. A null member is unknown, except that a null
// FastForwardReason means that FastForward is known.
type movementBody struct {
	Outdated    bool    `json:"outdated"`
	SourceMoved *bool   `json:"source_moved"`
	TargetMoved *bool   `json:"target_moved"`
	FastForward *string `json:"fast_forward"`

	FastForwardReason *string `json:"fast_forward_reason"`
}

// body leaves out who opened the pull request, because a response never holds
// an account ID or a subject.
func body(pr PullRequest) pullBody {
	var editedAt *time.Time
	if pr.DescriptionEditedAt.Valid {
		editedAt = new(pr.DescriptionEditedAt.Time.UTC())
	}
	return pullBody{
		ID: pr.ID, RepositoryID: pr.RepositoryID, Title: pr.Title, State: pr.State, CreatedAt: pr.CreatedAt.UTC(),
		Description: &pr.Description, DescriptionRevision: pr.DescriptionRevision, DescriptionEditedAt: editedAt,
		IndependentReviewEligible: pr.Registered,
		Version:                   newVersionBody(pr.Version),
	}
}

// newVersionBody leaves out the author for the same reason as body.
func newVersionBody(v Version) versionBody {
	return versionBody{
		ID: v.ID, SourceRef: v.SourceRef, TargetRef: v.TargetRef,
		SourceOID: v.SourceOID, TargetOID: v.TargetOID, MergeBaseOID: v.MergeBaseOID, CreatedAt: v.CreatedAt.UTC(),
	}
}

type commentListBody struct {
	Comments []commentBody `json:"comments"`
}

type commentBody struct {
	ID        string        `json:"id"`
	ParentID  string        `json:"parent_id,omitzero"` // only on a reply
	Position  *positionBody `json:"position,omitzero"`
	Body      string        `json:"body"`
	CreatedAt time.Time     `json:"created_at"`
}

type positionBody struct {
	PathRaw []byte `json:"path_raw"`
	Side    string `json:"side"`
	Line    int    `json:"line"`
}

// newCommentBody leaves out the author for the same reason as body.
func newCommentBody(c Comment) commentBody {
	b := commentBody{ID: c.ID, ParentID: c.ParentID, Body: c.Body, CreatedAt: c.CreatedAt.UTC()}
	if p := c.Position; p != (Position{}) {
		b.Position = &positionBody{PathRaw: []byte(p.Path), Side: p.Side, Line: p.Line}
	}
	return b
}

func (h *handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	ref, ok := errors.AsType[*refusal](err)
	if !ok {
		h.log.ErrorContext(r.Context(), "forge api", "route", r.Pattern, "error", err)
		ref = &refusal{http.StatusServiceUnavailable, "storage or the database is unavailable, try again later"}
	}
	switch ref.status {
	case http.StatusUnauthorized:
		w.Header().Set("WWW-Authenticate", `Bearer realm="margit"`)
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		w.Header().Set("Retry-After", "10")
	}
	h.write(w, r, ref.status, struct {
		Message string `json:"message"`
	}{ref.Error()})
}

func (h *handler) write(w http.ResponseWriter, r *http.Request, status int, v any) {
	contentType := "text/plain; charset=utf-8"
	b, ok := v.([]byte)
	if !ok {
		contentType = "application/json"
		var err error
		if b, err = json.Marshal(v); err != nil {
			// The error can quote the record.
			h.log.ErrorContext(r.Context(), "forge api: can't encode the response", "route", r.Pattern)
			status, b = http.StatusInternalServerError, []byte(`{"message":"internal error"}`)
		}
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	_, _ = w.Write(b) // #nosec G705 -- JSON or text/plain, with nosniff and CSP sandbox. gosec reports it on some runs only.
}
