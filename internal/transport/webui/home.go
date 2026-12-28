package webui

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// maxHomes bounds the front pages that hold a page slot, because each one waits for a
// list that can be slow. The other slots stay free for the pages of repositories.
const maxHomes = 4

// homeWait bounds the wait for the list of repositories. It is a variable, so tests can
// lower it.
var homeWait = 10 * time.Second

// homePage is what the front page has besides its list.
type homePage struct {
	// ByName shows the form that asks for the name of an organization, and Note says
	// why the list doesn't do.
	ByName bool
	Note   string
}

// repoList is the list of repositories on the front page and on the page of an
// organization, with a field that filters it.
type repoList struct {
	Groups []repoGroup

	// NoMatch is set if the search text hides every repository.
	NoMatch bool
}

// repoGroup is an organization in a list. The search text hides rows, and the script
// shows them again when the text changes.
type repoGroup struct {
	Org    string
	Hidden bool
	Repos  []repoRow
}

// repoRow is a repository in a list. Match is the text that the filter looks in.
type repoRow struct {
	Name, Match     string
	Private, Hidden bool
}

// home shows the repositories of all organizations. Without that list it asks for the
// name of an organization, so a storage server that is slow, busy or older doesn't keep
// visitors out. See docs/adr/0118-repository-list.md.
func (h *handler) home(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	v := &view{Template: "home", Title: "Repositories", Query: strings.TrimSpace(q.Get("org")), Search: q.Get("q"), Home: &homePage{ByName: true}}
	switch {
	case v.Query == "":
	case !orgName.MatchString(v.Query) || v.Query == reservedOrg:
		v.Message = "Use 1 to 39 lowercase letters, digits and hyphens. The name can't start or end with a hyphen. The name api is reserved."
		h.render(w, r, http.StatusBadRequest, v)
		return
	default:
		w.Header().Set("Location", "/"+v.Query)
		w.WriteHeader(http.StatusSeeOther)
		return
	}

	release, ok := h.homeSlot()
	defer release()
	var list *storageapiv1.HostRepositoryList
	err := errBusy
	if ok {
		list, err = h.allRepos(r)
	}
	switch {
	case r.Context().Err() != nil:
		return // The browser is gone.
	case errors.Is(err, errSession):
		h.fail(w, r, err)
		return
	case statusCode(err) == http.StatusNotFound && !errors.Is(err, errUnavailable):
		// Storage is older than the list. A 404 for the session means something else.
	case err != nil:
		h.log.WarnContext(r.Context(), "list repositories", "route", r.Pattern, "error", err)
		v.Home.Note = "The list of repositories can't be shown right now. Enter the name of an organization, or try again later."
	default:
		v.Home = &homePage{ByName: list.Incomplete}
		if list.Incomplete {
			v.Home.Note = "This list is incomplete. Enter the name of an organization to see its repositories."
		}
		v.Listed = newRepoList(list.Repositories, v.Search, func(r storageapiv1.Repository) string { return r.Org + "/" + r.Name })
	}
	h.render(w, r, http.StatusOK, v)
}

// homeSlot takes a slot for a front page and one for a page, without a wait. release
// frees what it took.
func (h *handler) homeSlot() (release func(), ok bool) {
	select {
	case h.homes <- struct{}{}:
	default:
		return func() {}, false
	}
	select {
	case h.pages <- struct{}{}:
		return func() { <-h.pages; <-h.homes }, true
	default:
		return func() { <-h.homes }, false
	}
}

// allRepos reads the list as the visitor. It returns errSession if storage refuses the
// session, and never the list for anonymous visitors in its place.
func (h *handler) allRepos(r *http.Request) (*storageapiv1.HostRepositoryList, error) {
	ctx, cancel := context.WithTimeout(r.Context(), homeWait)
	defer cancel()
	visitor, err := h.authenticate(ctx, r)
	if err != nil {
		return nil, err
	}
	list, err := visitor.client.ListAllRepos(ctx)
	if visitor != h && statusCode(err) == http.StatusUnauthorized {
		return nil, errSession
	}
	return list, err
}

// newRepoList groups repos by organization, and hides those without search in the text
// that match returns. It sorts repos.
func newRepoList(repos []storageapiv1.Repository, search string, match func(storageapiv1.Repository) string) *repoList {
	l := &repoList{NoMatch: len(repos) > 0}
	search = strings.ToLower(search)

	// The order of the bucket puts a-b before a.
	slices.SortStableFunc(repos, func(a, b storageapiv1.Repository) int { return cmp.Compare(a.Org, b.Org) })
	for _, repo := range repos {
		if n := len(l.Groups); n == 0 || l.Groups[n-1].Org != repo.Org {
			l.Groups = append(l.Groups, repoGroup{Org: repo.Org, Hidden: true})
		}
		g := &l.Groups[len(l.Groups)-1]
		row := repoRow{Name: repo.Name, Match: match(repo), Private: repo.Visibility != storageapiv1.Public}
		row.Hidden = !strings.Contains(row.Match, search)
		g.Repos = append(g.Repos, row)
		g.Hidden = g.Hidden && row.Hidden
		l.NoMatch = l.NoMatch && row.Hidden
	}
	return l
}
