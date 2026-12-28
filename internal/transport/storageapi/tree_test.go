package storageapi_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// source is a bare repository whose refs a test pushes to a repository in
// the env's store, through the WAL as a push would.
type source struct {
	e   *env
	dir string
	id  string
}

func (e *env) source(repoID string) *source {
	e.t.Helper()
	s := &source{e: e, dir: e.t.TempDir(), id: repoID}
	s.git(nil, "init", "-q", "--bare")
	return s
}

// git runs git in the source with stdin, if set, and returns its trimmed
// stdout.
func (s *source) git(stdin io.Reader, args ...string) string {
	s.e.t.Helper()
	cmd := exec.CommandContext(context.WithoutCancel(s.e.t.Context()), "git", args...)
	cmd.Dir, cmd.Stdin = s.dir, stdin
	cmd.Env = append(os.Environ(), "GIT_DIR="+s.dir, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		s.e.t.Fatalf("git %v: %v\n%s", args, err, stderr.Bytes())
	}
	return strings.TrimSpace(string(out))
}

func (s *source) blob(content string) string {
	return s.git(strings.NewReader(content), "hash-object", "-w", "--stdin")
}

// tree writes a tree of entries, each "<mode> <type> <oid>\t<name>".
func (s *source) tree(entries ...string) string {
	return s.git(strings.NewReader(strings.Join(entries, "\x00")+"\x00"), "mktree", "-z", "--missing")
}

func (s *source) commit(tree string, parents ...string) string {
	args := make([]string, 0, 4+2*len(parents))
	args = append(args, "commit-tree", tree, "-m", "c")
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	return s.git(nil, args...)
}

// push sets ref to oid in the store's manifest, with a pack of every object
// reachable from oid.
func (s *source) push(ref, oid string) {
	t := s.e.t
	t.Helper()
	base := filepath.Join(t.TempDir(), "p")
	s.git(strings.NewReader(oid+"\n"), "pack-objects", "-q", "--revs", base)
	packs, err := filepath.Glob(base + "-*.pack")
	if err != nil || len(packs) != 1 {
		t.Fatalf("pack-objects wrote %v: %v", packs, err)
	}
	data, err := os.ReadFile(packs[0])
	if err != nil {
		t.Fatal(err)
	}
	index, err := os.ReadFile(strings.TrimSuffix(packs[0], ".pack") + ".idx")
	if err != nil {
		t.Fatal(err)
	}
	snap, err := manifest.Read(t.Context(), s.e.s, s.id)
	if err != nil {
		t.Fatal(err)
	}
	var old string
	for _, r := range snap.Manifest.GetRefs() {
		if string(r.GetName()) == ref {
			old = r.GetOid()
		}
	}
	update := &margitv1.RefUpdate{Ref: []byte(ref), OldOid: old, NewOid: oid}
	if _, err := s.e.w.Push(t.Context(), wal.Actor{}, s.id, snap, []*margitv1.RefUpdate{update},
		&wal.Pack{Data: bytes.NewReader(data), Index: bytes.NewReader(index)}, nil); err != nil {
		t.Fatal(err)
	}
}

// browseEnv is acme/app, private, with main at a commit of a tree with odd
// names, a symlink and a submodule.
type browseEnv struct {
	*env
	src                *source
	main, docs, readme string
}

const (
	readme = "# app\n"
	sub    = "1111111111111111111111111111111111111111"
)

func newBrowseEnv(t *testing.T) *browseEnv {
	t.Helper()
	return newBrowseEnvWith(t, func(*storageapi.Config) {})
}

// newBrowseEnvWith is newBrowseEnv with change applied to the handler's
// Config.
func newBrowseEnvWith(t *testing.T, change func(*storageapi.Config)) *browseEnv {
	t.Helper()
	e := newEnvWith(t, builtin.New(), change)
	e.org("acme")
	src := e.source(e.repo("acme", "app", false))
	b := &browseEnv{env: e, src: src, readme: src.blob(readme)}
	guide := src.blob("guide\n")
	b.docs = src.tree("100644 blob " + guide + "\tguide.md")
	tree := src.tree(
		"100644 blob "+b.readme+"\tREADME.md",
		"040000 tree "+b.docs+"\tdocs",
		"120000 blob "+src.blob("README.md")+"\tlink",
		"160000 commit "+sub+"\tsub",
		"100644 blob "+src.blob("star")+"\t*",
		"100644 blob "+src.blob("colon")+"\t:x",
		"100644 blob "+src.blob("dash")+"\t-x",
		"100644 blob "+src.blob("odd")+"\ta\xffb c\n%",
	)
	b.main = src.commit(tree)
	src.push("refs/heads/main", b.main)
	return b
}

func TestTree(t *testing.T) {
	b := newBrowseEnv(t)
	var tree storageapiv1.Tree
	b.do("GET", "/-/api/v1/repos/acme/app/tree", "appreader", "").decode(t, http.StatusOK, &tree)
	got := map[string]storageapiv1.TreeEntry{}
	for _, e := range tree.Entries {
		got[string(e.NameRaw)] = e
	}
	if len(got) != 8 || tree.Truncated {
		t.Fatalf("got %v", &tree)
	}
	if e := got["README.md"]; e.Type != "blob" || e.Mode != "100644" || e.Oid != b.readme || e.Size != int64(len(readme)) {
		t.Errorf("README.md = %v", e)
	}
	if e := got["docs"]; e.Type != "tree" || e.Oid != b.docs || e.Size != 0 {
		t.Errorf("docs = %v", e)
	}
	if e := got["sub"]; e.Type != "commit" || e.Mode != "160000" || e.Oid != sub {
		t.Errorf("sub = %v", e)
	}
	if e := got["link"]; e.Type != "blob" || e.Mode != "120000" {
		t.Errorf("link = %v", e)
	}
	if e := got["a\xffb c\n%"]; e.Name != "a�b c\n%" {
		t.Errorf("odd name = %v", e)
	}
	if tree.Oid != b.src.git(nil, "rev-parse", b.main+"^{tree}") {
		t.Errorf("oid = %s, want the root tree", tree.Oid)
	}

	b.do("GET", "/-/api/v1/repos/acme/app/tree/docs", "appreader", "").decode(t, http.StatusOK, &tree)
	if tree.Oid != b.docs || len(tree.Entries) != 1 || tree.Entries[0].Name != "guide.md" {
		t.Errorf("docs = %v", &tree)
	}
	for path, want := range map[string]int{
		"/tree/README.md":  http.StatusNotFound,
		"/tree/sub":        http.StatusNotFound,
		"/tree/nothing":    http.StatusNotFound,
		"/tree/docs/":      http.StatusNotFound,
		"/tree/do%00cs":    http.StatusNotFound,
		"/tree/docs/../x":  http.StatusNotFound,
		"/tree/d%2F..%2Fx": http.StatusNotFound,
		"/tree/./docs":     http.StatusNotFound,
		"/tree/docs/.":     http.StatusNotFound,
		"/tree/%2E/docs":   http.StatusNotFound,
		"/tree//docs":      http.StatusNotFound,
		"/tree/docs//":     http.StatusNotFound,
	} {
		if r := b.do("GET", "/-/api/v1/repos/acme/app"+path, "appreader", ""); r.status != want {
			t.Errorf("%s: status %d, want %d: %s", path, r.status, want, r.body)
		}
	}
	if r := b.do("GET", "/-/api/v1/repos/acme/app/tree", "", ""); r.status != http.StatusUnauthorized {
		t.Errorf("anonymous on a private repository: status %d, want 401", r.status)
	}
}

func TestTreeTruncated(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	src := e.source(e.repo("acme", "app", false))
	blob := src.blob("x")
	lines := make([]string, 10001)
	for i := range lines {
		lines[i] = fmt.Sprintf("100644 blob %s\tf%05d", blob, i)
	}
	src.push("refs/heads/main", src.commit(src.tree(lines...)))
	var tree storageapiv1.Tree
	e.do("GET", "/-/api/v1/repos/acme/app/tree", "appreader", "").decode(t, http.StatusOK, &tree)
	if n := len(tree.Entries); n != 10000 || !tree.Truncated || tree.Entries[n-1].Name != "f09999" {
		t.Errorf("%d entries, truncated %v", n, tree.Truncated)
	}

	src.push("refs/heads/main", src.commit(src.tree(lines[:10000]...)))
	e.do("GET", "/-/api/v1/repos/acme/app/tree", "appreader", "").decode(t, http.StatusOK, &tree)
	if n := len(tree.Entries); n != 10000 || tree.Truncated {
		t.Errorf("%d entries, truncated %v, want all 10000", n, tree.Truncated)
	}
}

func TestRevisions(t *testing.T) {
	b := newBrowseEnv(t)
	other := b.src.commit(b.docs)
	b.src.push("refs/heads/other", other)
	b.src.git(nil, "tag", "-a", "-m", "v1", "v1", other)
	b.src.push("refs/tags/v1", b.src.git(nil, "rev-parse", "v1"))
	b.src.git(nil, "tag", "-a", "-m", "t", "tree", b.docs)
	b.src.push("refs/tags/tree", b.src.git(nil, "rev-parse", "tree"))

	for ref, want := range map[string]string{
		"":                 "README.md",
		"refs/heads/main":  "README.md",
		"refs/heads/other": "guide.md",
		"refs/tags/v1":     "guide.md",
		other:              "guide.md",
	} {
		var tree storageapiv1.Tree
		b.do("GET", "/-/api/v1/repos/acme/app/tree?ref="+ref, "appreader", "").decode(t, http.StatusOK, &tree)
		if !slices.ContainsFunc(tree.Entries, func(e storageapiv1.TreeEntry) bool { return e.Name == want }) {
			t.Errorf("ref %q: entries %v, want %s among them", ref, tree.Entries, want)
		}
	}
	for ref, want := range map[string]int{
		"refs/tags/tree":       http.StatusNotFound,
		"refs/heads/missing":   http.StatusNotFound,
		sub:                    http.StatusNotFound,
		b.docs:                 http.StatusNotFound,
		"HEAD":                 http.StatusUnprocessableEntity,
		"HEAD~1":               http.StatusUnprocessableEntity,
		"main":                 http.StatusUnprocessableEntity,
		"refs/heads/main~1":    http.StatusUnprocessableEntity,
		"refs/heads/main@{1}":  http.StatusUnprocessableEntity,
		":/c":                  http.StatusUnprocessableEntity,
		"-x":                   http.StatusUnprocessableEntity,
		"--output=x":           http.StatusUnprocessableEntity,
		other[:12]:             http.StatusUnprocessableEntity,
		strings.ToUpper(other): http.StatusUnprocessableEntity,
	} {
		if r := b.do("GET", "/-/api/v1/repos/acme/app/tree?ref="+url(ref), "appreader", ""); r.status != want {
			t.Errorf("ref %q: status %d, want %d: %s", ref, r.status, want, r.body)
		}
	}
}

func url(s string) string {
	return strings.NewReplacer("%", "%25", "@", "%40", "{", "%7B", "}", "%7D", "~", "%7E").Replace(s)
}

func TestTreeUnborn(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	e.repo("acme", "app", false)
	if r := e.do("GET", "/-/api/v1/repos/acme/app/tree", "appreader", ""); r.status != http.StatusNotFound {
		t.Errorf("status %d, want 404", r.status)
	}
}

func TestBlob(t *testing.T) {
	b := newBrowseEnv(t)
	for name, c := range map[string]struct {
		content string
		text    bool
	}{
		"html":    {"<script>alert(1)</script>", true},
		"nul":     {"a\x00b", false},
		"latin1":  {"caf\xe9", false},
		"empty":   {"", true},
		"cut":     {"abc\xe2\x82", false},
		"nullate": {strings.Repeat("a", 8000) + "\x00", true},
		// A character across byte 8000 is cut off by the sniff, and an
		// invalid byte just before the end of it is not.
		"across":  {strings.Repeat("a", 7999) + "é" + strings.Repeat("b", 100), true},
		"invalid": {strings.Repeat("a", 7998) + "\xe9" + strings.Repeat("b", 100), false},
	} {
		commit := b.src.commit(b.src.tree("100644 blob " + b.src.blob(c.content) + "\tf"))
		b.src.push("refs/heads/"+name, commit)
		r := b.do("GET", "/-/api/v1/repos/acme/app/blob/f?ref=refs/heads/"+name, "appreader", "")
		if r.status != http.StatusOK || string(r.body) != c.content {
			t.Errorf("%s: status %d, body %q", name, r.status, r.body)
			continue
		}
		if got := r.header.Values("Margit-Commit-Oid"); len(got) != 1 || got[0] != commit {
			t.Errorf("%s: Margit-Commit-Oid %q, want %s", name, got, commit)
		}
		if r.header.Get("Content-Length") != strconv.Itoa(len(c.content)) {
			t.Errorf("%s: Content-Length %s, want %d", name, r.header.Get("Content-Length"), len(c.content))
		}
		ct, cd := r.header.Get("Content-Type"), r.header.Get("Content-Disposition")
		if c.text && (ct != "text/plain; charset=utf-8" || cd != "") || !c.text && (ct != "application/octet-stream" || cd != "attachment") {
			t.Errorf("%s: Content-Type %q, Content-Disposition %q, want text %v", name, ct, cd, c.text)
		}
		if r.header.Get("Content-Security-Policy") != "sandbox" || r.header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: headers %v", name, r.header)
		}
	}

	r := b.do("GET", "/-/api/v1/repos/acme/app/blob/docs/guide.md", "appreader", "")
	if r.status != http.StatusOK || string(r.body) != "guide\n" {
		t.Errorf("docs/guide.md: status %d, body %q", r.status, r.body)
	}
	r = b.do("HEAD", "/-/api/v1/repos/acme/app/blob/docs/guide.md", "appreader", "")
	if r.status != http.StatusOK || r.header.Get("Margit-Commit-Oid") != b.main || r.header.Get("Content-Length") != "6" || r.header.Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Errorf("HEAD docs/guide.md: status %d, headers %v", r.status, r.header)
	}
	for path, want := range map[string]string{"%2A": "star", ":x": "colon", "-x": "dash", "a%FFb%20c%0A%25": "odd", "link": "README.md"} {
		r := b.do("GET", "/-/api/v1/repos/acme/app/blob/"+path, "appreader", "")
		if r.status != http.StatusOK || string(r.body) != want {
			t.Errorf("%s: status %d, body %q, want %q", path, r.status, r.body, want)
		}
	}
	for _, path := range []string{"docs", "sub", "nothing", "docs/nothing", "READ%00ME.md", "README.md/x"} {
		if r := b.do("GET", "/-/api/v1/repos/acme/app/blob/"+path, "appreader", ""); r.status != http.StatusNotFound || r.header.Get("Margit-Commit-Oid") != "" {
			t.Errorf("%s: status %d, headers %v, want 404: %s", path, r.status, r.header, r.body)
		}
	}
}

func TestGitTimeout(t *testing.T) {
	b := newBrowseEnv(t)
	defer storageapi.SetGitTimeout(time.Nanosecond)()
	if r := b.do("GET", "/-/api/v1/repos/acme/app/tree", "appreader", ""); r.status != http.StatusServiceUnavailable {
		t.Errorf("status %d, want 503: %s", r.status, r.body)
	}
}

// TestBlobAbort has a client stop reading while the response streams. The
// timeout releases the cache lock, and the client gets a short body with an
// error, never a complete-looking file.
func TestBlobAbort(t *testing.T) {
	b := newBrowseEnv(t)
	big := strings.Repeat("x", 64<<20)
	b.src.push("refs/heads/big", b.src.commit(b.src.tree("100644 blob "+b.src.blob(big)+"\tf")))
	// The first request fills the cache, so the second starts git at once.
	if r := b.do("GET", "/-/api/v1/repos/acme/app/blob/f?ref=refs/heads/big", "appreader", ""); r.status != http.StatusOK || len(r.body) != len(big) {
		t.Fatalf("status %d, %d bytes", r.status, len(r.body))
	}
	// A timeout that ends before git's first byte gets a complete 503, so a
	// slow start retries with a longer one.
	defer storageapi.SetGitTimeout(500 * time.Millisecond)()
	var res *http.Response
	for d := 500 * time.Millisecond; ; d *= 2 {
		storageapi.SetGitTimeout(d)
		req, err := http.NewRequestWithContext(t.Context(), "GET", b.srv.URL+"/-/api/v1/repos/acme/app/blob/f?ref=refs/heads/big", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer appreader")
		res, err = http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode == http.StatusOK {
			break
		}
		_ = res.Body.Close()
		if d >= 4*time.Second {
			t.Fatalf("status %d with a %v timeout, want 200", res.StatusCode, d)
		}
	}
	defer func() { _ = res.Body.Close() }()
	// The client reads nothing, so the socket fills while the server still
	// has bytes to send. A push needs the lock the stream holds.
	locked := make(chan error, 1)
	go func() {
		locked <- b.c.Write(context.WithoutCancel(t.Context()), b.src.id, func(string, manifest.Snapshot) error { return nil })
	}()
	select {
	case err := <-locked:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Error("the stream still holds the cache lock after the timeout")
	}
	n, err := io.Copy(io.Discard, res.Body)
	if err == nil || n >= int64(len(big)) {
		t.Errorf("read %d of %d bytes, error %v, want a short body and an error", n, len(big), err)
	}
}

// The git timeout includes the wait for the cache lock, so a request behind a
// push that holds it gets its 503 in time. See
// docs/adr/0065-cache-lock-waits.md.
func TestGitTimeoutIncludesLockWait(t *testing.T) {
	b := newBrowseEnv(t)
	held, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- b.c.Write(context.WithoutCancel(t.Context()), b.src.id, func(string, manifest.Snapshot) error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	defer storageapi.SetGitTimeout(500 * time.Millisecond)()
	start := time.Now()
	r := b.do("GET", "/-/api/v1/repos/acme/app/tree", "appreader", "")
	close(release)
	if r.status != http.StatusServiceUnavailable || time.Since(start) > time.Second {
		t.Errorf("status %d after %v, want 503 within a second: %s", r.status, time.Since(start), r.body)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// A client that stops reading a stream loses it soon after a push starts to
// wait for the cache lock, long before the git timeout. See
// docs/adr/0065-cache-lock-waits.md.
func TestStreamTightensForPush(t *testing.T) {
	b := newBrowseEnv(t)
	big := strings.Repeat("x", 64<<20)
	b.src.push("refs/heads/big", b.src.commit(b.src.tree("100644 blob "+b.src.blob(big)+"\tf")))
	if r := b.do("GET", "/-/api/v1/repos/acme/app/blob/f?ref=refs/heads/big", "appreader", ""); r.status != http.StatusOK {
		t.Fatalf("status %d", r.status)
	}
	req, err := http.NewRequestWithContext(t.Context(), "GET", b.srv.URL+"/-/api/v1/repos/acme/app/blob/f?ref=refs/heads/big", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer appreader")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	start := time.Now()
	if err := b.c.Write(t.Context(), b.src.id, func(string, manifest.Snapshot) error { return nil }); err != nil {
		t.Fatal(err)
	}
	// The stream fails within one tightened deadline, about 5.5 seconds with
	// a 4 MiB send buffer on Linux.
	if d := time.Since(start); d > 12*time.Second {
		t.Fatalf("the push waited %v behind a stream nobody read", d)
	}
}
