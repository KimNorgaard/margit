package push_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/gitexec"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/usecases/createorg"
	"github.com/KimNorgaard/margit/internal/usecases/createrepo"
	"github.com/KimNorgaard/margit/internal/usecases/push"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const zero = "0000000000000000000000000000000000000000"

// sandbox runs git through the test binary's git-sandbox subcommand.
var sandbox = gitexectest.Runner()

func TestMain(m *testing.M) { gitexectest.Main(m) }

func git(tb testing.TB, dir, stdin string, args ...string) string {
	tb.Helper()
	cmd := exec.CommandContext(context.WithoutCancel(tb.Context()), "git", args...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(stdin)

	// Inherited variables such as GIT_DIR would point git at another repository.
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
	}

	out, err := cmd.CombinedOutput()
	if err != nil {
		tb.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// The fixtures work in their own repository even if the environment names another.
// Every path here is under decoy, so a broken helper can't reach a real one either.
func TestGitIgnoresEnvironment(t *testing.T) {
	decoy := t.TempDir()
	for name, value := range map[string]string{
		"GIT_DIR":                          filepath.Join(decoy, "git"),
		"GIT_COMMON_DIR":                   filepath.Join(decoy, "common"),
		"GIT_WORK_TREE":                    decoy,
		"GIT_INDEX_FILE":                   filepath.Join(decoy, "index"),
		"GIT_OBJECT_DIRECTORY":             filepath.Join(decoy, "objects"),
		"GIT_ALTERNATE_OBJECT_DIRECTORIES": filepath.Join(decoy, "alternate"),
		"GIT_SHALLOW_FILE":                 filepath.Join(decoy, "shallow"),
		"GIT_NAMESPACE":                    "decoy",
		"GIT_CONFIG_PARAMETERS":            "",
		"GIT_CONFIG_COUNT":                 "1",
		"GIT_CONFIG_KEY_0":                 "core.worktree",
		"GIT_CONFIG_VALUE_0":               decoy,
	} {
		t.Setenv(name, value)
	}

	e := newEnv(t)
	c := e.commit()
	e.chain(c, days(1700000000, 2)...)
	e.mustPush(line(zero, c, "refs/heads/main"), []string{c})
	want, err := filepath.EvalSymlinks(e.src)
	if err != nil {
		t.Fatal(err)
	}
	if got := git(t, e.src, "", "rev-parse", "--absolute-git-dir"); got != filepath.Join(want, ".git") {
		t.Errorf("git uses %s, want the repository in %s", got, want)
	}
	if left, err := os.ReadDir(decoy); err != nil || len(left) != 0 {
		t.Errorf("decoy holds %v, %v, want nothing", left, err)
	}
}

// env is a repository in a fake store with a cache, and a working repository
// whose objects the tests push.
type env struct {
	t   testing.TB
	s   *fake.Store
	w   *wal.Writer
	c   *cache.Cache
	id  string
	src string
	n   int

	// admit decides every push. It admits all of them unless a test
	// replaces it.
	admit admitFunc

	signers *policy.SignerChecker

	// retried, if set, is the pushes' Retried.
	retried func()

	// account is the account ID of pushes through pushOn, and addPacks their
	// AddPacks.
	account  string
	addPacks func(context.Context, *margitv1.Manifest) error

	// org and final are the OrgID and FinalAuthz of pushes through pushOn.
	org   string
	final authz.Authorizer

	// git, if set, runs git in place of the sandbox.
	git *gitexec.Runner

	// ctx is the context pushes run with, t.Context() unless a test
	// replaces it.
	ctx context.Context
}

type admitFunc func(context.Context, *margitv1.AdmissionRequest) error

func (f admitFunc) Admit(ctx context.Context, req *margitv1.AdmissionRequest, _, _ string) error {
	return f(ctx, req)
}

// The push stops at admission, which gets the IDs of the request unchanged, also
// when they are empty.
func TestCommitChecksIDs(t *testing.T) {
	for _, ids := range []struct{ account, org string }{
		{},
		{"01ARYZ6S41TSV4RRFFQ69G5FA1", "01ARYZ6S41TSV4RRFFQ69G5FR6"},
	} {
		const repoID = "01ARYZ6S41TSV4RRFFQ69G5FAV"
		checks := 0
		deny := authz.Func(func(_ context.Context, _ authn.Principal, accountID string, act authz.Action, res authz.Resource) (bool, error) {
			checks++
			want := authz.Resource{Org: "acme", Repo: "widgets", OrgID: ids.org, RepoID: repoID}
			if accountID != ids.account || act != authz.Write || res != want {
				t.Errorf("checked account %q, action %d on %+v, want %q and Write on %+v", accountID, act, res, ids.account, want)
			}
			return false, nil
		})
		err := push.Commit(t.Context(), push.Request{
			Admit: policy.New(deny), Principal: alice, AccountID: ids.account,
			Org: "acme", Repo: "widgets", OrgID: ids.org, RepoID: repoID,
			Lines: []byte(line(zero, strings.Repeat("a", 40), "refs/heads/main")),
		})
		if !errors.Is(err, admission.ErrDenied) || checks != 1 {
			t.Errorf("Commit = %v after %d checks, want ErrDenied after 1", err, checks)
		}
	}
}

var alice = authn.Principal{Subject: "alice", Groups: []string{"dev"}, Scopes: []string{"acme/widgets:write"}, TokenID: "t1"}

func newEnv(tb testing.TB) *env {
	tb.Helper()
	s := fake.New(nil)
	w := wal.NewWriter(s, wal.NewGuard(s, signingtest.Verifier(tb, fake.New(time.Now))), signingtest.Signer(), time.Now)
	if _, err := createorg.Create(tb.Context(), s, audit.NewWriter(s, signingtest.Signer(), time.Now), wal.Actor{}, "acme"); err != nil {
		tb.Fatal(err)
	}
	id, err := createrepo.Create(tb.Context(), s, w, wal.Actor{}, "acme", "widgets", nil)
	if err != nil {
		tb.Fatal(err)
	}
	src := tb.TempDir()
	git(tb, src, "", "init", "-q", "-b", "main")
	admitAll := func(context.Context, *margitv1.AdmissionRequest) error { return nil }
	return &env{t: tb, s: s, w: w, c: cache.New(tb.TempDir(), s, wal.NewGuard(s, signingtest.Verifier(tb, fake.New(time.Now))), cache.Options{}), id: id, src: src, admit: admitAll, ctx: tb.Context()}
}

func (e *env) commit() string {
	e.t.Helper()
	e.n++
	name := fmt.Sprintf("f%d", e.n)
	if err := os.WriteFile(filepath.Join(e.src, name), []byte(name), 0o600); err != nil {
		e.t.Fatal(err)
	}
	git(e.t, e.src, "", "add", name)
	git(e.t, e.src, "", "commit", "-q", "-m", name)
	return git(e.t, e.src, "", "rev-parse", "HEAD")
}

// noQuarantine stands for a push that only deletes, where git sets no
// quarantine. An empty revs list makes an empty quarantine.
var noQuarantine []string

// push runs Commit for lines under the cache's exclusive lock, with a
// quarantine that holds a pack of revs, as git leaves it.
func (e *env) push(lines string, revs []string) error {
	e.t.Helper()
	return e.c.Write(e.t.Context(), e.id, func(gitDir string, snap manifest.Snapshot) error {
		var q string
		if revs != nil {
			q = filepath.Join(gitDir, "objects", "tmp_objdir-incoming-test")
			if err := os.MkdirAll(filepath.Join(q, "pack"), 0o700); err != nil {
				return err
			}
			defer func() { _ = os.RemoveAll(q) }()
			if len(revs) > 0 {
				git(e.t, e.src, strings.Join(revs, "\n")+"\n", "pack-objects", "-q", "--revs", filepath.Join(q, "pack", "pack"))
			}
		}
		return push.Commit(e.ctx, push.Request{
			Git: e.runner(),
			WAL: e.w, Admit: e.admit,
			Refs: policy.RefChecker{Signers: e.signers}, Principal: alice,
			Org: "acme", Repo: "widgets", RepoID: e.id,
			Snapshot: snap, GitDir: gitDir, Quarantine: q, Lines: []byte(lines),
		})
	})
}

func (e *env) runner() *gitexec.Runner {
	if e.git != nil {
		return e.git
	}
	return sandbox
}

func (e *env) manifest() manifest.Snapshot {
	e.t.Helper()
	snap, err := manifest.Read(e.t.Context(), e.s, e.id)
	if err != nil {
		e.t.Fatal(err)
	}
	return snap
}

func (e *env) refs() map[string]string {
	e.t.Helper()
	refs := map[string]string{}
	for _, r := range e.manifest().Manifest.GetRefs() {
		refs[string(r.GetName())] = r.GetOid()
	}
	return refs
}

func line(old, next, ref string) string {
	return old + " " + next + " " + ref + "\n"
}

func TestPushes(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	if err := e.push(line(zero, c1, "refs/heads/main"), []string{c1}); err != nil {
		t.Fatal(err)
	}
	c2 := e.commit()
	if err := e.push(line(c1, c2, "refs/heads/main"), []string{c2, "^" + c1}); err != nil {
		t.Fatal(err)
	}

	// A new ref at an existing commit brings no pack.
	packs := len(e.manifest().Manifest.GetPacks())
	if err := e.push(line(zero, c1, "refs/heads/old"), []string{}); err != nil {
		t.Fatal(err)
	}
	if got := len(e.manifest().Manifest.GetPacks()); got != packs {
		t.Fatalf("a push without objects added a pack: %d packs, want %d", got, packs)
	}

	// A tag object may go anywhere but a branch.
	git(t, e.src, "", "tag", "-a", "v1", "-m", "v1")
	tag := git(t, e.src, "", "rev-parse", "v1")
	if err := e.push(line(zero, tag, "refs/tags/v1"), []string{tag, "^" + c2}); err != nil {
		t.Fatal(err)
	}

	// Rewind main and delete old and the tag, which git sends without a
	// quarantine.
	if err := e.push(line(c2, c1, "refs/heads/main")+line(c1, zero, "refs/heads/old")+line(tag, zero, "refs/tags/v1"), noQuarantine); err != nil {
		t.Fatal(err)
	}
	if got := e.refs(); len(got) != 1 || got["refs/heads/main"] != c1 {
		t.Fatalf("refs = %v, want only main at %s", got, c1)
	}

	// The cache now serves the pushed objects.
	target, err := manifest.Read(t.Context(), e.s, e.id)
	if err != nil {
		t.Fatal(err)
	}
	err = e.c.Read(t.Context(), e.id, target, func(_ context.Context, gitDir string, _ manifest.Snapshot) error {
		git(t, "", "", "--git-dir="+gitDir, "fsck", "--full", "--strict")
		if got := git(t, "", "", "--git-dir="+gitDir, "rev-parse", c2+"^{commit}"); got != c2 {
			return fmt.Errorf("cache has %s, want %s", got, c2)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestDeleteMissingRef(t *testing.T) {
	e := newEnv(t)
	before := e.manifest().Version
	if err := e.push(line(zero, zero, "refs/heads/nothing"), noQuarantine); err != nil {
		t.Fatal(err)
	}
	if e.manifest().Version != before {
		t.Fatal("deleting a missing ref wrote a manifest")
	}
}

// A delete of a missing ref that another push created first is stale, because
// git would delete the ref from the cache.
func TestDeleteCreatedRef(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	if err := e.push(line(zero, c1, "refs/heads/main")+line(zero, c1, "refs/heads/a/b"), []string{c1}); err != nil {
		t.Fatal(err)
	}
	for _, lines := range []string{
		line(zero, zero, "refs/heads/main"),
		line(zero, zero, "refs/heads/a/b") + line(zero, c1, "refs/heads/a"),
	} {
		before := e.manifest().Version
		if err := e.push(lines, []string{}); !errors.Is(err, wal.ErrStale) && !errors.Is(err, push.ErrRefused) {
			t.Errorf("%q: Commit = %v, want a refusal", lines, err)
		}
		if e.manifest().Version != before {
			t.Errorf("%q: changed the manifest", lines)
		}
	}
}

func TestStale(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	if err := e.push(line(c1, c1, "refs/heads/main"), []string{c1}); !errors.Is(err, wal.ErrStale) {
		t.Fatalf("push with a wrong old OID = %v, want ErrStale", err)
	}
}

func TestRefused(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	if err := e.push(line(zero, c1, "refs/heads/main")+line(zero, c1, "refs/heads/a/b"), []string{c1}); err != nil {
		t.Fatal(err)
	}
	git(t, e.src, "", "tag", "-a", "v1", "-m", "v1")
	tag := git(t, e.src, "", "rev-parse", "v1")
	blob := git(t, e.src, "", "rev-parse", "HEAD:f1")

	// A commit whose parent the repository never got, as a shallow clone
	// pushes it.
	git(t, e.src, "", "checkout", "-q", "-b", "side")
	hidden := e.commit()
	shallow := e.commit()
	git(t, e.src, "", "checkout", "-q", "main")
	c2 := e.commit()

	long := "refs/heads/" + strings.Repeat("x", 251)
	longName := "refs/heads/" + strings.Repeat("abcdefghi/", 99) + "x"
	for _, tc := range []struct {
		name   string
		lines  string
		revs   []string
		reason string
	}{
		{"one level", line(zero, c1, "refs/foo"), []string{}, "invalid ref name"},
		{"invalid name", line(zero, c1, "refs/heads/a..b"), []string{}, "invalid ref name"},
		{"invalid name of a missing ref", line(zero, zero, "refs/heads/a..b"), noQuarantine, "invalid ref name"},
		{"carriage return", line(c1, c1, "refs/heads/main\r"), []string{}, "invalid ref name"},
		{"long component", line(zero, c1, long), []string{}, "too long"},
		{"long name", line(zero, c1, longName), []string{}, "too long"},
		{"twice", line(c1, c2, "refs/heads/main") + line(c2, c1, "refs/heads/main"), []string{c2, "^" + c1}, "updated twice"},
		{"create before delete", line(zero, c1, "refs/heads/a") + line(c1, zero, "refs/heads/a/b"), []string{}, "conflicts with"},
		{"under a ref", line(zero, c1, "refs/heads/main/x"), []string{}, "conflicts with"},
		{"delete of a missing ref under a ref", line(c1, c2, "refs/heads/main") + line(zero, zero, "refs/heads/main/x"), []string{c2, "^" + c1}, "conflicts with"},
		{"delete of a missing ref over a ref", line(c1, c2, "refs/heads/main") + line(zero, zero, "refs/heads/a"), []string{c2, "^" + c1}, "conflicts with"},
		{"deletes of nested missing refs", line(c1, c2, "refs/heads/main") + line(zero, zero, "refs/heads/q/r") + line(zero, zero, "refs/heads/q"), []string{c2, "^" + c1}, "in one push"},
		{"tag on a branch", line(zero, tag, "refs/heads/rel"), []string{tag, "^" + c1}, "isn't a commit"},
		{"blob on a branch", line(zero, blob, "refs/heads/blob"), []string{}, "isn't a commit"},
		{"shallow", line(zero, shallow, "refs/heads/side"), []string{shallow, "^" + hidden}, "incomplete"},
		{"malformed OID", line("xyz", c1, "refs/heads/main"), noQuarantine, "malformed"},
	} {
		before := e.manifest().Version
		err := e.push(tc.lines, tc.revs)
		if !errors.Is(err, push.ErrRefused) || !strings.Contains(err.Error(), tc.reason) {
			t.Errorf("%s: Commit = %v, want a refusal with %q", tc.name, err, tc.reason)
		}
		if e.manifest().Version != before {
			t.Errorf("%s: a refused push changed the manifest", tc.name)
		}
	}

	// git sends this swap with the delete first, and it succeeds.
	if err := e.push(line(c1, zero, "refs/heads/a/b")+line(zero, c1, "refs/heads/a"), []string{}); err != nil {
		t.Fatalf("delete then create: %v", err)
	}
}

// A refs/replace/ ref must not make a blob look like a commit.
func TestReplaceRefsIgnored(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	blob := git(t, e.src, "", "rev-parse", "HEAD:f1")
	if err := e.push(line(zero, c1, "refs/heads/main")+line(zero, c1, "refs/replace/"+blob), []string{c1}); err != nil {
		t.Fatal(err)
	}
	if err := e.push(line(zero, blob, "refs/heads/blob"), []string{}); !errors.Is(err, push.ErrRefused) || !strings.Contains(err.Error(), "isn't a commit") {
		t.Fatalf("blob on a branch behind a replace ref = %v, want a refusal for the type", err)
	}
}

func TestQuarantine(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	c2 := e.commit()
	for _, tc := range []struct {
		name  string
		plant func(q string) error
		ok    bool
	}{
		{"loose object", func(q string) error { return os.Mkdir(filepath.Join(q, "ab"), 0o700) }, false},
		{"other pack file", func(q string) error { return os.WriteFile(filepath.Join(q, "pack", "pack-junk.tmp"), nil, 0o600) }, false},
		{"two packs", func(q string) error {
			git(t, e.src, c2+"\n^"+c1+"\n", "pack-objects", "-q", "--revs", filepath.Join(q, "pack", "pack"))
			return nil
		}, false},
		{"other file", func(q string) error { return os.WriteFile(filepath.Join(q, "pack", "junk"), nil, 0o600) }, false},
		{"stray index", func(q string) error { return os.WriteFile(filepath.Join(q, "pack", "pack-junk.idx"), nil, 0o600) }, false},
		// The pack moves into the repository, so the pushed commit exists and only the index is left.
		{"index without pack", func(q string) error {
			packs, err := filepath.Glob(filepath.Join(q, "pack", "*.pack"))
			if err != nil || len(packs) != 1 {
				return fmt.Errorf("packs %v: %w", packs, err)
			}
			base := strings.TrimSuffix(packs[0], ".pack")
			dst := filepath.Join(filepath.Dir(q), "pack", filepath.Base(base))
			for _, ext := range []string{".pack", ".idx"} {
				if err := os.Rename(base+ext, dst+ext); err != nil {
					return err
				}
			}
			return os.WriteFile(filepath.Join(q, "pack", "pack-junk.idx"), nil, 0o600)
		}, false},
		// The symlink's target stays in the quarantine, so only the final
		// symlink is refused.
		{"symlinked pack", func(q string) error {
			packs, err := filepath.Glob(filepath.Join(q, "pack", "*.pack"))
			if err != nil || len(packs) != 1 {
				return fmt.Errorf("packs %v: %w", packs, err)
			}
			if err := os.Rename(packs[0], filepath.Join(q, "pack", "moved.keep")); err != nil {
				return err
			}
			return os.Symlink("moved.keep", packs[0])
		}, false},
		// Last, because it commits.
		{"keep and rev", func(q string) error {
			for _, ext := range []string{".keep", ".rev"} {
				if err := os.WriteFile(filepath.Join(q, "pack", "pack-other"+ext), nil, 0o600); err != nil {
					return err
				}
			}
			return nil
		}, true},
	} {
		err := e.c.Write(t.Context(), e.id, func(gitDir string, snap manifest.Snapshot) error {
			q := filepath.Join(gitDir, "objects", "tmp_objdir-incoming-test")
			if err := os.MkdirAll(filepath.Join(q, "pack"), 0o700); err != nil {
				return err
			}
			defer func() { _ = os.RemoveAll(q) }()
			git(t, e.src, c1+"\n", "pack-objects", "-q", "--revs", filepath.Join(q, "pack", "pack"))
			if err := tc.plant(q); err != nil {
				return err
			}
			return push.Commit(t.Context(), push.Request{
				Git: sandbox,
				WAL: e.w, Admit: e.admit, Refs: policy.RefChecker{}, RepoID: e.id,
				Snapshot: snap, GitDir: gitDir, Quarantine: q, Lines: []byte(line(zero, c1, "refs/heads/main")),
			})
		})
		switch {
		case tc.ok && err != nil:
			t.Errorf("%s: Commit = %v, want nil", tc.name, err)
		case !tc.ok && (!errors.Is(err, push.ErrRefused) || !strings.Contains(err.Error(), "quarantine")):
			t.Errorf("%s: Commit = %v, want a refusal for the quarantine", tc.name, err)
		}
	}
}

// A pack that the disk damaged after git wrote it must not be committed.
func TestDamagedPack(t *testing.T) {
	e := newEnv(t)
	c := e.commit()
	for _, tc := range []struct {
		name, pattern string
		back          int
	}{
		// The last object is a blob, which the connectivity check doesn't read.
		{"pack", "*.pack", 21},
		{"index", "*.idx", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := e.manifest().Version
			err := e.c.Write(t.Context(), e.id, func(gitDir string, snap manifest.Snapshot) error {
				q := filepath.Join(gitDir, "objects", "tmp_objdir-incoming-test")
				if err := os.MkdirAll(filepath.Join(q, "pack"), 0o700); err != nil {
					return err
				}
				defer func() { _ = os.RemoveAll(q) }()
				git(t, e.src, c+"\n", "pack-objects", "-q", "--revs", filepath.Join(q, "pack", "pack"))
				if err := damage(filepath.Join(q, "pack", tc.pattern), tc.back); err != nil {
					return err
				}
				return push.Commit(t.Context(), push.Request{
					Git: sandbox,
					WAL: e.w, Admit: e.admit, Refs: policy.RefChecker{}, RepoID: e.id,
					Snapshot: snap, GitDir: gitDir, Quarantine: q, Lines: []byte(line(zero, c, "refs/heads/main")),
				})
			})
			if !errors.Is(err, wal.ErrDamagedPack) {
				t.Errorf("Commit = %v, want ErrDamagedPack", err)
			}
			if e.manifest().Version != before {
				t.Error("a damaged push changed the manifest")
			}
			for o, err := range e.s.List(t.Context(), "repos/"+e.id+"/packs/", "") {
				t.Errorf("a damaged push uploaded %s, %v", o.Key, err)
			}
		})
	}
}

// damage flips the byte that is back bytes before the end of the one file that
// matches pattern.
func damage(pattern string, back int) error {
	files, err := filepath.Glob(pattern)
	if err != nil || len(files) != 1 {
		return fmt.Errorf("files %v: %w", files, err)
	}
	b, err := os.ReadFile(files[0])
	if err != nil {
		return err
	}
	b[len(b)-back] ^= 1
	if err := os.Remove(files[0]); err != nil {
		return err
	}
	return os.WriteFile(files[0], b, 0o400)
}

// TestQuarantineEscape checks that Commit doesn't read a pack outside the
// repository through a symlinked quarantine directory.
func TestQuarantineEscape(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	err := e.c.Write(t.Context(), e.id, func(gitDir string, snap manifest.Snapshot) error {
		q := filepath.Join(gitDir, "objects", "tmp_objdir-incoming-test")
		outside := t.TempDir()
		git(t, e.src, c1+"\n", "pack-objects", "-q", "--revs", filepath.Join(outside, "pack"))
		if err := os.Mkdir(q, 0o700); err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(q) }()
		if err := os.Symlink(outside, filepath.Join(q, "pack")); err != nil {
			return err
		}
		return push.Commit(t.Context(), push.Request{
			Git: sandbox,
			WAL: e.w, Admit: e.admit, Refs: policy.RefChecker{}, RepoID: e.id,
			Snapshot: snap, GitDir: gitDir, Quarantine: q, Lines: []byte(line(zero, c1, "refs/heads/main")),
		})
	})
	if err == nil {
		t.Fatal("Commit read a pack outside the repository")
	}
}

func TestAdmissionRequest(t *testing.T) {
	e := newEnv(t)
	if _, err := e.w.SetVisibility(t.Context(), wal.Actor{}, e.id, e.manifest(), margitv1.Visibility_VISIBILITY_PUBLIC); err != nil {
		t.Fatal(err)
	}
	c1 := e.commit()
	var got *margitv1.AdmissionRequest
	e.admit = func(_ context.Context, req *margitv1.AdmissionRequest) error {
		got = req
		return nil
	}
	lines := line(zero, c1, "refs/heads/main") + line(zero, zero, "refs/heads/gone")
	if err := e.push(lines, []string{c1}); err != nil {
		t.Fatal(err)
	}
	want := &margitv1.AdmissionRequest{
		SchemaVersion: admission.SchemaVersion,
		RepoId:        e.id,
		Org:           "acme",
		Repo:          "widgets",
		Principal:     &margitv1.Principal{Subject: "alice", Groups: []string{"dev"}, Scopes: []string{"acme/widgets:write"}, TokenId: "t1"},
		Updates: []*margitv1.RefUpdate{
			{Ref: []byte("refs/heads/main"), NewOid: c1},
			{Ref: []byte("refs/heads/gone")},
		},
		Visibility: margitv1.Visibility_VISIBILITY_PUBLIC,
	}
	if !proto.Equal(got, want) {
		t.Errorf("admission request\n got %v\nwant %v", got, want)
	}
}

func TestAdmissionDenies(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	if err := e.push(line(zero, c1, "refs/heads/main"), []string{c1}); err != nil {
		t.Fatal(err)
	}
	before := e.manifest().Manifest.GetSeq()
	c2 := e.commit()
	denied := fmt.Errorf("%w: no write access", admission.ErrDenied)
	broken := errors.New("openfga: connection refused")
	for _, tc := range []struct {
		name   string
		lines  string
		revs   []string
		reason error
	}{
		{"update", line(c1, c2, "refs/heads/main"), []string{c2}, denied},
		{"no-op delete", line(zero, zero, "refs/heads/gone"), noQuarantine, denied},
		// Without admission first, these would fail on the existing ref.
		{"stale", line(zero, c2, "refs/heads/main"), []string{c2}, denied},
		{"directory conflict", line(zero, c2, "refs/heads/main/x"), []string{c2}, denied},
		{"no decision", line(c1, c2, "refs/heads/main"), []string{c2}, broken},
	} {
		e.admit = func(context.Context, *margitv1.AdmissionRequest) error { return tc.reason }
		err := e.push(tc.lines, tc.revs)
		if !errors.Is(err, tc.reason) || errors.Is(err, push.ErrRefused) {
			t.Errorf("%s: Commit = %v, want %v", tc.name, err, tc.reason)
		}
		if seq := e.manifest().Manifest.GetSeq(); seq != before {
			t.Errorf("%s: manifest at seq %d, want %d", tc.name, seq, before)
		}
	}
}

func TestPushRecordsActor(t *testing.T) {
	e := newEnv(t)
	requestid.Middleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		e.ctx = r.Context()
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	c1 := e.commit()
	if err := e.push(line(zero, c1, "refs/heads/main"), []string{c1}); err != nil {
		t.Fatal(err)
	}

	es := e.manifest().Manifest.GetEntries()
	_, entry, err := wal.Read(t.Context(), e.s, signingtest.Verifier(t, fake.New(nil)), e.id, es[len(es)-1])
	if err != nil {
		t.Fatal(err)
	}
	if entry.GetPush().GetCertificate() != nil {
		t.Error("unsigned push has a certificate")
	}
	id := requestid.FromContext(e.ctx)
	if entry.GetActor() != alice.Subject || entry.GetActorTokenId() != alice.TokenID || entry.GetRequestId() != id || id == "" {
		t.Errorf("entry = %v, want actor %s, token %s and request %s", entry, alice.Subject, alice.TokenID, id)
	}
}

// reviewMarker is the pod's marker for the repository in every push of pushOn.
const reviewMarker = "initial-01ARYZ6S41TSV4RRFFQ69G5FAV"

// pushOn runs Commit for lines on snap, which may be older than the manifest,
// so the push's CAS loses to the writes made since. A zero snap stands for the one
// that the cache was reconciled to.
func (e *env) pushOn(snap manifest.Snapshot, lines string, revs []string) error {
	e.t.Helper()
	return e.c.Write(e.t.Context(), e.id, func(gitDir string, cached manifest.Snapshot) error {
		if snap.Manifest == nil {
			snap = cached
		}
		q := filepath.Join(gitDir, "objects", "tmp_objdir-incoming-test")
		if err := os.MkdirAll(filepath.Join(q, "pack"), 0o700); err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(q) }()
		if len(revs) > 0 {
			git(e.t, e.src, strings.Join(revs, "\n")+"\n", "pack-objects", "-q", "--revs", filepath.Join(q, "pack", "pack"))
		}
		return push.Commit(e.ctx, push.Request{
			Git: e.runner(),
			WAL: e.w.WithReviewMarkers(map[string]string{e.id: reviewMarker}), Admit: e.admit,
			Refs: policy.RefChecker{Signers: e.signers}, Principal: alice,
			Org: "acme", Repo: "widgets", RepoID: e.id,
			Snapshot: snap, GitDir: gitDir, Quarantine: q, Lines: []byte(lines),
			Retried: e.retried, AccountID: e.account, AddPacks: e.addPacks,
			OrgID: e.org, FinalAuthz: e.final,
		})
	})
}

// TestRetry checks which writes since a push read the manifest let it commit
// on the newer one. See docs/adr/0043-disjoint-cas-retry.md.
func TestRetry(t *testing.T) {
	for name, tc := range map[string]struct {
		// other is the write made after the push read the manifest.
		other func(e *env, c string)
		// lines are the push's, and want is whether it commits.
		lines func(c string) string
		want  bool
	}{
		"other ref": {
			other: func(e *env, c string) { e.mustPush(line(zero, c, "refs/heads/dev"), []string{c}) },
			lines: func(c string) string { return line(zero, c, "refs/heads/main") },
			want:  true,
		},
		"same ref": {
			other: func(e *env, c string) { e.mustPush(line(zero, c, "refs/heads/main"), []string{c}) },
			lines: func(c string) string { return line(zero, c, "refs/heads/main") },
		},
		"visibility": {
			other: func(e *env, _ string) {
				if _, err := e.w.SetVisibility(e.t.Context(), wal.Actor{}, e.id, e.manifest(), margitv1.Visibility_VISIBILITY_PUBLIC); err != nil {
					e.t.Fatal(err)
				}
			},
			lines: func(c string) string { return line(zero, c, "refs/heads/main") },
		},
		"directory/file": {
			other: func(e *env, c string) { e.mustPush(line(zero, c, "refs/heads/a"), []string{c}) },
			lines: func(c string) string { return line(zero, c, "refs/heads/a/b") },
		},
		"dropped delete": {
			other: func(e *env, c string) { e.mustPush(line(zero, c, "refs/heads/dev"), []string{c}) },
			lines: func(c string) string { return line(zero, zero, "refs/heads/dev") + line(zero, c, "refs/heads/main") },
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			c := e.commit()
			snap := e.manifest()
			tc.other(e, c)
			before := e.refs()
			retried := 0
			e.retried = func() { retried++ }

			err := e.pushOn(snap, tc.lines(c), []string{c})
			if retried != 1 {
				t.Errorf("Retried called %d times, want 1", retried)
			}
			if !tc.want {
				if !errors.Is(err, wal.ErrConflict) {
					t.Fatalf("Commit = %v, want ErrConflict", err)
				}
				if got := e.refs(); !maps.Equal(got, before) {
					t.Fatalf("refs %v, want %v", got, before)
				}
				return
			}
			if err != nil {
				t.Fatalf("Commit: %v", err)
			}
			if got := e.refs(); got["refs/heads/main"] != c || got["refs/heads/dev"] != c {
				t.Fatalf("refs %v, want main and dev at %s", got, c)
			}
		})
	}
}

func (e *env) mustPush(lines string, revs []string) {
	e.t.Helper()
	if err := e.push(lines, revs); err != nil {
		e.t.Fatal(err)
	}
}

// A cat-file answer that doesn't name each object once, in order, fails the
// push. Only a compromised git gives one.
func TestCatFileAnswer(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	other := strings.Repeat("1", 40)
	for _, tc := range []struct {
		name   string
		answer func(c1 string) string
	}{
		{"no line", func(string) string { return "" }},
		{"another object", func(string) string { return other + " commit\n" }},
		{"extra line", func(c1 string) string { return c1 + " commit\n" + other + " commit\n" }},
		{"no newline", func(c1 string) string { return c1 + " commit" }},
		{"past the cap", func(c1 string) string { return strings.Repeat(c1+" commit\n", 1000) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			c1 := e.commit()
			dir := t.TempDir()
			answer := filepath.Join(dir, "answer")
			if err := os.WriteFile(answer, []byte(tc.answer(c1)), 0o600); err != nil {
				t.Fatal(err)
			}
			script := fmt.Sprintf("#!/bin/sh\nfor a; do if [ \"$a\" = cat-file ]; then cat >/dev/null; cat %s; exit 0; fi; done\nexec %s \"$@\"\n", gitexectest.ShellQuote(answer), gitexectest.ShellQuote(realGit))
			if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			e.git = gitexectest.PassThrough(t)
			if err := e.push(line(zero, c1, "refs/heads/main"), []string{c1}); err == nil {
				t.Fatal("push succeeded")
			}
			if got := e.refs(); len(got) != 0 {
				t.Fatalf("refs = %v, want none", got)
			}
		})
	}
}
