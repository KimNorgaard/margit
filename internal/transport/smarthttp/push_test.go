package smarthttp_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	mathrand "math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/smarthttp"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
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
	a := allow
	a.pushes = metrics.NewRegistry().Counter("pushes_total", "Pushes.", "result")
	a.recorded = newRecorded()
	e := newEnv(t, a)
	base := work(t, e.url+"/acme/widgets")
	git(t, base, "checkout", "-q", "-b", "main")
	commitFile(t, base, "a", []byte("a"))
	git(t, base, "push", "-q", "origin", "main")

	urls := []string{e.url, e.serve(a)}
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
	if c, n := a.pushes.Value("committed"), a.pushes.Value("conflict"); c != 2 || n != 1 {
		t.Fatalf("pushes committed %v, conflict %v, want 2 and 1", c, n)
	}
	a.recorded.pushes(t, map[string]uint64{"committed": 2, "conflict": 1})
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

// A client whose own history is shallow names a new commit as a shallow root
// when that commit's parent is already on the server. Git refuses such a ref
// update after pre-receive unless receive.shallowUpdate is on.
func TestPushShallowRoot(t *testing.T) {
	e := newEnv(t, allow)
	w := work(t, e.url+"/acme/widgets")
	git(t, w, "checkout", "-q", "-b", "main")
	commitFile(t, w, "a", []byte("a"))
	git(t, w, "push", "-q", "origin", "main")
	c2 := commitFile(t, w, "b", []byte("b"))
	c3 := commitFile(t, w, "c", []byte("c"))
	if err := os.WriteFile(filepath.Join(w, ".git", "shallow"), []byte(c2+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, w, "push", "-q", "--force", "origin", "main")
	if got := e.refs()["refs/heads/main"]; got != c3 {
		t.Fatalf("main = %s, want %s", got, c3)
	}

	// The cache doesn't keep the shallow file receive-pack wrote, so a clone
	// from the same pod gets the whole history.
	clone := work(t, e.url+"/acme/widgets")
	if got := git(t, clone, "rev-list", "--count", "HEAD"); got != "3" {
		t.Fatalf("clone has %s commits, want 3", got)
	}
	git(t, clone, "fsck", "--full", "--strict")
}

// git applies an atomic push in one ref transaction, which refuses a ref and
// a ref under it together, after pre-receive. Without --atomic, git updates
// refs one at a time, so the swap works when the delete comes first.
func TestPushAtomicSwap(t *testing.T) {
	e := newEnv(t, allow)
	w := work(t, e.url+"/acme/widgets")
	git(t, w, "checkout", "-q", "-b", "main")
	c := commitFile(t, w, "a", []byte("a"))
	git(t, w, "push", "-q", "origin", "main", "main:refs/heads/a")
	before := e.refs()

	out, err := gitErr(t, w, "push", "--atomic", "origin", ":refs/heads/a", "main:refs/heads/a/b")
	if err == nil || !strings.Contains(out, "margit: push refused") {
		t.Fatalf("atomic swap = %v, %s, want a refusal from margit", err, out)
	}
	if got := e.refs(); !equal(got, before) {
		t.Fatalf("refs after atomic swap = %v, want %v", got, before)
	}

	git(t, w, "push", "-q", "origin", ":refs/heads/a", "main:refs/heads/a/b")
	want := map[string]string{"refs/heads/main": c, "refs/heads/a/b": c}
	if got := e.refs(); !equal(got, want) {
		t.Fatalf("refs after swap = %v, want %v", got, want)
	}

	// The swap back is refused too.
	out, err = gitErr(t, w, "push", "--atomic", "origin", ":refs/heads/a/b", "main:refs/heads/a")
	if err == nil || !strings.Contains(out, "margit: push refused") {
		t.Fatalf("atomic swap back = %v, %s, want a refusal from margit", err, out)
	}
	if got := e.refs(); !equal(got, want) {
		t.Fatalf("refs after atomic swap back = %v, want %v", got, want)
	}
}

// TestPushRandom sends random pushes over names that nest. git must not refuse
// a ref of a push that landed.
func TestPushRandom(t *testing.T) {
	const pushes = 80
	e := newEnv(t, allow)
	w := work(t, e.url+"/acme/widgets")
	git(t, w, "checkout", "-q", "-b", "main")
	zero := strings.Repeat("0", 40)
	oids := []string{zero, zero, commitFile(t, w, "a", []byte("a")), commitFile(t, w, "b", []byte("b"))}
	git(t, w, "push", "-q", "origin", "main")

	names := []string{"refs/heads/a", "refs/heads/a/b", "refs/heads/a/b/c", "refs/heads/a-x", "refs/heads/d"}
	r := mathrand.New(mathrand.NewPCG(7, 9))
	landed := 0
	for range pushes {
		before := e.refs()
		caps := "\x00report-status" + []string{"", " atomic"}[r.IntN(2)]
		var body strings.Builder
		for _, i := range r.Perm(len(names))[:1+r.IntN(4)] {
			old := before[names[i]]
			if old == "" {
				old = zero
			}
			body.WriteString(pkt(old + " " + oids[r.IntN(len(oids))] + " " + names[i] + caps))
			caps = ""
		}
		body.WriteString("0000" + string(emptyPack()))
		_, reply := e.do(http.MethodPost, "/acme/widgets/git-receive-pack",
			http.Header{"Content-Type": {"application/x-git-receive-pack-request"}}, strings.NewReader(body.String()))
		if equal(before, e.refs()) {
			continue
		}
		landed++
		if bytes.Contains(reply, []byte("ng ")) {
			t.Errorf("refs %q, push %q landed, and git replied %q", before, body.String(), reply)
		}
	}
	if landed < pushes/5 {
		t.Errorf("only %d of %d pushes landed, so the test covers little", landed, pushes)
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
	var seen []authz.Action
	var checked []authz.Resource
	const account = "01JF000000000000000000000B"
	record := authz.Func(func(_ context.Context, _ authn.Principal, accountID string, act authz.Action, res authz.Resource) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		if accountID != account {
			t.Errorf("action %d checked account %q, want %q", act, accountID, account)
		}
		seen = append(seen, act)
		checked = append(checked, res)
		return true, nil
	})
	actions := func() []authz.Action {
		mu.Lock()
		defer mu.Unlock()
		a := seen
		seen = nil
		return a
	}
	e := newEnv(t, access{authn: accountAuthn(account), authz: record, admit: policy.New(record)})
	w := work(t, e.url+"/acme/widgets")
	git(t, w, "checkout", "-q", "-b", "main")
	commitFile(t, w, "a", []byte("a"))
	actions()

	// The advertisement, the POST and admission.
	git(t, w, "push", "-q", "origin", "main")
	if got := actions(); !slices.Equal(got, []authz.Action{authz.Write, authz.Write, authz.Write}) {
		t.Errorf("push checked %v, want Write three times", got)
	}
	git(t, w, "fetch", "-q")
	if got := actions(); len(got) == 0 || slices.ContainsFunc(got, func(a authz.Action) bool { return a != authz.Read }) {
		t.Errorf("fetch checked %v, want only Read", got)
	}
	mu.Lock()
	defer mu.Unlock()
	want := authz.Resource{Org: "acme", Repo: "widgets", RepoID: e.id}
	for _, res := range checked {
		if res != want {
			t.Errorf("checked %+v, want %+v", res, want)
		}
	}
}

// A push that loses the manifest CAS to a write on other refs retries, and
// the handler counts the retry.
func TestPushRetryCounted(t *testing.T) {
	var e *env
	var armed atomic.Bool

	// Admission runs after the push read the manifest and before its CAS, so
	// a write here makes the CAS lose.
	admit := admitFunc(func(ctx context.Context, _ *margitv1.AdmissionRequest) error {
		if !armed.Swap(false) {
			return nil
		}
		snap, err := manifest.Read(ctx, e.s, e.id)
		if err != nil {
			return err
		}
		_, err = e.w.SetDefaultBranch(ctx, wal.Actor{}, e.id, snap, []byte("refs/heads/other"))
		return err
	})
	a := allow
	a.admit = admit
	a.retries = metrics.NewRegistry().Counter("retries_total", "Retries.")
	e = newEnv(t, a)
	w := work(t, e.url+"/acme/widgets")
	git(t, w, "checkout", "-q", "-b", "main")
	commitFile(t, w, "a", []byte("a"))
	git(t, w, "push", "-q", "origin", "main", "main:other")

	armed.Store(true)
	c := commitFile(t, w, "b", []byte("b"))
	git(t, w, "push", "-q", "origin", "main:dev")
	if got := e.refs()["refs/heads/dev"]; got != c {
		t.Fatalf("dev = %s, want %s", got, c)
	}
	if got := a.retries.Value(); got != 1 {
		t.Errorf("retries = %v, want 1", got)
	}
}

// With review state, a push that loses the manifest CAS to a push through another
// pod commits on top of it, though its own pod has never seen the other pack.
func TestPushRetryAddsPacks(t *testing.T) {
	var armed atomic.Bool
	var rival func() error
	a := allow
	a.admit = admitFunc(func(context.Context, *margitv1.AdmissionRequest) error {
		if !armed.Swap(false) {
			return nil
		}
		return rival()
	})
	a.retries = metrics.NewRegistry().Counter("retries_total", "Retries.")
	e := newEnv(t, a)
	w := work(t, e.url+"/acme/widgets")
	git(t, w, "checkout", "-q", "-b", "main")
	commitFile(t, w, "a", []byte("a"))
	git(t, w, "push", "-q", "origin", "main")

	const marker = "initial-01ARYZ6S41TSV4RRFFQ69G5FAV"
	waltest.EnableReview(t, e.s, signingtest.Signer(), e.id, marker)
	e.w = e.w.WithReviewMarkers(map[string]string{e.id: marker})
	one, two := e.serve(a)+"/acme/widgets", e.serve(a)+"/acme/widgets"
	other := work(t, two)
	theirs := commitFile(t, other, "b", []byte("b"))
	mine := commitFile(t, w, "c", []byte("c"))
	rival = func() error {
		if out, err := gitErr(t, other, "push", "-q", "origin", "HEAD:refs/heads/theirs"); err != nil {
			return fmt.Errorf("rival push: %w: %s", err, out)
		}
		return nil
	}

	armed.Store(true)
	git(t, w, "push", "-q", one, "HEAD:refs/heads/mine")
	if got := e.refs(); got["refs/heads/mine"] != mine || got["refs/heads/theirs"] != theirs {
		t.Fatalf("refs = %v, want mine at %s and theirs at %s", got, mine, theirs)
	}
	if got := a.retries.Value(); got != 1 {
		t.Errorf("retries = %v, want 1", got)
	}
	git(t, work(t, one), "fsck", "--full", "--strict")
}

func TestPushAdmission(t *testing.T) {
	alice := authn.Principal{Subject: "alice", Groups: []string{"dev"}, Scopes: []string{"acme/widgets:write"}, TokenID: "t1"}
	var mu sync.Mutex
	var got *margitv1.AdmissionRequest
	var reason error
	admit := admitFunc(func(_ context.Context, req *margitv1.AdmissionRequest) error {
		mu.Lock()
		defer mu.Unlock()
		got = req
		return reason
	})
	asAlice := authnFunc(func(*http.Request) (authn.Principal, error) { return alice, nil })
	e := newEnv(t, access{authn: asAlice, authz: allowAll, admit: admit})
	w := work(t, e.url+"/acme/widgets")
	git(t, w, "checkout", "-q", "-b", "main")
	commitFile(t, w, "a", []byte("a"))
	git(t, w, "push", "-q", "origin", "main")
	want := &margitv1.Principal{Subject: "alice", Groups: []string{"dev"}, Scopes: []string{"acme/widgets:write"}, TokenId: "t1"}
	mu.Lock()
	if !proto.Equal(got.GetPrincipal(), want) || got.GetOrg() != "acme" || got.GetRepo() != "widgets" || got.GetRepoId() != e.id {
		t.Errorf("admitted %v, want alice's push to acme/widgets", got)
	}

	mu.Unlock()

	before := e.refs()
	commitFile(t, w, "b", []byte("b"))
	for _, tc := range []struct {
		name   string
		reason error
		show   string
		hide   string
	}{
		{"denied", fmt.Errorf("%w: no write access to acme/widgets", admission.ErrDenied), "no write access to acme/widgets", ""},
		{"no decision", errors.New("openfga at secret-host:8080 unreachable"), "margit: the push failed", "secret-host"},
	} {
		mu.Lock()
		reason = tc.reason
		mu.Unlock()
		out, err := gitErr(t, w, "push", "origin", "main")
		if err == nil || !strings.Contains(out, tc.show) || (tc.hide != "" && strings.Contains(out, tc.hide)) {
			t.Errorf("%s: push = %v, %s, want %q shown", tc.name, err, out, tc.show)
		}
		if refs := e.refs(); !equal(refs, before) {
			t.Errorf("%s: refs = %v, want %v", tc.name, refs, before)
		}
	}
}

// The real git client sees why the ref policy refuses a push, and one refused
// ref keeps every ref of the push where it was.
func TestPushRefPolicy(t *testing.T) {
	e := newEnv(t, allow)
	waltest.SetRefPolicy(t, e.s, signingtest.Signer(), e.id, &margitv1.RefPolicy{Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV", Rules: []*margitv1.RefPolicyRule{
		{Ref: []byte("refs/heads/checked"), RequiredChecks: []*margitv1.RequiredCheck{{Context: "ci/build", Reporter: "serviceaccount:ci"}}},
		{Ref: []byte("refs/heads/main")},
		{Ref: []byte("refs/heads/reviewed"), RequiredApprovals: 1},
	}})
	w := work(t, e.url+"/acme/widgets")
	git(t, w, "checkout", "-q", "-b", "main")
	commitFile(t, w, "a", []byte("a"))
	git(t, w, "push", "-q", "origin", "main")
	commitFile(t, w, "b", []byte("b"))
	git(t, w, "push", "-q", "origin", "main", "main:dev")

	before := e.refs()
	for name, tc := range map[string]struct {
		args []string
		show string
	}{
		"force push":          {[]string{"--force", "origin", "main~1:main"}, "accepts only a fast-forward"},
		"delete":              {[]string{"origin", ":main"}, "can't be deleted"},
		"create":              {[]string{"origin", "main:reviewed"}, "moves only through a merge"},
		"create with a check": {[]string{"origin", "main:checked"}, "moves only through a merge"},
		"one refused of two":  {[]string{"--force", "origin", "main~1:dev", "main~1:main"}, "accepts only a fast-forward"},
	} {
		out, err := gitErr(t, w, append([]string{"push"}, tc.args...)...)
		if err == nil || !strings.Contains(out, "the ref policy refuses the push") || !strings.Contains(out, tc.show) {
			t.Errorf("%s: push = %v, %s, want %q shown", name, err, out, tc.show)
		}
		if refs := e.refs(); !equal(refs, before) {
			t.Errorf("%s: refs = %v, want %v", name, refs, before)
		}
	}
}

// A successful check opens its branch to a merge only, so a push of the checked commit
// is refused, also one that creates the branch.
func TestPushAfterCheckSuccess(t *testing.T) {
	e := newEnv(t, allow)
	w := work(t, e.url+"/acme/widgets")
	git(t, w, "checkout", "-q", "-b", "main")
	commitFile(t, w, "a", []byte("a"))
	git(t, w, "push", "-q", "origin", "main", "main:checked")
	oid := commitFile(t, w, "b", []byte("b"))
	git(t, w, "push", "-q", "origin", "main")

	const reporter, tokenID = "serviceaccount:ci", "01ARYZ6S41TSV4RRFFQ69G5FA5"
	checks := []*margitv1.RequiredCheck{{Context: "ci/build", Reporter: reporter}}
	waltest.EnableReview(t, e.s, signingtest.Signer(), e.id, "initial-01ARYZ6S41TSV4RRFFQ69G5FAV")
	waltest.SetRefPolicy(t, e.s, signingtest.Signer(), e.id, &margitv1.RefPolicy{Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV", Rules: []*margitv1.RefPolicyRule{
		{Ref: []byte("refs/heads/checked"), RequiredChecks: checks},
		{Ref: []byte("refs/heads/missing"), RequiredChecks: checks},
	}})
	waltest.ReportCheck(t, e.s, signingtest.Signer(), e.id, &margitv1.Entry{
		Actor: reporter, ActorTokenId: tokenID,
		Body: &margitv1.Entry_ReportCheck{ReportCheck: &margitv1.ReportCheck{Commit: oid, Result: &margitv1.ReviewCheckResult{
			Context: "ci/build", State: margitv1.CheckState_CHECK_STATE_SUCCESS, Id: "01ARYZ6S41TSV4RRFFQ69G5FA6",
			ReporterSubject: reporter, TokenId: tokenID,
		}}},
	})

	before := e.refs()
	for _, branch := range []string{"checked", "missing"} {
		out, err := gitErr(t, w, "push", "origin", oid+":refs/heads/"+branch)
		if err == nil || !strings.Contains(out, "the ref policy refuses the push") || !strings.Contains(out, "moves only through a merge") {
			t.Errorf("%s: push = %v, %s, want a refusal by the ref policy", branch, err, out)
		}
		if refs := e.refs(); !equal(refs, before) {
			t.Errorf("%s: refs = %v, want %v", branch, refs, before)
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
		{"certificate disabled", pushType, pkt("push-cert\x00"), http.StatusBadRequest},
		{"late certificate", pushType, "0004" + pkt("push-cert"), http.StatusRequestEntityTooLarge},
	} {
		resp, body := e.do(http.MethodPost, path, tc.header, strings.NewReader(tc.body))
		if resp.StatusCode != tc.status {
			t.Errorf("%s: status %d, want %d: %s", tc.name, resp.StatusCode, tc.status, body)
		}
	}
}

// receive.fsckObjects refuses objects that git's fsck reports.
func TestPushMalformedObject(t *testing.T) {
	const person = "t <t@example.com> 0 +0000"
	for _, tc := range []struct {
		name string
		// entry, if set, is the mode and name of the only entry in the
		// commit's tree, in place of the pushed tree.
		entry  string
		author string
	}{
		{"author without email", "", "nobody 0 +0000"},
		{"bad timezone", "", "t <t@example.com> 0 +00000"},
		{"tree entry .git", "100644 .git", person},
		{"zero-padded mode", "0100644 b", person},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, allow)
			w := work(t, e.url+"/acme/widgets")
			git(t, w, "checkout", "-q", "-b", "main")
			c := commitFile(t, w, "a", []byte("a"))
			git(t, w, "push", "-q", "origin", "main")
			tree := git(t, w, "rev-parse", "HEAD^{tree}")
			if tc.entry != "" {
				blob, err := hex.DecodeString(git(t, w, "rev-parse", "HEAD:a"))
				if err != nil {
					t.Fatal(err)
				}
				tree = gitIn(t, w, tc.entry+"\x00"+string(blob), "hash-object", "-t", "tree", "--literally", "-w", "--stdin")
			}
			bad := gitIn(t, w, "tree "+tree+"\nparent "+c+"\nauthor "+tc.author+"\ncommitter "+person+"\n\nbad\n",
				"hash-object", "-t", "commit", "--literally", "-w", "--stdin")
			before := e.refs()
			if out, err := gitErr(t, w, "push", "origin", bad+":refs/heads/main"); err == nil {
				t.Fatalf("push of a malformed object succeeded: %s", out)
			}
			if got := e.refs(); !equal(got, before) {
				t.Fatalf("refs = %v, want %v", got, before)
			}
		})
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

// A committed push reports the repository, and a refused one reports
// nothing.
func TestPushCommitted(t *testing.T) {
	var mu sync.Mutex
	var got []string
	a := allow
	a.committed = func(repoID, org, repo string) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, repoID+" "+org+"/"+repo)
	}
	e := newEnv(t, a)
	w := work(t, e.url+"/acme/widgets")
	git(t, w, "checkout", "-q", "-b", "main")
	commitFile(t, w, "a", []byte("a"))
	git(t, w, "push", "-q", "origin", "main")
	if _, err := gitErr(t, w, "push", "origin", "main:refs/foo"); err == nil {
		t.Fatal("a one-level ref was accepted")
	}
	mu.Lock()
	defer mu.Unlock()
	if want := e.id + " acme/widgets"; len(got) != 1 || got[0] != want {
		t.Fatalf("committed = %v, want [%s]", got, want)
	}
}

// Each push that reaches the commit is counted by its result.
func TestPushResults(t *testing.T) {
	a := allow
	a.pushes = metrics.NewRegistry().Counter("pushes_total", "Pushes.", "result")
	e := newEnv(t, a)
	w := newWork(t, e.url+"/acme/widgets")
	commitFile(t, w, "a", []byte("a"))
	git(t, w, "push", "-q", "origin", "main")
	if _, err := gitErr(t, w, "push", "origin", "main:refs/foo"); err == nil {
		t.Fatal("a one-level ref was accepted")
	}

	// A manifest CAS whose outcome stays unknown through every resend.
	e.s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Times: 4, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
	commitFile(t, w, "b", []byte("b"))
	if _, err := gitErr(t, w, "push", "origin", "main"); err == nil {
		t.Fatal("a push with an unknown outcome succeeded")
	}

	// A pack upload fails before the CAS.
	e.s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/packs/*", Times: 1, Fault: fake.Fail(errors.New("boom"))})
	commitFile(t, w, "c", []byte("c"))
	if _, err := gitErr(t, w, "push", "origin", "main"); err == nil {
		t.Fatal("a push whose pack upload failed succeeded")
	}

	want := map[string]float64{"committed": 1, "denied": 1, "unknown_outcome": 1, "error": 1, "conflict": 0, "busy": 0}
	for r, n := range want {
		if got := a.pushes.Value(r); got != n {
			t.Errorf("pushes{result=%q} = %v, want %v", r, got, n)
		}
	}
}

// A push that would grow the manifest past its cap is refused, and the
// client is told why.
func TestPushManifestTooLarge(t *testing.T) {
	a := allow
	a.pushes = metrics.NewRegistry().Counter("pushes_total", "Pushes.", "result")
	e := newEnv(t, a)
	w := newWork(t, e.url+"/acme/widgets")
	commitFile(t, w, "a", []byte("a"))
	git(t, w, "push", "-q", "origin", "main")

	// Entries that no request reads take the manifest past the cap.
	snap, err := manifest.Read(t.Context(), e.s, e.id)
	if err != nil {
		t.Fatal(err)
	}
	m := proto.CloneOf(snap.Manifest)
	entry := func(i int) *margitv1.ObjectRef {
		return &margitv1.ObjectRef{Key: fmt.Sprintf("repos/%s/wal/%0100d", e.id, i)}
	}
	n := wal.MaxManifestSize/proto.Size(&margitv1.Manifest{Entries: []*margitv1.ObjectRef{entry(0)}}) + 1
	for i := range n {
		m.Entries = append(m.Entries, entry(i))
	}
	b, err := manifest.Encode(e.id, m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Put(t.Context(), manifest.Key(e.id), bytes.NewReader(b), int64(len(b)), objectstore.IfMatch(snap.Version)); err != nil {
		t.Fatal(err)
	}

	before := e.refs()
	commitFile(t, w, "b", []byte("b"))
	out, err := gitErr(t, w, "push", "origin", "main")
	if err == nil || !strings.Contains(out, "margit: the push would grow the repository's manifest past 2 MiB") {
		t.Fatalf("push = %v, %s, want a refusal for the manifest size", err, out)
	}
	if got := e.refs(); !equal(got, before) {
		t.Fatalf("refs = %v, want %v", got, before)
	}
	if got := a.pushes.Value("denied"); got != 1 {
		t.Fatalf("pushes{result=denied} = %v, want 1", got)
	}
}

// pkt frames s as a pkt-line.
func pkt(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }

func atomicSeeds() map[string]string {
	zero := strings.Repeat("0", 40)
	cmd := zero + " " + zero + " refs/heads/a"
	return map[string]string{
		"no caps":           pkt(cmd+"\n") + "0000",
		"caps":              pkt(cmd+"\x00report-status side-band-64k\n") + "0000",
		"atomic":            pkt(cmd+"\x00report-status atomic\n") + "0000",
		"atomic with value": pkt(cmd+"\x00atomic=1 agent=git/2.54\n") + "0000",
		"atomic after tab":  pkt(cmd+"\x00report-status\tatomic") + "0000",
		"atomic substring":  pkt(cmd+"\x00atomicx xatomic\n") + "0000",
		"after second NUL":  pkt(cmd+"\x00report-status\x00atomic\n") + "0000",
		"on a later line":   pkt(cmd+"\n") + pkt(cmd+"\x00atomic\n") + "0000",
		"after the flush":   pkt(cmd+"\n") + "0000" + pkt(cmd+"\x00atomic\n"),
		"push-cert":         pkt("push-cert\x00report-status atomic\n") + pkt("certificate version 0.1\n") + pkt("push-cert-end\n") + "0000",
		"flush only":        "0000",
		"empty":             "",
		"truncated":         pkt(cmd + "\n")[:10],
		"no flush":          pkt(cmd + "\n"),
		"bad length":        "zzzz",
		"short length":      "0003",
	}
}

func TestAtomicPush(t *testing.T) {
	want := map[string]bool{
		"atomic": true, "atomic with value": true, "atomic after tab": true, "on a later line": true, "push-cert": true,
		"empty": true, "truncated": true, "no flush": true, "bad length": true, "short length": true,
	}
	for name, body := range atomicSeeds() {
		if got := smarthttp.AtomicPush(strings.NewReader(body)); got != want[name] {
			t.Errorf("%s: atomic = %v, want %v", name, got, want[name])
		}
	}
}

func FuzzAtomicPush(f *testing.F) {
	for _, body := range atomicSeeds() {
		f.Add([]byte(body))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		// A body read to its flush ignores what follows.
		if !smarthttp.AtomicPush(bytes.NewReader(body)) {
			if smarthttp.AtomicPush(io.MultiReader(bytes.NewReader(body), strings.NewReader(pkt("x\x00atomic")))) {
				t.Fatalf("bytes after the flush changed the result for %q", body)
			}
		}
	})
}

// A push authenticated with a real token stores the token's ID in the WAL
// entry and no part of the token, its MAC or the key (Spec 4 section 4.2).
func TestPushEntryHoldsNoCredential(t *testing.T) {
	secret := bytes.Repeat([]byte{0x5a}, 48)
	k, err := token.NewKey(secret)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	tok, id, err := token.Issue(k, token.Claims{Subject: "serviceaccount:ci", Scopes: []string{"acme/widgets:write"}}, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(tok, token.Prefix))
	if err != nil {
		t.Fatal(err)
	}
	var signed margitv1.SignedToken
	if err := proto.Unmarshal(raw, &signed); err != nil {
		t.Fatal(err)
	}

	s := fake.New(nil)
	if err := token.EnsureRevocations(t.Context(), s, now); err != nil {
		t.Fatal(err)
	}
	auth := &token.Authenticator{Keys: token.Keys{k.ID: k}, Revocations: token.NewRevocationCache(s, time.Now), Now: time.Now}
	e := newEnv(t, access{authn: auth, authz: allowAll, admit: policy.New(allowAll)})
	w := work(t, e.url+"/acme/widgets")
	git(t, w, "checkout", "-q", "-b", "main")
	commitFile(t, w, "a", []byte("a"))
	git(t, w, "-c", "http.extraHeader=Authorization: Bearer "+tok, "push", "-q", "origin", "main")

	var pushes int
	for o, err := range e.s.List(t.Context(), "repos/"+e.id+"/wal/", "") {
		if err != nil {
			t.Fatal(err)
		}
		obj, err := e.s.Get(t.Context(), o.Key, "")
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(obj.Body)
		_ = obj.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		_, entry, err := wal.Decode(b)
		if err != nil {
			t.Fatal(err)
		}
		if entry.GetPush() == nil {
			continue
		}
		pushes++
		if entry.GetActor() != "serviceaccount:ci" || entry.GetActorTokenId() != id {
			t.Errorf("actor %q with token %q, want serviceaccount:ci with %s", entry.GetActor(), entry.GetActorTokenId(), id)
		}
		for name, c := range map[string][]byte{
			"token": []byte(tok), "encoded token": []byte(strings.TrimPrefix(tok, token.Prefix)),
			"signed token": raw, "MAC": signed.GetMac().GetValue(), "key": secret,
		} {
			if bytes.Contains(b, c) {
				t.Errorf("entry %s holds the %s", o.Key, name)
			}
		}
	}
	if pushes != 1 {
		t.Errorf("%d push entries, want 1", pushes)
	}
}

// accountChecker accepts every human credential for the account it holds.
type accountChecker struct{ id atomic.Pointer[string] }

func (c *accountChecker) Accepts(context.Context, string, time.Time) (string, bool, error) {
	return *c.id.Load(), true, nil
}

// The entry signs the account that authenticated the push, also after a lost
// CAS, and admission never sees it.
func TestPushAccount(t *testing.T) {
	const account, later = "01JF000000000000000000000A", "01JF000000000000000000000B"
	alice := authn.HumanSubject("https://idp.example.com", "alice")
	for name, tc := range map[string]struct{ subject, checked, want string }{
		"bound human":     {alice, account, account},
		"unbound human":   {alice, "", ""},
		"service account": {"serviceaccount:ci", account, ""},
	} {
		t.Run(name, func(t *testing.T) {
			k, err := token.NewKey(bytes.Repeat([]byte{0x5a}, 48))
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			tok, _, err := token.Issue(k, token.Claims{Subject: tc.subject, Scopes: []string{"acme/widgets:write"}}, now, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			s := fake.New(nil)
			if err := token.EnsureRevocations(t.Context(), s, now); err != nil {
				t.Fatal(err)
			}
			checker := &accountChecker{}
			checker.id.Store(&tc.checked)

			// The armed push loses its CAS to a write that lands after it read the
			// manifest. The subject gets another account at the same time.
			var e *env
			var armed atomic.Bool
			a := allow
			a.authn = &token.Authenticator{Keys: token.Keys{k.ID: k}, Revocations: token.NewRevocationCache(s, time.Now), Accounts: checker, Now: time.Now}
			a.retries = metrics.NewRegistry().Counter("retries_total", "Retries.")
			a.admit = admitFunc(func(ctx context.Context, req *margitv1.AdmissionRequest) error {
				if strings.Contains(req.String(), account) {
					t.Errorf("admission request %v holds the account", req)
				}
				if !armed.Swap(false) {
					return nil
				}
				checker.id.Store(new(later))
				snap, err := manifest.Read(ctx, e.s, e.id)
				if err != nil {
					return err
				}
				_, err = e.w.SetDefaultBranch(ctx, wal.Actor{}, e.id, snap, []byte("refs/heads/other"))
				return err
			})
			e = newEnv(t, a)
			w := work(t, e.url+"/acme/widgets")
			git(t, w, "checkout", "-q", "-b", "main")
			git(t, w, "config", "http.extraHeader", "Authorization: Bearer "+tok)
			commitFile(t, w, "a", []byte("a"))
			git(t, w, "push", "-q", "origin", "main", "main:other")
			armed.Store(true)
			git(t, w, "push", "-q", "origin", "main:dev")
			if got := a.retries.Value(); got != 1 {
				t.Fatalf("retries = %v, want 1", got)
			}

			snap, err := manifest.Read(t.Context(), e.s, e.id)
			if err != nil {
				t.Fatal(err)
			}
			var pushes int
			for _, ref := range snap.Manifest.GetEntries() {
				_, entry, err := wal.Read(t.Context(), e.s, signingtest.Verifier(t, fake.New(time.Now)), e.id, ref)
				if err != nil {
					t.Fatal(err)
				}
				if entry.GetPush() == nil {
					continue
				}
				pushes++
				if entry.GetActor() != tc.subject || entry.GetActorAccountId() != tc.want {
					t.Errorf("entry %d by %q with account %q, want %q with %q", entry.GetSeq(), entry.GetActor(), entry.GetActorAccountId(), tc.subject, tc.want)
				}
			}
			if pushes != 2 {
				t.Errorf("%d push entries, want 2", pushes)
			}
		})
	}
}

// A pre-receive hook that git can't run, as one removed after startup, makes
// git accept the push without the hook. The client must not see it succeed, and
// the log names the repository.
func TestPushHookMissing(t *testing.T) {
	var log lockedBuffer
	a := allow
	a.log = slog.New(slog.NewTextHandler(&log, nil))
	e := newEnv(t, a)
	w := newWork(t, e.url+"/acme/widgets")
	commitFile(t, w, "a", []byte("a"))
	if err := os.Remove(filepath.Join(e.run, "hooks", "pre-receive")); err != nil {
		t.Fatal(err)
	}
	out, err := gitErr(t, w, "push", "origin", "main")
	if err == nil {
		t.Fatalf("push without the hook succeeded:\n%s", out)
	}
	if got := e.refs(); len(got) != 0 {
		t.Fatalf("refs = %v, want none", got)
	}
	want := `route="POST /{org}/{repo}/git-receive-pack" repo=` + e.id + ` error="receive-pack exited without calling the pre-receive hook"`
	if got := log.String(); !strings.Contains(got, want) {
		t.Errorf("log %q, want %q", got, want)
	}
}
