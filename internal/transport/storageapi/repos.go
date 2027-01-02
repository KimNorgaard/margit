package storageapi

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/org"
	"github.com/KimNorgaard/margit/internal/refname"
	"github.com/KimNorgaard/margit/internal/usecases/createorg"
	"github.com/KimNorgaard/margit/internal/usecases/createrepo"
	"github.com/KimNorgaard/margit/internal/usecases/setdefaultbranch"
	"github.com/KimNorgaard/margit/internal/usecases/setvisibility"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	defaultLimit = 30
	maxLimit     = 100

	private = "private"
	public  = "public"
)

func (h *handler) createOrg(w http.ResponseWriter, r *http.Request, c *call) {
	var req storageapiv1.CreateOrganizationRequest
	if !h.decode(w, r, &req) {
		return
	}
	id, err := createorg.Create(r.Context(), h.Store, h.Audit, c.actor(r), req.Name)
	if err != nil {
		h.useCaseError(w, r, err)
		return
	}
	h.write(w, r, http.StatusCreated, &storageapiv1.Organization{Id: id, Name: req.Name})
}

func (h *handler) getOrg(w http.ResponseWriter, r *http.Request, c *call) {
	o, err := org.Read(r.Context(), h.Store, c.org)
	if errors.Is(err, objectstore.ErrNotFound) {
		h.error(w, r, http.StatusNotFound, "organization not found")
		return
	} else if err != nil {
		h.fail(w, r, err)
		return
	}
	h.write(w, r, http.StatusOK, &storageapiv1.Organization{Id: o.GetId(), Name: c.org})
}

func (h *handler) createRepo(w http.ResponseWriter, r *http.Request, c *call) {
	var req storageapiv1.CreateRepositoryRequest
	if !h.decode(w, r, &req) {
		return
	}
	var branch []byte
	if req.DefaultBranch != nil && *req.DefaultBranch != "" {
		branch = []byte(*req.DefaultBranch)
	}
	id, err := createrepo.Create(r.Context(), h.Store, h.WAL, c.actor(r), c.org, req.Name, branch)
	if err != nil {
		h.useCaseError(w, r, err)
		return
	}
	if branch == nil {
		branch = []byte("refs/heads/main")
	}
	h.write(w, r, http.StatusCreated, &storageapiv1.Repository{
		Id: id, Org: c.org, Name: req.Name, Visibility: private, DefaultBranch: string(branch),
	})
}

func (h *handler) getRepo(w http.ResponseWriter, r *http.Request, c *call) {
	h.write(w, r, http.StatusOK, toRepository(c.repoID, c.org, c.repo, c.snap))
}

// updateRepo checks the visibility, then sets the default branch and the
// visibility, each with its own WAL entry. setdefaultbranch checks the branch
// before it writes, so a bad field of either kind writes nothing.
func (h *handler) updateRepo(w http.ResponseWriter, r *http.Request, c *call) {
	var req storageapiv1.UpdateRepositoryRequest
	if !h.decode(w, r, &req) {
		return
	}
	var v margitv1.Visibility
	if req.Visibility != nil {
		var ok bool
		if v, ok = visibilities[*req.Visibility]; !ok {
			h.error(w, r, http.StatusUnprocessableEntity, `visibility must be "public" or "private"`)
			return
		}
	}
	snap, err := c.snap, error(nil)
	if req.DefaultBranch != nil {
		if snap, err = setdefaultbranch.Set(r.Context(), h.Store, h.Guard, h.WAL, c.actor(r), c.org, c.repo, []byte(*req.DefaultBranch)); err != nil {
			h.useCaseError(w, r, err)
			return
		}
	}
	if req.Visibility != nil {
		if snap, err = setvisibility.Set(r.Context(), h.Store, h.Guard, h.WAL, c.actor(r), c.org, c.repo, v); err != nil {
			h.useCaseError(w, r, err)
			return
		}
	}
	h.write(w, r, http.StatusOK, toRepository(c.repoID, c.org, c.repo, snap))
}

var visibilities = map[string]margitv1.Visibility{
	private: margitv1.Visibility_VISIBILITY_PRIVATE,
	public:  margitv1.Visibility_VISIBILITY_PUBLIC,
}

// listRepos returns one page of the organization's repositories that the
// caller may read. It looks one readable repository past the page, so Link
// appears only when another readable repository follows.
func (h *handler) listRepos(w http.ResponseWriter, r *http.Request, c *call) {
	limit, ok := parseLimit(r.URL.Query())
	if !ok {
		h.error(w, r, http.StatusUnprocessableEntity, "limit must be an integer from 1 to 100")
		return
	}
	cursor := r.URL.Query().Get("cursor")
	prefix := names.Key(c.org, "")
	list := &storageapiv1.RepositoryList{}
	more := false
	// ponytail: lists the organization from the start on every page, add a
	// start-after parameter to objectstore.Lister if organizations grow large.
	for e, err := range h.Store.List(r.Context(), prefix, "") {
		if err != nil {
			h.fail(w, r, err)
			return
		}
		name := strings.TrimPrefix(e.Key, prefix)
		if name <= cursor || names.CheckRepo(name) != nil {
			continue
		}
		repo, err := h.readable(r, c, name)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		if repo == nil {
			continue
		}
		if len(list.Repositories) == limit {
			more = true
			break
		}
		list.Repositories = append(list.Repositories, *repo)
	}
	if more {
		setNext(w, r, limit, list.Repositories[len(list.Repositories)-1].Name, nil)
	}
	h.write(w, r, http.StatusOK, list)
}

// readable returns name as an API repository if c's principal may read it,
// and nil if not. A lookup that fails for a repository the principal may read
// is an error, as it is for a single repository.
func (h *handler) readable(r *http.Request, c *call, name string) (*storageapiv1.Repository, error) {
	id, snap, missing, lookupErr := h.lookup(r, c.org, name)
	res := authz.Resource{Org: c.org, Repo: name, RepoID: id, Public: manifest.Public(snap.Manifest.GetVisibility())}
	ok, err := h.Authz.Check(r.Context(), c.principal, c.accountID, authz.Read, res)
	switch {
	case err != nil:
		return nil, err
	case !ok || missing:
		// A name listed but gone has nothing to show.
		return nil, nil
	case lookupErr != nil:
		return nil, lookupErr
	}
	return toRepository(id, c.org, name, snap), nil
}

// setNext links the next page, at r's path with limit, cursor and the
// filters in q, which may be nil.
func setNext(w http.ResponseWriter, r *http.Request, limit int, cursor string, q url.Values) {
	if q == nil {
		q = url.Values{}
	}
	q.Set("limit", strconv.Itoa(limit))
	q.Set("cursor", cursor)
	w.Header().Set("Link", "<"+r.URL.EscapedPath()+"?"+q.Encode()+`>; rel="next"`)
}

const badLimit = "limit must be an integer from 1 to 100"

func parseLimit(q url.Values) (int, bool) {
	if !q.Has("limit") {
		return defaultLimit, true
	}
	n, err := strconv.Atoi(q.Get("limit"))
	return n, err == nil && n >= 1 && n <= maxLimit
}

func toRepository(id, orgName, repoName string, snap manifest.Snapshot) *storageapiv1.Repository {
	v := storageapiv1.RepositoryVisibility(private)
	if manifest.Public(snap.Manifest.GetVisibility()) {
		v = public
	}
	return &storageapiv1.Repository{
		Id: id, Org: orgName, Name: repoName, Visibility: v, DefaultBranch: string(snap.Manifest.GetDefaultBranch()),
	}
}

// useCaseError answers a use case's error with the status ADR 0033 gives it.
func (h *handler) useCaseError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	// An unknown outcome can wrap the error of its read-back, such as a 404,
	// and the change may still have landed.
	case errors.Is(err, createorg.ErrUnknownOutcome), errors.Is(err, createrepo.ErrUnknownOutcome), errors.Is(err, wal.ErrUnknownOutcome):
		h.Log.WarnContext(r.Context(), "storage api: outcome unknown", "route", r.Pattern, "error", err)
		h.error(w, r, http.StatusServiceUnavailable, "the outcome is unknown, read the organization or repository back")
	case errors.Is(err, names.ErrName), errors.Is(err, refname.ErrInvalid), errors.Is(err, manifest.ErrVisibility):
		h.error(w, r, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, wal.ErrStale):
		h.error(w, r, http.StatusUnprocessableEntity, "the default branch must be an existing branch")
	case errors.Is(err, createorg.ErrExists), errors.Is(err, createrepo.ErrExists):
		h.error(w, r, http.StatusConflict, "already exists")
	case errors.Is(err, wal.ErrConflict):
		h.error(w, r, http.StatusConflict, "the repository changed during the request, try again")
	case errors.Is(err, createrepo.ErrNoOrg), errors.Is(err, objectstore.ErrNotFound):
		h.error(w, r, http.StatusNotFound, "not found")
	default:
		h.fail(w, r, err)
	}
}
