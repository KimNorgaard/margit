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

// maxWaiting is the number of waiting pull requests that the front page checks, and
// firstWaiting the number that it shows before the visitor asks for the rest.
const (
	maxWaiting   = 100
	firstWaiting = 5
)

// waitingWait bounds the time to find the pull requests that wait. It is part of
// homeWait.
var waitingWait = 2 * time.Second

// homePage is what the front page has besides its list.
type homePage struct {
	// ByName shows the form that asks for the name of an organization, and Note says
	// why the list doesn't do.
	ByName bool
	Note   string

	// Waiting is nil if there is nothing to say about pull requests.
	Waiting *waitingList
}

// waitingList is the section with the pull requests that wait for the visitor.
type waitingList struct {
	First, Rest []waitingRow

	// Failed means that the pull requests couldn't be read, and Missing that there can
	// be more than the rows.
	Failed, Missing bool
}

// Len is the number of rows.
func (l *waitingList) Len() int { return len(l.First) + len(l.Rest) }

type waitingRow struct{ Title, URL, Repo, Date, Age string }

// homeData is what the front page reads. The pull requests are those of the visitor in
// all repositories, also in ones that they can't read.
type homeData struct {
	list       *storageapiv1.HostRepositoryList
	waiting    []WaitingPull
	waitingErr error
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
	var data homeData
	err := errBusy
	if ok {
		data, err = h.readHome(r)
	} else if s, _ := h.session(r); s != nil && h.auth.WaitingPulls != nil {
		data.waitingErr = errBusy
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
		list := data.list
		v.Home = &homePage{ByName: list.Incomplete}
		if list.Incomplete {
			v.Home.Note = "This list is incomplete. Enter the name of an organization to see its repositories."
		}
		v.Listed = newRepoList(list.Repositories, v.Search, func(r storageapiv1.Repository) string { return r.Org + "/" + r.Name })
	}
	if data.waitingErr != nil {
		h.log.WarnContext(r.Context(), "list waiting pull requests", "route", r.Pattern, "error", data.waitingErr)
	}
	v.Home.Waiting = v.waiting(data)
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

// readHome reads the front page as the visitor. It returns errSession if storage refuses
// the session, and never the list for anonymous visitors in its place.
//
// The repositories come last, because they are also the check that the visitor may read
// those of the pull requests.
func (h *handler) readHome(r *http.Request) (homeData, error) {
	ctx, cancel := context.WithTimeout(r.Context(), homeWait)
	defer cancel()
	visitor, err := h.authenticate(ctx, r)
	if err != nil {
		return homeData{}, err
	}
	var data homeData
	if visitor.signedIn && h.auth.WaitingPulls != nil {
		waitCtx, cancel := context.WithTimeout(ctx, waitingWait)
		data.waiting, data.waitingErr = h.auth.WaitingPulls(waitCtx, visitor.client, maxWaiting+1)
		cancel()
		if statusCode(data.waitingErr) == http.StatusUnauthorized {
			return homeData{}, errSession
		}
	}
	data.list, err = visitor.client.ListAllRepos(ctx)
	if visitor.signedIn && statusCode(err) == http.StatusUnauthorized {
		return homeData{}, errSession
	}
	return data, err
}

// waiting returns the section with the pull requests in data whose repository is in its
// list, and nil for no section.
func (v *view) waiting(data homeData) *waitingList {
	switch {
	case data.waitingErr != nil:
		return &waitingList{Failed: true}
	case len(data.waiting) == 0:
		return nil
	case data.list == nil:
		return &waitingList{Failed: true}
	}
	repos := make(map[string]*storageapiv1.Repository, len(data.list.Repositories))
	for i := range data.list.Repositories {
		repos[data.list.Repositories[i].Id] = &data.list.Repositories[i]
	}
	l := &waitingList{Missing: data.list.Incomplete || len(data.waiting) > maxWaiting}
	now := time.Now()
	for _, pr := range data.waiting[:min(len(data.waiting), maxWaiting)] {
		repo := repos[pr.RepositoryID]
		if repo == nil {
			continue
		}
		if pr.Unavailable {
			l.Missing = true
			continue
		}
		opened := pr.CreatedAt.Unix()
		row := waitingRow{Title: v.title(pr.Title), URL: pullURL(repo, pr.ID), Repo: repo.Org + "/" + repo.Name, Date: date(opened, ""), Age: age(now, opened)}
		if len(l.First) < firstWaiting {
			l.First = append(l.First, row)
		} else {
			l.Rest = append(l.Rest, row)
		}
	}
	if l.Len() == 0 && !l.Missing {
		return nil
	}
	return l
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
