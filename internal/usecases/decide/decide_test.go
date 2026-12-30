package decide_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/tracing"
	"github.com/KimNorgaard/margit/internal/tracingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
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

	op1 = "01ARYZ6S41TSV4RRFFQ69G5F01"
	op2 = "01ARYZ6S41TSV4RRFFQ69G5F02"
	op3 = "01ARYZ6S41TSV4RRFFQ69G5F03"
	op4 = "01ARYZ6S41TSV4RRFFQ69G5F04"

	devRef  = "refs/heads/dev"
	mainRef = "refs/heads/main"
	sideRef = "refs/heads/side"
)

// Alice opens the pull request, carol introduced its commits, and bob and dave may
// approve it.
var (
	alice = person("alice", "01ARYZ6S41TSV4RRFFQ69G5FA1")
	bob   = person("bob", "01ARYZ6S41TSV4RRFFQ69G5FB2")
	carol = person("carol", "01ARYZ6S41TSV4RRFFQ69G5FC3")
	dave  = person("dave", "01ARYZ6S41TSV4RRFFQ69G5FD4")

	here = decide.Target{RepositoryID: repoID, Marker: marker}
)

func person(name, account string) wal.Actor {
	return wal.Actor{Subject: "oidc-0123456789abcdef0123456789abcdef:" + name, AccountID: account, TokenID: ulid.New(time.UnixMilli(1790000000123))}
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

	e := newEnv(t)
	e.commit(e.base, file("f", "x\n"))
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

// env is a stored repository with a registered version, and the repository its
// commits are made in.
type env struct {
	t   *testing.T
	s   *fake.Store
	src string

	// w writes as another pod does, past the hooks of a Decider.
	w *wal.Writer

	base, source, target string

	// unpushed is the manifest from before carol pushed the proposed commits.
	unpushed []byte
}

func newEnv(t *testing.T) *env {
	t.Helper()
	s := fake.New(nil)
	e := &env{t: t, s: s, src: t.TempDir()}
	e.w = e.writer(marker, nil)
	if _, err := e.w.Create(t.Context(), wal.Actor{}, repoID, "acme", "app", []byte(mainRef)); err != nil {
		t.Fatal(err)
	}
	git(t, e.src, "", "init", "-q")
	e.base = e.chain("", 1)[0]
	e.target = e.chain(e.base, 1)[0]
	e.move(wal.Actor{}, nil, mainRef, "", e.target)
	e.move(wal.Actor{}, nil, sideRef, "", e.base)
	waltest.EnableReview(t, s, signingtest.Signer(), repoID, marker)
	proposed := e.chain(e.base, 2)
	e.source = proposed[1]
	e.unpushed = e.stored()
	e.move(carol, proposed, devRef, "", e.source)
	_, err := e.w.RegisterPullRequest(t.Context(), alice, repoID, e.snapshot(), &margitv1.RegisterPullRequest{
		PullRequestId: pr1,
		PullRequest: &margitv1.ReviewPullRequest{
			OpenerAccountId: alice.AccountID, OpenerSubject: alice.Subject,
			SourceRef: []byte(devRef), TargetRef: []byte(mainRef), FirstVersionId: v1,
		},
		FirstVersion: &margitv1.ReviewVersion{
			AuthorAccountId: alice.AccountID, AuthorSubject: alice.Subject,
			SourceOid: e.source, TargetOid: e.target, MergeBase: e.base,
		},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) guard() *wal.Guard {
	return wal.NewGuard(e.s, signingtest.Verifier(e.t, fake.New(time.Now)))
}

func (e *env) writer(marker string, before func()) *wal.Writer {
	return wal.NewWriter(&casHook{e.s, before, nil}, e.guard(), signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repoID: marker})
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

func (e *env) snapshot() manifest.Snapshot {
	e.t.Helper()
	snap, err := e.guard().Read(e.t.Context(), repoID)
	if err != nil {
		e.t.Fatal(err)
	}
	return snap
}

// stored returns the bytes of the manifest.
func (e *env) stored() []byte {
	e.t.Helper()
	o, err := e.s.Get(e.t.Context(), manifest.Key(repoID), "")
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(o.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	return b
}

// unchanged runs fn and fails the test if it stored anything. An attempt uploads
// its entry before the CAS, so no new object means no CAS either.
func (e *env) unchanged(name string, fn func()) {
	e.t.Helper()
	keys := func() (keys []string) {
		for o, err := range e.s.List(e.t.Context(), "", "") {
			if err != nil {
				e.t.Fatal(err)
			}
			keys = append(keys, o.Key)
		}
		return keys
	}
	version, before := e.snapshot().Version, keys()
	fn()
	if e.snapshot().Version != version || !slices.Equal(keys(), before) {
		e.t.Errorf("%s: the bucket changed", name)
	}
}

// casHook calls before ahead of each manifest CAS and after behind it.
type casHook struct {
	*fake.Store
	before, after func()
}

func (h *casHook) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if key == manifest.Key(repoID) && h.before != nil {
		h.before()
	}
	v, err := h.Store.Put(ctx, key, body, size, cond)
	if key == manifest.Key(repoID) && h.after != nil {
		h.after()
	}
	return v, err
}

// pod returns a Decider with its own guard and cache. before runs ahead of
// each of its CASes, unless it is nil.
func (e *env) pod(before func()) decide.Decider {
	e.t.Helper()
	g := e.guard()
	w := wal.NewWriter(&casHook{e.s, before, nil}, g, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repoID: marker})
	return decide.Decider{Guard: g, WAL: w, Cache: cache.New(e.t.TempDir(), e.s, g, cache.Options{}), Git: gitexectest.Runner()}
}

func (e *env) approval(op string, withdrawalSeq uint64) *margitv1.Approve {
	return &margitv1.Approve{
		OperationId: op, PullRequestId: pr1, VersionId: v1,
		SourceRef: []byte(devRef), TargetRef: []byte(mainRef), SourceOid: e.source, TargetOid: e.target, MergeBase: e.base,
		LatestWithdrawalSeq: withdrawalSeq,
	}
}

func withdrawal(op string, reviewer wal.Actor) *margitv1.Withdraw {
	return &margitv1.Withdraw{OperationId: op, PullRequestId: pr1, VersionId: v1, ReviewerAccountId: reviewer.AccountID}
}

// caller is a, who keeps their access.
func caller(a wal.Actor) decide.Caller {
	return decide.Caller{Actor: a, Authorize: func(context.Context, authz.Action) (wal.Actor, error) { return a, nil }}
}

func (e *env) approve(d decide.Decider, a wal.Actor, r *margitv1.Approve) (wal.ReviewReceipt, error) {
	return d.Approve(e.t.Context(), caller(a), repoID, here, r)
}

func (e *env) withdraw(d decide.Decider, a wal.Actor, r *margitv1.Withdraw) (wal.ReviewReceipt, error) {
	return d.Withdraw(e.t.Context(), caller(a), repoID, here, r)
}

func (e *env) must(got wal.ReviewReceipt, err error) wal.ReviewReceipt {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
	return got
}

func equal(a, b wal.ReviewReceipt) bool {
	return a.Seq == b.Seq && a.Operation != nil && proto.Equal(a.Operation, b.Operation)
}

func (e *env) leaveGap() {
	e.t.Helper()
	w := e.writer("restored-01ARYZ6S41TSV4RRFFQ69G5FAV", nil)
	if _, err := w.SetVisibility(e.t.Context(), wal.Actor{}, repoID, e.snapshot(), margitv1.Visibility_VISIBILITY_PUBLIC); err != nil {
		e.t.Fatal(err)
	}
}

// The person, the token and its issue time come from the caller. A replay gets its
// receipt after the version went stale and the approval was withdrawn, and changes
// nothing, and a new approval has to name the withdrawal.
func TestDecide(t *testing.T) {
	e := newEnv(t)
	d := e.pod(nil)
	forged := e.approval(op1, 0)
	forged.RequestDigest = bytes.Repeat([]byte{1}, 48)
	forged.Approval = &margitv1.ReviewApproval{ReviewerSubject: dave.Subject, TokenId: op4}
	before := e.snapshot().Manifest.GetSeq()
	first := e.must(e.approve(d, bob, forged))
	got := first.Operation.GetApprove().GetApproval()
	if first.Seq != before+1 || got.GetReviewerSubject() != bob.Subject || got.GetTokenId() != bob.TokenID || !got.GetCredentialIssuedAt().AsTime().Equal(time.UnixMilli(1790000000123)) {
		t.Errorf("receipt %v at seq %d, want bob's token and its issue time at %d", got, first.Seq, before+1)
	}
	m := e.snapshot().Manifest
	_, entry, err := wal.Read(t.Context(), e.s, signingtest.Verifier(t, fake.New(time.Now)), repoID, m.GetEntries()[len(m.GetEntries())-1])
	if err != nil {
		t.Fatal(err)
	}
	if entry.GetActorAccountId() != bob.AccountID || entry.GetActorTokenId() != bob.TokenID || entry.GetApprove() == nil {
		t.Errorf("entry %v, want an approval by bob", entry)
	}

	taken := e.must(e.withdraw(d, dave, withdrawal(op2, bob)))
	if w := taken.Operation.GetWithdraw(); w.GetReviewerAccountId() != bob.AccountID || w.GetWithdrawal().GetWithdrawerAccountId() != dave.AccountID {
		t.Errorf("receipt %v, want bob's approval withdrawn by dave", w)
	}
	other := e.pod(nil)
	renewed, login := bob, bob
	renewed.TokenID = ulid.New(time.Now())
	login.Subject += "2"
	replay := func(name string) {
		t.Helper()
		e.unchanged(name, func() {
			if got, err := e.approve(other, renewed, e.approval(op1, 0)); err != nil || !equal(got, first) {
				t.Errorf("%s: Approve again = %v, %v, want %v", name, got, err, first)
			}
			if got, err := e.withdraw(other, dave, withdrawal(op2, bob)); err != nil || !equal(got, taken) {
				t.Errorf("%s: Withdraw again = %v, %v, want %v", name, got, err, taken)
			}
			for what, err := range map[string]error{
				"other values": second(e.approve(other, bob, e.approval(op1, taken.Seq))),
				"other login":  second(e.approve(other, login, e.approval(op1, 0))),
				"other kind":   second(e.withdraw(other, bob, withdrawal(op1, bob))),
			} {
				if !errors.Is(err, wal.ErrOperationReused) {
					t.Errorf("%s, %s: %v, want ErrOperationReused", name, what, err)
				}
			}
		})
	}
	replay("withdrawn")

	e.unchanged("delayed", func() {
		if _, err := e.approve(d, bob, e.approval(op3, 0)); !errors.Is(err, reviewindex.ErrApprovalRefused) {
			t.Errorf("approval from before the withdrawal: %v, want ErrApprovalRefused", err)
		}
	})
	e.must(e.approve(d, bob, e.approval(op3, taken.Seq)))

	// Neither branch is at the version's commits any more.
	e.move(wal.Actor{}, nil, devRef, e.source, "")
	e.move(wal.Actor{}, nil, mainRef, e.target, e.base)
	replay("stale")
	if _, err := e.withdraw(d, bob, withdrawal(op4, bob)); err != nil {
		t.Errorf("withdrawal of a stale version: %v", err)
	}
}

func second(_ wal.ReviewReceipt, err error) error { return err }

func TestApproveRefused(t *testing.T) {
	e := newEnv(t)
	d := e.pod(nil)
	login, service, noAccount, noTime := alice, bob, bob, bob
	login.Subject += "2"
	service.Subject = "serviceaccount:ci"
	noAccount.AccountID = ""
	noTime.TokenID = "session"
	edit := func(fn func(*margitv1.Approve)) *margitv1.Approve {
		r := e.approval(op1, 0)
		fn(r)
		return r
	}
	same := e.approval(op1, 0)
	otherRepo, otherMarker, restored := here, here, here
	otherRepo.RepositoryID = "01JF0000000000000000000009"
	otherMarker.Marker = "initial-01ARYZ6S41TSV4RRFFQ69G5FAX"
	restored.Marker = "restored-01ARYZ6S41TSV4RRFFQ69G5FAV"
	refused := reviewindex.ErrApprovalRefused
	for name, tc := range map[string]struct {
		actor wal.Actor
		on    decide.Target
		r     *margitv1.Approve
		want  error
	}{
		"opener":               {alice, here, same, refused},
		"opener's other login": {login, here, same, refused},
		"introducer":           {carol, here, same, refused},
		"service account":      {service, here, same, decide.ErrNoAccount},
		"no account":           {noAccount, here, same, decide.ErrNoAccount},
		"no issue time":        {noTime, here, same, decide.ErrNoIssueTime},
		"other repository":     {bob, otherRepo, same, decide.ErrOtherRepository},
		"other marker":         {bob, otherMarker, same, wal.ErrReviewUnavailable},
		"restored marker":      {bob, restored, same, wal.ErrReviewUnavailable},

		"unregistered pull request": {bob, here, edit(func(r *margitv1.Approve) { r.PullRequestId = pr2 }), refused},
		"unregistered version":      {bob, here, edit(func(r *margitv1.Approve) { r.VersionId = v2 }), refused},
		"other source tip":          {bob, here, edit(func(r *margitv1.Approve) { r.SourceOid = e.base }), refused},
		"other target tip":          {bob, here, edit(func(r *margitv1.Approve) { r.TargetOid = e.base }), refused},
		"other merge base":          {bob, here, edit(func(r *margitv1.Approve) { r.MergeBase = e.target }), refused},
		"other withdrawal":          {bob, here, edit(func(r *margitv1.Approve) { r.LatestWithdrawalSeq = 1 }), refused},
		"other source branch":       {bob, here, edit(func(r *margitv1.Approve) { r.SourceRef, r.SourceOid = []byte(sideRef), e.base }), refused},
		"missing branch":            {bob, here, edit(func(r *margitv1.Approve) { r.SourceRef = []byte("refs/heads/gone") }), refused},
		"unknown source commit":     {bob, here, edit(func(r *margitv1.Approve) { r.SourceOid = strings.Repeat("a", 40) }), refused},
		"unknown target commit":     {bob, here, edit(func(r *margitv1.Approve) { r.TargetOid = strings.Repeat("a", 40) }), refused},

		"nil":              {bob, here, nil, decide.ErrInvalid},
		"no operation":     {bob, here, edit(func(r *margitv1.Approve) { r.OperationId = "" }), decide.ErrInvalid},
		"no pull request":  {bob, here, edit(func(r *margitv1.Approve) { r.PullRequestId = "" }), decide.ErrInvalid},
		"no version":       {bob, here, edit(func(r *margitv1.Approve) { r.VersionId = "" }), decide.ErrInvalid},
		"no source ref":    {bob, here, edit(func(r *margitv1.Approve) { r.SourceRef = nil }), decide.ErrInvalid},
		"no target ref":    {bob, here, edit(func(r *margitv1.Approve) { r.TargetRef = nil }), decide.ErrInvalid},
		"no source commit": {bob, here, edit(func(r *margitv1.Approve) { r.SourceOid = "" }), decide.ErrInvalid},
		"no target commit": {bob, here, edit(func(r *margitv1.Approve) { r.TargetOid = "" }), decide.ErrInvalid},
		"no merge base":    {bob, here, edit(func(r *margitv1.Approve) { r.MergeBase = "" }), decide.ErrInvalid},
	} {
		e.unchanged(name, func() {
			if got, err := d.Approve(t.Context(), caller(tc.actor), repoID, tc.on, tc.r); !errors.Is(err, tc.want) || got.Operation != nil {
				t.Errorf("%s: Approve = %v, %v, want %v", name, got, err, tc.want)
			}
		})
	}
}

// The registered values and the current tips are separate conditions, and equal tips
// don't show that a branch never moved.
func TestApproveStale(t *testing.T) {
	e := newEnv(t)
	d := e.pod(nil)
	refuses := func(name string, r *margitv1.Approve) {
		t.Helper()
		e.unchanged(name, func() {
			if _, err := e.approve(d, bob, r); !errors.Is(err, reviewindex.ErrApprovalRefused) {
				t.Errorf("%s: %v, want ErrApprovalRefused", name, err)
			}
		})
	}
	next := e.chain(e.source, 1)[0]
	e.move(carol, []string{next}, devRef, e.source, next)
	refuses("registered values, other tip", e.approval(op1, 0))
	current := e.approval(op1, 0)
	current.SourceOid = next
	refuses("current tip, other registered values", current)
	e.move(carol, nil, devRef, next, e.source)
	refuses("source moved back", e.approval(op1, 0))

	e = newEnv(t)
	d = e.pod(nil)
	e.move(wal.Actor{}, nil, mainRef, e.target, e.base)
	e.move(wal.Actor{}, nil, mainRef, e.base, e.target)
	refuses("target moved back", e.approval(op1, 0))

	e = newEnv(t)
	d = e.pod(nil)
	e.move(wal.Actor{}, nil, devRef, e.source, "")
	e.move(carol, nil, devRef, "", e.source)
	refuses("source recreated", e.approval(op1, 0))

	e = newEnv(t)
	d = e.pod(nil)
	e.move(wal.Actor{}, nil, mainRef, e.target, "")
	e.move(wal.Actor{}, nil, mainRef, "", e.target)
	refuses("target recreated", e.approval(op1, 0))
}

// A restore drops a withdrawal, a branch movement, or the push that introduced the
// proposed commits, which someone else then pushes again. The index in the manifest
// looks complete at first, so only the restored marker stops a decision. The first
// push leaves a gap, which also stops a pod with the old marker.
func TestAfterRestore(t *testing.T) {
	const restored = "restored-01ARYZ6S41TSV4RRFFQ69G5FAX"
	for name, tc := range map[string]struct {
		// lose makes the commit that the restore drops. Without it, the restore goes
		// back to before carol's push.
		lose func(e *env, d decide.Decider)

		// ref doesn't exist after the restore, and dave pushes the source commit to it.
		ref string
	}{
		"withdrawal":   {lose: func(e *env, d decide.Decider) { e.must(e.withdraw(d, bob, withdrawal(op2, bob))) }, ref: "refs/heads/new"},
		"source moved": {lose: func(e *env, _ decide.Decider) { e.move(carol, nil, devRef, e.source, e.base) }, ref: "refs/heads/new"},
		"target moved": {lose: func(e *env, _ decide.Decider) { e.move(carol, nil, mainRef, e.target, e.base) }, ref: "refs/heads/new"},
		"push":         {ref: devRef},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			gets := &countedGets{Getter: e.s, gets: map[string]int{}}
			pod := func(marker string) decide.Decider {
				d := e.pod(nil)
				d.Guard = wal.NewGuard(gets, signingtest.Verifier(t, fake.New(time.Now)))
				d.Cache = cache.New(t.TempDir(), e.s, d.Guard, cache.Options{})
				d.WAL = wal.NewWriter(e.s, d.Guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repoID: marker})
				return d
			}
			refuses := func(step string, d decide.Decider, want error) {
				t.Helper()
				clear(gets.gets)
				e.unchanged(step, func() {
					for _, m := range []string{marker, restored} {
						on := decide.Target{RepositoryID: repoID, Marker: m}
						for what, err := range map[string]error{
							"replayed approval":      second(d.Approve(t.Context(), caller(bob), repoID, on, e.approval(op1, 0))),
							"approval":               second(d.Approve(t.Context(), caller(dave), repoID, on, e.approval(op3, 0))),
							"introducer's approval":  second(d.Approve(t.Context(), caller(carol), repoID, on, e.approval(op3, 0))),
							"withdrawal of approval": second(d.Withdraw(t.Context(), caller(bob), repoID, on, withdrawal(op4, bob))),
						} {
							if !errors.Is(err, want) {
								t.Errorf("%s, %s under %s: %v, want %v", step, what, m, err, want)
							}
						}
					}
				})

				// The index is intact, so only this shows a lookup before the refusal.
				if len(gets.gets) != 0 {
					t.Errorf("%s: read review nodes %v, want none", step, gets.gets)
				}
			}

			// This pod breaks the runbook and runs through the restore.
			old := pod(marker)
			e.must(e.approve(old, bob, e.approval(op1, 0)))
			backup := e.unpushed
			if tc.lose != nil {
				backup = e.stored()
				tc.lose(e, old)
			}
			if _, err := old.Guard.Read(t.Context(), repoID); err != nil {
				t.Fatal(err)
			}
			if _, err := e.s.Put(t.Context(), manifest.Key(repoID), bytes.NewReader(backup), int64(len(backup)), objectstore.IfMatch(e.snapshot().Version)); err != nil {
				t.Fatal(err)
			}
			refuses("pod from before the restore", old, wal.ErrStateRefused)

			running := pod(restored)
			refuses("restored", running, wal.ErrReviewUnavailable)

			before := e.snapshot().Manifest
			e.w = running.WAL
			e.move(dave, []string{e.source}, tc.ref, "", e.source)
			if m := e.snapshot().Manifest; m.GetSeq() != before.GetSeq()+1 || !proto.Equal(m.GetReview(), before.GetReview()) {
				t.Fatalf("the push left review state %v at seq %d, want %v at %d", m.GetReview(), m.GetSeq(), before.GetReview(), before.GetSeq()+1)
			}
			refuses("running pod", running, wal.ErrReviewUnavailable)
			refuses("restarted pod", pod(restored), wal.ErrReviewUnavailable)
			refuses("restarted pod with the old marker", pod(marker), wal.ErrReviewUnavailable)
		})
	}
}

// More commits than a registered version can have are refused, not a failure of git.
func TestApproveTooManyCommits(t *testing.T) {
	e := newEnv(t)
	commits := e.chain(e.base, 1001)
	e.move(wal.Actor{}, commits[:1000], sideRef, e.base, commits[1000])
	r := e.approval(op1, 0)
	r.SourceRef, r.SourceOid = []byte(sideRef), commits[1000]
	e.unchanged("commits", func() {
		if _, err := e.approve(e.pod(nil), bob, r); !errors.Is(err, reviewindex.ErrApprovalRefused) || !strings.Contains(err.Error(), "1000 proposed commits") {
			t.Errorf("Approve = %v, want a refusal", err)
		}
	})
}

func TestWithdrawRefused(t *testing.T) {
	e := newEnv(t)
	d := e.pod(nil)
	service, noAccount := bob, bob
	service.Subject = "serviceaccount:ci"
	noAccount.AccountID = ""
	edit := func(fn func(*margitv1.Withdraw)) *margitv1.Withdraw {
		r := withdrawal(op1, bob)
		fn(r)
		return r
	}
	same := withdrawal(op1, bob)
	for name, tc := range map[string]struct {
		actor wal.Actor
		on    decide.Target
		r     *margitv1.Withdraw
		want  error
	}{
		"service account":           {service, here, same, decide.ErrNoAccount},
		"no account":                {noAccount, here, same, decide.ErrNoAccount},
		"other repository":          {bob, decide.Target{RepositoryID: pr1, Marker: marker}, same, decide.ErrOtherRepository},
		"other marker":              {bob, decide.Target{RepositoryID: repoID, Marker: "initial-" + pr1}, same, wal.ErrReviewUnavailable},
		"unregistered pull request": {bob, here, edit(func(r *margitv1.Withdraw) { r.PullRequestId = pr2 }), wal.ErrNotRegistered},
		"unregistered version":      {bob, here, edit(func(r *margitv1.Withdraw) { r.VersionId = v2 }), wal.ErrNotRegistered},
		"no operation":              {bob, here, edit(func(r *margitv1.Withdraw) { r.OperationId = "" }), decide.ErrInvalid},
		"no pull request":           {bob, here, edit(func(r *margitv1.Withdraw) { r.PullRequestId = "" }), decide.ErrInvalid},
		"no version":                {bob, here, edit(func(r *margitv1.Withdraw) { r.VersionId = "" }), decide.ErrInvalid},
		"no reviewer":               {bob, here, edit(func(r *margitv1.Withdraw) { r.ReviewerAccountId = "" }), decide.ErrInvalid},
	} {
		e.unchanged(name, func() {
			if got, err := d.Withdraw(t.Context(), caller(tc.actor), repoID, tc.on, tc.r); !errors.Is(err, tc.want) || got.Operation != nil {
				t.Errorf("%s: Withdraw = %v, %v, want %v", name, got, err, tc.want)
			}
		})
	}
}

// An approval and a reviewer's own withdrawal need Write, and a withdrawal for
// someone else needs Admin, also when it is a replay.
func TestAccess(t *testing.T) {
	e := newEnv(t)
	d := e.pod(nil)
	errDenied := errors.New("denied")
	only := func(a wal.Actor, granted authz.Action) decide.Caller {
		return decide.Caller{Actor: a, Authorize: func(_ context.Context, act authz.Action) (wal.Actor, error) {
			if act != granted {
				return wal.Actor{}, errDenied
			}
			return a, nil
		}}
	}
	for _, tc := range []struct {
		name string
		need authz.Action
		send func(granted authz.Action) error
	}{
		{"approve", authz.Write, func(act authz.Action) error {
			return second(d.Approve(t.Context(), only(bob, act), repoID, here, e.approval(op1, 0)))
		}},
		{"withdraw own", authz.Write, func(act authz.Action) error {
			return second(d.Withdraw(t.Context(), only(bob, act), repoID, here, withdrawal(op2, bob)))
		}},
		{"withdraw another's", authz.Admin, func(act authz.Action) error {
			return second(d.Withdraw(t.Context(), only(dave, act), repoID, here, withdrawal(op3, bob)))
		}},
	} {
		for _, state := range []string{"new", "replay"} {
			for _, act := range []authz.Action{authz.Read, authz.Write, authz.Admin} {
				if act == tc.need {
					continue
				}
				e.unchanged(tc.name, func() {
					if err := tc.send(act); !errors.Is(err, errDenied) {
						t.Errorf("%s, %s with action %d: %v, want a denial", tc.name, state, act, err)
					}
				})
			}
			if err := tc.send(tc.need); err != nil {
				t.Errorf("%s, %s: %v", tc.name, state, err)
			}
		}
	}
	e.unchanged("no Authorize", func() {
		if _, err := d.Approve(t.Context(), decide.Caller{Actor: bob}, repoID, here, e.approval(op4, 0)); err == nil {
			t.Error("no Authorize: got no error")
		}
	})
}

// Another write wins the first CAS, and the retry judges the newer manifest.
func TestLostCAS(t *testing.T) {
	refused := reviewindex.ErrApprovalRefused
	approve := func(e *env, d decide.Decider) (wal.ReviewReceipt, error) {
		return e.approve(d, bob, e.approval(op1, 0))
	}
	withdraw := func(e *env, d decide.Decider) (wal.ReviewReceipt, error) {
		return e.withdraw(d, bob, withdrawal(op1, bob))
	}
	for name, tc := range map[string]struct {
		send  func(*env, decide.Decider) (wal.ReviewReceipt, error)
		rival func(e *env)
		want  error

		// commits is how many commits there are after the rival's.
		commits uint64
	}{
		"other ref":    {approve, func(e *env) { e.move(dave, nil, sideRef, e.base, e.target) }, nil, 1},
		"source moved": {approve, func(e *env) { e.move(dave, nil, devRef, e.source, e.base) }, refused, 0},
		"target moved": {approve, func(e *env) { e.move(dave, nil, mainRef, e.target, e.base) }, refused, 0},
		"source gone":  {approve, func(e *env) { e.move(dave, nil, devRef, e.source, "") }, refused, 0},
		"source moved and back": {approve, func(e *env) {
			e.move(dave, nil, devRef, e.source, e.base)
			e.move(dave, nil, devRef, e.base, e.source)
		}, refused, 0},
		"reviewer introduced a commit": {approve, func(e *env) { e.move(bob, []string{e.source}, sideRef, e.base, e.source) }, refused, 0},
		"withdrawn":                    {approve, func(e *env) { e.must(e.withdraw(e.pod(nil), dave, withdrawal(op2, bob))) }, refused, 0},
		"same request":                 {approve, func(e *env) { e.must(e.approve(e.pod(nil), bob, e.approval(op1, 0))) }, nil, 0},
		"operation reused":             {approve, func(e *env) { e.must(e.withdraw(e.pod(nil), bob, withdrawal(op1, bob))) }, wal.ErrOperationReused, 0},
		"index has gap":                {approve, func(e *env) { e.leaveGap() }, wal.ErrReviewUnavailable, 0},

		"withdrawal, approved":      {withdraw, func(e *env) { e.must(e.approve(e.pod(nil), bob, e.approval(op2, 0))) }, nil, 1},
		"withdrawal, source gone":   {withdraw, func(e *env) { e.move(dave, nil, devRef, e.source, "") }, nil, 1},
		"withdrawal, same request":  {withdraw, func(e *env) { e.must(e.withdraw(e.pod(nil), bob, withdrawal(op1, bob))) }, nil, 0},
		"withdrawal, index has gap": {withdraw, func(e *env) { e.leaveGap() }, wal.ErrReviewUnavailable, 0},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			calls := 0
			var won uint64
			d := e.pod(func() {
				if calls++; calls == 1 {
					tc.rival(e)
					won = e.snapshot().Manifest.GetSeq()
				}
			})
			got, err := tc.send(e, d)
			if !errors.Is(err, tc.want) || errors.Is(err, wal.ErrConflict) || (got.Operation != nil) != (tc.want == nil) {
				t.Errorf("got %v, %v, want %v", got, err, tc.want)
			}
			if seq := e.snapshot().Manifest.GetSeq(); won == 0 || seq != won+tc.commits {
				t.Errorf("seq %d, want %d after the rival's %d", seq, won+tc.commits, won)
			}
		})
	}
}

// A write before every CAS ends in a definite conflict after five retries.
func TestRetries(t *testing.T) {
	e := newEnv(t)
	calls, visibility := 0, []margitv1.Visibility{margitv1.Visibility_VISIBILITY_PUBLIC, margitv1.Visibility_VISIBILITY_PRIVATE}
	d := e.pod(func() {
		if _, err := e.w.SetVisibility(t.Context(), wal.Actor{}, repoID, e.snapshot(), visibility[calls%2]); err != nil {
			t.Fatal(err)
		}
		calls++
	})
	rec, next := tracingtest.Collector(t)
	tr := rec.Start("approval")
	_, err := d.Approve(tracing.WithTrace(t.Context(), tr), caller(bob), repoID, here, e.approval(op1, 0))
	tr.End("conflict", true)
	if !errors.Is(err, wal.ErrConflict) || calls != 6 {
		t.Errorf("Approve = %v after %d attempts, want ErrConflict after 6", err, calls)
	}
	checkRetrySpans(t, next())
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
				e := newEnv(t)
				cas := 0
				d := e.pod(func() {
					if cas++; cas == 1 {
						time.Sleep(tc.took)
						e.move(dave, nil, sideRef, e.base, e.target)
					}
				})
				if _, err := e.approve(d, bob, e.approval(op1, 0)); !errors.Is(err, tc.want) || cas != tc.cas {
					t.Errorf("Approve = %v after %d CASes, want %v after %d", err, cas, tc.want, tc.cas)
				}
			})
		})
	}
}

// Every attempt asks for the caller before it reads the manifest and before its
// commit, and an answer other than the caller the request started with ends it.
func TestReauthorized(t *testing.T) {
	errDenied := errors.New("no access")
	errConflict := fmt.Errorf("account directory: %w", wal.ErrConflict)
	token, login := bob, bob
	token.TokenID = op4
	login.Subject += "2"
	sends := map[string]func(*env, decide.Decider, decide.Caller) (wal.ReviewReceipt, error){
		"approve": func(e *env, d decide.Decider, by decide.Caller) (wal.ReviewReceipt, error) {
			return d.Approve(e.t.Context(), by, repoID, here, e.approval(op1, 0))
		},
		"withdraw": func(e *env, d decide.Decider, by decide.Caller) (wal.ReviewReceipt, error) {
			return d.Withdraw(e.t.Context(), by, repoID, here, withdrawal(op1, bob))
		},
	}
	for name, tc := range map[string]struct {
		call  int // The one call that gets this answer.
		actor wal.Actor
		err   error
		cas   int
		want  error
	}{
		"denied at once":         {1, bob, errDenied, 0, errDenied},
		"denied before commit":   {2, bob, errDenied, 0, errDenied},
		"denied on a retry":      {3, bob, errDenied, 1, errDenied},
		"denied late on a retry": {4, bob, errDenied, 1, errDenied},
		"other account":          {2, dave, nil, 0, decide.ErrOtherCaller},
		"other login":            {3, login, nil, 1, decide.ErrOtherCaller},
		"other token":            {4, token, nil, 1, decide.ErrOtherCaller},

		// Only a CAS that the decision lost is retried.
		"conflict from authorization": {2, bob, errConflict, 0, errConflict},
	} {
		for op, send := range sends {
			t.Run(name+", "+op, func(t *testing.T) {
				e := newEnv(t)
				calls, cas := 0, 0
				d := e.pod(func() {
					if cas++; cas == 1 {
						e.move(dave, nil, sideRef, e.base, e.target)
					}
				})
				start := e.snapshot().Manifest.GetSeq()
				got, err := send(e, d, decide.Caller{Actor: bob, Authorize: func(context.Context, authz.Action) (wal.Actor, error) {
					if calls++; calls == tc.call {
						return tc.actor, tc.err
					}
					return bob, nil
				}})
				if !errors.Is(err, tc.want) || got.Operation != nil || calls != tc.call || cas != tc.cas {
					t.Errorf("got %v, %v after %d calls and %d CASes, want %v after %d and %d", got, err, calls, cas, tc.want, tc.call, tc.cas)
				}
				if seq := e.snapshot().Manifest.GetSeq(); seq != start+uint64(tc.cas) {
					t.Errorf("seq %d, want only the rival's commit after %d", seq, start)
				}
			})
		}
	}
}

// A receipt answers only a caller who still has access after the lookup, and the
// request is the one that was checked, even if the caller changes its message.
func TestReplayAuthorized(t *testing.T) {
	e := newEnv(t)
	d := e.pod(nil)
	calls := 0
	r := e.approval(op1, 0)
	first := e.must(d.Approve(t.Context(), decide.Caller{Actor: bob, Authorize: func(context.Context, authz.Action) (wal.Actor, error) {
		calls++
		r.OperationId, r.VersionId = op2, v2
		copy(r.GetSourceRef(), "refs/heads/new")
		return bob, nil
	}}, repoID, here, r))
	if got := first.Operation.GetApprove().GetVersionId(); calls != 2 || got != v1 {
		t.Errorf("approved version %s after %d calls, want %s after 2", got, calls, v1)
	}

	errDenied := errors.New("no access")
	calls = 0
	got, err := d.Approve(t.Context(), decide.Caller{Actor: bob, Authorize: func(context.Context, authz.Action) (wal.Actor, error) {
		if calls++; calls == 2 {
			return wal.Actor{}, errDenied
		}
		return bob, nil
	}}, repoID, here, e.approval(op1, 0))
	if !errors.Is(err, errDenied) || got.Operation != nil {
		t.Errorf("replay without access = %v, %v, want a denial", got, err)
	}
	if got, err := e.approve(d, bob, e.approval(op1, 0)); err != nil || !equal(got, first) {
		t.Errorf("replay = %v, %v, want %v", got, err, first)
	}
}

// The CAS lands, its reply is lost and the request ends before the read-back. The
// outcome is unknown, and the same request then finds its receipt.
func TestUnknownOutcome(t *testing.T) {
	for name, send := range map[string]func(context.Context, *env, decide.Decider) (wal.ReviewReceipt, error){
		"approve": func(ctx context.Context, e *env, d decide.Decider) (wal.ReviewReceipt, error) {
			return d.Approve(ctx, caller(bob), repoID, here, e.approval(op1, 0))
		},
		"withdraw": func(ctx context.Context, _ *env, d decide.Decider) (wal.ReviewReceipt, error) {
			return d.Withdraw(ctx, caller(bob), repoID, here, withdrawal(op1, bob))
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			d := e.pod(nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cas := 0
			d.WAL = wal.NewWriter(&casHook{e.s, func() { cas++ }, cancel}, d.Guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repoID: marker})
			e.s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(repoID), Times: 1, Fault: fake.DropResponse()})
			if _, err := send(ctx, e, d); !errors.Is(err, wal.ErrUnknownOutcome) || cas != 1 {
				t.Fatalf("got %v after %d CASes, want ErrUnknownOutcome after one", err, cas)
			}
			seq := e.snapshot().Manifest.GetSeq()
			e.unchanged("retry", func() {
				if got, err := send(t.Context(), e, e.pod(nil)); err != nil || got.Seq != seq {
					t.Errorf("retry: %v, %v, want the receipt at seq %d", got, err, seq)
				}
			})
		})
	}
}

// Git runs only inside Slot, which can refuse it. A replay, a stale approval and a
// withdrawal need none, and git that hangs is stopped after 60 seconds.
func TestSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t)
		errFull := errors.New("no slot")
		full := e.pod(nil)
		full.Slot = func(context.Context, func() error) error { return errFull }
		full.Git = nil // A git command outside Slot panics.
		hung := e.pod(nil)
		hung.Slot = func(ctx context.Context, _ func() error) error { <-ctx.Done(); return errors.New("signal: killed") }
		e.unchanged("no slot", func() {
			if _, err := e.approve(full, bob, e.approval(op1, 0)); !errors.Is(err, errFull) {
				t.Errorf("Approve = %v, want the error of Slot", err)
			}
			other := decide.Target{RepositoryID: repoID, Marker: "initial-" + pr1}
			if _, err := full.Approve(t.Context(), caller(bob), repoID, other, e.approval(op1, 0)); !errors.Is(err, wal.ErrReviewUnavailable) {
				t.Errorf("Approve under another marker = %v, want ErrReviewUnavailable", err)
			}
			start := time.Now()
			if _, err := e.approve(hung, bob, e.approval(op1, 0)); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != time.Minute {
				t.Errorf("Approve = %v after %v, want a timeout after a minute", err, time.Since(start))
			}
		})

		calls := 0
		free := e.pod(nil)
		free.Slot = func(_ context.Context, fn func() error) error { calls++; return fn() }
		first := e.must(e.approve(free, bob, e.approval(op1, 0)))
		if got, err := e.approve(full, bob, e.approval(op1, 0)); calls != 1 || err != nil || !equal(got, first) {
			t.Errorf("%d slots, and a replay without one = %v, %v, want one and %v", calls, got, err, first)
		}
		if _, err := e.withdraw(full, bob, withdrawal(op2, bob)); err != nil {
			t.Errorf("Withdraw without a slot: %v", err)
		}
		e.move(wal.Actor{}, nil, devRef, e.source, "")
		if _, err := e.approve(full, dave, e.approval(op3, 0)); !errors.Is(err, reviewindex.ErrApprovalRefused) {
			t.Errorf("Approve of a stale version = %v, want ErrApprovalRefused", err)
		}
	})
}

// An attempt whose authorization takes the 60 seconds commits nothing, even if the
// answer is yes. At exactly 60 seconds the context may not have ended yet.
func TestPrepareDeadline(t *testing.T) {
	sends := map[string]func(*env, decide.Caller) (wal.ReviewReceipt, error){
		"approve": func(e *env, by decide.Caller) (wal.ReviewReceipt, error) {
			return e.pod(nil).Approve(e.t.Context(), by, repoID, here, e.approval(op1, 0))
		},
		"withdraw": func(e *env, by decide.Caller) (wal.ReviewReceipt, error) {
			return e.pod(nil).Withdraw(e.t.Context(), by, repoID, here, withdrawal(op1, bob))
		},
	}
	for op, send := range sends {
		for _, took := range []time.Duration{time.Minute - time.Nanosecond, time.Minute, time.Minute + time.Second} {
			t.Run(fmt.Sprintf("%s after %v", op, took), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					e := newEnv(t)
					calls := 0
					by := decide.Caller{Actor: bob, Authorize: func(context.Context, authz.Action) (wal.Actor, error) {
						if calls++; calls == 2 {
							time.Sleep(took)
						}
						return bob, nil
					}}
					if took < time.Minute {
						e.must(send(e, by))
						return
					}
					e.unchanged("late authorization", func() {
						if got, err := send(e, by); !errors.Is(err, context.DeadlineExceeded) || got.Operation != nil || calls != 2 {
							t.Errorf("got %v, %v after %d calls, want a timeout after 2", got, err, calls)
						}
					})
				})
			})
		}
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

// The receipt lookup, the writer and the retries after a lost CAS read each node
// once. A change of visibility keeps the root, and a push replaces it.
func TestReadsNodesOnce(t *testing.T) {
	sends := map[string]func(*env, decide.Decider) (wal.ReviewReceipt, error){
		"approve": func(e *env, d decide.Decider) (wal.ReviewReceipt, error) {
			return e.approve(d, bob, e.approval(op1, 0))
		},
		"approve with the patch": func(e *env, d decide.Decider) (wal.ReviewReceipt, error) {
			d.RequirePatch = true
			return e.approve(d, bob, e.approval(op1, 0))
		},
		"withdraw": func(e *env, d decide.Decider) (wal.ReviewReceipt, error) {
			return e.withdraw(d, bob, withdrawal(op1, bob))
		},
	}
	for op, send := range sends {
		t.Run(op, func(t *testing.T) {
			e := newEnv(t)
			gets := &countedGets{Getter: e.s, gets: map[string]int{}}
			cas := 0
			roots := map[string]bool{}
			hook := &casHook{e.s, func() {
				cas++
				roots[e.snapshot().Manifest.GetReview().GetRoot().GetKey()] = true
				switch cas {
				case 1:
					if _, err := e.w.SetVisibility(t.Context(), wal.Actor{}, repoID, e.snapshot(), margitv1.Visibility_VISIBILITY_PUBLIC); err != nil {
						t.Fatal(err)
					}
				case 2:
					e.move(dave, nil, sideRef, e.base, e.target)
				}
			}, nil}
			d := e.pod(nil)
			d.Guard = wal.NewGuard(gets, signingtest.Verifier(t, fake.New(time.Now)))
			d.WAL = wal.NewWriter(hook, d.Guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repoID: marker})
			d.Cache = cache.New(t.TempDir(), e.s, d.Guard, cache.Options{})
			first := e.must(send(e, d))
			if cas != 3 || len(roots) != 2 {
				t.Fatalf("%d CASes on %d roots, want 3 on 2", cas, len(roots))
			}
			for root := range roots {
				if gets.gets[root] == 0 {
					t.Errorf("never read the root %s", root)
				}
			}
			for key, n := range gets.gets {
				if n != 1 {
					t.Errorf("read %s %d times, want once", key, n)
				}
			}

			// A replay reads the path to its receipt once too.
			clear(gets.gets)
			if got, err := send(e, d); err != nil || !equal(got, first) {
				t.Errorf("replay = %v, %v, want %v", got, err, first)
			}
			if len(gets.gets) == 0 {
				t.Error("the replay read no review node")
			}
			for key, n := range gets.gets {
				if n != 1 {
					t.Errorf("the replay read %s %d times, want once", key, n)
				}
			}
		})
	}
}

// An index that can't be read is a failure of storage, never a missing receipt or a
// refusal.
func TestUnreadableIndex(t *testing.T) {
	e := newEnv(t)
	d := e.pod(nil)
	e.must(e.approve(d, bob, e.approval(op1, 0)))
	root := e.snapshot().Manifest.GetReview().GetRoot().GetKey()
	for name, tc := range map[string]struct {
		fault fake.Fault
		want  error
	}{
		"missing": {fake.Fail(objectstore.ErrNotFound), objectstore.ErrNotFound},
		"damaged": {fake.Corrupt(), reviewindex.ErrNode},
	} {
		e.unchanged(name, func() {
			e.s.Add(fake.Rule{Op: fake.OpGet, Key: root, Times: 2, Fault: tc.fault})
			_, approve := e.approve(d, bob, e.approval(op1, 0))
			_, withdraw := e.withdraw(d, bob, withdrawal(op2, bob))
			for op, err := range map[string]error{"approve": approve, "withdraw": withdraw} {
				if !errors.Is(err, tc.want) || errors.Is(err, decide.ErrInvalid) || errors.Is(err, reviewindex.ErrApprovalRefused) || errors.Is(err, wal.ErrNotRegistered) {
					t.Errorf("%s, %s: %v, want %v", name, op, err, tc.want)
				}
			}
		})
	}
}
