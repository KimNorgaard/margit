package webui_test

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// repoTabs returns the tabs of a page, or "" if it has none.
func repoTabs(body string) string {
	_, tabs, _ := strings.Cut(body, `<nav class="tabs"`)
	tabs, _, _ = strings.Cut(tabs, "</nav>")
	return tabs
}

func TestTabs(t *testing.T) {
	e, _ := newReviewersEnv(t)
	for i := range e.store.private.repos {
		e.store.private.repos[i].Id = testRepository
	}
	l := &listingStore{repository: testRepository, keys: map[string]string{}}
	e.auth.ListReviewer, e.auth.WithdrawReviewer = l.change("list", true), l.change("withdraw", false)
	pod := e.pullPod(e.pulls)
	current := regexp.MustCompile(`<a href="[^"]*" aria-current="page">([^<]*)</a>`)

	const v1 = "?ref=refs%2Ftags%2Fv1"
	for target, tt := range map[string]struct {
		tab   string
		links []string
	}{
		"/acme/app":                     {"Files", []string{"/acme/app", "/acme/app/commits/"}},
		"/acme/app/tree/" + v1:          {"Files", []string{"/acme/app/tree/" + v1, "/acme/app/commits/" + v1, "/acme/app/branches/" + v1}},
		"/acme/app/blob/README.md":      {"Files", []string{"/acme/app/commits/README.md?ref=refs%2Fheads%2Fmain&amp;view=blob"}},
		"/acme/app/commits/":            {"History", []string{"/acme/app"}},
		"/acme/app/commit/" + oid(1):    {"History", []string{"/acme/app/tree/?ref=" + oid(1), "/acme/app/tags/?ref=" + oid(1)}},
		"/acme/app/branches/src" + v1:   {"Branches", []string{"/acme/app/tree/" + v1, "/acme/app/commits/src" + v1}},
		"/acme/app/tags/x?view=file":    {"Tags", []string{"/acme/app/commits/x?ref=refs%2Fheads%2Fmain&amp;view=blob"}},
		"/acme/app/branches/?view=file": {"Branches", []string{"/acme/app/commits/"}},
		"/acme/empty":                   {"Files", []string{"/acme/empty", "/acme/empty/commits/"}},
		"/acme/secret/pulls":            {"Pull requests", []string{"/acme/secret", "/acme/secret/branches/", "/acme/secret/tags/"}},
		secretPull:                      {"Pull requests", nil},
		reviewersPath:                   {"Pull requests", nil},
		listingPath:                     {"Pull requests", nil},
	} {
		w, body := e.b.get(t, pod, target)
		tabs := repoTabs(body)
		if m := current.FindAllStringSubmatch(tabs, -1); w.Code != http.StatusOK || len(m) != 1 || m[0][1] != tt.tab {
			t.Errorf("%s: status %d, current tabs %q, want %q", target, w.Code, m, tt.tab)
		}
		for _, link := range tt.links {
			contains(t, tabs, `<a href="`+link+`"`)
		}
	}

	// These pages belong to no repository, or say nothing about one.
	for _, target := range []string{"/", "/acme", "/acme/missing", "/acme/app/tree/nope"} {
		if _, body := e.b.get(t, pod, target); repoTabs(body) != "" {
			t.Errorf("%s has tabs:\n%s", target, body)
		}
	}
}
