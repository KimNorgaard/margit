package reviewers

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	searchPath = "/-/forge/v1/repos/{org}/{repo}/reviewers"
	selfPath   = searchPath + "/self"

	assignedPath = "/-/forge/v1/repos/{org}/{repo}/pulls/{id}/reviewers"

	defaultSearchLimit = 30

	// requestTimeout bounds the storage and database work of one request.
	requestTimeout = 30 * time.Second

	// maxRequests bounds the requests that run at once.
	maxRequests = 16

	maxBody = 16 << 10
)

var bearerToken = regexp.MustCompile(`^(?i:bearer) ([A-Za-z0-9._~+/-]+=*)$`)

type handler struct {
	db         *sql.DB
	storage    *client.Client
	credential string
	csrfKey    [32]byte
	log        *slog.Logger
	mux        *http.ServeMux
	slots      chan struct{}
}

// NewHandler returns the handler for the routes with which a person lists
// themselves as a reviewer, withdraws, searches the listings, or assigns, reads
// and removes the reviewers of a pull request. It calls storage only with the
// bearer token of each request and never reads a cookie. credential is the
// forge's secret for client.ActiveAccounts, which checks the caller's write
// access. csrfKey makes the consent values and the intent values of package
// pulls, so every pod needs the same one.
func NewHandler(db *sql.DB, storage *client.Client, credential string, csrfKey [32]byte, log *slog.Logger) http.Handler {
	h := &handler{
		db: db, storage: storage, credential: credential, csrfKey: csrfKey, log: log,
		mux: http.NewServeMux(), slots: make(chan struct{}, maxRequests),
	}
	h.mux.HandleFunc("GET "+searchPath, h.list(h.searchListed))
	h.mux.HandleFunc("GET "+assignedPath, h.list(h.listAssigned))
	h.mux.HandleFunc("GET "+selfPath, h.route(h.getConsent))
	h.mux.HandleFunc("POST "+selfPath, h.route(h.addSelf))
	h.mux.HandleFunc("DELETE "+selfPath, h.route(h.withdrawSelf))
	h.mux.HandleFunc("POST "+assignedPath, h.route(h.assignReviewer))
	h.mux.HandleFunc("DELETE "+assignedPath+"/{handle}", h.route(h.removeReviewer))
	return h
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "sandbox")

	// ServeMux redirects a path that isn't clean, and answers what it doesn't
	// match with a text error.
	if _, pattern := h.mux.Handler(r); pattern == "" || path.Clean(r.URL.Path) != r.URL.Path {
		h.fail(w, r, &searchRefusal{http.StatusNotFound, "not found"})
		return
	}
	h.mux.ServeHTTP(w, r)
}

// route adapts fn, which returns the JSON body of a 200, or nil for a 204. The
// body of a new assignment is that of a 201.
func (h *handler) route(fn func(*http.Request, *client.Client) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := bearer(r)
		if tok == "" {
			h.fail(w, r, &searchRefusal{http.StatusUnauthorized, "a bearer token is required"})
			return
		}
		select {
		case h.slots <- struct{}{}:
			defer func() { <-h.slots }()
		default:
			h.fail(w, r, &searchRefusal{http.StatusServiceUnavailable, "the server is busy, try again later"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()

		v, err := fn(r.WithContext(ctx), h.storage.WithToken(tok))
		switch {
		case r.Context().Err() != nil: // The client is gone.
		case err != nil:
			h.fail(w, r, err)
		case v == nil:
			w.WriteHeader(http.StatusNoContent)
		default:
			status := http.StatusOK
			if a, ok := v.(assignedReviewer); ok && a.created {
				status = http.StatusCreated
			}
			h.write(w, r, status, v)
		}
	}
}

// list is route for a fn that also sets Link in the header of the response.
func (h *handler) list(fn func(*http.Request, *client.Client, http.Header) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h.route(func(r *http.Request, storage *client.Client) (any, error) {
			return fn(r, storage, w.Header())
		})(w, r)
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

type reviewerList struct {
	Reviewers []reviewer `json:"reviewers"`
}

type reviewer struct {
	Handle string `json:"handle"`
}

// searchListed sets Link in header, which is that of the response, if there is
// another page.
func (h *handler) searchListed(r *http.Request, storage *client.Client, header http.Header) (any, error) {
	req, err := readSearch(r.URL.RawQuery)
	if err != nil {
		return nil, err
	}
	req.Org, req.Repo = r.PathValue("org"), r.PathValue("repo")
	handles, next, err := Search(r.Context(), h.db, storage, h.credential, req)
	if err != nil {
		return nil, err
	}
	return reviewerPage(r, header, handles, next, url.Values{"q": {req.Prefix}, "limit": {strconv.Itoa(req.Limit)}}), nil
}

// listAssigned sets Link as searchListed does.
func (h *handler) listAssigned(r *http.Request, storage *client.Client, header http.Header) (any, error) {
	q, limit, err := readPage(r.URL.RawQuery, "limit", "cursor")
	if err != nil {
		return nil, err
	}
	handles, next, err := Assigned(r.Context(), h.db, storage, h.credential, AssignedRequest{
		Org: r.PathValue("org"), Repo: r.PathValue("repo"), PullRequestID: r.PathValue("id"),
		Cursor: q.Get("cursor"), Limit: limit,
	})
	if err != nil {
		return nil, err
	}
	return reviewerPage(r, header, handles, next, url.Values{"limit": {strconv.Itoa(limit)}}), nil
}

// reviewerPage returns the body of a page. Unless next is "", it sets Link in
// header to query with next as the cursor.
func reviewerPage(r *http.Request, header http.Header, handles []string, next string, query url.Values) reviewerList {
	list := reviewerList{make([]reviewer, len(handles))}
	for i, handle := range handles {
		list.Reviewers[i].Handle = handle
	}
	if next != "" {
		query.Set("cursor", next)
		header.Set("Link", "<"+r.URL.EscapedPath()+"?"+query.Encode()+`>; rel="next"`)
	}
	return list
}

// readSearch reads the query string of a search. Search checks the values.
func readSearch(query string) (SearchRequest, error) {
	q, limit, err := readPage(query, "q", "limit", "cursor")
	if err != nil {
		return SearchRequest{}, err
	}
	return SearchRequest{Prefix: q.Get("q"), Cursor: q.Get("cursor"), Limit: limit}, nil
}

// readPage parses the query string of a list and refuses a repeated parameter
// among names. An invalid limit is 0, which checkPage refuses.
func readPage(query string, names ...string) (q url.Values, limit int, err error) {
	q, err = url.ParseQuery(query)
	if err != nil {
		return nil, 0, &searchRefusal{http.StatusBadRequest, "malformed query string"}
	}
	for _, name := range names {
		if len(q[name]) > 1 {
			return nil, 0, &searchRefusal{http.StatusUnprocessableEntity, name + " must not be repeated"}
		}
	}
	if !q.Has("limit") {
		return q, defaultSearchLimit, nil
	}
	if limit, err = strconv.Atoi(q.Get("limit")); err != nil {
		limit = 0
	}
	return q, limit, nil
}

// getConsent doesn't look the listing up, so its answer can't say whether the
// caller is listed.
func (h *handler) getConsent(r *http.Request, storage *client.Client) (any, error) {
	req, err := h.writer(r, storage)
	if err != nil {
		return nil, err
	}
	return struct {
		Consent string `json:"consent"`
	}{ConsentValue(h.csrfKey, req.AccountID, req.RepositoryID)}, nil
}

func (h *handler) addSelf(r *http.Request, storage *client.Client) (any, error) {
	req, err := h.readChange(r, storage)
	if err != nil {
		return nil, err
	}
	expiresAt, err := AddListing(r.Context(), h.db, h.csrfKey, req)
	if err != nil {
		return nil, changeError(err)
	}
	return struct {
		ExpiresAt time.Time `json:"expires_at"`
	}{expiresAt.UTC()}, nil
}

func (h *handler) withdrawSelf(r *http.Request, storage *client.Client) (any, error) {
	req, err := h.readChange(r, storage)
	if err != nil {
		return nil, err
	}
	return nil, changeError(WithdrawListing(r.Context(), h.db, h.csrfKey, req))
}

// readChange returns the request to list or withdraw the caller, who can write
// to the repository. AddListing and WithdrawListing check the consent value.
func (h *handler) readChange(r *http.Request, storage *client.Client) (Request, error) {
	// The body comes first, because the server's read timeout can pass while
	// storage answers.
	if err := readNoFields(r); err != nil {
		return Request{}, err
	}
	key, err := readKey(r)
	if err != nil {
		return Request{}, err
	}

	req, err := h.writer(r, storage)
	if err != nil {
		return Request{}, err
	}
	req.IdempotencyKey = key

	// Any other number of values leaves the consent empty, which is malformed.
	if consents := r.Header.Values("Margit-Reviewer-Consent"); len(consents) == 1 {
		req.Consent = consents[0]
	}
	return req, nil
}

// readKey returns the idempotency key of the request.
func readKey(r *http.Request) (string, error) {
	keys := r.Header.Values("Idempotency-Key")
	if len(keys) != 1 {
		return "", &searchRefusal{http.StatusBadRequest, "exactly one Idempotency-Key header is required"}
	}
	if err := checkKey(keys[0]); err != nil {
		return "", &searchRefusal{http.StatusUnprocessableEntity, strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": ")}
	}
	return keys[0], nil
}

// writer returns a Request with only the caller and the repository. It refuses
// anyone but a person with an account and write access.
func (h *handler) writer(r *http.Request, storage *client.Client) (Request, error) {
	ctx, org, repo := r.Context(), r.PathValue("org"), r.PathValue("repo")
	caller, repositoryID, err := access(ctx, storage, org, repo)
	if err != nil {
		return Request{}, err
	}

	// Without IDs this checks only write access and the repository ID.
	if _, err := (search{tokenCheck(storage, h.credential, org, repo), repositoryID, *caller.AccountId}).active(ctx, nil); err != nil {
		return Request{}, err
	}
	return Request{RepositoryID: repositoryID, AccountID: *caller.AccountId, Subject: caller.Subject}, nil
}

// readNoFields refuses a body other than an empty JSON object. The routes need
// no body.
func readNoFields(r *http.Request) error {
	if r.ContentLength == 0 {
		return nil
	}
	b, err := readBody(r)
	if err != nil || len(b) == 0 { // The length was unknown.
		return err
	}
	return decodeObject(r, b, &struct{}{}, "the body must be empty or a JSON object without fields")
}

func readBody(r *http.Request) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		return nil, &searchRefusal{http.StatusBadRequest, "can't read body"}
	}
	if len(b) > maxBody {
		return nil, &searchRefusal{http.StatusRequestEntityTooLarge, "body too large"}
	}
	return b, nil
}

// decodeObject decodes the body b of r into the struct that in points to. Any
// other JSON is a refusal with message.
func decodeObject(r *http.Request, b []byte, in any, message string) error {
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return &searchRefusal{http.StatusUnsupportedMediaType, "Content-Type must be application/json"}
	}

	// Unmarshal takes null for an object.
	if jsontext.Value(bytes.TrimLeft(b, " \t\r\n")).Kind() != '{' ||
		json.Unmarshal(b, in, json.RejectUnknownMembers(true)) != nil {
		return &searchRefusal{http.StatusBadRequest, message}
	}
	return nil
}

// changeError maps an error of AddListing or WithdrawListing whose idempotency
// key is well-formed. It returns nil for nil.
func changeError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrInvalid):
		return &searchRefusal{http.StatusBadRequest, "exactly one Margit-Reviewer-Consent header with the value from a GET of this path is required"}
	case errors.Is(err, ErrStaleConsent):
		return &searchRefusal{http.StatusConflict, "consent value is stale"}
	case errors.Is(err, ErrConflict):
		return &searchRefusal{http.StatusConflict, "the Idempotency-Key was used for another request"}
	case errors.Is(err, ErrNoProfile):
		return &searchRefusal{http.StatusUnprocessableEntity, "only a person with a profile can be listed"}
	}
	return searchDatabaseError(err)
}

func (h *handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	ref, ok := errors.AsType[*searchRefusal](err)
	if !ok {
		h.log.ErrorContext(r.Context(), "forge api", "route", r.Pattern, "error", err)
		ref = &searchRefusal{http.StatusServiceUnavailable, "storage or the database is unavailable, try again later"}
	}
	switch ref.status {
	case http.StatusUnauthorized:
		w.Header().Set("WWW-Authenticate", `Bearer realm="margit"`)
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		w.Header().Set("Retry-After", "10")
	}
	h.write(w, r, ref.status, struct {
		Message string `json:"message"`
	}{ref.message})
}

func (h *handler) write(w http.ResponseWriter, r *http.Request, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		h.log.ErrorContext(r.Context(), "forge api: can't encode the response", "route", r.Pattern)
		status, b = http.StatusInternalServerError, []byte(`{"message":"internal error"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}
