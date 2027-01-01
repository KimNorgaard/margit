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
	current := regexp.MustCompile(`<a href="[^"]*" aria-current="(?:page|true)">([^<]*)</a>`)

	const v1 = "?ref=refs%2Ftags%2Fv1"
	for target, tt := range map[string]struct{ tab, files string }{
		"/acme/app":                   {"Files", "/acme/app"},
		"/acme/app/tree/" + v1:        {"Files", "/acme/app/tree/" + v1},
		"/acme/app/blob/README.md":    {"Files", "/acme/app"},
		"/acme/app/commits/":          {"Files", "/acme/app"},
		"/acme/app/commit/" + oid(1):  {"Files", "/acme/app/tree/?ref=" + oid(1)},
		"/acme/app/branches/src" + v1: {"Files", "/acme/app/tree/" + v1},
		"/acme/app/tags/x?view=file":  {"Files", "/acme/app"},
		"/acme/app/compare":           {"Files", "/acme/app"},
		"/acme/empty":                 {"Files", "/acme/empty"},
		"/acme/secret/pulls":          {"Pull requests", "/acme/secret"},
		secretPull:                    {"Pull requests", "/acme/secret"},
		reviewersPath:                 {"Pull requests", "/acme/secret"},
		listingPath:                   {"Pull requests", "/acme/secret"},
	} {
		w, body := e.b.get(t, pod, target)
		tabs := repoTabs(body)
		if m := current.FindAllStringSubmatch(tabs, -1); w.Code != http.StatusOK || len(m) != 1 || m[0][1] != tt.tab {
			t.Errorf("%s: status %d, current tabs %q, want %q", target, w.Code, m, tt.tab)
		}
		contains(t, tabs, `<a href="`+tt.files+`"`)
	}

	// These pages belong to no repository, or say nothing about one.
	for _, target := range []string{"/", "/acme", "/acme/missing", "/acme/app/tree/nope"} {
		if _, body := e.b.get(t, pod, target); repoTabs(body) != "" {
			t.Errorf("%s has tabs:\n%s", target, body)
		}
	}

	// Settings needs no collaboration.
	_, body := get(t, start(t, newStorage()), "/acme/app")
	tabs := repoTabs(body)
	contains(t, tabs, `<a href="/acme/app/settings/branch-protection">Settings</a>`)
	if strings.Contains(tabs, "Pull requests") {
		t.Errorf("a link to pull requests without them:\n%s", tabs)
	}
}
