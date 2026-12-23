package pulls

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"path"
	"regexp"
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
	// comparison alone can wait 30 seconds in storage for a read slot.
	requestTimeout = 90 * time.Second

	// maxRequests bounds the requests that run at once, because each one can
	// hold a comparison of 16 MiB.
	maxRequests = 16

	// maxBody fits the longest title and refs with every character escaped.
	maxBody  = 16 << 10
	maxTitle = 256 // characters

	// maxRef is the longest ref name that a push can create (Spec 8).
	maxRef = 1000
)

var (
	bearerToken = regexp.MustCompile(`^(?i:bearer) ([A-Za-z0-9._~+/-]+=*)$`)
	ulid        = regexp.MustCompile(`^[0-7][0-9A-HJKMNP-TV-Z]{25}$`)
)

type handler struct {
	db         *sql.DB
	storage    *client.Client
	credential string
	log        *slog.Logger
	mux        *http.ServeMux
	slots      chan struct{}
}

// NewHandler returns the handler for the paths under PathPrefix. It calls
// storage only with the bearer token of each request and never reads a cookie.
// credential is the forge's secret for client.ActiveAccounts, which checks the
// caller's write access.
func NewHandler(db *sql.DB, storage *client.Client, credential string, log *slog.Logger) http.Handler {
	h := &handler{
		db: db, storage: storage, credential: credential, log: log,
		mux: http.NewServeMux(), slots: make(chan struct{}, maxRequests),
	}
	h.mux.HandleFunc("POST "+PathPrefix+"repos/{org}/{repo}/pulls", h.route(h.openPull))
	h.mux.HandleFunc("GET "+PathPrefix+"repos/{org}/{repo}/pulls/{id}", h.route(h.getPull))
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

// call is one request, with a client that acts as its caller.
type call struct {
	client    *client.Client
	org, repo string
}

// route adapts fn, which returns the body of a response with status.
func (h *handler) route(fn func(*http.Request, call) (status int, b pullBody, err error)) http.HandlerFunc {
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

		status, b, err := fn(r.WithContext(ctx), call{h.storage.WithToken(tok), r.PathValue("org"), r.PathValue("repo")})
		switch {
		case r.Context().Err() != nil: // The client is gone.
		case err != nil:
			h.fail(w, r, err)
		default:
			h.write(w, r, status, b)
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

func (h *handler) openPull(r *http.Request, c call) (int, pullBody, error) {
	// The body comes first, because the server's read timeout can pass while
	// storage answers.
	req, err := readOpen(r)
	if err != nil {
		return 0, pullBody{}, err
	}

	ctx := r.Context()
	caller, repo, err := c.access(ctx)
	if err != nil {
		return 0, pullBody{}, err
	}
	if caller.Kind != "human" || caller.AccountId == nil {
		return 0, pullBody{}, &refusal{http.StatusForbidden, "only a person with an account can open a pull request"}
	}
	if err := h.checkWrite(ctx, c, repo.Id); err != nil {
		return 0, pullBody{}, err
	}
	req.RepositoryID = repo.Id
	req.Opener = Actor{AccountID: *caller.AccountId, Subject: caller.Subject}

	// The lookup comes before the comparison, so a retry works after a branch
	// was deleted.
	pr, err := Replay(ctx, h.db, req)
	if !errors.Is(err, ErrNotFound) {
		return http.StatusCreated, body(pr), databaseError(err)
	}

	cmpErr := c.compare(ctx, &req)
	ref, refused := errors.AsType[*refusal](cmpErr)
	refused = refused && ref.status == http.StatusUnprocessableEntity
	if cmpErr != nil && !refused {
		return 0, pullBody{}, cmpErr
	}

	// A comparison doesn't say which repository it read, and it can take long
	// enough for the caller to lose access.
	if err := h.checkWrite(ctx, c, req.RepositoryID); err != nil {
		return 0, pullBody{}, err
	}
	if refused {
		// Another attempt with the key can have committed since the first
		// lookup, before a branch was deleted.
		pr, err = Replay(ctx, h.db, req)
		if errors.Is(err, ErrNotFound) {
			return 0, pullBody{}, cmpErr
		}
		return http.StatusCreated, body(pr), databaseError(err)
	}
	pr, err = Open(ctx, h.db, req)
	return http.StatusCreated, body(pr), databaseError(err)
}

func (h *handler) getPull(r *http.Request, c call) (int, pullBody, error) {
	ctx := r.Context()
	_, repo, err := c.access(ctx)
	if err != nil {
		return 0, pullBody{}, err
	}
	id := r.PathValue("id")
	if !ulid.MatchString(id) {
		return 0, pullBody{}, databaseError(ErrNotFound)
	}
	pr, err := Get(ctx, h.db, repo.Id, id)
	if err != nil {
		return 0, pullBody{}, databaseError(err)
	}
	outdated, err := c.outdated(ctx, pr.Version)
	if err != nil {
		return 0, pullBody{}, err
	}
	b := body(pr)
	b.Version.Outdated = &outdated
	return http.StatusOK, b, nil
}

// access returns who the caller is and the repository, which storage lets them
// read. Asking for the caller refuses an anonymous one on a public repository.
func (c call) access(ctx context.Context) (*storageapiv1.Caller, *storageapiv1.Repository, error) {
	caller, err := c.client.VerifiedCaller(ctx)
	if err != nil {
		return nil, nil, storageError("caller", err)
	}
	repo, err := c.client.GetRepo(ctx, c.org, c.repo)
	if errors.Is(err, client.ErrName) || status(err) == http.StatusNotFound {
		return nil, nil, &refusal{http.StatusNotFound, "repository not found"}
	}
	if err != nil {
		return nil, nil, storageError("repository", err)
	}
	if !ulid.MatchString(repo.Id) {
		return nil, nil, errors.New("pulls: storage sent a missing or malformed repository ID")
	}
	return caller, repo, nil
}

// checkWrite asks storage whether the caller may write to the repository, and
// that its name still leads to repositoryID.
func (h *handler) checkWrite(ctx context.Context, c call, repositoryID string) error {
	active, err := c.client.ActiveAccounts(ctx, c.org, c.repo, h.credential, []string{})
	if err != nil {
		return storageError("write access", err)
	}
	if active.RepositoryId != repositoryID {
		return errors.New("pulls: the repository's name led to two repositories")
	}
	return nil
}

// compare sets the OIDs of req from one comparison of its branches.
// Branches that can't be compared are a 422 refusal.
func (c call) compare(ctx context.Context, req *OpenRequest) error {
	cmp, err := c.client.Compare(ctx, c.org, c.repo, req.TargetRef, req.SourceRef)
	switch {
	case status(err) == http.StatusNotFound:
		return &refusal{http.StatusUnprocessableEntity, "a branch doesn't exist, or the branches have no common history"}
	case status(err) == http.StatusUnprocessableEntity, errors.Is(err, client.ErrTooLarge):
		return &refusal{http.StatusUnprocessableEntity, "these branches can't be compared"}
	case err != nil:
		return storageError("comparison", err)
	}
	req.SourceOID, req.TargetOID, req.MergeBaseOID = cmp.HeadOid, cmp.BaseOid, cmp.MergeBase
	return nil
}

// outdated reports whether a branch of v no longer points at its recorded
// commit.
func (c call) outdated(ctx context.Context, v Version) (bool, error) {
	cmp, err := c.client.Compare(ctx, c.org, c.repo, v.TargetRef, v.SourceRef)
	switch {
	case status(err) == http.StatusNotFound, errors.Is(err, client.ErrTooLarge):
		// The recorded commits have a merge base and a comparison that fits, so
		// a branch is gone or points elsewhere.
		return true, nil
	case err != nil:
		return false, storageError("comparison", err)
	}
	return cmp.HeadOid != v.SourceOID || cmp.BaseOid != v.TargetOID, nil
}

// readOpen reads and checks what the client sends to open a pull request.
func readOpen(r *http.Request) (OpenRequest, error) {
	keys := r.Header.Values("Idempotency-Key")
	if len(keys) != 1 {
		return OpenRequest{}, &refusal{http.StatusBadRequest, "exactly one Idempotency-Key header is required"}
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return OpenRequest{}, &refusal{http.StatusUnsupportedMediaType, "Content-Type must be application/json"}
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		return OpenRequest{}, &refusal{http.StatusBadRequest, "can't read body"}
	}
	if len(b) > maxBody {
		return OpenRequest{}, &refusal{http.StatusRequestEntityTooLarge, "body too large"}
	}

	// ponytail: refs are JSON strings, so a branch whose name isn't UTF-8 can't
	// be used. Add raw fields, as in the Storage API, if somebody needs one.
	var in struct {
		Title     string `json:"title"`
		SourceRef string `json:"source_ref"`
		TargetRef string `json:"target_ref"`
	}

	// Unmarshal takes null for an object and leaves in unchanged.
	if jsontext.Value(bytes.TrimLeft(b, " \t\r\n")).Kind() != '{' {
		return OpenRequest{}, &refusal{http.StatusBadRequest, "invalid JSON: the body must be an object"}
	}
	if err := json.Unmarshal(b, &in, json.RejectUnknownMembers(true)); err != nil {
		return OpenRequest{}, &refusal{http.StatusBadRequest, "invalid JSON: " + strings.ToValidUTF8(err.Error(), "\uFFFD")}
	}

	req := OpenRequest{IdempotencyKey: keys[0], Title: in.Title, SourceRef: in.SourceRef, TargetRef: in.TargetRef}
	if err := req.check(); err != nil {
		return OpenRequest{}, &refusal{http.StatusUnprocessableEntity, strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": ")}
	}
	if utf8.RuneCountInString(in.Title) > maxTitle {
		return OpenRequest{}, &refusal{http.StatusUnprocessableEntity, fmt.Sprintf("the title is longer than %d characters", maxTitle)}
	}
	if max(len(in.SourceRef), len(in.TargetRef)) > maxRef {
		return OpenRequest{}, &refusal{http.StatusUnprocessableEntity, fmt.Sprintf("a branch name is longer than %d bytes", maxRef)}
	}
	return req, nil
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
// user, or quote a record. It returns nil for nil.
func databaseError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrNotFound):
		return &refusal{http.StatusNotFound, "pull request not found"}
	case errors.Is(err, ErrConflict):
		return &refusal{http.StatusConflict, "the Idempotency-Key was used for another request"}
	case errors.Is(err, context.DeadlineExceeded):
		return errors.New("pulls: the database took too long")
	}
	for _, state := range []error{collabdb.ErrMissing, collabdb.ErrOutdated, collabdb.ErrIncompatible} {
		if errors.Is(err, state) {
			return state
		}
	}
	return errors.New("pulls: the database failed")
}

type pullBody struct {
	ID           string    `json:"id"`
	RepositoryID string    `json:"repository_id"`
	Title        string    `json:"title"`
	State        string    `json:"state"`
	CreatedAt    time.Time `json:"created_at"`

	// IndependentReviewEligible is false for every pull request, because none
	// is registered in storage and registration can't be added later.
	IndependentReviewEligible bool `json:"independent_review_eligible"`

	Version versionBody `json:"version"`
}

type versionBody struct {
	ID           string    `json:"id"`
	SourceRef    string    `json:"source_ref"`
	TargetRef    string    `json:"target_ref"`
	SourceOID    string    `json:"source_oid"`
	TargetOID    string    `json:"target_oid"`
	MergeBaseOID string    `json:"merge_base_oid"`
	CreatedAt    time.Time `json:"created_at"`

	// Outdated is nil in the response to a POST, because a retry repeats the
	// first response.
	Outdated *bool `json:"outdated,omitzero"`
}

// body leaves out who opened the pull request, because a response never holds
// an account ID or a subject.
func body(pr PullRequest) pullBody {
	v := pr.Version
	return pullBody{
		ID: pr.ID, RepositoryID: pr.RepositoryID, Title: pr.Title, State: pr.State, CreatedAt: pr.CreatedAt.UTC(),
		Version: versionBody{
			ID: v.ID, SourceRef: v.SourceRef, TargetRef: v.TargetRef,
			SourceOID: v.SourceOID, TargetOID: v.TargetOID, MergeBaseOID: v.MergeBaseOID, CreatedAt: v.CreatedAt.UTC(),
		},
	}
}

func (h *handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	ref, ok := errors.AsType[*refusal](err)
	if !ok {
		h.log.ErrorContext(r.Context(), "forge api", "method", r.Method, "path", r.URL.Path, "error", err)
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
	b, err := json.Marshal(v)
	if err != nil {
		// The error can quote the record.
		h.log.ErrorContext(r.Context(), "forge api: can't encode the response", "path", r.URL.Path)
		status, b = http.StatusInternalServerError, []byte(`{"message":"internal error"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b) //nolint:gosec,nolintlint // G705: JSON, with nosniff and CSP sandbox. gosec reports it on some runs only.
}
