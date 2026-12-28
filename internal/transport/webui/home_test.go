package webui_test

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/transport/webui"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const orgForm = `<form class="home"`

var shownRow = regexp.MustCompile(`<li data-name="[^"]*"><a href="/([^"]*)">`)

// shown returns the repositories that a page lists without the ones that it hides.
func shown(body string) []string {
	rows := shownRow.FindAllStringSubmatch(body, -1)
	names := make([]string, 0, len(rows))
	for _, m := range rows {
		names = append(names, m[1])
	}
	return names
}

func otherRepo(org, name string, v storageapiv1.RepositoryVisibility) storageapiv1.Repository {
	r := repo(name, v)
	r.Org = org
	return r
}

func TestHome(t *testing.T) {
	s := newStorage()
	s.listsAll = true
	// The bucket's order, in which acme-labs comes before acme.
	s.repos = slices.Insert(s.repos, 0, otherRepo("acme-labs", "app", storageapiv1.Public))
	s.repos = append(s.repos, otherRepo("hidden", "x", storageapiv1.Private))
	h := start(t, s)

	for query, want := range map[string][]string{
		"":              {"acme/app", "acme/empty", "acme-labs/app"},
		"?q=":           {"acme/app", "acme/empty", "acme-labs/app"},
		"?q=EMP":        {"acme/empty"},
		"?q=labs%2Fa":   {"acme-labs/app"},
		"?q=%3Cscript":  nil,
		"?q=hidden":     nil,
		"?org=&q=empty": {"acme/empty"},
	} {
		w, body := get(t, h, "/"+query)
		if got := shown(body); w.Code != http.StatusOK || !slices.Equal(got, want) {
			t.Errorf("%q: status %d, repositories %q, want %q", query, w.Code, got, want)
		}
		if none := strings.Contains(body, "No name in this list matches."); none != (want == nil) {
			t.Errorf("%q: says that nothing matches: %v", query, none)
		}
		// Each organization with a match has a heading, and the others are hidden.
		for _, org := range []string{"acme", "acme-labs"} {
			match := slices.ContainsFunc(want, func(n string) bool { return strings.HasPrefix(n, org+"/") })
			if got := strings.Contains(body, `<section><h2><a href="/`+org+`">`); got != match {
				t.Errorf("%q: shows a heading for %s: %v, want %v", query, org, got, match)
			}
		}
		for _, bad := range []string{orgForm, "secret", "hidden/", "<script"} {
			if strings.Contains(body, bad) {
				t.Errorf("%q: %q in:\n%s", query, bad, body)
			}
		}
	}

	s.repos = nil
	if _, body := get(t, h, "/"); !strings.Contains(body, "There are no public repositories.") || strings.Contains(body, orgForm) {
		t.Errorf("without repositories:\n%s", body)
	}
}

// Without a complete list, the page still leads to the repositories.
func TestHomeWithoutList(t *testing.T) {
	const incomplete, failed = "This list is incomplete.", "The list of repositories can&#39;t be shown right now."
	for name, tt := range map[string]struct {
		change func(*storage)
		note   string
		listed bool
	}{
		"incomplete":    {func(s *storage) { s.listsAll, s.incomplete = true, true }, incomplete, true},
		"nothing found": {func(s *storage) { s.listsAll, s.incomplete, s.repos = true, true, nil }, incomplete, false},
		"older storage": {func(*storage) {}, "", false},
		"busy":          {func(s *storage) { s.status = http.StatusTooManyRequests }, failed, false},
		"broken":        {func(s *storage) { s.status = http.StatusInternalServerError }, failed, false},
		"slow":          {func(s *storage) { s.listsAll, s.slow = true, time.Minute }, failed, false},
	} {
		t.Run(name, func(t *testing.T) {
			if name == "slow" {
				defer webui.SetHomeWait(20 * time.Millisecond)()
			}
			s := newStorage()
			tt.change(s)
			w, body := get(t, start(t, s), "/")
			if w.Code != http.StatusOK || !strings.Contains(body, orgForm) || len(shown(body)) > 0 != tt.listed {
				t.Errorf("status %d, want 200 and the form:\n%s", w.Code, body)
			}
			for _, note := range []string{incomplete, failed} {
				if got := strings.Contains(body, note); got != (note == tt.note) {
					t.Errorf("says %q: %v", note, got)
				}
			}
			if strings.Contains(body, "There are no") || strings.Contains(body, "storage detail") {
				t.Errorf("a wrong reason in:\n%s", body)
			}
		})
	}
}

func TestHomeSession(t *testing.T) {
	e := newAuthEnv(t)
	e.store.public.listsAll, e.store.private.listsAll = true, true
	if _, body := (browser{}).get(t, e.pods[0], "/"); strings.Contains(body, "acme/secret") || !strings.Contains(body, "/-/login") {
		t.Errorf("without a session:\n%s", body)
	}
	b := browser{}
	e.signIn(t, b)
	want := []string{"acme/app", "acme/empty", "acme/secret"}
	if _, body := b.get(t, e.pods[0], "/"); !slices.Equal(shown(body), want) || !strings.Contains(body, `<span class="tag">Private</span>`) {
		t.Errorf("signed in: %q, want %q", shown(body), want)
	}

	// A session that can't be checked gives no list, not even the public one.
	// Storage without session routes answers 404.
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusNotFound} {
		e.store.status = status
		if w, body := b.get(t, e.pods[0], "/"); w.Code != http.StatusOK || !strings.Contains(body, orgForm) || !strings.Contains(body, "right now") || len(shown(body)) > 0 {
			t.Errorf("sessions answer %d: status %d:\n%s", status, w.Code, body)
		}
	}
	e.store.status = 0

	for name, end := range map[string]func(){
		"token refused": func() { e.store.tokenRevoked = true },
		"session ended": func() {
			for id := range e.store.digests {
				e.store.ended[id] = true
			}
		},
	} {
		e.store.tokenRevoked = false
		end()
		if w, body := b.get(t, e.pods[0], "/"); w.Code != http.StatusUnauthorized || strings.Contains(body, "acme") {
			t.Errorf("%s: status %d, want 401 without a list:\n%s", name, w.Code, body)
		}
	}
}

// Front pages can't take the slots of the other pages, and always have an answer.
func TestHomeSlots(t *testing.T) {
	s := newStorage()
	s.listsAll = true
	h := start(t, s)
	hold := func(target string, n int) (release func()) {
		started, stop := make(chan struct{}, n), make(chan struct{})
		var group sync.WaitGroup
		for range n {
			group.Go(func() {
				h.ServeHTTP(slowReader{httptest.NewRecorder(), started, stop}, httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil))
			})
		}
		for range n {
			<-started
		}
		return func() { close(stop); group.Wait() }
	}
	check := func(when string, listed bool) {
		t.Helper()
		w, body := get(t, h, "/")
		if w.Code != http.StatusOK || len(shown(body)) > 0 != listed || strings.Contains(body, orgForm) == listed {
			t.Errorf("%s: status %d, want the list: %v\n%s", when, w.Code, listed, body)
		}
	}

	release := hold("/", webui.MaxHomes)
	check("all front pages taken", false)
	if w, _ := get(t, h, "/acme"); w.Code != http.StatusOK {
		t.Errorf("another page: status %d, want 200", w.Code)
	}
	release()
	check("after the front pages", true)

	release = hold("/acme", 16)
	for range webui.MaxHomes {
		check("all pages taken", false)
	}
	release()
	check("after the pages", true)
}

func TestOrgFilter(t *testing.T) {
	h := start(t, newStorage())
	for query, want := range map[string][]string{
		"": {"acme/app", "acme/empty"}, "?q=PP": {"acme/app"},
		// The name of the organization is in no row.
		"?q=acme": nil,
	} {
		w, body := get(t, h, "/acme"+query)
		if got := shown(body); w.Code != http.StatusOK || !slices.Equal(got, want) {
			t.Errorf("%q: status %d, repositories %q, want %q", query, w.Code, got, want)
		}
		contains(t, body, `<div class="overview"><form action="/acme" method="get">`)
	}
}
