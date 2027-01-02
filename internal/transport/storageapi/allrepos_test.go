package storageapi_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const allReposPath = "/-/api/v1/repos"

// allRepos returns the names in the list of all repositories, and whether it is
// incomplete.
func (e *env) allRepos(token string) (string, bool) {
	e.t.Helper()
	var l storageapiv1.HostRepositoryList
	r := e.do("GET", allReposPath, token, "")
	r.decode(e.t, http.StatusOK, &l)
	if !strings.Contains(string(r.body), `"repositories":[`) {
		e.t.Errorf("body %s has no list", r.body)
	}
	out := make([]string, 0, len(l.Repositories))
	for _, repo := range l.Repositories {
		out = append(out, repo.Org+"/"+repo.Name)
	}
	return strings.Join(out, " "), l.Incomplete
}

// claim adds a name for the repository id.
func (e *env) claim(org, name, id string) {
	e.t.Helper()
	b, err := names.Encode(&margitv1.NameClaim{SchemaVersion: names.SchemaVersion, RepoId: id})
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.s.Put(e.t.Context(), names.Key(org, name), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		e.t.Fatal(err)
	}
}

func TestListAllRepos(t *testing.T) {
	e := newEnv(t, builtin.New())
	if got, incomplete := e.allRepos(""); got != "" || incomplete {
		t.Errorf("empty bucket: %q, incomplete %t", got, incomplete)
	}
	for _, o := range []string{"acme", "hidden", "other"} {
		e.org(o)
	}
	e.repo("other", "x", true)
	e.repo("other", "y", false)
	e.repo("acme", "pub", true)
	e.repo("acme", "app", false)
	e.repo("acme", "lib", false)
	public := e.do("GET", allReposPath, "", "")
	e.repo("hidden", "secret", false)

	// The names come from names/ and nowhere else.
	e.s.Add(fake.Rule{Op: fake.OpList, Key: "names/"})
	e.s.Add(fake.Rule{Op: fake.OpList, Fault: fake.Fail(errors.New("listed outside names/"))})

	for token, want := range map[string]string{
		"":          "acme/pub other/x",
		"admin":     "acme/pub other/x",
		"appreader": "acme/app acme/pub other/x",
		"reader":    "acme/app acme/lib acme/pub other/x",
		"other":     "acme/pub other/x other/y",
	} {
		if got, incomplete := e.allRepos(token); got != want || incomplete {
			t.Errorf("%q: got %q, incomplete %t, want %q", token, got, incomplete, want)
		}
	}
	if r := e.do("GET", allReposPath, "", `{"org":"acme"}`); r.status != http.StatusBadRequest {
		t.Errorf("body with a field: status %d, want 400", r.status)
	}
	if r := e.do("GET", allReposPath, "nope", ""); r.status != http.StatusUnauthorized {
		t.Errorf("bad token: status %d, want 401", r.status)
	}

	// Another private repository changes nothing for a caller who can't read it.
	if got := e.do("GET", allReposPath, "", ""); !bytes.Equal(got.body, public.body) || got.header.Get("Link") != "" {
		t.Errorf("with a hidden repository: %s, want %s", got.body, public.body)
	}
}

func TestListAllReposBound(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	e.org("zoo")
	id := e.repo("acme", "app", false)
	last := e.repo("zoo", "last", true)
	for i := range storageapi.MaxListed - 2 {
		e.claim("acme", fmt.Sprintf("n%03d", i), id)
	}
	if got, incomplete := e.allRepos(""); got != "zoo/last" || incomplete {
		t.Errorf("%d names: %q, incomplete %t, want zoo/last and complete", storageapi.MaxListed, got, incomplete)
	}
	e.claim("zoo", "more", last)
	if got, incomplete := e.allRepos(""); got != "zoo/last" || !incomplete {
		t.Errorf("%d names: %q, incomplete %t, want zoo/last and incomplete", storageapi.MaxListed+1, got, incomplete)
	}
}

// A repository that can't be read is missing for every caller, and the list says
// so to every caller.
func TestListAllReposUnreadable(t *testing.T) {
	for _, public := range []bool{true, false} {
		for _, key := range []string{"names/acme/bad", "repos/%s/manifest", "repos/%s/wal/*"} {
			var log bytes.Buffer
			e := newEnvWith(t, builtin.New(), func(c *storageapi.Config) { c.Log = slog.New(slog.NewTextHandler(&log, nil)) })
			e.org("acme")
			e.repo("acme", "good", true)
			id := e.repo("acme", "bad", public)
			key := strings.ReplaceAll(key, "%s", id)
			e.s.Add(fake.Rule{Op: fake.OpGet, Key: key, Fault: fake.Fail(errors.New("store down"))})
			for _, token := range []string{"", "reader", "other"} {
				if got, incomplete := e.allRepos(token); got != "acme/good" || !incomplete {
					t.Errorf("%s, public %t, %q: got %q, incomplete %t, want acme/good and incomplete", key, public, token, got, incomplete)
				}
			}
			e.srv.Close()
			if n := strings.Count(log.String(), "repository left out of the list"); n != 3 {
				t.Errorf("%s: %d log lines, want one for each list: %s", key, n, log.String())
			}
		}
	}
}

func TestListAllReposFailures(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.s.Add(fake.Rule{Op: fake.OpList, Fault: fake.Fail(errors.New("store down"))})
	if r := e.do("GET", allReposPath, "", ""); r.status != http.StatusInternalServerError {
		t.Errorf("List error: status %d, want 500", r.status)
	}

	broken := newEnv(t, authz.Func(func(_ context.Context, _ authn.Principal, _ string, _ authz.Action, res authz.Resource) (bool, error) {
		if res.Repo == "b" {
			return false, errors.New("no decision")
		}
		return true, nil
	}))
	broken.org("acme")
	broken.repo("acme", "a", true)
	broken.repo("acme", "b", true)
	if r := broken.do("GET", allReposPath, "", ""); r.status != http.StatusInternalServerError || strings.Contains(string(r.body), "acme") {
		t.Errorf("Check error: status %d, want 500 without a list: %s", r.status, r.body)
	}
}

func TestListAllReposTurns(t *testing.T) {
	defer storageapi.SetListWait(20 * time.Millisecond)()
	started, release := make(chan struct{}), make(chan struct{})
	e := newEnv(t, authz.Func(func(context.Context, authn.Principal, string, authz.Action, authz.Resource) (bool, error) {
		started <- struct{}{}
		<-release
		return true, nil
	}))
	e.org("acme")
	e.repo("acme", "app", true)

	done := make(chan response, storageapi.MaxLists)
	for range storageapi.MaxLists {
		go func() { done <- e.do("GET", allReposPath, "", "") }()
		<-started
	}
	if r := e.do("GET", allReposPath, "", ""); r.status != http.StatusTooManyRequests || r.header.Get("Retry-After") != "10" {
		t.Errorf("one list too many: status %d, Retry-After %q, want 429 and 10", r.status, r.header.Get("Retry-After"))
	}

	// A list that waits gets the turn of one that ends.
	storageapi.SetListWait(time.Minute)
	go func() { done <- e.do("GET", allReposPath, "", "") }()
	select {
	case r := <-done:
		close(release)
		t.Fatalf("status %d while all turns are taken, want a wait", r.status)
	case <-time.After(50 * time.Millisecond):
	}
	release <- struct{}{}
	<-started
	close(release)
	for range storageapi.MaxLists + 1 {
		if r := <-done; r.status != http.StatusOK {
			t.Errorf("list with a turn: status %d, want 200", r.status)
		}
	}
}

// A client that doesn't read its answer holds no turn.
func TestListAllReposSlowClient(t *testing.T) {
	defer storageapi.SetListWait(20 * time.Millisecond)()
	e := newEnv(t, builtin.New())
	release := make(chan struct{})
	var wg sync.WaitGroup
	for range storageapi.MaxLists {
		w := &stuckWriter{httptest.NewRecorder(), make(chan struct{}), release}
		wg.Go(func() {
			e.srv.Config.Handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, allReposPath, nil))
		})
		<-w.writing
	}
	if r := e.do("GET", allReposPath, "", ""); r.status != http.StatusOK {
		t.Errorf("status %d, want 200 while others write", r.status)
	}
	close(release)
	wg.Wait()
}

// stuckWriter closes writing at the first write, which then waits for release.
type stuckWriter struct {
	*httptest.ResponseRecorder
	writing, release chan struct{}
}

// SetWriteDeadline is there for writedeadline.Handler.
func (w *stuckWriter) SetWriteDeadline(time.Time) error { return nil }

func (w *stuckWriter) Write(b []byte) (int, error) {
	close(w.writing)
	<-w.release
	return w.ResponseRecorder.Write(b)
}

func TestListAllReposLookups(t *testing.T) {
	var running, most atomic.Int64
	e := newEnv(t, authz.Func(func(context.Context, authn.Principal, string, authz.Action, authz.Resource) (bool, error) {
		n := running.Add(1)
		defer running.Add(-1)
		for old := most.Load(); n > old && !most.CompareAndSwap(old, n); old = most.Load() {
		}
		time.Sleep(5 * time.Millisecond)
		return true, nil
	}))
	e.org("acme")
	id := e.repo("acme", "app", true)
	for i := range 4 * storageapi.ListLookups {
		e.claim("acme", fmt.Sprintf("n%02d", i), id)
	}
	e.allRepos("")
	if n := most.Load(); n < 2 || n > storageapi.ListLookups {
		t.Errorf("%d lookups at once, want 2 to %d", n, storageapi.ListLookups)
	}
}

// Names that can't be served, or whose claim is gone, are no sign of damage.
func TestListAllReposSkipped(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	id := e.repo("acme", "app", true)
	e.claim("acme", "gone", id)
	e.claim("acme", "UPPER", id)
	e.claim("api", "reserved", id)
	e.s.Add(fake.Rule{Op: fake.OpGet, Key: "names/acme/gone", Fault: fake.Fail(objectstore.ErrNotFound)})
	if got, incomplete := e.allRepos(""); got != "acme/app" || incomplete {
		t.Errorf("got %q, incomplete %t, want acme/app and complete", got, incomplete)
	}
}

// One long default branch leaves out its own repository only, for the callers who
// may read it.
func TestListAllReposLongBranch(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	e.repo("acme", "app", true)
	for name, n := range map[string]int{"fits": storageapi.MaxListedBranch, "long": storageapi.MaxListedBranch + 1} {
		branch := "refs/heads/" + strings.Repeat("a", n-len("refs/heads/"))
		if r := e.do("POST", "/-/api/v1/orgs/acme/repos", "acmeadmin", `{"name":"`+name+`","default_branch":"`+branch+`"}`); r.status != http.StatusCreated {
			t.Fatalf("create %s: status %d: %s", name, r.status, r.body)
		}
	}
	if got, incomplete := e.allRepos("reader"); got != "acme/app acme/fits" || !incomplete {
		t.Errorf("reader: got %q, incomplete %t, want acme/app acme/fits and incomplete", got, incomplete)
	}
	if got, incomplete := e.allRepos(""); got != "acme/app" || incomplete {
		t.Errorf("anonymous: got %q, incomplete %t, want acme/app and complete", got, incomplete)
	}
}

// Lookups that end because the client left aren't read errors.
func TestListAllReposClientGone(t *testing.T) {
	var log bytes.Buffer
	e := newEnvWith(t, builtin.New(), func(c *storageapi.Config) { c.Log = slog.New(slog.NewTextHandler(&log, nil)) })
	e.org("acme")
	e.repo("acme", "app", true)
	e.s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/manifest", Fault: fake.Delay(time.Minute)})

	for _, body := range []string{"", "{}"} {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		t.Cleanup(cancel)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.srv.URL+allReposPath, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if resp, err := e.srv.Client().Do(req); err == nil {
			_ = resp.Body.Close()
			t.Fatalf("body %q: status %d, want no answer", body, resp.StatusCode)
		}
	}

	// Close waits for the handlers.
	start := time.Now()
	e.srv.Close()
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("the lookups went on for %s", d)
	}
	if log.Len() > 0 {
		t.Errorf("logged %s", log.String())
	}
}
