package smarthttp_test

import (
	"crypto/rand"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/transport/smarthttp"
)

// refs returns the manifest's refs.
func (e *env) refs() map[string]string {
	e.t.Helper()
	snap, err := manifest.Read(e.t.Context(), e.s, e.id)
	if err != nil {
		e.t.Fatal(err)
	}
	refs := map[string]string{}
	for _, r := range snap.Manifest.GetRefs() {
		refs[string(r.GetName())] = r.GetOid()
	}
	return refs
}

// work clones url into a new working repository.
func work(t *testing.T, url string, args ...string) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "work")
	git(t, "", append(append([]string{"clone", "-q"}, args...), url, dst)...)
	return dst
}

func commitFile(t *testing.T, dir, name string, content []byte) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", name)
	git(t, dir, "commit", "-q", "-m", name)
	return git(t, dir, "rev-parse", "HEAD")
}

func TestPush(t *testing.T) {
	e := newEnv(t, allow)
	w := work(t, e.url+"/acme/widgets.git")
	git(t, w, "checkout", "-q", "-b", "main")
	c1 := commitFile(t, w, "a", []byte("a"))
	git(t, w, "push", "-q", "origin", "main")
	c2 := commitFile(t, w, "b", []byte("b"))
	git(t, w, "push", "-q", "origin", "main", "main:refs/heads/topic", "main:refs/tags/v1")

	// Force-push a rewritten main, and make a ref at an existing commit.
	git(t, w, "reset", "-q", "--hard", c1)
	c3 := commitFile(t, w, "c", []byte("c"))
	git(t, w, "push", "-q", "--force", "origin", "main", c1+":refs/heads/old")
	want := map[string]string{"refs/heads/main": c3, "refs/heads/topic": c2, "refs/tags/v1": c2, "refs/heads/old": c1}
	if got := e.refs(); !equal(got, want) {
		t.Fatalf("refs = %v, want %v", got, want)
	}

	// Another pod serves the same refs and objects.
	other := work(t, e.serve(allow)+"/acme/widgets")
	git(t, other, "fsck", "--full", "--strict")
	for ref, oid := range want {
		if got := git(t, other, "rev-parse", strings.Replace(ref, "refs/heads/", "refs/remotes/origin/", 1)); got != oid {
			t.Errorf("other pod: %s = %s, want %s", ref, got, oid)
		}
	}

	// Deleting the default branch works, as git refuses only after
	// pre-receive.
	git(t, w, "push", "-q", "origin", ":topic", ":main")
	want = map[string]string{"refs/tags/v1": c2, "refs/heads/old": c1}
	if got := e.refs(); !equal(got, want) {
		t.Fatalf("refs after deletes = %v, want %v", got, want)
	}
}

func equal(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// A push over git's 1 MiB http.postBuffer sends a probe and then a chunked
// body.
func TestLargePush(t *testing.T) {
	e := newEnv(t, allow)
	w := work(t, e.url+"/acme/widgets")
	git(t, w, "checkout", "-q", "-b", "main")
	big := make([]byte, 3<<20)
	_, _ = rand.Read(big)
	c := commitFile(t, w, "big", big)
	git(t, w, "push", "-q", "origin", "main")
	if got := e.refs()["refs/heads/main"]; got != c {
		t.Fatalf("main = %s, want %s", got, c)
	}
}

func TestConcurrentPushes(t *testing.T) {
	e := newEnv(t, allow)
	base := work(t, e.url+"/acme/widgets")
	git(t, base, "checkout", "-q", "-b", "main")
	commitFile(t, base, "a", []byte("a"))
	git(t, base, "push", "-q", "origin", "main")

	urls := []string{e.url, e.serve(allow)}
	works := make([]string, len(urls))
	commits := make([]string, len(urls))
	for i, url := range urls {
		works[i] = work(t, url+"/acme/widgets")
		commits[i] = commitFile(t, works[i], "b", []byte(url))
	}
	errs := make([]error, len(urls))
	var wg sync.WaitGroup
	for i := range urls {
		wg.Go(func() { _, errs[i] = gitErr(t, works[i], "push", "-q", "origin", "main") })
	}
	wg.Wait()

	if (errs[0] == nil) == (errs[1] == nil) {
		t.Fatalf("push errors = %v, want exactly one success", errs)
	}
	winner, loser := commits[0], commits[1]
	if errs[0] != nil {
		winner, loser = loser, winner
	}
	if got := e.refs()["refs/heads/main"]; got != winner {
		t.Fatalf("main = %s, want the winner %s", got, winner)
	}
	fresh := work(t, e.serve(allow)+"/acme/widgets")
	if _, err := gitErr(t, fresh, "cat-file", "-e", loser); err == nil {
		t.Fatal("a fresh clone holds the losing push's commit")
	}
}

func TestPushRefused(t *testing.T) {
	e := newEnv(t, allow)
	w := work(t, e.url+"/acme/widgets")
	git(t, w, "checkout", "-q", "-b", "main")
	commitFile(t, w, "a", []byte("a"))
	commitFile(t, w, "b", []byte("b"))
	git(t, w, "push", "-q", "origin", "main")
	git(t, w, "tag", "-a", "v1", "-m", "v1")

	// The shallow clone's root has a parent the server never got.
	git(t, w, "checkout", "-q", "-b", "side")
	commitFile(t, w, "c", []byte("c"))
	commitFile(t, w, "d", []byte("d"))
	git(t, w, "checkout", "-q", "main")
	shallow := work(t, "file://"+w, "--depth=1", "--branch=side")
	commitFile(t, shallow, "e", []byte("e"))
	git(t, shallow, "remote", "set-url", "origin", e.url+"/acme/widgets")
	before := e.refs()

	for _, tc := range []struct {
		name string
		dir  string
		args []string
	}{
		{"one level", w, []string{"push", "origin", "main:refs/foo"}},
		{"tag on a branch", w, []string{"push", "origin", "v1:refs/heads/rel"}},
		{"shallow", shallow, []string{"push", "origin", "HEAD:refs/heads/side"}},
	} {
		out, err := gitErr(t, tc.dir, tc.args...)
		if err == nil || !strings.Contains(out, "margit: push refused") {
			t.Errorf("%s: push = %v, %s, want a refusal from margit", tc.name, err, out)
		}
		if got := e.refs(); !equal(got, before) {
			t.Errorf("%s: refs = %v, want %v", tc.name, got, before)
		}
	}
}

func TestPushNonUTF8Ref(t *testing.T) {
	// APFS refuses file names that aren't UTF-8, so receive-pack can't write
	// the loose ref on macOS after pre-receive committed it.
	if runtime.GOOS != "linux" {
		t.Skip("needs a file system that takes any bytes in a name")
	}
	e := newEnv(t, allow)
	w := work(t, e.url+"/acme/widgets")
	git(t, w, "checkout", "-q", "-b", "main")
	c := commitFile(t, w, "a", []byte("a"))
	git(t, w, "push", "-q", "origin", "main:refs/heads/caf\xe9")
	if got := e.refs()["refs/heads/caf\xe9"]; got != c {
		t.Fatalf("refs = %q, want refs/heads/caf\\xe9 at %s", e.refs(), c)
	}
}

func TestPushAccess(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]smarthttp.Access{}
	record := func(r *http.Request, _, _ string, a smarthttp.Access) error {
		mu.Lock()
		defer mu.Unlock()
		service := r.URL.Query().Get("service")
		if service == "" {
			service = filepath.Base(r.URL.Path)
		}
		if old, ok := seen[service]; ok && old != a {
			t.Errorf("%s asked for %v and %v", service, old, a)
		}
		seen[service] = a
		return nil
	}
	e := newEnv(t, record)
	w := work(t, e.url+"/acme/widgets")
	git(t, w, "checkout", "-q", "-b", "main")
	commitFile(t, w, "a", []byte("a"))
	git(t, w, "push", "-q", "origin", "main")
	git(t, w, "fetch", "-q")
	want := map[string]smarthttp.Access{
		"git-upload-pack": smarthttp.Read, "git-receive-pack": smarthttp.Write,
	}
	for service, a := range want {
		if got, ok := seen[service]; !ok || got != a {
			t.Errorf("%s: access %v (seen %v), want %v", service, got, ok, a)
		}
	}
}

func TestPushBody(t *testing.T) {
	e := newEnv(t, allow)
	defer smarthttp.SetMaxPush(16)()
	const path = "/acme/widgets/git-receive-pack"
	pushType := http.Header{"Content-Type": {"application/x-git-receive-pack-request"}}
	gzipped := http.Header{"Content-Type": {"application/x-git-receive-pack-request"}, "Content-Encoding": {"gzip"}}
	for _, tc := range []struct {
		name   string
		header http.Header
		body   string
		status int
	}{
		{"probe", pushType, "0000", http.StatusOK},
		{"content type", http.Header{"Content-Type": {"application/x-git-upload-pack-request"}}, "0000", http.StatusUnsupportedMediaType},
		{"encoding", gzipped, "0000", http.StatusUnsupportedMediaType},
		{"over the limit", pushType, strings.Repeat("0", 17), http.StatusRequestEntityTooLarge},
	} {
		resp, body := e.do(http.MethodPost, path, tc.header, strings.NewReader(tc.body))
		if resp.StatusCode != tc.status {
			t.Errorf("%s: status %d, want %d: %s", tc.name, resp.StatusCode, tc.status, body)
		}
	}
}

func TestPushMalformedObject(t *testing.T) {
	e := newEnv(t, allow)
	w := work(t, e.url+"/acme/widgets")
	git(t, w, "checkout", "-q", "-b", "main")
	c := commitFile(t, w, "a", []byte("a"))
	tree := git(t, w, "rev-parse", "HEAD^{tree}")

	// A commit whose author line has no email.
	bad := gitIn(t, w, "tree "+tree+"\nparent "+c+"\nauthor nobody 0 +0000\ncommitter t <t@example.com> 0 +0000\n\nbad\n",
		"hash-object", "-t", "commit", "--literally", "-w", "--stdin")
	before := e.refs()
	if out, err := gitErr(t, w, "push", "origin", bad+":refs/heads/main"); err == nil {
		t.Fatalf("push of a malformed commit succeeded: %s", out)
	}
	if got := e.refs(); !equal(got, before) {
		t.Fatalf("refs = %v, want %v", got, before)
	}
}

func gitIn(t *testing.T, dir, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir, cmd.Stdin = dir, strings.NewReader(stdin)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}
