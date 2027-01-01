package webui_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/transport/webui"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	waitingFailed  = "The pull requests that wait for you can't be shown right now."
	waitingMissing = "Pull requests can be missing from this list."
)

// waitingEnv is a signed-in browser in front of a forge that finds prs.
type waitingEnv struct {
	*authEnv
	pod   http.Handler
	b     browser
	prs   []webui.WaitingPull
	err   error
	slow  bool
	calls int
}

func newWaitingEnv(t *testing.T) *waitingEnv {
	t.Helper()
	e := &waitingEnv{authEnv: newAuthEnv(t), b: browser{}}
	for _, s := range []*storage{e.store.public, e.store.private} {
		s.listsAll = true
		for i := range s.repos {
			s.repos[i].Id = "id-" + s.repos[i].Name
		}
	}
	e.auth.WaitingPulls = func(ctx context.Context, _ *client.Client, limit int) ([]webui.WaitingPull, error) {
		e.calls++
		if e.slow {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return e.prs[:min(len(e.prs), limit)], e.err
	}
	e.pod = e.authEnv.pod(e.auth)
	e.signIn(t, e.b)
	return e
}

// add adds n pull requests of a repository, the first of which is number 0.
func (e *waitingEnv) add(repo string, n int) {
	for i := range n {
		e.prs = append(e.prs, webui.WaitingPull{RepositoryID: "id-" + repo, ID: fmt.Sprintf("%s-%d", repo, i), Title: fmt.Sprintf("Change %d of %s", i, repo), CreatedAt: time.Now().Add(-49 * time.Hour)})
	}
}

// section returns the section of the front page, and "" if there is none. It checks
// that the page still lists the repositories.
func (e *waitingEnv) section(t *testing.T) string {
	t.Helper()
	w, body := e.b.get(t, e.pod, "/")
	if w.Code != http.StatusOK || len(shown(body)) != 3 {
		t.Errorf("status %d, repositories %q, want three", w.Code, shown(body))
	}
	_, rest, _ := strings.Cut(body, `<section class="waiting">`)
	section, _, _ := strings.Cut(rest, "</section>")
	return section
}

func TestWaitingSection(t *testing.T) {
	e := newWaitingEnv(t)
	if got := e.section(t); got != "" || e.calls != 1 {
		t.Errorf("nothing waits: %d calls, section %q", e.calls, got)
	}

	e.add("secret", 5)
	e.prs[0].Title = "<b>\u202e"
	got := e.section(t)
	contains(t, got, `<h2>Waiting for you</h2>`, `<a href="/acme/secret/pulls/secret-0"><bdi>&lt;b&gt;`, `<a href="/acme/secret/pulls/secret-4"><bdi>Change 4 of secret</bdi></a>`, "acme/secret · ", "2 days ago")
	if strings.Contains(got, "<details") || strings.Contains(got, "\u202e") || strings.Contains(got, waitingMissing) {
		t.Errorf("five pull requests:\n%s", got)
	}

	// A repository that the visitor can't read, or that isn't the same any more,
	// leaves no trace.
	e.add("gone", 3)
	if after := e.section(t); after != got {
		t.Errorf("with an unreadable repository:\n%s\nwant:\n%s", after, got)
	}
	e.add("app", 2)
	first, rest, ok := strings.Cut(e.section(t), "<details><summary>Show all 7</summary>")
	if !ok || strings.Count(first, "<li>") != 5 || strings.Count(rest, "<li>") != 2 || !strings.Contains(rest, "/acme/app/pulls/app-1") {
		t.Errorf("seven pull requests:\n%s%s", first, rest)
	}
	e.prs = e.prs[5:8]
	if got := e.section(t); got != "" {
		t.Errorf("only unreadable ones: %q", got)
	}
}

func TestWaitingMissing(t *testing.T) {
	e := newWaitingEnv(t)
	e.add("app", 100)
	if got := e.section(t); strings.Count(got, "<li>") != 100 || strings.Contains(got, waitingMissing) {
		t.Errorf("100: %d rows, %v", strings.Count(got, "<li>"), strings.Contains(got, waitingMissing))
	}
	e.add("app", 1)
	if got := e.section(t); strings.Count(got, "<li>") != 100 || !strings.Contains(got, waitingMissing) {
		t.Errorf("101: %d rows, %v", strings.Count(got, "<li>"), strings.Contains(got, waitingMissing))
	}

	// Only a visitor with an assignment learns that the list of repositories matters.
	e.store.private.incomplete, e.prs = true, nil
	if got := e.section(t); got != "" {
		t.Errorf("incomplete without an assignment: %q", got)
	}
	e.add("gone", 1)
	if got := e.section(t); !strings.Contains(got, waitingMissing) || strings.Contains(got, "<li>") || strings.Contains(got, "gone") {
		t.Errorf("incomplete with an unreadable one: %q", got)
	}
}

func TestWaitingFailed(t *testing.T) {
	defer webui.SetWaitingWait(20 * time.Millisecond)()
	e := newWaitingEnv(t)
	e.add("app", 1)
	e.err = errors.New("the database failed")
	if got := e.section(t); !strings.Contains(got, waitingFailed) || strings.Contains(got, "<li>") || !strings.Contains(e.logs.String(), "the database failed") {
		t.Errorf("failed: %q, log %s", got, e.logs.String())
	}
	e.err, e.slow = nil, true
	if got := e.section(t); !strings.Contains(got, waitingFailed) {
		t.Errorf("slow: %q", got)
	}
	e.slow = false

	// Without the repositories, nobody has checked access.
	e.store.private.listsAll = false
	if w, body := e.b.get(t, e.pod, "/"); w.Code != http.StatusOK || !strings.Contains(body, orgForm) || !strings.Contains(body, waitingFailed) || strings.Contains(body, "Change 0") {
		t.Errorf("no repositories: status %d\n%s", w.Code, body)
	}
	e.prs = nil
	if _, body := e.b.get(t, e.pod, "/"); strings.Contains(body, waitingFailed) {
		t.Errorf("no repositories and nothing waits:\n%s", body)
	}

	e.err = refused(http.StatusUnauthorized)
	if w, body := e.b.get(t, e.pod, "/"); w.Code != http.StatusUnauthorized || strings.Contains(body, "acme") {
		t.Errorf("ended session: status %d\n%s", w.Code, body)
	}
}

func TestWaitingAccessAfterRead(t *testing.T) {
	e := newWaitingEnv(t)
	e.add("secret", 1)
	read := e.auth.WaitingPulls
	e.auth.WaitingPulls = func(ctx context.Context, c *client.Client, limit int) ([]webui.WaitingPull, error) {
		prs, err := read(ctx, c, limit)

		// The visitor loses access while the database answers.
		e.store.mu.Lock()
		defer e.store.mu.Unlock()
		e.store.private.repos = []storageapiv1.Repository{e.store.private.repos[0]}
		return prs, err
	}
	_, body := e.b.get(t, e.authEnv.pod(e.auth), "/")
	if len(shown(body)) != 1 || strings.Contains(body, "secret") || strings.Contains(body, "Waiting for you") {
		t.Errorf("after losing access:\n%s", body)
	}
}

func TestWaitingAnonymous(t *testing.T) {
	e := newWaitingEnv(t)
	e.add("app", 1)
	if _, body := (browser{}).get(t, e.pod, "/"); strings.Contains(body, "Waiting for you") || e.calls != 0 {
		t.Errorf("without a session: %d calls\n%s", e.calls, body)
	}

	// The forge has no pull requests in the browser.
	if _, body := e.b.get(t, e.pods[0], "/"); strings.Contains(body, "Waiting for you") || len(shown(body)) != 3 {
		t.Errorf("without pull requests:\n%s", body)
	}
}

// Without a slot nothing is read, and only a signed-in visitor hears about pull requests.
func TestWaitingBusy(t *testing.T) {
	e := newWaitingEnv(t)
	started, release := make(chan struct{}, webui.MaxHomes), make(chan struct{})
	var group sync.WaitGroup
	for range webui.MaxHomes {
		group.Go(func() {
			e.pod.ServeHTTP(slowReader{httptest.NewRecorder(), started, release}, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
		})
	}
	for range webui.MaxHomes {
		<-started
	}
	_, signedIn := e.b.get(t, e.pod, "/")
	_, anonymous := (browser{}).get(t, e.pod, "/")
	close(release)
	group.Wait()
	if !strings.Contains(signedIn, orgForm) || !strings.Contains(signedIn, waitingFailed) || e.calls != 0 {
		t.Errorf("signed in: %d calls\n%s", e.calls, signedIn)
	}
	if !strings.Contains(anonymous, orgForm) || strings.Contains(anonymous, waitingFailed) {
		t.Errorf("anonymous:\n%s", anonymous)
	}
}

func TestWaitingUnavailable(t *testing.T) {
	e := newWaitingEnv(t)
	e.add("gone", 1)
	e.prs[0].Unavailable = true
	if got := e.section(t); got != "" {
		t.Errorf("unreadable: %q", got)
	}
	e.add("secret", 1)
	e.prs[1].Unavailable = true
	e.add("app", 1)
	got := e.section(t)
	contains(t, got, waitingMissing, "Change 0 of app")
	if strings.Contains(got, "secret") || strings.Contains(got, "gone") {
		t.Errorf("unavailable: %s", got)
	}
}
