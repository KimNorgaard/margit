package register_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/usecases/register"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	repoID = "01JF0000000000000000000000"
	marker = "initial-01ARYZ6S41TSV4RRFFQ69G5FAV"

	pr1 = "01ARYZ6S41TSV4RRFFQ69G5FP1"
	pr2 = "01ARYZ6S41TSV4RRFFQ69G5FP2"
	v1  = "01ARYZ6S41TSV4RRFFQ69G5FV1"
	v2  = "01ARYZ6S41TSV4RRFFQ69G5FV2"

	devRef  = "refs/heads/dev"
	mainRef = "refs/heads/main"
	sideRef = "refs/heads/side"
)

var (
	alice = person("alice", "01ARYZ6S41TSV4RRFFQ69G5FA1")
	bob   = person("bob", "01ARYZ6S41TSV4RRFFQ69G5FB2")
	carol = person("carol", "01ARYZ6S41TSV4RRFFQ69G5FC3")
)

func person(name, account string) wal.Actor {
	return wal.Actor{Subject: "oidc-0123456789abcdef0123456789abcdef:" + name, AccountID: account, TokenID: "t-" + name}
}

func TestMain(m *testing.M) { gitexectest.Main(m) }

func git(t *testing.T, dir, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir, cmd.Stdin = dir, strings.NewReader(stdin)

	// Inherited variables such as GIT_DIR would point git at another repository.
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"}

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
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

	e, _ := newEnv(t)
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

// env is a stored repository and the repository its commits are made in.
type env struct {
	t   *testing.T
	s   *fake.Store
	src string

	// w writes as another pod does, past the hooks of a Registrar.
	w *wal.Writer
}

// newEnv stores a repository with review state whose main is one commit after the
// base and whose dev is two commits after it.
func newEnv(t *testing.T) (e *env, c register.Comparison) {
	t.Helper()
	s := fake.New(nil)
	e = &env{t: t, s: s, src: t.TempDir()}
	e.w = wal.NewWriter(s, e.guard(), signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repoID: marker})
	if _, err := e.w.Create(t.Context(), wal.Actor{}, repoID, "acme", "app", []byte(mainRef)); err != nil {
		t.Fatal(err)
	}
	git(t, e.src, "", "init", "-q")
	base := e.chain("", 1)[0]
	c = register.Comparison{SourceOID: e.chain(base, 2)[1], TargetOID: e.chain(base, 1)[0], MergeBase: base}
	e.move(wal.Actor{}, nil, mainRef, "", c.TargetOID)
	e.move(wal.Actor{}, nil, devRef, "", c.SourceOID)
	e.move(wal.Actor{}, nil, sideRef, "", base)
	waltest.EnableReview(t, s, signingtest.Signer(), repoID, marker)
	return e, c
}

func (e *env) guard() *wal.Guard {
	return wal.NewGuard(e.s, signingtest.Verifier(e.t, fake.New(time.Now)))
}

// chain makes n commits in a row on parent, or without a parent if it is empty.
func (e *env) chain(parent string, n int) []string {
	e.t.Helper()
	var in strings.Builder
	for i := range n {
		// The message keeps the commits of two chains apart.
		msg := e.t.TempDir()
		fmt.Fprintf(&in, "commit refs/heads/chain\ncommitter t <t@example.com> %d +0000\ndata %d\n%s\n", 1700000000+i, len(msg), msg)
		if i == 0 && parent != "" {
			fmt.Fprintf(&in, "from %s\n", parent)
		}
	}
	git(e.t, e.src, in.String(), "fast-import", "--quiet", "--force")
	return strings.Fields(git(e.t, e.src, "", "rev-list", "--reverse", "--topo-order", fmt.Sprintf("--max-count=%d", n), "refs/heads/chain"))
}

// move pushes one ref as a, with a pack of next's history, and records a for the
// commits introduced.
func (e *env) move(a wal.Actor, introduced []string, ref, old, next string) {
	e.t.Helper()
	var pack *wal.Pack
	if next != "" {
		name := filepath.Join(e.t.TempDir(), "pack")
		sum := git(e.t, e.src, next+"\n", "pack-objects", "-q", "--revs", name)
		open := func(ext string) io.ReadSeeker {
			b, err := os.ReadFile(name + "-" + sum + ext) // #nosec G304 -- A file that git wrote for this test.
			if err != nil {
				e.t.Fatal(err)
			}
			return bytes.NewReader(b)
		}
		pack = &wal.Pack{Data: open(".pack"), Index: open(".idx")}
	}
	review := wal.Review{Introduced: func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]wal.IntroducedCommit, error) {
		commits := make([]wal.IntroducedCommit, len(introduced))
		for i, oid := range introduced {
			commits[i].OID = oid
		}
		return commits, nil
	}}
	update := &margitv1.RefUpdate{Ref: []byte(ref), OldOid: old, NewOid: next}
	if _, err := e.w.PushReview(e.t.Context(), a, repoID, e.snapshot(), []*margitv1.RefUpdate{update}, pack, nil, review); err != nil {
		e.t.Fatal(err)
	}
}

// snapshot reads the manifest as a pod that starts now, which checks its head
// entry.
func (e *env) snapshot() manifest.Snapshot {
	e.t.Helper()
	snap, err := e.guard().Read(e.t.Context(), repoID)
	if err != nil {
		e.t.Fatal(err)
	}
	return snap
}

func (e *env) keys() []string {
	e.t.Helper()
	var keys []string
	for o, err := range e.s.List(e.t.Context(), "", "") {
		if err != nil {
			e.t.Fatal(err)
		}
		keys = append(keys, o.Key)
	}
	return keys
}

// unchanged runs fn and fails the test if it stored anything. An attempt uploads
// its entry before the CAS, so no new object means no CAS either.
func (e *env) unchanged(name string, fn func()) {
	e.t.Helper()
	before, keys := e.snapshot(), e.keys()
	fn()
	if after := e.snapshot(); after.Version != before.Version || !slices.Equal(e.keys(), keys) {
		e.t.Errorf("%s: the bucket changed", name)
	}
}

// casHook calls before ahead of each manifest CAS.
type casHook struct {
	*fake.Store
	before func()
}

func (h *casHook) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if key == manifest.Key(repoID) && h.before != nil {
		h.before()
	}
	return h.Store.Put(ctx, key, body, size, cond)
}

// pod returns a Registrar with its own guard, cache and marker. before runs ahead
// of each of its CASes, unless it is nil.
func (e *env) pod(marker string, before func()) register.Registrar {
	e.t.Helper()
	g := e.guard()
	w := wal.NewWriter(&casHook{e.s, before}, g, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repoID: marker})
	return register.Registrar{Guard: g, WAL: w, Cache: cache.New(e.t.TempDir(), e.s, g, cache.Options{}), Git: gitexectest.Runner()}
}

func id(pullRequest, version string) register.ID {
	return register.ID{RepositoryID: repoID, Marker: marker, PullRequestID: pullRequest, VersionID: version}
}

// caller is a, who keeps their access.
func caller(a wal.Actor) register.Caller {
	return register.Caller{Actor: a, Authorize: func(context.Context) (wal.Actor, error) { return a, nil }}
}

func open(t *testing.T, r register.Registrar, a wal.Actor, id register.ID, c register.Comparison) (register.Registration, error) {
	t.Helper()
	return r.PullRequest(t.Context(), caller(a), repoID, id, []byte(devRef), []byte(mainRef), c)
}

func equal(a, b register.Registration) bool {
	return proto.Equal(a.PullRequest, b.PullRequest) && proto.Equal(a.Version, b.Version)
}

func registration(opener, author wal.Actor, c register.Comparison) register.Registration {
	return register.Registration{
		PullRequest: &margitv1.ReviewPullRequest{
			OpenerAccountId: opener.AccountID, OpenerSubject: opener.Subject,
			SourceRef: []byte(devRef), TargetRef: []byte(mainRef), FirstVersionId: v1,
		},
		Version: &margitv1.ReviewVersion{
			AuthorAccountId: author.AccountID, AuthorSubject: author.Subject,
			SourceOid: c.SourceOID, TargetOid: c.TargetOID, MergeBase: c.MergeBase,
		},
	}
}

// The people come from the caller, a later version keeps the opener and the refs,
// and sending a request again changes nothing, even after a branch has moved.
func TestRegister(t *testing.T) {
	e, c := newEnv(t)
	r := e.pod(marker, nil)
	before := e.snapshot().Manifest

	want := registration(alice, alice, c)
	if got, err := open(t, r, alice, id(pr1, v1), c); err != nil || !equal(got, want) {
		t.Fatalf("PullRequest = %v, %v, want %v", got, err, want)
	}
	m := e.snapshot().Manifest
	if m.GetSeq() != before.GetSeq()+1 || m.GetReview().GetThroughSeq() != m.GetSeq() || !slices.EqualFunc(m.GetRefs(), before.GetRefs(), func(a, b *margitv1.Ref) bool { return proto.Equal(a, b) }) {
		t.Errorf("manifest %v, want one more commit, a complete index and the same refs", m)
	}
	_, entry, err := wal.Read(t.Context(), e.s, signingtest.Verifier(t, fake.New(time.Now)), repoID, m.GetEntries()[len(m.GetEntries())-1])
	if err != nil {
		t.Fatal(err)
	}
	if body := entry.GetRegisterPullRequest(); entry.GetActorAccountId() != alice.AccountID || entry.GetActorTokenId() != alice.TokenID || body.GetPullRequestId() != pr1 || !proto.Equal(body.GetPullRequest(), want.PullRequest) || !proto.Equal(body.GetFirstVersion(), want.Version) {
		t.Errorf("entry %v, want the registration by alice", entry)
	}

	// Someone else refreshes it after a push.
	next := c
	next.SourceOID = e.chain(c.SourceOID, 1)[0]
	e.move(bob, []string{next.SourceOID}, devRef, c.SourceOID, next.SourceOID)
	later := registration(alice, bob, next)
	if got, err := r.Version(t.Context(), caller(bob), repoID, id(pr1, v2), next); err != nil || !equal(got, later) {
		t.Fatalf("Version = %v, %v, want %v", got, err, later)
	}

	// A version ID is unique only within its pull request.
	if _, err := open(t, r, bob, id(pr2, v1), next); err != nil {
		t.Errorf("the same version ID in another pull request: %v", err)
	}
	e.move(wal.Actor{}, nil, devRef, next.SourceOID, "")

	other := e.pod(marker, nil)
	renewed := alice
	renewed.TokenID, renewed.RequestID = "t-renewed", "other"
	e.unchanged("replay", func() {
		if got, err := open(t, other, renewed, id(pr1, v1), c); err != nil || !equal(got, want) {
			t.Errorf("PullRequest again = %v, %v, want %v", got, err, want)
		}
		if got, err := other.Version(t.Context(), caller(bob), repoID, id(pr1, v2), next); err != nil || !equal(got, later) {
			t.Errorf("Version again = %v, %v, want %v", got, err, later)
		}
		if got, err := other.Get(t.Context(), repoID, e.snapshot().Manifest, id(pr1, v1)); err != nil || !equal(got, want) {
			t.Errorf("Get = %v, %v, want %v", got, err, want)
		}
		if got, err := other.Get(t.Context(), repoID, e.snapshot().Manifest, id(pr1, v2)); err != nil || !equal(got, later) {
			t.Errorf("Get of the later version = %v, %v, want %v", got, err, later)
		}
	})
}

// Registered IDs take no other value, whoever sends it.
func TestMismatch(t *testing.T) {
	e, c := newEnv(t)
	r := e.pod(marker, nil)
	if _, err := open(t, r, alice, id(pr1, v1), c); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Version(t.Context(), caller(bob), repoID, id(pr1, v2), c); err != nil {
		t.Fatal(err)
	}
	login := alice
	login.Subject += "2"
	swapped := register.Comparison{SourceOID: c.TargetOID, TargetOID: c.SourceOID, MergeBase: c.MergeBase}
	source, target, mergeBase := c, c, c
	source.SourceOID, target.TargetOID, mergeBase.MergeBase = c.MergeBase, c.MergeBase, c.TargetOID

	e.unchanged("mismatch", func() {
		for name, tc := range map[string]struct {
			actor          wal.Actor
			version        string
			source, target string
			c              register.Comparison
		}{
			"other account":       {bob, v1, devRef, mainRef, c},
			"other login":         {login, v1, devRef, mainRef, c},
			"other source ref":    {alice, v1, sideRef, mainRef, c},
			"other target ref":    {alice, v1, devRef, sideRef, c},
			"swapped refs":        {alice, v1, mainRef, devRef, swapped},
			"other first version": {alice, v2, devRef, mainRef, c},
			"other source":        {alice, v1, devRef, mainRef, source},
			"other target":        {alice, v1, devRef, mainRef, target},
			"other merge base":    {alice, v1, devRef, mainRef, mergeBase},
		} {
			if _, err := r.PullRequest(t.Context(), caller(tc.actor), repoID, id(pr1, tc.version), []byte(tc.source), []byte(tc.target), tc.c); !errors.Is(err, register.ErrMismatch) {
				t.Errorf("%s: PullRequest = %v, want ErrMismatch", name, err)
			}
		}
		for name, tc := range map[string]struct {
			actor wal.Actor
			c     register.Comparison
		}{
			"other account": {alice, c}, "other source": {bob, source}, "other target": {bob, target}, "other merge base": {bob, mergeBase},
		} {
			if _, err := r.Version(t.Context(), caller(tc.actor), repoID, id(pr1, v2), tc.c); !errors.Is(err, register.ErrMismatch) {
				t.Errorf("%s: Version = %v, want ErrMismatch", name, err)
			}
		}
	})
}

func TestRefused(t *testing.T) {
	e, c := newEnv(t)
	unrelated := e.chain("", 1)[0]
	e.move(wal.Actor{}, nil, "refs/heads/unrelated", "", unrelated)
	r := e.pod(marker, nil)
	if _, err := open(t, r, alice, id(pr1, v1), c); err != nil {
		t.Fatal(err)
	}
	edit := func(fn func(*register.Comparison)) register.Comparison {
		c := c
		fn(&c)
		return c
	}
	otherRepo, otherMarker, restored := id(pr2, v2), id(pr2, v2), id(pr2, v2)
	otherRepo.RepositoryID = "01JF0000000000000000000009"
	otherRepoBadID := otherRepo
	otherRepoBadID.VersionID = "1"
	otherMarker.Marker = "initial-01ARYZ6S41TSV4RRFFQ69G5FAX"
	restored.Marker = "restored-01ARYZ6S41TSV4RRFFQ69G5FAV"

	for name, tc := range map[string]struct {
		actor          wal.Actor
		id             register.ID
		source, target string
		c              register.Comparison
		want           error
	}{
		"no account":                     {wal.Actor{Subject: alice.Subject}, id(pr2, v2), devRef, mainRef, c, register.ErrNoAccount},
		"service account":                {wal.Actor{Subject: "serviceaccount:ci", AccountID: alice.AccountID}, id(pr2, v2), devRef, mainRef, c, reviewindex.ErrRecord},
		"other repository":               {alice, otherRepo, devRef, mainRef, c, register.ErrRefused},
		"other repository, malformed ID": {alice, otherRepoBadID, devRef, mainRef, c, register.ErrInvalid},
		"other repository, tag":          {alice, otherRepo, "refs/tags/v1", mainRef, c, register.ErrInvalid},
		"other repository, not a commit": {alice, otherRepo, devRef, mainRef, edit(func(c *register.Comparison) { c.SourceOID = "dev" }), register.ErrInvalid},
		"other marker":                   {alice, otherMarker, devRef, mainRef, c, wal.ErrReviewUnavailable},
		"restored marker":                {alice, restored, devRef, mainRef, c, wal.ErrReviewUnavailable},
		"malformed ID":                   {alice, id("1", v2), devRef, mainRef, c, register.ErrInvalid},
		"tag":                            {alice, id(pr2, v2), "refs/tags/v1", mainRef, c, register.ErrInvalid},
		"one ref":                        {alice, id(pr2, v2), devRef, devRef, c, register.ErrInvalid},
		"revision as commit":             {alice, id(pr2, v2), devRef, mainRef, edit(func(c *register.Comparison) { c.SourceOID = "dev" }), register.ErrInvalid},
		"missing branch":                 {alice, id(pr2, v2), "refs/heads/gone", mainRef, c, register.ErrRefused},
		"other source tip":               {alice, id(pr2, v2), devRef, mainRef, edit(func(c *register.Comparison) { c.SourceOID = c.MergeBase }), register.ErrRefused},
		"other target tip":               {alice, id(pr2, v2), devRef, mainRef, edit(func(c *register.Comparison) { c.TargetOID = c.MergeBase }), register.ErrRefused},
		"other merge base":               {alice, id(pr2, v2), devRef, mainRef, edit(func(c *register.Comparison) { c.MergeBase = c.TargetOID }), register.ErrRefused},
		"unrelated history":              {alice, id(pr2, v2), "refs/heads/unrelated", mainRef, edit(func(c *register.Comparison) { c.SourceOID = unrelated }), register.ErrRefused},
	} {
		e.unchanged(name, func() {
			if got, err := r.PullRequest(t.Context(), caller(tc.actor), repoID, tc.id, []byte(tc.source), []byte(tc.target), tc.c); !errors.Is(err, tc.want) || got.PullRequest != nil || got.Version != nil {
				t.Errorf("%s: PullRequest = %v, %v, want %v", name, got, err, tc.want)
			}
		})
	}

	// The refs of a later version come from the registration.
	stale := edit(func(c *register.Comparison) { c.TargetOID = c.MergeBase })
	unmerged := edit(func(c *register.Comparison) { c.MergeBase = c.TargetOID })
	for name, tc := range map[string]struct {
		id   register.ID
		c    register.Comparison
		want error
	}{
		"unregistered pull request":      {id(pr2, v2), c, register.ErrNotRegistered},
		"other tip":                      {id(pr1, v2), stale, register.ErrRefused},
		"other merge base":               {id(pr1, v2), unmerged, register.ErrRefused},
		"other marker":                   {otherMarker, c, wal.ErrReviewUnavailable},
		"other repository":               {otherRepo, c, register.ErrRefused},
		"other repository, malformed ID": {otherRepoBadID, c, register.ErrInvalid},
		"other repository, not a commit": {otherRepo, edit(func(c *register.Comparison) { c.SourceOID = "dev" }), register.ErrInvalid},
	} {
		e.unchanged(name, func() {
			if _, err := r.Version(t.Context(), caller(alice), repoID, tc.id, tc.c); !errors.Is(err, tc.want) {
				t.Errorf("%s: Version = %v, want %v", name, err, tc.want)
			}
		})
	}

	for name, tc := range map[string]struct {
		id   register.ID
		want error
	}{
		"unknown pull request":          {id(pr2, v1), register.ErrNotRegistered},
		"unknown version":               {id(pr1, v2), register.ErrNotRegistered},
		"malformed ID":                  {id(pr1, "1"), reviewindex.ErrKey},
		"other marker":                  {otherMarker, wal.ErrReviewUnavailable},
		"other repository, same marker": {otherRepo, register.ErrRefused},
	} {
		if _, err := r.Get(t.Context(), repoID, e.snapshot().Manifest, tc.id); !errors.Is(err, tc.want) {
			t.Errorf("%s: Get = %v, want %v", name, err, tc.want)
		}
	}
}

// After a restore the operator gives the pod a restored marker. The first commit
// then leaves a gap, which also stops a pod with the old marker.
func TestAfterRestore(t *testing.T) {
	e, c := newEnv(t)
	if _, err := open(t, e.pod(marker, nil), alice, id(pr1, v1), c); err != nil {
		t.Fatal(err)
	}
	refuses := func(name string, r register.Registrar) {
		t.Helper()
		e.unchanged(name, func() {
			_, replay := open(t, r, alice, id(pr1, v1), c)
			_, first := open(t, r, alice, id(pr2, v1), c)
			_, later := r.Version(t.Context(), caller(alice), repoID, id(pr1, v2), c)
			_, get := r.Get(t.Context(), repoID, e.snapshot().Manifest, id(pr1, v1))
			for op, err := range map[string]error{"replay": replay, "first": first, "later": later, "get": get} {
				if !errors.Is(err, wal.ErrReviewUnavailable) {
					t.Errorf("%s, %s: %v, want ErrReviewUnavailable", name, op, err)
				}
			}
		})
	}
	const restored = "restored-01ARYZ6S41TSV4RRFFQ69G5FAV"
	refuses("restored marker", e.pod(restored, nil))
	refuses("no marker", e.pod("", nil))
	w := e.w.WithReviewMarkers(map[string]string{repoID: restored})
	if _, err := w.SetVisibility(t.Context(), wal.Actor{}, repoID, e.snapshot(), margitv1.Visibility_VISIBILITY_PUBLIC); err != nil {
		t.Fatal(err)
	}
	refuses("gap", e.pod(marker, nil))
}

// Another write wins the first CAS, and the retry judges the newer manifest.
func TestLostCAS(t *testing.T) {
	for name, tc := range map[string]struct {
		rival func(e *env, c register.Comparison)
		want  error

		// Whether the pull request is registered with alice as its opener.
		registered bool
	}{
		"other ref":     {func(e *env, c register.Comparison) { e.move(bob, nil, sideRef, c.MergeBase, c.TargetOID) }, nil, true},
		"source moved":  {func(e *env, c register.Comparison) { e.move(bob, nil, devRef, c.SourceOID, c.MergeBase) }, register.ErrRefused, false},
		"target moved":  {func(e *env, c register.Comparison) { e.move(bob, nil, mainRef, c.TargetOID, c.MergeBase) }, register.ErrRefused, false},
		"source gone":   {func(e *env, c register.Comparison) { e.move(bob, nil, devRef, c.SourceOID, "") }, register.ErrRefused, false},
		"same request":  {func(e *env, c register.Comparison) { e.open(alice, c) }, nil, true},
		"other opener":  {func(e *env, c register.Comparison) { e.open(bob, c) }, register.ErrMismatch, false},
		"index has gap": {func(e *env, _ register.Comparison) { e.leaveGap() }, wal.ErrReviewUnavailable, false},
	} {
		t.Run(name, func(t *testing.T) {
			e, c := newEnv(t)
			calls := 0
			r := e.pod(marker, func() {
				if calls++; calls == 1 {
					tc.rival(e, c)
				}
			})
			start := e.snapshot().Manifest.GetSeq()
			got, err := open(t, r, alice, id(pr1, v1), c)
			if !errors.Is(err, tc.want) || errors.Is(err, wal.ErrConflict) || calls == 0 {
				t.Fatalf("PullRequest = %v after %d CASes, want %v", err, calls, tc.want)
			}
			if tc.registered != equal(got, registration(alice, alice, c)) {
				t.Errorf("PullRequest = %v, want alice's registration: %t", got, tc.registered)
			}

			// The rival's commit, and ours if the rival did something else.
			want := start + 1
			if name == "other ref" {
				want++
			}
			if seq := e.snapshot().Manifest.GetSeq(); seq != want {
				t.Errorf("seq %d, want %d", seq, want)
			}
		})
	}
}

func (e *env) open(a wal.Actor, c register.Comparison) {
	e.t.Helper()
	if _, err := open(e.t, e.pod(marker, nil), a, id(pr1, v1), c); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) leaveGap() {
	e.t.Helper()
	w := e.w.WithReviewMarkers(map[string]string{repoID: "restored-01ARYZ6S41TSV4RRFFQ69G5FAV"})
	if _, err := w.SetVisibility(e.t.Context(), wal.Actor{}, repoID, e.snapshot(), margitv1.Visibility_VISIBILITY_PUBLIC); err != nil {
		e.t.Fatal(err)
	}
}

// A later version checks its branches again on a retry too, and a write before
// every CAS ends in a definite error.
func TestVersionLostCAS(t *testing.T) {
	e, c := newEnv(t)
	e.open(alice, c)
	r := e.pod(marker, func() { e.move(bob, nil, mainRef, c.TargetOID, c.MergeBase) })
	if _, err := r.Version(t.Context(), caller(bob), repoID, id(pr1, v2), c); !errors.Is(err, register.ErrRefused) {
		t.Errorf("target moved: Version = %v, want ErrRefused", err)
	}
	e.move(bob, nil, mainRef, c.MergeBase, c.TargetOID)

	calls, visibility := 0, []margitv1.Visibility{margitv1.Visibility_VISIBILITY_PUBLIC, margitv1.Visibility_VISIBILITY_PRIVATE}
	r = e.pod(marker, func() {
		if _, err := e.w.SetVisibility(t.Context(), wal.Actor{}, repoID, e.snapshot(), visibility[calls%2]); err != nil {
			t.Fatal(err)
		}
		calls++
	})
	if _, err := r.Version(t.Context(), caller(bob), repoID, id(pr1, v2), c); !errors.Is(err, wal.ErrConflict) || calls != 6 {
		t.Errorf("a write before every CAS: Version = %v after %d attempts, want ErrConflict after 6", err, calls)
	}
	if _, err := r.Get(t.Context(), repoID, e.snapshot().Manifest, id(pr1, v2)); !errors.Is(err, register.ErrNotRegistered) {
		t.Errorf("Get = %v, want ErrNotRegistered", err)
	}
}

// Pods that register one ID for different people agree on the winner.
func TestConcurrentOpeners(t *testing.T) {
	e, c := newEnv(t)
	people := []wal.Actor{alice, bob, carol, alice}
	got := make([]register.Registration, len(people))
	errs := make([]error, len(people))
	var wg sync.WaitGroup
	for i, a := range people {
		r := e.pod(marker, nil)
		wg.Go(func() {
			got[i], errs[i] = r.PullRequest(t.Context(), caller(a), repoID, id(pr1, v1), []byte(devRef), []byte(mainRef), c)
		})
	}
	wg.Wait()
	stored, err := e.pod(marker, nil).Get(t.Context(), repoID, e.snapshot().Manifest, id(pr1, v1))
	if err != nil {
		t.Fatal(err)
	}
	for i, a := range people {
		if a.AccountID == stored.PullRequest.GetOpenerAccountId() {
			if errs[i] != nil || !equal(got[i], stored) {
				t.Errorf("winner %d: %v, %v, want %v", i, got[i], errs[i], stored)
			}
		} else if !errors.Is(errs[i], register.ErrMismatch) {
			t.Errorf("loser %d: %v, want ErrMismatch", i, errs[i])
		}
	}
}

// The CAS lands and its reply is lost. The writer reads the manifest back, and if
// it can't, the same request finds the registration.
func TestLostReply(t *testing.T) {
	e, c := newEnv(t)
	key := manifest.Key(repoID)
	e.s.Add(fake.Rule{Op: fake.OpPut, Key: key, Times: 1, Fault: fake.DropResponse()})
	if _, err := open(t, e.pod(marker, nil), alice, id(pr1, v1), c); err != nil {
		t.Errorf("read back: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	r := e.pod(marker, nil)
	e.s.Add(fake.Rule{Op: fake.OpPut, Key: key, Times: 1, Fault: fake.DropResponse()})
	r.WAL = wal.NewWriter(&canceledPut{e.s, cancel}, r.Guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repoID: marker})
	if _, err := r.Version(ctx, caller(bob), repoID, id(pr1, v2), c); !errors.Is(err, wal.ErrUnknownOutcome) {
		t.Fatalf("no read-back: Version = %v, want ErrUnknownOutcome", err)
	}
	e.unchanged("retry", func() {
		if got, err := e.pod(marker, nil).Version(t.Context(), caller(bob), repoID, id(pr1, v2), c); err != nil || !equal(got, registration(alice, bob, c)) {
			t.Errorf("retry: Version = %v, %v, want bob's", got, err)
		}
	})
}

const padRef = "refs/heads/pad"

// fill pushes long branches at oid until the manifest has room for free more bytes
// under the cap. The last one, padRef, takes 100,000 bytes or more.
func (e *env) fill(oid string, free int) {
	e.t.Helper()
	snap := e.snapshot()
	m := proto.CloneOf(snap.Manifest)

	// The push adds an entry like the last one.
	m.Entries = append(m.Entries, m.GetEntries()[len(m.GetEntries())-1])
	add := func(name string) *margitv1.Ref {
		ref := &margitv1.Ref{Name: []byte(name), Oid: oid}
		m.Refs = append(m.Refs, ref)
		return ref
	}
	room := func() int { return wal.MaxManifestSize - free - manifest.Size(m) }
	for i := 0; room() > 200_000; i++ {
		add(fmt.Sprintf("refs/heads/%03d%s", i, strings.Repeat("f", 100_000)))
	}
	last := add(padRef + strings.Repeat("d", 100_000))
	last.Name = append(last.Name, bytes.Repeat([]byte("d"), room())...)
	added := m.GetRefs()[len(snap.Manifest.GetRefs()):]
	updates := make([]*margitv1.RefUpdate, len(added))
	for i, r := range added {
		updates[i] = &margitv1.RefUpdate{Ref: r.GetName(), NewOid: oid}
	}
	e.push(updates)
	if got := wal.MaxManifestSize - manifest.Size(e.snapshot().Manifest); got < free-10 || got > free+10 {
		e.t.Fatalf("%d bytes free, want about %d", got, free)
	}
}

// makeRoom deletes the branch that fill pushed last.
func (e *env) makeRoom() {
	e.t.Helper()
	for _, r := range e.snapshot().Manifest.GetRefs() {
		if bytes.HasPrefix(r.GetName(), []byte(padRef)) {
			e.push([]*margitv1.RefUpdate{{Ref: r.GetName(), OldOid: r.GetOid()}})
			return
		}
	}
	e.t.Fatal("no branch to delete")
}

func (e *env) push(updates []*margitv1.RefUpdate) {
	e.t.Helper()
	review := wal.Review{Introduced: func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]wal.IntroducedCommit, error) {
		return nil, nil
	}}
	if _, err := e.w.PushReview(e.t.Context(), wal.Actor{}, repoID, e.snapshot(), updates, nil, nil, review); err != nil {
		e.t.Fatal(err)
	}
}

// A registration adds about 140 bytes to the manifest. One that doesn't fit under
// the cap is refused before a CAS and never retried, and one that exists is found.
func TestManifestCap(t *testing.T) {
	e, c := newEnv(t)
	e.open(alice, c)
	e.fill(c.MergeBase, 50)
	cas := 0
	r := e.pod(marker, func() { cas++ })
	first := func() (register.Registration, error) { return open(t, r, bob, id(pr2, v1), c) }
	later := func() (register.Registration, error) {
		return r.Version(t.Context(), caller(bob), repoID, id(pr1, v2), c)
	}
	version := e.snapshot().Version
	for name, send := range map[string]func() (register.Registration, error){"first": first, "later": later} {
		if got, err := send(); !errors.Is(err, wal.ErrManifestTooLarge) || errors.Is(err, wal.ErrConflict) || got.PullRequest != nil || got.Version != nil {
			t.Errorf("%s: %v, %v, want ErrManifestTooLarge", name, got, err)
		}
	}
	if cas != 0 || e.snapshot().Version != version {
		t.Errorf("sent %d CASes, want none", cas)
	}
	e.unchanged("replay", func() {
		if got, err := open(t, r, alice, id(pr1, v1), c); err != nil || !equal(got, registration(alice, alice, c)) {
			t.Errorf("replay at the cap: %v, %v, want alice's", got, err)
		}
	})

	// The refusal recorded nothing, so the same IDs work once there is room.
	e.makeRoom()
	for name, send := range map[string]func() (register.Registration, error){"first": first, "later": later} {
		if _, err := send(); err != nil {
			t.Errorf("%s with room: %v", name, err)
		}
	}
}

// The retry after a lost CAS measures the manifest that won.
func TestManifestCapLostCAS(t *testing.T) {
	for name, tc := range map[string]struct {
		rival func(e *env, c register.Comparison)
		want  error
		cas   int
	}{
		"filled":    {func(e *env, c register.Comparison) { e.fill(c.MergeBase, 50) }, wal.ErrManifestTooLarge, 1},
		"room left": {func(e *env, c register.Comparison) { e.fill(c.MergeBase, 1000) }, nil, 2},
	} {
		t.Run(name, func(t *testing.T) {
			e, c := newEnv(t)
			cas := 0
			r := e.pod(marker, func() {
				if cas++; cas == 1 {
					tc.rival(e, c)
				}
			})
			if _, err := open(t, r, alice, id(pr1, v1), c); !errors.Is(err, tc.want) || errors.Is(err, wal.ErrConflict) || cas != tc.cas {
				t.Errorf("PullRequest = %v after %d CASes, want %v after %d", err, cas, tc.want, tc.cas)
			}
		})
	}
}

// A refusal says nothing about another send of the same registration, which can
// commit once there is room, so only Get tells.
func TestManifestCapOverlap(t *testing.T) {
	e, c := newEnv(t)
	e.fill(c.MergeBase, 50)
	calls := 0
	by := register.Caller{Actor: alice, Authorize: func(context.Context) (wal.Actor, error) {
		// The second call comes after the attempt has read the full manifest.
		if calls++; calls == 2 {
			e.makeRoom()
			e.open(alice, c)
		}
		return alice, nil
	}}
	r := e.pod(marker, nil)
	if _, err := r.PullRequest(t.Context(), by, repoID, id(pr1, v1), []byte(devRef), []byte(mainRef), c); !errors.Is(err, wal.ErrManifestTooLarge) {
		t.Errorf("PullRequest = %v, want ErrManifestTooLarge", err)
	}
	if got, err := r.Get(t.Context(), repoID, e.snapshot().Manifest, id(pr1, v1)); err != nil || !equal(got, registration(alice, alice, c)) {
		t.Errorf("Get = %v, %v, want the other send's registration", got, err)
	}
}

// A reply lost at the cap ends in the registration, never in a refusal.
func TestManifestCapLostReply(t *testing.T) {
	e, c := newEnv(t)
	e.fill(c.MergeBase, 200)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := e.pod(marker, nil)
	e.s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(repoID), Times: 1, Fault: fake.DropResponse()})
	r.WAL = wal.NewWriter(&canceledPut{e.s, cancel}, r.Guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repoID: marker})
	if _, err := r.PullRequest(ctx, caller(alice), repoID, id(pr1, v1), []byte(devRef), []byte(mainRef), c); !errors.Is(err, wal.ErrUnknownOutcome) {
		t.Fatalf("PullRequest = %v, want ErrUnknownOutcome", err)
	}
	r = e.pod(marker, nil)
	e.unchanged("retry", func() {
		if got, err := open(t, r, alice, id(pr1, v1), c); err != nil || !equal(got, registration(alice, alice, c)) {
			t.Errorf("retry: %v, %v, want the registration", got, err)
		}
	})
	if _, err := open(t, r, alice, id(pr2, v1), c); !errors.Is(err, wal.ErrManifestTooLarge) {
		t.Errorf("another registration: %v, want ErrManifestTooLarge", err)
	}
}

// canceledPut ends the request once the manifest CAS has returned.
type canceledPut struct {
	*fake.Store
	cancel func()
}

func (p *canceledPut) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	v, err := p.Store.Put(ctx, key, body, size, cond)
	if key == manifest.Key(repoID) {
		p.cancel()
	}
	return v, err
}

// A version has at most 1,000 proposed commits and 2,000 introducer records.
func TestLimits(t *testing.T) {
	e, c := newEnv(t)
	commits := e.chain(c.MergeBase, 1001)
	at := func(i int) register.Comparison {
		return register.Comparison{SourceOID: commits[i], TargetOID: c.TargetOID, MergeBase: c.MergeBase}
	}
	thousand := commits[:1000]
	e.move(alice, thousand, devRef, c.SourceOID, commits[1000])
	r := e.pod(marker, nil)
	e.unchanged("commits", func() {
		if _, err := open(t, r, alice, id(pr1, v1), at(1000)); !errors.Is(err, register.ErrRefused) || !strings.Contains(err.Error(), "1000 proposed commits") {
			t.Errorf("1,001 commits: %v, want a refusal", err)
		}
	})

	e.move(bob, thousand, devRef, commits[1000], commits[999])
	if _, err := open(t, r, alice, id(pr1, v1), at(999)); err != nil {
		t.Errorf("1,000 commits with 2,000 records: %v", err)
	}
	e.move(carol, thousand[500:501], sideRef, c.MergeBase, commits[500])
	e.unchanged("introducers", func() {
		if _, err := r.Version(t.Context(), caller(alice), repoID, id(pr1, v2), at(999)); !errors.Is(err, register.ErrRefused) || !strings.Contains(err.Error(), "2000 introducer records") {
			t.Errorf("2,001 records: %v, want a refusal", err)
		}
	})
}

// A node that can't be read refuses the request, and never looks like an ID that
// isn't registered.
func TestUnreadableIndex(t *testing.T) {
	e, c := newEnv(t)
	e.open(alice, c)
	r := e.pod(marker, nil)
	root := e.snapshot().Manifest.GetReview().GetRoot().GetKey()
	for name, tc := range map[string]struct {
		fault fake.Fault
		want  error
	}{
		"missing": {fake.Fail(objectstore.ErrNotFound), objectstore.ErrNotFound},
		"damaged": {fake.Corrupt(), reviewindex.ErrNode},
	} {
		errs := map[string]error{}
		e.unchanged(name, func() {
			e.s.Add(fake.Rule{Op: fake.OpGet, Key: root, Times: 3, Fault: tc.fault})
			_, errs["get"] = r.Get(t.Context(), repoID, e.snapshot().Manifest, id(pr1, v1))
			_, errs["first"] = open(t, r, alice, id(pr2, v1), c)
			_, errs["later"] = r.Version(t.Context(), caller(alice), repoID, id(pr1, v2), c)
		})
		for _, op := range slices.Sorted(maps.Keys(errs)) {
			if err := errs[op]; !errors.Is(err, tc.want) || errors.Is(err, register.ErrNotRegistered) {
				t.Errorf("%s, %s: %v, want %v", name, op, err, tc.want)
			}
		}
	}
}

// Every attempt asks for the caller again, before its checks and before its
// commit, and an answer other than the caller the request started with ends it,
// even if the next one would be right.
func TestReauthorized(t *testing.T) {
	errDenied := errors.New("no write access")
	errConflict := fmt.Errorf("account directory: %w", wal.ErrConflict)
	token, login := alice, alice
	token.TokenID = "t-other"
	login.Subject += "2"
	for name, tc := range map[string]struct {
		call  int // The one call that gets this answer.
		actor wal.Actor
		err   error
		cas   int
		want  error
	}{
		"denied at once":         {1, alice, errDenied, 0, errDenied},
		"denied after git":       {2, alice, errDenied, 0, errDenied},
		"denied on a retry":      {3, alice, errDenied, 1, errDenied},
		"denied late on a retry": {4, alice, errDenied, 1, errDenied},
		"denied with no actor":   {3, wal.Actor{}, errDenied, 1, errDenied},
		"other account":          {3, bob, nil, 1, register.ErrOtherCaller},
		"other login":            {3, login, nil, 1, register.ErrOtherCaller},
		"other token":            {3, token, nil, 1, register.ErrOtherCaller},
		"no caller":              {1, wal.Actor{}, nil, 0, register.ErrOtherCaller},

		// Only a CAS that the registration lost is retried.
		"conflict at once":         {1, alice, errConflict, 0, errConflict},
		"conflict after git":       {2, alice, errConflict, 0, errConflict},
		"conflict on a retry":      {3, alice, errConflict, 1, errConflict},
		"conflict late on a retry": {4, alice, errConflict, 1, errConflict},
	} {
		t.Run(name, func(t *testing.T) {
			e, c := newEnv(t)
			calls, cas := 0, 0
			r := e.pod(marker, func() {
				if cas++; cas == 1 {
					e.move(bob, nil, sideRef, c.MergeBase, c.TargetOID)
				}
			})
			by := register.Caller{Actor: alice, Authorize: func(context.Context) (wal.Actor, error) {
				if calls++; calls == tc.call {
					return tc.actor, tc.err
				}
				return alice, nil
			}}
			got, err := r.PullRequest(t.Context(), by, repoID, id(pr1, v1), []byte(devRef), []byte(mainRef), c)
			if !errors.Is(err, tc.want) || got.PullRequest != nil || got.Version != nil || calls != tc.call || cas != tc.cas {
				t.Errorf("PullRequest = %v, %v after %d calls and %d CASes, want %v after %d and %d", got, err, calls, cas, tc.want, tc.call, tc.cas)
			}
			if _, err := r.Get(t.Context(), repoID, e.snapshot().Manifest, id(pr1, v1)); !errors.Is(err, register.ErrNotRegistered) {
				t.Errorf("Get = %v, want ErrNotRegistered", err)
			}
		})
	}
}

// A request that finds its registration is authorized twice too, and one that
// can't be authorized never starts.
func TestReplayAuthorized(t *testing.T) {
	e, c := newEnv(t)
	e.open(alice, c)
	r := e.pod(marker, nil)
	if _, err := r.Version(t.Context(), caller(alice), repoID, id(pr1, v2), c); err != nil {
		t.Fatal(err)
	}
	errDenied := errors.New("no write access")
	replays := map[string]func(register.Caller) (register.Registration, error){
		"first": func(by register.Caller) (register.Registration, error) {
			return r.PullRequest(t.Context(), by, repoID, id(pr1, v1), []byte(devRef), []byte(mainRef), c)
		},
		"later": func(by register.Caller) (register.Registration, error) {
			return r.Version(t.Context(), by, repoID, id(pr1, v2), c)
		},
	}
	for name, tc := range map[string]struct {
		call  int // The one call that gets this answer.
		actor wal.Actor
		err   error
		want  error
	}{
		"denied at once":          {1, alice, errDenied, errDenied},
		"denied after the lookup": {2, alice, errDenied, errDenied},
		"other caller":            {2, bob, nil, register.ErrOtherCaller},
	} {
		for op, replay := range replays {
			e.unchanged(name, func() {
				calls := 0
				got, err := replay(register.Caller{Actor: alice, Authorize: func(context.Context) (wal.Actor, error) {
					if calls++; calls == tc.call {
						return tc.actor, tc.err
					}
					return alice, nil
				}})
				if !errors.Is(err, tc.want) || got.PullRequest != nil || got.Version != nil || calls != tc.call {
					t.Errorf("%s, %s: %v, %v after %d calls, want %v after %d", name, op, got, err, calls, tc.want, tc.call)
				}
			})
		}
	}
	e.unchanged("no Authorize", func() {
		if got, err := r.Version(t.Context(), register.Caller{Actor: alice}, repoID, id(pr1, v2), c); err == nil {
			t.Errorf("no Authorize: %v, want an error", got)
		}
	})
}

// The registration holds the refs that were checked, even if the caller reuses
// their buffers while it authorizes the request.
func TestRefsCopied(t *testing.T) {
	for call, name := range []string{"first check", "second check", "first check of a retry", "second check of a retry"} {
		t.Run(name, func(t *testing.T) {
			e, c := newEnv(t)
			calls, cas := 0, 0
			r := e.pod(marker, func() {
				if cas++; cas == 1 {
					e.move(bob, nil, sideRef, c.MergeBase, c.TargetOID)
				}
			})
			source, target := []byte(devRef), []byte(mainRef)
			by := register.Caller{Actor: alice, Authorize: func(context.Context) (wal.Actor, error) {
				if calls == call {
					copy(source, "refs/heads/new")
					copy(target, "refs/heads/next")
				}
				calls++
				return alice, nil
			}}
			want := registration(alice, alice, c)
			if got, err := r.PullRequest(t.Context(), by, repoID, id(pr1, v1), source, target, c); err != nil || !equal(got, want) || calls != 4 {
				t.Errorf("PullRequest = %v, %v after %d calls, want %v after 4", got, err, calls, want)
			}
			if got, err := r.Get(t.Context(), repoID, e.snapshot().Manifest, id(pr1, v1)); err != nil || !equal(got, want) {
				t.Errorf("Get = %v, %v, want %v", got, err, want)
			}
		})
	}
}

// An oversized ref is refused before it is copied and before the caller is asked.
func TestLongRefs(t *testing.T) {
	e, c := newEnv(t)
	r := e.pod(marker, nil)
	by := register.Caller{Actor: alice, Authorize: func(context.Context) (wal.Actor, error) {
		t.Error("Authorize was called")
		return alice, nil
	}}
	const size = 64 << 20
	long := append([]byte("refs/heads/"), bytes.Repeat([]byte("a"), size)...)
	for name, tc := range map[string]struct{ source, target []byte }{
		"source": {long, []byte(mainRef)},
		"target": {[]byte(devRef), long},
	} {
		e.unchanged(name, func() {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			_, err := r.PullRequest(t.Context(), by, repoID, id(pr1, v1), tc.source, tc.target, c)
			runtime.ReadMemStats(&after)
			if !errors.Is(err, reviewindex.ErrRecord) {
				t.Errorf("%s: PullRequest = %v, want ErrRecord", name, err)
			}
			if n := after.TotalAlloc - before.TotalAlloc; n >= size {
				t.Errorf("%s: allocated %d bytes for a ref of %d", name, n, len(long))
			}
		})
	}
}

// A retry starts only within ten seconds of the start of the first attempt.
func TestRetryWindow(t *testing.T) {
	for name, tc := range map[string]struct {
		took time.Duration
		want error
		cas  int
	}{
		"just inside": {10*time.Second - time.Nanosecond, nil, 2},
		"over":        {10 * time.Second, wal.ErrConflict, 1},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e, c := newEnv(t)
				cas, slow := 0, true
				r := e.pod(marker, func() {
					if cas++; cas == 1 {
						e.move(bob, nil, sideRef, c.MergeBase, c.TargetOID)
					}
				})
				by := register.Caller{Actor: alice, Authorize: func(context.Context) (wal.Actor, error) {
					if slow {
						time.Sleep(tc.took)
						slow = false
					}
					return alice, nil
				}}
				if _, err := r.PullRequest(t.Context(), by, repoID, id(pr1, v1), []byte(devRef), []byte(mainRef), c); !errors.Is(err, tc.want) || cas != tc.cas {
					t.Errorf("PullRequest = %v after %d CASes, want %v after %d", err, cas, tc.want, tc.cas)
				}
			})
		})
	}
}

// lateContext has a deadline but no timer, so passing it never ends the context.
type lateContext struct {
	context.Context
	deadline time.Time
}

func (c lateContext) Deadline() (time.Time, bool) { return c.deadline, true }

// An attempt whose authorization takes the 60 seconds commits nothing, even if the
// answer is yes and the timer that ends the context runs late. A canceled request
// keeps its own error.
func TestPrepareDeadline(t *testing.T) {
	sends := map[string]func(context.Context, register.Registrar, register.Caller, register.Comparison) (register.Registration, error){
		"first": func(ctx context.Context, r register.Registrar, by register.Caller, c register.Comparison) (register.Registration, error) {
			return r.PullRequest(ctx, by, repoID, id(pr2, v1), []byte(devRef), []byte(mainRef), c)
		},
		"later": func(ctx context.Context, r register.Registrar, by register.Caller, c register.Comparison) (register.Registration, error) {
			return r.Version(ctx, by, repoID, id(pr1, v2), c)
		},
	}
	for name, tc := range map[string]struct {
		took time.Duration
		late bool // No timer runs at 60 seconds.
		want error
	}{
		"just inside":             {time.Minute - time.Nanosecond, false, nil},
		"just inside, late timer": {time.Minute - time.Nanosecond, true, nil},
		"at the deadline":         {time.Minute, false, context.DeadlineExceeded},
		"late timer":              {time.Minute, true, context.DeadlineExceeded},
		"over":                    {time.Minute + time.Second, false, context.DeadlineExceeded},
		"canceled":                {0, false, context.Canceled},
		"canceled, late timer":    {time.Minute, true, context.Canceled},
	} {
		for op, send := range sends {
			t.Run(op+", "+name, func(t *testing.T) {
				if tc.late {
					// The context takes over a parent's deadline, without a timer,
					// only if it is earlier than its own.
					defer register.SetPrepareTimeout(time.Minute + time.Nanosecond)()
				}
				synctest.Test(t, func(t *testing.T) {
					e, c := newEnv(t)
					e.open(alice, c)
					r := e.pod(marker, nil)
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					if tc.late {
						ctx = lateContext{ctx, time.Now().Add(time.Minute)}
					}
					calls := 0
					by := register.Caller{Actor: alice, Authorize: func(context.Context) (wal.Actor, error) {
						if calls++; calls == 2 {
							time.Sleep(tc.took)
							if errors.Is(tc.want, context.Canceled) {
								cancel()
							}
						}
						return alice, nil
					}}
					if tc.want == nil {
						if _, err := send(ctx, r, by, c); err != nil {
							t.Errorf("got %v, want a registration", err)
						}
						return
					}
					e.unchanged("late authorization", func() {
						if got, err := send(ctx, r, by, c); !errors.Is(err, tc.want) || got.PullRequest != nil || got.Version != nil || calls != 2 {
							t.Errorf("got %v, %v after %d calls, want %v after 2", got, err, calls, tc.want)
						}
					})
				})
			})
		}
	}
}

// brokenGets fails every Get until a point in time.
type brokenGets struct {
	objectstore.Getter
	until time.Time
}

func (g *brokenGets) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	if time.Now().Before(g.until) {
		return nil, errors.New("store is down")
	}
	return g.Getter.Get(ctx, key, v)
}

// The commit of a retry has 60 seconds of its own, whatever the first attempt
// used. The reply to its CAS is lost, and the store is down for the read-back.
func TestCommitDeadline(t *testing.T) {
	for name, tc := range map[string]struct {
		down time.Duration
		want error
	}{
		"inside": {55 * time.Second, nil},
		"over":   {61 * time.Second, wal.ErrUnknownOutcome},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e, c := newEnv(t)
				gets := &brokenGets{Getter: e.s}
				cas := 0
				hook := &casHook{e.s, func() {
					switch cas++; cas {
					case 1:
						time.Sleep(8 * time.Second)
						e.move(bob, nil, sideRef, c.MergeBase, c.TargetOID)
					case 2:
						e.s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(repoID), Times: 1, Fault: fake.DropResponse()})
						gets.until = time.Now().Add(tc.down)
					}
				}}
				r := e.pod(marker, nil)
				r.Guard = wal.NewGuard(gets, signingtest.Verifier(t, fake.New(time.Now)))
				r.WAL = wal.NewWriter(hook, r.Guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repoID: marker})
				r.Cache = cache.New(t.TempDir(), e.s, r.Guard, cache.Options{})
				if _, err := open(t, r, alice, id(pr1, v1), c); !errors.Is(err, tc.want) || cas != 2 {
					t.Errorf("PullRequest = %v after %d CASes, want %v after 2", err, cas, tc.want)
				}
			})
		})
	}
}

// countedGets counts the Gets of each review node.
type countedGets struct {
	objectstore.Getter

	mu   sync.Mutex
	gets map[string]int
}

func (g *countedGets) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	if strings.Contains(key, "/review/") {
		g.mu.Lock()
		g.gets[key]++
		g.mu.Unlock()
	}
	return g.Getter.Get(ctx, key, v)
}

// The lookups, the count, the update and a retry under the same root read each
// node once.
func TestReadsNodesOnce(t *testing.T) {
	e, c := newEnv(t)
	gets := &countedGets{Getter: e.s, gets: map[string]int{}}
	cas, visibility := 0, margitv1.Visibility_VISIBILITY_PUBLIC
	hook := &casHook{e.s, func() {
		if cas++; cas == 1 {
			if _, err := e.w.SetVisibility(t.Context(), wal.Actor{}, repoID, e.snapshot(), visibility); err != nil {
				t.Fatal(err)
			}
		}
	}}
	r := e.pod(marker, nil)
	r.Guard = wal.NewGuard(gets, signingtest.Verifier(t, fake.New(time.Now)))
	r.WAL = wal.NewWriter(hook, r.Guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repoID: marker})
	r.Cache = cache.New(t.TempDir(), e.s, r.Guard, cache.Options{})
	if _, err := open(t, r, alice, id(pr1, v1), c); err != nil || cas != 2 {
		t.Fatalf("PullRequest = %v after %d CASes, want one retry", err, cas)
	}
	if len(gets.gets) == 0 {
		t.Error("read no review node")
	}
	for key, n := range gets.gets {
		if n != 1 {
			t.Errorf("read %s %d times, want once", key, n)
		}
	}
}

// Git that hangs in the walk of the target's history is killed at the deadline,
// and the request commits nothing and gives the cache lock back.
func TestGitDeadline(t *testing.T) {
	e, c := newEnv(t)
	r := e.pod(marker, nil)
	slow := r
	slow.Git = gitexectest.PassThrough(t)

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in
*--max-count*) ;;
*rev-list*) touch %q; exec sleep 60 ;;
esac
exec %q "$@"
`, started, realGit)
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil { // #nosec G306 -- The test runs it.
		t.Fatal(err)
	}
	path := os.Getenv("PATH")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+path)
	restore := register.SetPrepareTimeout(3 * time.Second)
	defer restore()

	e.unchanged("hung git", func() {
		start := time.Now()
		if _, err := open(t, slow, alice, id(pr1, v1), c); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, wal.ErrUnknownOutcome) {
			t.Errorf("PullRequest = %v, want a definite timeout", err)
		}
		if took := time.Since(start); took > 30*time.Second {
			t.Errorf("took %v", took)
		}
	})
	if _, err := os.Stat(started); err != nil {
		t.Errorf("git never reached the walk: %v", err)
	}

	restore()
	t.Setenv("PATH", path)
	if err := r.Cache.Write(t.Context(), repoID, func(string, manifest.Snapshot) error { return nil }); err != nil {
		t.Errorf("exclusive lock after the timeout: %v", err)
	}
}

// Git runs only inside Slot, which can refuse it, and an answer from the index
// needs none.
func TestSlot(t *testing.T) {
	e, c := newEnv(t)
	r := e.pod(marker, nil)
	errFull := errors.New("no slot")
	r.Slot = func(context.Context, func() error) error { return errFull }
	r.Git = nil // A git command outside Slot panics.
	e.unchanged("no slot", func() {
		if _, err := open(t, r, alice, id(pr1, v1), c); !errors.Is(err, errFull) {
			t.Errorf("PullRequest = %v, want the error of Slot", err)
		}
	})

	calls := 0
	free := e.pod(marker, nil)
	free.Slot = func(_ context.Context, fn func() error) error { calls++; return fn() }
	if _, err := open(t, free, alice, id(pr1, v1), c); err != nil || calls != 1 {
		t.Fatalf("PullRequest = %v after %d slots, want one", err, calls)
	}
	if got, err := open(t, r, alice, id(pr1, v1), c); err != nil || !equal(got, registration(alice, alice, c)) {
		t.Errorf("again = %v, %v, want the registration without a slot", got, err)
	}
}

// A damaged record of the index is a failure of storage, never an invalid request.
func TestDamagedIndexNotInvalid(t *testing.T) {
	e, c := newEnv(t)
	e.open(alice, c)
	r := e.pod(marker, nil)
	e.s.Add(fake.Rule{Op: fake.OpGet, Key: e.snapshot().Manifest.GetReview().GetRoot().GetKey(), Fault: fake.Corrupt()})
	if _, err := open(t, r, alice, id(pr1, v1), c); err == nil || errors.Is(err, register.ErrInvalid) || errors.Is(err, register.ErrRefused) {
		t.Errorf("PullRequest = %v, want a failure that isn't the request's", err)
	}
}
