package push_test

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/gitexec"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/usecases/push"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func update(old, next, ref string) *margitv1.RefUpdate {
	return &margitv1.RefUpdate{Ref: []byte(ref), OldOid: old, NewOid: next}
}

// oids returns the sorted object IDs of commits.
func oids(commits []push.IntroducedCommit, err error) ([]string, error) {
	ids := make([]string, 0, len(commits))
	for _, c := range commits {
		ids = append(ids, c.OID)
	}
	slices.Sort(ids)
	return ids, err
}

// introduced returns the object IDs that lookUp finds.
func (e *env) introduced(gitDir string, m *margitv1.Manifest, updates []*margitv1.RefUpdate, revs []string) ([]string, error) {
	e.t.Helper()
	return oids(e.lookUp(gitDir, m, updates, revs))
}

// lookUp asks what Commit passes to the WAL for the commits that updates
// introduce on m, with a pack of revs in quarantine.
func (e *env) lookUp(gitDir string, m *margitv1.Manifest, updates []*margitv1.RefUpdate, revs []string) ([]push.IntroducedCommit, error) {
	e.t.Helper()
	var q string
	if len(revs) > 0 {
		q = e.quarantine(gitDir, revs)
		defer func() { _ = os.RemoveAll(q) }()
	}
	return push.Review(push.Request{Git: e.runner(), GitDir: gitDir, Quarantine: q}).Introduced(e.ctx, m, updates)
}

// quarantine makes a quarantine in gitDir with a pack of revs, and returns its
// path.
func (e *env) quarantine(gitDir string, revs []string) string {
	e.t.Helper()
	q := filepath.Join(gitDir, "objects", "tmp_objdir-incoming-test")
	if err := os.MkdirAll(filepath.Join(q, "pack"), 0o700); err != nil {
		e.t.Fatal(err)
	}
	git(e.t, e.src, strings.Join(revs, "\n")+"\n", "pack-objects", "-q", "--revs", filepath.Join(q, "pack", "pack"))
	return q
}

// inCache runs fn on the cache repository and the manifest it holds.
func (e *env) inCache(fn func(gitDir string, snap manifest.Snapshot)) {
	e.t.Helper()
	if err := e.c.Write(e.t.Context(), e.id, func(gitDir string, snap manifest.Snapshot) error {
		fn(gitDir, snap)
		return nil
	}); err != nil {
		e.t.Fatal(err)
	}
}

// chain makes one commit per date in a row on parent, or without a parent if
// it is empty, and returns them, oldest first.
func (e *env) chain(parent string, dates ...int) []string {
	e.t.Helper()
	var in strings.Builder
	for i, date := range dates {
		fmt.Fprintf(&in, "commit refs/heads/chain\ncommitter t <t@example.com> %d +0000\ndata 0\n", date)
		if i == 0 && parent != "" {
			fmt.Fprintf(&in, "from %s\n", parent)
		}
	}
	git(e.t, e.src, in.String(), "fast-import", "--quiet", "--force")
	return strings.Fields(git(e.t, e.src, "", "rev-list", "--reverse", "--topo-order", fmt.Sprintf("--max-count=%d", len(dates)), "refs/heads/chain"))
}

// days returns n dates in a row, starting at first.
func days(first, n int) []int {
	dates := make([]int, n)
	for i := range dates {
		dates[i] = first + i
	}
	return dates
}

func TestIntroducedCommits(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	c2 := e.commit()
	blob := git(t, e.src, "", "rev-parse", "HEAD:f1")
	tree := git(t, e.src, "", "rev-parse", "HEAD^{tree}")
	git(t, e.src, "", "tag", "-a", "blob", "-m", "blob", blob)
	blobTag := git(t, e.src, "", "rev-parse", "blob")
	git(t, e.src, "", "tag", "-a", "v2", "-m", "v2", c2)
	oldTag := git(t, e.src, "", "rev-parse", "v2")

	// main is at c1, and only an annotated tag reaches c2.
	e.mustPush(line(zero, c1, "refs/heads/main")+line(zero, oldTag, "refs/tags/v2")+line(zero, blob, "refs/tags/blob"), []string{oldTag, c1, blob})

	// c3 and c4 are siblings on c2, and a tag of a tag names c4.
	c3 := e.commit()
	git(t, e.src, "", "checkout", "-q", "--detach", c2)
	c4 := e.commit()
	git(t, e.src, "", "tag", "-a", "v4", "-m", "v4", c4)
	git(t, e.src, "", "tag", "-a", "nested", "-m", "nested", "v4")
	nested := git(t, e.src, "", "rev-parse", "nested")

	for name, tc := range map[string]struct {
		updates []*margitv1.RefUpdate
		revs    []string
		want    []string
	}{
		"one branch":              {[]*margitv1.RefUpdate{update(c1, c3, "refs/heads/main")}, []string{c3}, []string{c3}},
		"reached by a tag":        {[]*margitv1.RefUpdate{update(c1, c2, "refs/heads/main")}, nil, nil},
		"rewind":                  {[]*margitv1.RefUpdate{update(oldTag, c1, "refs/tags/v2")}, nil, nil},
		"nested tag":              {[]*margitv1.RefUpdate{update("", nested, "refs/tags/nested")}, []string{nested}, []string{c4}},
		"blob, tree and blob tag": {[]*margitv1.RefUpdate{update("", blob, "refs/x/blob"), update("", tree, "refs/x/tree"), update("", blobTag, "refs/x/tag")}, []string{blobTag, tree}, nil},
		"delete":                  {[]*margitv1.RefUpdate{update(oldTag, "", "refs/tags/v2")}, nil, nil},

		// The manifest that the push replaces still has the tag.
		"rename": {[]*margitv1.RefUpdate{update(oldTag, "", "refs/tags/v2"), update("", c2, "refs/heads/two")}, nil, nil},
		"several refs": {
			[]*margitv1.RefUpdate{update(c1, c3, "refs/heads/main"), update("", c3, "refs/heads/same"), update("", c4, "refs/heads/four"), update("", nested, "refs/tags/nested"), update("", blob, "refs/x/blob")},
			[]string{c3, nested},
			[]string{c3, c4},
		},
	} {
		t.Run(name, func(t *testing.T) {
			slices.Sort(tc.want)
			e.inCache(func(gitDir string, snap manifest.Snapshot) {
				got, err := e.introduced(gitDir, snap.Manifest, tc.updates, tc.revs)
				if err != nil || !slices.Equal(got, tc.want) {
					t.Errorf("introduced %v, %v, want %v", got, err, tc.want)
				}
			})
		})
	}
}

// loseTo pushes updates on the cache's manifest after another writer deleted
// the branch other. It returns what the push introduces on its first attempt
// and on its retry, and the error of the push. The cache keeps the deleted
// branch throughout.
func (e *env) loseTo(other string, updates []*margitv1.RefUpdate) (first, retry []push.IntroducedCommit, err error) {
	e.t.Helper()
	e.inCache(func(gitDir string, snap manifest.Snapshot) {
		var ferr error
		if first, ferr = e.lookUp(gitDir, snap.Manifest, updates, nil); ferr != nil {
			e.t.Fatal(ferr)
		}
		del := []*margitv1.RefUpdate{update(other, "", "refs/heads/other")}
		if _, derr := e.w.Push(e.ctx, wal.Actor{}, e.id, snap, del, nil, nil); derr != nil {
			e.t.Fatal(derr)
		}
		_, err = e.w.Push(e.ctx, wal.Actor{}, e.id, snap, updates, nil, func(_ context.Context, _, newer *margitv1.Manifest) error {
			var rerr error
			retry, rerr = e.lookUp(gitDir, newer, updates, nil)
			return rerr
		})
		if got := git(e.t, "", "", "--git-dir="+gitDir, "rev-parse", "refs/heads/other"); got != other {
			e.t.Errorf("the cache has other at %s, want %s", got, other)
		}
	})
	return first, retry, err
}

// A commit that a deleted branch left behind stays apart from one that only the
// quarantine has, even if the push brings both.
func TestIntroducedHeld(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	e.mustPush(line(zero, c1, "refs/heads/main"), []string{c1})
	c2 := e.commit()
	c3 := e.commit()
	updates := []*margitv1.RefUpdate{update(c1, c3, "refs/heads/main")}
	both := []string{c3, "^" + c1}

	e.inCache(func(gitDir string, snap manifest.Snapshot) {
		want := []push.IntroducedCommit{{OID: c3}, {OID: c2}}
		if got, err := e.lookUp(gitDir, snap.Manifest, updates, both); err != nil || !slices.Equal(got, want) {
			t.Errorf("before: %v, %v, want %v", got, err, want)
		}

		// Another pod commits c2 and deletes its branch again. This cache
		// still lacks the pack, so it can't tell that the repository has c2.
		other := *e
		other.c = cache.New(t.TempDir(), e.s, wal.NewGuard(e.s, signingtest.Verifier(t, fake.New(time.Now))), cache.Options{})
		if err := other.push(line(zero, c2, "refs/heads/gone"), []string{c2, "^" + c1}); err != nil {
			t.Fatal(err)
		}
		if err := other.push(line(c2, zero, "refs/heads/gone"), noQuarantine); err != nil {
			t.Fatal(err)
		}
		if got, err := e.lookUp(gitDir, e.manifest().Manifest, updates, both); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("out of date cache: %v, %v, want ErrNotExist", got, err)
		}
	})

	e.inCache(func(gitDir string, snap manifest.Snapshot) {
		want := []push.IntroducedCommit{{OID: c3}, {OID: c2, Held: true}}
		for name, revs := range map[string][]string{"both in quarantine": both, "only c3 in quarantine": {c3, "^" + c2}} {
			calls := e.countGit()
			if got, err := e.lookUp(gitDir, snap.Manifest, updates, revs); err != nil || !slices.Equal(got, want) {
				t.Errorf("%s: %v, %v, want %v", name, got, err, want)
			}

			// The two walks and one cat-file.
			if n := calls(); n != 3 {
				t.Errorf("%s: git ran %d times, want 3", name, n)
			}
		}
	})
}

// A deletion that wins the CAS leaves the retry to introduce what the deleted
// branch reached.
func TestIntroducedAfterConcurrentDeletion(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	c2 := e.commit()
	e.mustPush(line(zero, c1, "refs/heads/main")+line(zero, c2, "refs/heads/other"), []string{c2})

	first, retry, err := e.loseTo(c2, []*margitv1.RefUpdate{update("", c2, "refs/heads/new")})
	if err != nil {
		t.Fatal(err)
	}
	if want := []push.IntroducedCommit{{OID: c2, Held: true}}; len(first) != 0 || !slices.Equal(retry, want) {
		t.Errorf("introduced %v, then %v, want none, then %v", first, retry, want)
	}
}

// A repository without review state costs no Git command beyond the checks of
// every push, even with a marker and on a retry.
func TestNoReviewNoGit(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	snap := e.manifest()
	e.mustPush(line(zero, c1, "refs/heads/dev"), []string{c1})
	retried := 0
	e.retried = func() { retried++ }

	calls := e.countGit()
	err := e.pushOn(snap, line(zero, c1, "refs/heads/main"), []string{c1})

	// checkTypes and checkConnected.
	if n := calls(); err != nil || retried != 1 || n != 2 {
		t.Errorf("Commit = %v after %d retries and %d git commands, want nil, 1 and 2", err, retried, n)
	}
}

// A push to a stored version 3 or 4 manifest records its account for the commits
// that Git finds, also when it lost the CAS to a push of another ref. A ref policy
// that protects the pushed branch stays as it was.
func TestReviewRecordsPush(t *testing.T) {
	for _, version := range []uint32{manifest.ReviewSchemaVersion, manifest.RefPolicySchemaVersion} {
		t.Run(fmt.Sprintf("version %d", version), func(t *testing.T) { checkPushAttributionForVersion(t, version) })
	}
}

func checkPushAttributionForVersion(t *testing.T, version uint32) {
	t.Helper()
	const account = "01ARYZ6S41TSV4RRFFQ69G5FA1"
	e := newEnv(t)
	c1 := e.commit()
	e.mustPush(line(zero, c1, "refs/heads/main"), []string{c1})
	snap := waltest.EnableReview(t, e.s, signingtest.Signer(), e.id, reviewMarker)
	if version == manifest.RefPolicySchemaVersion {
		snap = e.protect(0, "refs/heads/main")
	}
	c2 := e.commit()
	c3 := e.commit()

	// The first push has no account, so its commit is unattributed.
	if err := e.pushOn(snap, line(zero, c2, "refs/heads/other"), []string{c2, "^" + c1}); err != nil {
		t.Fatal(err)
	}
	e.account = account
	retried := 0
	e.retried = func() { retried++ }
	if err := e.pushOn(snap, line(c1, c3, "refs/heads/main"), []string{c3, "^" + c1}); err != nil || retried != 1 {
		t.Fatalf("Commit = %v after %d retries, want nil and 1", err, retried)
	}

	got, err := wal.NewGuard(e.s, signingtest.Verifier(t, fake.New(time.Now))).Read(t.Context(), e.id)
	if err != nil {
		t.Fatal(err)
	}
	m := got.Manifest
	r := m.GetReview()
	if m.GetSchemaVersion() != version || m.GetSeq() != snap.Manifest.GetSeq()+2 || r.GetThroughSeq() != m.GetSeq() {
		t.Fatalf("manifest %v, want version %d with a complete index two commits later", m, version)
	}
	if !proto.Equal(m.GetRefPolicy(), snap.Manifest.GetRefPolicy()) {
		t.Errorf("ref policy %v, want %v", m.GetRefPolicy(), snap.Manifest.GetRefPolicy())
	}
	e.checkIntroducers(m, []introducer{
		{c1, account, 0},
		{c1, reviewindex.Unattributed, 0},
		{c2, account, 0},
		{c2, reviewindex.Unattributed, m.GetSeq() - 1},
		{c3, account, m.GetSeq()},
		{c3, reviewindex.Unattributed, 0},
	})
}

// introducer is a record that the review index should have, or should lack if
// seq is 0.
type introducer struct {
	oid, account string
	seq          uint64
}

func (e *env) checkIntroducers(m *margitv1.Manifest, want []introducer) {
	e.t.Helper()
	tree := reviewindex.Tree{RepoID: e.id, ManifestVersion: m.GetSchemaVersion(), Review: m.GetReview()}
	for _, w := range want {
		key, err := reviewindex.IntroducerKey(w.oid, w.account)
		if err != nil {
			e.t.Fatal(err)
		}
		if rec, found, err := reviewindex.Lookup(e.t.Context(), e.s, tree, key); err != nil || found != (w.seq > 0) || rec.Seq != w.seq {
			e.t.Errorf("commit %.7s by %s: seq %d, %t, %v, want seq %d", w.oid, w.account, rec.Seq, found, err, w.seq)
		}
	}
}

// A commit that Alice introduced on a deleted branch counts toward the limit of
// Bob's push, and keeps Alice as an introducer when Bob pushes it again.
func TestReintroducedLimit(t *testing.T) {
	const (
		alice = "01ARYZ6S41TSV4RRFFQ69G5FA1"
		bob   = "01ARYZ6S41TSV4RRFFQ69G5FA2"
	)
	for _, version := range []uint32{manifest.ReviewSchemaVersion, manifest.RefPolicySchemaVersion} {
		t.Run(fmt.Sprintf("version %d", version), func(t *testing.T) {
			e := newEnv(t)
			base := e.commit()
			e.mustPush(line(zero, base, "refs/heads/main"), []string{base})
			snap := waltest.EnableReview(t, e.s, signingtest.Signer(), e.id, reviewMarker)
			if version == manifest.RefPolicySchemaVersion {
				snap = e.protect(1, "refs/heads/main")
			}
			shared := e.chain(base, 1700000000)[0]
			others := e.chain(shared, days(1700000001, 1000)...)

			e.account = alice
			if err := e.pushOn(snap, line(zero, shared, "refs/heads/alice"), []string{shared, "^" + base}); err != nil {
				t.Fatal(err)
			}
			if err := e.pushOn(e.manifest(), line(shared, zero, "refs/heads/alice"), noQuarantine); err != nil {
				t.Fatal(err)
			}

			// No ref shows Bob's client that the repository has the shared commit, so the
			// pack holds it again.
			e.account = bob
			pushBob := func(tip string) error {
				return e.pushOn(e.manifest(), line(zero, tip, "refs/heads/bob"), []string{tip, "^" + base})
			}
			before, objects := e.manifest(), e.keys()
			if err := pushBob(others[999]); !errors.Is(err, push.ErrRefused) || !strings.Contains(err.Error(), "more than 1000 commits") {
				t.Errorf("the shared commit and 1,000 others: %v, want a refusal", err)
			}
			if after := e.manifest(); after.Version != before.Version || !proto.Equal(after.Manifest, before.Manifest) {
				t.Errorf("manifest %v, want it unchanged at %v", after.Manifest, before.Manifest)
			}

			// A push uploads its entry before the CAS, so no new object means no CAS.
			if got := e.keys(); !slices.Equal(got, objects) {
				t.Errorf("%d objects after the refusal, want the same %d", len(got), len(objects))
			}

			if err := pushBob(others[998]); err != nil {
				t.Fatalf("the shared commit and 999 others: %v", err)
			}
			got, err := wal.NewGuard(e.s, signingtest.Verifier(t, fake.New(time.Now))).Read(t.Context(), e.id)
			if err != nil {
				t.Fatal(err)
			}
			m, seq := got.Manifest, snap.Manifest.GetSeq()
			if m.GetSchemaVersion() != version || m.GetSeq() != seq+3 || m.GetReview().GetThroughSeq() != seq+3 {
				t.Fatalf("manifest %v, want version %d with a complete index at seq %d", m, version, seq+3)
			}
			if !proto.Equal(m.GetRefPolicy(), snap.Manifest.GetRefPolicy()) {
				t.Errorf("ref policy %v, want %v", m.GetRefPolicy(), snap.Manifest.GetRefPolicy())
			}
			e.checkIntroducers(m, []introducer{{shared, alice, seq + 1}, {shared, bob, seq + 3}, {shared, reviewindex.Unattributed, 0}})
			for _, c := range others[:999] {
				e.checkIntroducers(m, []introducer{{c, bob, seq + 3}})
			}
		})
	}
}

// keys lists every key in the store.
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

// The limit is 1,000 commits, and a deletion can push a retry over it.
func TestIntroducedLimit(t *testing.T) {
	e := newEnv(t)
	commits := e.chain("", days(1700000000, 1001)...)
	base, tip := commits[0], commits[1000]
	updates := []*margitv1.RefUpdate{update("", tip, "refs/heads/new")}

	e.inCache(func(gitDir string, snap manifest.Snapshot) {
		if _, err := e.introduced(gitDir, snap.Manifest, updates, []string{tip}); !errors.Is(err, push.ErrRefused) || !strings.Contains(err.Error(), "more than 1000 commits") {
			t.Errorf("1,001 commits: %v, want a refusal", err)
		}
	})

	// The tag brings the objects, and its deletion keeps them in the pack.
	e.mustPush(line(zero, base, "refs/heads/other")+line(zero, tip, "refs/tags/tip"), []string{tip})
	e.mustPush(line(tip, zero, "refs/tags/tip"), noQuarantine)
	first, _, err := e.loseTo(base, updates)
	got, _ := oids(first, nil)
	if want := slices.Sorted(slices.Values(commits[1:])); !slices.Equal(got, want) {
		t.Errorf("introduced %d commits, want the 1,000 after the base", len(got))
	}
	if !errors.Is(err, wal.ErrConflict) || !strings.Contains(err.Error(), "more than 1000 commits") {
		t.Errorf("retry over the limit = %v, want ErrConflict", err)
	}
	if refs := e.refs(); len(refs) != 0 {
		t.Errorf("refs = %v, want none", refs)
	}
}

// countGit makes e run git through a script that counts its calls, until the
// returned function reports how many there were.
func (e *env) countGit() func() int {
	e.t.Helper()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		e.t.Fatal(err)
	}
	dir := e.t.TempDir()
	log := filepath.Join(dir, "log")
	script := fmt.Sprintf("#!/bin/sh\necho >>%s\nwhile [ \"$1\" != -- ]; do shift; done\nshift\nshift\nexec %s \"$@\"\n", gitexectest.ShellQuote(log), gitexectest.ShellQuote(gitPath))
	exe := filepath.Join(dir, "sandbox")
	if err := os.WriteFile(exe, []byte(script), 0o700); err != nil {
		e.t.Fatal(err)
	}
	saved := e.git
	e.git = &gitexec.Runner{Exe: exe, MaxCPU: time.Hour, MaxMemory: 4 << 30}
	return func() int {
		e.git = saved
		b, err := os.ReadFile(log)
		if err != nil {
			e.t.Fatal(err)
		}
		return len(b)
	}
}

// main reaches the shared commits only through commits with much older dates,
// where rev-list ends its walk before it gets to them.
func TestIntroducedBackdated(t *testing.T) {
	for name, shared := range map[string]int{
		"under the limit": 3,
		"over the limit":  1500,
		"many times over": 20020,
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			old := e.chain("", days(1700000000, shared)...)
			base := old[shared-1]
			main := e.chain(base, days(1000, 20)...)[19]
			e.mustPush(line(zero, main, "refs/heads/main"), []string{main})

			// Git lists late after every shared commit.
			early := e.chain(base, 1800000000)[0]
			late := e.chain(base, 1600000000)[0]
			updates := []*margitv1.RefUpdate{update("", early, "refs/heads/early"), update("", late, "refs/heads/late")}
			revs := []string{early, late, "^" + base}

			in := early + "\n" + late + "\n^" + main + "\n"
			if n := len(strings.Fields(git(t, e.src, in, "rev-list", "--stdin"))); n != shared+2 {
				t.Fatalf("rev-list lists %d commits, want the %d shared ones too", n, shared)
			}
			e.inCache(func(gitDir string, snap manifest.Snapshot) {
				want := []string{early, late}
				slices.Sort(want)
				calls := e.countGit()
				if got, err := e.introduced(gitDir, snap.Manifest, updates, revs); err != nil || !slices.Equal(got, want) {
					t.Errorf("introduced %d commits, %v, want only %v", len(got), err, want)
				}

				// Two rounds of at most two walks and a cat-file, however
				// many shared commits there are.
				if n := calls(); n == 0 || n > 6 {
					t.Errorf("git ran %d times, want 1 to 6", n)
				}
			})

			// 998 commits that a deleted tag left behind bring the push to the
			// limit, and one more brings it over.
			more := e.chain(base, days(1750000000, 999)...)
			e.mustPush(line(zero, more[998], "refs/tags/more"), []string{more[998], "^" + base})
			e.mustPush(line(more[998], zero, "refs/tags/more"), noQuarantine)
			e.inCache(func(gitDir string, snap manifest.Snapshot) {
				want := append([]string{early, late}, more[:998]...)
				slices.Sort(want)
				got, err := e.introduced(gitDir, snap.Manifest, append(updates, update("", more[997], "refs/heads/more")), revs)
				if err != nil || !slices.Equal(got, want) {
					t.Errorf("introduced %d commits, %v, want the 1,000 new ones", len(got), err)
				}
				_, err = e.introduced(gitDir, snap.Manifest, append(updates, update("", more[998], "refs/heads/more")), revs)
				if !errors.Is(err, push.ErrRefused) || !strings.Contains(err.Error(), "more than 1000 commits") {
					t.Errorf("1,001 commits: %v, want a refusal", err)
				}
			})
		})
	}
}

// Git skips a pack whose index it can't read and exits 0. A push that brings
// the shared commits again then makes them look new.
func TestIntroducedUnreadableIndex(t *testing.T) {
	e := newEnv(t)
	base := e.chain("", days(1700000000, 3)...)[2]
	e.mustPush(line(zero, base, "refs/heads/main"), []string{base})
	e.inCache(func(gitDir string, _ manifest.Snapshot) {
		files, err := filepath.Glob(filepath.Join(gitDir, "objects", "pack", "pack-*.idx"))
		if err != nil || len(files) != 1 {
			t.Fatalf("indexes %v, %v, want one", files, err)
		}

		// main moves on in a pack of its own, which stays readable.
		main := e.chain(base, days(1000, 20)...)[19]
		next := e.chain(base, 1800000000)[0]
		git(t, e.src, main+"\n^"+base+"\n", "pack-objects", "-q", "--revs", filepath.Join(gitDir, "objects", "pack", "pack"))
		m := &margitv1.Manifest{Refs: []*margitv1.Ref{{Name: []byte("refs/heads/main"), Oid: main}}}
		updates := []*margitv1.RefUpdate{update("", next, "refs/heads/next")}
		if got, err := e.introduced(gitDir, m, updates, []string{next}); err != nil || !slices.Equal(got, []string{next}) {
			t.Fatalf("introduced %v, %v, want %s", got, err, next)
		}

		b, err := os.ReadFile(files[0])
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(os.Remove(files[0]), os.WriteFile(files[0], make([]byte, len(b)), 0o600)); err != nil {
			t.Fatal(err)
		}
		if got, err := e.introduced(gitDir, m, updates, []string{next}); err == nil || errors.Is(err, push.ErrRefused) {
			t.Errorf("introduced %v, %v, want an error", got, err)
		}
	})
}

// Git says nothing about an index of the right size with wrong object IDs. A
// push that brings the shared commits again then makes them look new.
func TestIntroducedDamagedIndex(t *testing.T) {
	e := newEnv(t)
	base := e.chain("", days(1700000000, 3)...)[2]
	e.mustPush(line(zero, base, "refs/heads/shared"), []string{base})
	first := e.manifest().Manifest.GetPacks()[0].GetIndex().GetKey()
	main := e.chain(base, days(1000, 20)...)[19]
	e.mustPush(line(base, zero, "refs/heads/shared")+line(zero, main, "refs/heads/main"), []string{main, "^" + base})
	next := e.chain(base, 1800000000)[0]
	updates := []*margitv1.RefUpdate{update("", next, "refs/heads/next")}

	e.inCache(func(gitDir string, snap manifest.Snapshot) {
		if got, err := e.introduced(gitDir, snap.Manifest, updates, []string{next}); err != nil || !slices.Equal(got, []string{next}) {
			t.Fatalf("introduced %v, %v, want %s", got, err, next)
		}

		// A version 2 index has 8 bytes of header, 256 counts of 4 bytes and
		// then the sorted IDs. Changing their last bytes keeps the order.
		file := filepath.Join(gitDir, "objects", "pack", "pack-"+filepath.Base(first))
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		const ids = 8 + 256*4
		for i := range int(binary.BigEndian.Uint32(b[ids-4:])) {
			b[ids+20*i+19] ^= 1
		}
		if err := os.WriteFile(file, b, 0o600); err != nil {
			t.Fatal(err)
		}

		// Without its packs, the manifest gives nothing to check, and git's
		// answer is wrong without an error.
		unchecked := &margitv1.Manifest{Refs: snap.Manifest.GetRefs()}
		if got, err := e.introduced(gitDir, unchecked, updates, []string{next}); err != nil || len(got) != 4 {
			t.Fatalf("unchecked: introduced %v, %v, want the 3 shared commits too", got, err)
		}
		if got, err := e.introduced(gitDir, snap.Manifest, updates, []string{next}); err == nil || errors.Is(err, push.ErrRefused) || !strings.Contains(err.Error(), "SHA-384") {
			t.Errorf("introduced %v, %v, want the index refused", got, err)
		}

		// The hash ends with the context, before it finds the damage.
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if got, err := push.IntroducedCommits(ctx, push.Request{Git: e.runner(), GitDir: gitDir}, snap.Manifest, updates); !errors.Is(err, context.Canceled) {
			t.Errorf("canceled: introduced %v, %v, want context.Canceled", got, err)
		}
	})
}

func TestIntroducedMissingObjects(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	e.mustPush(line(zero, c1, "refs/heads/main"), []string{c1})
	c2 := e.commit()
	c3 := e.commit()
	create := []*margitv1.RefUpdate{update("", c3, "refs/heads/new")}

	e.inCache(func(gitDir string, snap manifest.Snapshot) {
		if got, err := e.introduced(gitDir, snap.Manifest, create, nil); err == nil {
			t.Errorf("missing target: introduced %v, want an error", got)
		}
		if got, err := e.introduced(gitDir, snap.Manifest, create, []string{c3, "^" + c2}); err == nil {
			t.Errorf("missing parent of the target: introduced %v, want an error", got)
		}
		m := proto.CloneOf(snap.Manifest)
		m.Refs[0].Oid = c2
		if got, err := e.introduced(gitDir, m, []*margitv1.RefUpdate{update("", c1, "refs/heads/new")}, nil); err == nil {
			t.Errorf("missing target of an old ref: introduced %v, want an error", got)
		}
	})

	// Another writer pushes c2 and then side, a child of c2. This push has
	// side in its own pack, so only c2, between side and c1, is missing.
	git(t, e.src, "", "checkout", "-q", "--detach", c2)
	side := e.commit()
	e.inCache(func(gitDir string, _ manifest.Snapshot) {
		other := *e
		other.c = cache.New(t.TempDir(), e.s, wal.NewGuard(e.s, signingtest.Verifier(t, fake.New(time.Now))), cache.Options{})
		for _, p := range []struct {
			lines string
			revs  []string
		}{
			{line(zero, c2, "refs/heads/side"), []string{c2, "^" + c1}},
			{line(c1, zero, "refs/heads/main") + line(c2, side, "refs/heads/side"), []string{side, "^" + c2}},
		} {
			if err := other.push(p.lines, p.revs); err != nil {
				t.Fatal(err)
			}
		}
		back := []*margitv1.RefUpdate{update("", c1, "refs/heads/back")}
		if got, err := e.introduced(gitDir, e.manifest().Manifest, back, []string{side, "^" + c2}); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("missing pack: introduced %v, %v, want ErrNotExist", got, err)
		}
	})

	// With the packs, side reaches c1.
	e.inCache(func(gitDir string, snap manifest.Snapshot) {
		if got, err := e.introduced(gitDir, snap.Manifest, []*margitv1.RefUpdate{update("", c1, "refs/heads/back")}, nil); err != nil || len(got) != 0 {
			t.Errorf("introduced %v, %v, want none", got, err)
		}
	})
}

// Only a compromised git answers with anything but object IDs.
func TestIntroducedAnswer(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	for name, answer := range map[string]string{
		"not an object ID": "x\n",
		"no newline":       c1,
		"past the cap":     strings.Repeat(c1+"\n", 1002),
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "answer")
			if err := os.WriteFile(file, []byte(answer), 0o600); err != nil {
				t.Fatal(err)
			}
			fakeGit(t, fmt.Sprintf("cat >/dev/null\ncat %s\n", gitexectest.ShellQuote(file)))
			got, err := push.IntroducedCommits(t.Context(), push.Request{Git: gitexectest.PassThrough(t), GitDir: t.TempDir()}, &margitv1.Manifest{}, []*margitv1.RefUpdate{update("", c1, "refs/heads/main")})
			if err == nil || errors.Is(err, push.ErrRefused) {
				t.Errorf("introduced %d commits, %v, want the answer refused", len(got), err)
			}
		})
	}
}

// fakeGit puts a git first in PATH that runs script.
func fakeGit(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// The walk from the old refs, the only one without an exclusion, refuses a
// wrong answer too and ends with the context.
func TestIntroducedOldWalk(t *testing.T) {
	c1, c2 := strings.Repeat("1", 40), strings.Repeat("2", 40)
	m := &margitv1.Manifest{Refs: []*margitv1.Ref{{Name: []byte("refs/heads/main"), Oid: c2}}}
	run := func(ctx context.Context, t *testing.T, walk string) ([]string, error) {
		t.Helper()
		fakeGit(t, fmt.Sprintf(`in=$(cat)
case "$*" in *cat-file*) echo "%[1]s commit"; exit ;; esac
case "$in" in *^*) echo %[1]s; exit ;; esac
%[2]s
`, c1, walk))
		return oids(push.IntroducedCommits(ctx, push.Request{Git: gitexectest.PassThrough(t), GitDir: t.TempDir()}, m, []*margitv1.RefUpdate{update("", c1, "refs/heads/new")}))
	}

	for name, tc := range map[string]struct {
		walk string
		want []string
		ok   bool
	}{
		"reached":          {"echo " + c2 + "; echo " + c1, nil, true},
		"not reached":      {"echo " + c2, []string{c1}, true},
		"not an object ID": {"echo " + strings.Repeat("x", 40), nil, false},
		"no newline":       {"printf " + c2, nil, false},
		"failure":          {"echo " + c2 + "; exit 1", nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := run(t.Context(), t, tc.walk)
			if !slices.Equal(got, tc.want) || (err == nil) != tc.ok || errors.Is(err, push.ErrRefused) {
				t.Errorf("introduced %v, %v, want %v", got, err, tc.want)
			}
		})
	}

	// Git exits 0 in each case, so only stderr shows the failure.
	for name, match := range map[string]string{"list": "*--max-count*", "local lookup": "*cat-file*", "old walk": "*--stdin"} {
		t.Run("stderr of "+name, func(t *testing.T) {
			fakeGit(t, fmt.Sprintf(`in=$(cat)
case "$*" in %[2]s) echo "error: index unavailable" >&2 ;; esac
case "$*" in *cat-file*) echo "%[1]s commit" ;; *) echo %[1]s ;; esac
`, c1, match))
			got, err := push.IntroducedCommits(t.Context(), push.Request{Git: gitexectest.PassThrough(t), GitDir: t.TempDir()}, m, []*margitv1.RefUpdate{update("", c1, "refs/heads/new")})
			if err == nil || !strings.Contains(err.Error(), "index unavailable") {
				t.Errorf("introduced %v, %v, want git's message", got, err)
			}
		})
	}

	// A git that ignores the exclusions must not keep the push going. The pause
	// makes git write to a closed pipe, which must not hide the reason.
	t.Run("no progress", func(t *testing.T) {
		page := filepath.Join(t.TempDir(), "page")
		if err := os.WriteFile(page, []byte(strings.Repeat(c1+"\n", 1001)), 0o600); err != nil {
			t.Fatal(err)
		}
		fakeGit(t, fmt.Sprintf(`case "$*" in *cat-file*) exec sed 's/$/ commit/' ;; esac
cat >/dev/null
case "$*" in *--max-count*) head -n 1 %[2]s; sleep 0.1; exec tail -n +2 %[2]s ;; *) echo %[1]s ;; esac
`, c1, gitexectest.ShellQuote(page)))
		got, err := push.IntroducedCommits(t.Context(), push.Request{Git: gitexectest.PassThrough(t), GitDir: t.TempDir()}, m, []*margitv1.RefUpdate{update("", c1, "refs/heads/new")})
		if err == nil || !strings.Contains(err.Error(), "listed the excluded commit") {
			t.Errorf("introduced %v, %v, want an error", got, err)
		}
	})

	t.Run("canceled", func(t *testing.T) {
		started := filepath.Join(t.TempDir(), "started")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			for ctx.Err() == nil {
				if _, err := os.Stat(started); err == nil {
					cancel()
				}
				time.Sleep(time.Millisecond)
			}
		}()
		if got, err := run(ctx, t, fmt.Sprintf("touch %s; exec sleep 60", gitexectest.ShellQuote(started))); err == nil || ctx.Err() == nil {
			t.Errorf("introduced %v, %v, want the walk canceled", got, err)
		}
	})
}

// Only a compromised git answers a lookup with anything but one line per commit.
func TestIntroducedLookUpAnswer(t *testing.T) {
	c1, c2 := strings.Repeat("1", 40), strings.Repeat("2", 40)
	for name, tc := range map[string]struct {
		answer string
		want   []push.IntroducedCommit
	}{
		"mixed":             {c1 + " commit\n" + c2 + " missing\n", []push.IntroducedCommit{{OID: c1, Held: true}, {OID: c2}}},
		"none held":         {c1 + " missing\n" + c2 + " missing\n", []push.IntroducedCommit{{OID: c1}, {OID: c2}}},
		"empty":             {"", nil},
		"line left out":     {c1 + " commit\n", nil},
		"wrong order":       {c2 + " missing\n" + c1 + " commit\n", nil},
		"same commit":       {c1 + " commit\n" + c1 + " commit\n", nil},
		"another type":      {c1 + " commit\n" + c2 + " tree\n", nil},
		"no state":          {c1 + " commit\n" + c2 + "\n", nil},
		"no newline":        {c1 + " commit\n" + c2 + " missing", nil},
		"line too many":     {c1 + " commit\n" + c2 + " commit\n\n", nil},
		"longer than asked": {strings.Repeat(c1+" commit\n", 3), nil},
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "answer")
			if err := os.WriteFile(file, []byte(tc.answer), 0o600); err != nil {
				t.Fatal(err)
			}

			// The manifest has no refs, so the old walk lists nothing.
			fakeGit(t, fmt.Sprintf(`cat >/dev/null
case "$*" in *cat-file*) cat %s ;; *--max-count*) echo %s; echo %s ;; esac
`, gitexectest.ShellQuote(file), c1, c2))
			got, err := push.IntroducedCommits(t.Context(), push.Request{Git: gitexectest.PassThrough(t), GitDir: t.TempDir()}, &margitv1.Manifest{}, []*margitv1.RefUpdate{update("", c1, "refs/heads/new")})
			if !slices.Equal(got, tc.want) || (err == nil) != (tc.want != nil) || errors.Is(err, push.ErrRefused) {
				t.Errorf("introduced %v, %v, want %v", got, err, tc.want)
			}
		})
	}
}

// A pack file that isn't the one in the manifest can lack commits that an old
// ref reaches.
func TestIntroducedDamagedPack(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	e.mustPush(line(zero, c1, "refs/heads/main"), []string{c1})
	c2 := e.commit()
	updates := []*margitv1.RefUpdate{update(c1, c2, "refs/heads/main")}

	for _, ext := range []string{".pack", ".idx"} {
		for name, replace := range map[string]func(file, saved string) error{
			"truncated": func(file, saved string) error {
				b, err := os.ReadFile(saved)
				if err != nil {
					return err
				}
				return os.WriteFile(file, b[:len(b)-1], 0o600)
			},
			"directory": func(file, _ string) error { return os.Mkdir(file, 0o700) },
			"symlink":   func(file, saved string) error { return os.Symlink(saved, file) },
		} {
			t.Run(name+ext, func(t *testing.T) {
				e.inCache(func(gitDir string, snap manifest.Snapshot) {
					files, err := filepath.Glob(filepath.Join(gitDir, "objects", "pack", "pack-*"+ext))
					if err != nil || len(files) != 1 {
						t.Fatalf("pack files %v, %v, want one", files, err)
					}
					saved := filepath.Join(gitDir, "saved")
					if err := os.Rename(files[0], saved); err != nil {
						t.Fatal(err)
					}
					if err := replace(files[0], saved); err != nil {
						t.Fatal(err)
					}
					m := proto.CloneOf(snap.Manifest)
					if name == "directory" {
						// Only its type gives this one away.
						fi, err := os.Lstat(files[0])
						if err != nil {
							t.Fatal(err)
						}
						ref := m.GetPacks()[0].GetData()
						if ext == ".idx" {
							ref = m.GetPacks()[0].GetIndex()
						}
						ref.Size = uint64(fi.Size())
					}
					if got, err := e.introduced(gitDir, m, updates, []string{c2}); err == nil || !strings.Contains(err.Error(), "isn't a regular file of") {
						t.Errorf("introduced %v, %v, want the pack refused", got, err)
					}
					if _, err := e.introduced(gitDir, m, []*margitv1.RefUpdate{update(c1, "", "refs/heads/main")}, nil); err == nil {
						t.Error("a deletion passed, want the pack refused")
					}
					if err := errors.Join(os.Remove(files[0]), os.Rename(saved, files[0])); err != nil {
						t.Fatal(err)
					}
				})
			})
		}
	}
}
