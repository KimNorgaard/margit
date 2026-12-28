package storageapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	// maxListed bounds the names that one list of all repositories looks up.
	maxListed = 500

	// maxLists and listLookups bound the manifests in memory, at 2 MiB each, and
	// the store requests that anonymous callers can cause.
	maxLists    = 4
	listLookups = 8

	// maxListedBranch bounds a default branch in the list, and so the size of the
	// whole list. Without it, a few repositories with names of 64 KiB would make the
	// list too large for its clients.
	maxListedBranch = 4 << 10
)

// listWait bounds the wait for a slot of h.lists. It is a variable, so tests can
// lower it.
var listWait = 5 * time.Second

// listAllRepos answers the repositories of all organizations that the caller may
// read. See docs/adr/0118-repository-list.md.
func (h *handler) listAllRepos(w http.ResponseWriter, r *http.Request, c *call) {
	// The route has no body fields, so decode refuses any field in a body. An unread
	// body would also hide from the server that the client has left.
	if r.ContentLength != 0 && !h.decode(w, r, &struct{}{}) {
		return
	}
	list, err := h.allRepos(r, c.principal)
	switch {
	case r.Context().Err() != nil:
		// The client is gone.
	case errors.Is(err, errBusy):
		h.Log.WarnContext(r.Context(), "storage api: repository list refused, no free slot", "route", r.Pattern)
		h.busy(w, r, "too many lists of all repositories on this server, try again later")
	case err != nil:
		h.fail(w, r, err)
	default:
		h.write(w, r, http.StatusOK, list)
	}
}

// allRepos makes the list while it holds a slot of h.lists, so a client that
// reads the answer slowly doesn't hold one. It returns errBusy if none came free
// within listWait.
func (h *handler) allRepos(r *http.Request, p authn.Principal) (*storageapiv1.HostRepositoryList, error) {
	timer := time.NewTimer(listWait)
	defer timer.Stop()
	select {
	case h.lists <- struct{}{}:
		defer func() { <-h.lists }()
	case <-timer.C:
		return nil, errBusy
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}

	claims, more, err := h.firstNames(r.Context())
	if err != nil {
		return nil, err
	}
	found := make([]*storageapiv1.Repository, len(claims))
	failed := make([]bool, len(claims))
	g, ctx := errgroup.WithContext(r.Context())
	g.SetLimit(listLookups)
	for i, n := range claims {
		g.Go(func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			id, snap, missing, lookupErr := h.lookup(r.WithContext(ctx), n.org, n.repo)
			// As for a single repository, one that can't be read is checked as private.
			ok, err := h.Authz.Check(ctx, p, authz.Read, authz.Resource{
				Org: n.org, Repo: n.repo, Public: manifest.Public(snap.Manifest.GetVisibility()),
			})
			switch {
			case err != nil:
				return err
			case ctx.Err() != nil:
				return ctx.Err()
			case missing:
				// A name listed but gone has nothing to show.
			case lookupErr != nil:
				// It could be public, so whoever asks, the list says that something is
				// missing.
				h.Log.ErrorContext(ctx, "storage api: repository left out of the list", "route", r.Pattern, "repo_id", id, "error", lookupErr)
				failed[i] = true
			case ok && len(snap.Manifest.GetDefaultBranch()) > maxListedBranch:
				h.Log.WarnContext(ctx, "storage api: repository with a long default branch left out of the list", "route", r.Pattern, "repo_id", id, "bytes", len(snap.Manifest.GetDefaultBranch()))
				failed[i] = true
			case ok:
				found[i] = toRepository(id, n.org, n.repo, snap)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}

	list := &storageapiv1.HostRepositoryList{Repositories: []storageapiv1.Repository{}, Incomplete: more}
	for i, repo := range found {
		if repo != nil {
			list.Repositories = append(list.Repositories, *repo)
		}
		list.Incomplete = list.Incomplete || failed[i]
	}
	return list, nil
}

type claimName struct{ org, repo string }

// firstNames returns the first maxListed names in key order, and whether more
// follow.
func (h *handler) firstNames(ctx context.Context) (claims []claimName, more bool, err error) {
	for e, err := range h.Store.List(ctx, "names/", "") {
		if err != nil {
			return nil, false, err
		}
		org, repo, _ := strings.Cut(strings.TrimPrefix(e.Key, "names/"), "/")
		if names.CheckOrg(org) != nil || names.CheckRepo(repo) != nil {
			continue
		}
		if len(claims) == maxListed {
			return claims, true, nil
		}
		claims = append(claims, claimName{org, repo})
	}
	return claims, false, nil
}
