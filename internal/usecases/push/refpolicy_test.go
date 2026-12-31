package push_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signerkeys/signerkeystest"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/usecases/push"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// protect stores a policy under a fresh revision, with one rule per name in the
// order given, which must be sorted. It returns the snapshot with the policy.
func (e *env) protect(approvals uint64, names ...string) manifest.Snapshot {
	e.t.Helper()
	p := &margitv1.RefPolicy{Revision: ulid.New(time.Now())}
	for _, n := range names {
		p.Rules = append(p.Rules, &margitv1.RefPolicyRule{Ref: []byte(n), RequiredApprovals: approvals})
	}
	return waltest.SetRefPolicy(e.t, e.s, signingtest.Signer(), e.id, p)
}

// Each push row of the rules table in docs/adr/0093-ref-policy.md, with real
// commits in the quarantine and in the cache.
func TestRefPolicy(t *testing.T) {
	const main, dev, missing = "refs/heads/main", "refs/heads/dev", "refs/heads/new"
	e := newEnv(t)
	base := e.commit()
	tip := e.commit()
	e.mustPush(line(zero, tip, main)+line(zero, tip, dev), []string{tip})
	next := e.commit()
	git(t, e.src, "", "checkout", "-q", "--detach", base)
	diverged := e.commit()
	unrelated := e.chain("", 1700000000)[0]
	start := e.refs()

	for name, tc := range map[string]struct {
		lines string
		revs  []string
		// allowed is the most approvals a rule can require for the push to
		// commit, or -1.
		allowed int
	}{
		"fast-forward":                 {line(tip, next, main), []string{next, "^" + tip}, 0},
		"create":                       {line(zero, next, missing), []string{next, "^" + tip}, 0},
		"rewind":                       {line(tip, base, main), []string{}, -1},
		"diverged":                     {line(tip, diverged, main), []string{diverged, "^" + base}, -1},
		"unrelated":                    {line(tip, unrelated, main), []string{unrelated}, -1},
		"delete":                       {line(tip, zero, main), noQuarantine, -1},
		"delete of a missing branch":   {line(zero, zero, missing), noQuarantine, -1},
		"refused after no rule":        {line(tip, next, dev) + line(tip, base, main), []string{next, "^" + tip}, -1},
		"refused before no rule":       {line(tip, base, main) + line(tip, next, dev), []string{next, "^" + tip}, -1},
		"refused after a fast-forward": {line(tip, next, main) + line(zero, zero, missing), []string{next, "^" + tip}, -1},
		"force push without a rule":    {line(tip, base, dev) + line(zero, base, "refs/tags/v1"), []string{}, 1},
	} {
		for approvals := range 2 {
			t.Run(fmt.Sprintf("%s/%d approvals", name, approvals), func(t *testing.T) {
				before := e.protect(uint64(approvals), main, missing)
				err := e.push(tc.lines, tc.revs)
				if approvals > tc.allowed {
					if !errors.Is(err, admission.ErrDenied) {
						t.Errorf("Commit = %v, want ErrDenied", err)
					}
					if e.manifest().Version != before.Version {
						t.Errorf("the refused push left refs %v", e.refs())
					}
					return
				}
				after := e.manifest()
				if err != nil || after.Version == before.Version {
					t.Fatalf("Commit = %v with refs %v, want a commit", err, e.refs())
				}
				if !proto.Equal(after.Manifest.GetRefPolicy(), before.Manifest.GetRefPolicy()) {
					t.Errorf("the push left policy %v, want %v", after.Manifest.GetRefPolicy(), before.Manifest.GetRefPolicy())
				}
				e.reset(start)
			})
		}
	}
}

// reset lifts every rule and pushes the refs back to want.
func (e *env) reset(want map[string]string) {
	e.t.Helper()
	e.protect(0)
	var lines string
	got := e.refs()
	for ref, oid := range got {
		if to, ok := want[ref]; !ok {
			lines += line(oid, zero, ref)
		} else if to != oid {
			lines += line(oid, to, ref)
		}
	}
	e.mustPush(lines, []string{})
	if refs := e.refs(); !maps.Equal(refs, want) {
		e.t.Fatalf("refs %v after the reset, want %v", refs, want)
	}
}

// The policy is that of the manifest that the push replaces, and not a newer one.
// A snapshot with an invalid policy can't come from the store.
func TestRefPolicyOfSnapshot(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	c2 := e.commit()
	e.mustPush(line(zero, c1, "refs/heads/main"), []string{c1})
	strict := e.protect(1, "refs/heads/main")
	lines, revs := line(c1, c2, "refs/heads/main"), []string{c2, "^" + c1}
	invalid := strict
	invalid.Manifest = proto.CloneOf(strict.Manifest)
	invalid.Manifest.RefPolicy.Revision = ""
	open := e.protect(0, "refs/heads/main")

	if err := e.pushOn(strict, lines, revs); !errors.Is(err, admission.ErrDenied) {
		t.Errorf("older policy: Commit = %v, want ErrDenied", err)
	}
	if err := e.pushOn(invalid, lines, revs); !errors.Is(err, manifest.ErrRefPolicy) || errors.Is(err, admission.ErrDenied) {
		t.Errorf("invalid policy: Commit = %v, want ErrRefPolicy and no denial", err)
	}
	if e.manifest().Version != open.Version {
		t.Error("a refused push changed the manifest")
	}
	if err := e.pushOn(open, lines, revs); err != nil {
		t.Errorf("current policy: Commit = %v", err)
	}
}

// The check runs after Admit and git's object checks, so their refusals win.
func TestRefPolicyOrder(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	blob := git(t, e.src, "", "rev-parse", "HEAD:f1")
	e.protect(1, "refs/heads/main")

	if err := e.push(line(zero, blob, "refs/heads/main"), []string{c1}); !errors.Is(err, push.ErrRefused) {
		t.Errorf("a branch at a blob: Commit = %v, want ErrRefused", err)
	}
	child := e.commit()
	if err := e.push(line(zero, child, "refs/heads/main"), []string{child, "^" + c1}); !errors.Is(err, push.ErrRefused) || !strings.Contains(err.Error(), "incomplete") {
		t.Errorf("a missing parent: Commit = %v, want ErrRefused for incomplete history", err)
	}
	denied := errors.New("no decision")
	e.admit = func(context.Context, *margitv1.AdmissionRequest) error { return denied }
	if err := e.push(line(zero, c1, "refs/heads/main"), []string{c1}); !errors.Is(err, denied) {
		t.Errorf("not admitted: Commit = %v, want %v", err, denied)
	}
}

// A push without a checker is refused, also in a repository without a policy.
func TestNoRefChecker(t *testing.T) {
	e := newEnv(t)
	for _, lines := range []string{line(zero, e.commit(), "refs/heads/main"), line(zero, zero, "refs/heads/gone")} {
		e.inCache(func(gitDir string, snap manifest.Snapshot) {
			// The objects are in the working repository.
			err := push.Commit(t.Context(), push.Request{
				Git: gitexectest.PassThrough(t), WAL: e.w, Admit: e.admit, RepoID: e.id,
				Snapshot: snap, GitDir: gitDir, Quarantine: filepath.Join(e.src, ".git", "objects"), Lines: []byte(lines),
			})
			if err == nil || errors.Is(err, push.ErrRefused) || err.Error() != "push: no ref checker" {
				t.Errorf("Commit = %v, want a missing checker", err)
			}
		})
	}
	if got := e.refs(); len(got) != 0 {
		t.Errorf("refs = %v, want none", got)
	}
}

// Only status 0 of merge-base allows an update, and only status 1 is a denial.
func TestRefPolicyAncestryStatus(t *testing.T) {
	for script, tc := range map[string]struct{ allowed, denied bool }{
		"exit 0":        {allowed: true},
		"exit 1":        {denied: true},
		"exit 2":        {},
		"exit 128":      {},
		"kill -KILL $$": {},
	} {
		t.Run(script, func(t *testing.T) {
			e := newEnv(t)
			c1 := e.commit()
			c2 := e.commit()
			e.mustPush(line(zero, c1, "refs/heads/main"), []string{c1})
			e.protect(0, "refs/heads/main")
			realGit, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			fakeGit(t, fmt.Sprintf("for a; do if [ \"$a\" = merge-base ]; then %s; fi; done\nexec %s \"$@\"\n", script, gitexectest.ShellQuote(realGit)))
			e.git = gitexectest.PassThrough(t)

			err = e.push(line(c1, c2, "refs/heads/main"), []string{c2, "^" + c1})
			if (err == nil) != tc.allowed || errors.Is(err, admission.ErrDenied) != tc.denied {
				t.Errorf("Commit = %v, want allowed %t, denied %t", err, tc.allowed, tc.denied)
			}
			if moved := e.refs()["refs/heads/main"] == c2; moved != tc.allowed {
				t.Errorf("main moved: %t, want %t", moved, tc.allowed)
			}
		})
	}
}

// A sandbox that can't start git gives no answer, so the push fails without a
// denial.
func TestRefPolicySandboxFails(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	c2 := e.commit()
	e.mustPush(line(zero, c1, "refs/heads/main"), []string{c1})
	e.protect(0, "refs/heads/main")
	e.git = gitexectest.FailLaunch(t, "merge-base")

	err := e.push(line(c1, c2, "refs/heads/main"), []string{c2, "^" + c1})
	if err == nil || errors.Is(err, admission.ErrDenied) || errors.Is(err, push.ErrRefused) || !strings.Contains(err.Error(), "git-sandbox: ") {
		t.Errorf("Commit = %v, want the sandbox's error and no denial", err)
	}
	if got := e.refs()["refs/heads/main"]; got != c1 {
		t.Errorf("main = %s, want %s", got, c1)
	}
}

// countPuts counts the writer's uploads of WAL entries and manifests.
type countPuts struct {
	*fake.Store
	entries, manifests int
}

func (c *countPuts) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	switch {
	case strings.Contains(key, "/wal/"):
		c.entries++
	case strings.HasSuffix(key, "/manifest"):
		c.manifests++
	}
	return c.Store.Put(ctx, key, body, size, cond)
}

// A push that lost the CAS commits on the newer manifest only if that has the
// same policy revision. Otherwise it returns ErrConflict and sends no second
// entry or CAS. All manifests are stored and signed.
func TestRetryRefPolicy(t *testing.T) {
	const main, dev, topic = "refs/heads/main", "refs/heads/dev", "refs/heads/topic"
	first := func(e *env) { e.protect(0, main) }
	for name, tc := range map[string]struct {
		before func(e *env) // sets the policy that the push checks, if any
		rival  func(e *env, c string)
		want   bool
	}{
		"no policy":              {nil, func(e *env, c string) { e.mustPush(line(zero, c, dev), []string{}) }, true},
		"same revision":          {first, func(e *env, c string) { e.mustPush(line(zero, c, dev), []string{}) }, true},
		"same, no rules":         {func(e *env) { e.protect(0) }, func(e *env, c string) { e.mustPush(line(zero, c, dev), []string{}) }, true},
		"other rules":            {first, func(e *env, _ string) { e.protect(1, main, topic) }, false},
		"equal rules, set again": {first, func(e *env, _ string) { e.protect(0, main) }, false},
		"emptied":                {first, func(e *env, _ string) { e.protect(0) }, false},
		"first policy":           {nil, func(e *env, _ string) { e.protect(0, main) }, false},
		"first policy, no rules": {nil, func(e *env, _ string) { e.protect(0) }, false},
	} {
		for with, review := range map[string]bool{"without review": false, "with review": true} {
			t.Run(name+"/"+with, func(t *testing.T) {
				e := newEnv(t)
				c1 := e.commit()
				e.mustPush(line(zero, c1, main), []string{c1})
				if review {
					waltest.EnableReview(t, e.s, signingtest.Signer(), e.id, reviewMarker)
				}
				if tc.before != nil {
					tc.before(e)
				}
				snap := e.manifest()
				e.w = e.w.WithReviewMarkers(map[string]string{e.id: reviewMarker})
				tc.rival(e, c1)
				newer := e.manifest()

				puts := &countPuts{Store: e.s}
				e.w = wal.NewWriter(puts, wal.NewGuard(e.s, signingtest.Verifier(t, fake.New(time.Now))), signingtest.Signer(), time.Now)
				retried := 0
				e.retried = func() { retried++ }
				c2 := e.commit()
				err := e.pushOn(snap, line(zero, c2, topic), []string{c2, "^" + c1})
				if retried != 1 {
					t.Errorf("rechecked %d times, want 1", retried)
				}
				got, rerr := wal.NewGuard(e.s, signingtest.Verifier(t, fake.New(time.Now))).Read(t.Context(), e.id)
				if rerr != nil {
					t.Fatal(rerr)
				}
				if !tc.want {
					if !errors.Is(err, wal.ErrConflict) || !strings.Contains(err.Error(), "ref policy changed") {
						t.Errorf("Commit = %v, want ErrConflict for the policy", err)
					}
					if puts.entries != 1 || puts.manifests != 1 {
						t.Errorf("sent %d entries and %d CAS requests, want one of each", puts.entries, puts.manifests)
					}
					if got.Version != newer.Version {
						t.Errorf("manifest %v, want the rival's %v", got.Manifest, newer.Manifest)
					}
					return
				}
				if err != nil || puts.entries != 2 || puts.manifests != 2 {
					t.Errorf("Commit = %v after %d entries and %d CAS requests, want a commit after two of each", err, puts.entries, puts.manifests)
				}
				m := got.Manifest
				if e.refs()[topic] != c2 || m.GetSchemaVersion() != snap.Manifest.GetSchemaVersion() || !proto.Equal(m.GetRefPolicy(), snap.Manifest.GetRefPolicy()) {
					t.Errorf("manifest %v, want topic at %s with the version and policy of %v", m, c2, snap.Manifest)
				}
				if review && m.GetReview().GetThroughSeq() != m.GetSeq() {
					t.Errorf("the index ends at %d, want %d", m.GetReview().GetThroughSeq(), m.GetSeq())
				}
			})
		}
	}
}

// No commit removes a policy, and none stores one without a revision, but the
// recheck refuses both.
func TestRecheckRefPolicy(t *testing.T) {
	with := &margitv1.Manifest{RefPolicy: &margitv1.RefPolicy{Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV"}}
	without := &margitv1.Manifest{}
	updates := []*margitv1.RefUpdate{update("", strings.Repeat("1", 40), "refs/heads/topic")}
	for name, tc := range map[string]struct {
		older, newer *margitv1.Manifest
		want         string
	}{
		"same":        {with, with, ""},
		"gone":        {with, without, "ref policy changed"},
		"no revision": {without, &margitv1.Manifest{RefPolicy: &margitv1.RefPolicy{}}, "ref policy changed"},
	} {
		err := push.Recheck(push.Request{Snapshot: manifest.Snapshot{Manifest: tc.older}}, updates, nil)(t.Context(), tc.older, tc.newer)
		if got := fmt.Sprint(err); tc.want == "" && err != nil || tc.want != "" && got != tc.want {
			t.Errorf("%s: Recheck = %v, want %q", name, err, tc.want)
		}
	}
}

// The signed tip is only in quarantine. The first attempt passes admission
// and reaches the WAL, where pins are still refused. The same revision can
// retry while the signer is active, but not after suspension.
func TestRecheckSignatures(t *testing.T) {
	path, key := signerkeystest.GenerateKey(t)
	s := signerkeystest.Register(t, fake.New(nil), fake.New(nil), key)
	e := newEnv(t)
	const main = "refs/heads/main"
	base := e.commit()
	tip := git(t, e.src, "signed", "-c", "gpg.format=ssh", "-c", "user.signingkey="+path, "commit-tree", "-S", base+"^{tree}", "-p", base)
	e.mustPush(line(zero, base, main), []string{base})
	snap := e.protect(0, main)
	snap.Manifest = proto.CloneOf(snap.Manifest)
	snap.Manifest.RefPolicy.Rules[0].RequiredSshSigners = []*margitv1.RequiredSSHSigner{
		{AccountId: s.AccountID, Fingerprint: key.Fingerprint[:]},
	}
	e.inCache(func(dir string, _ manifest.Snapshot) {
		req := push.Request{
			Refs: policy.RefChecker{Signers: policy.NewSignerChecker(s.Reader, s.Directory, []string{"rsa-sha2-512"})},
			WAL:  e.w, Admit: e.admit, RepoID: e.id, Snapshot: snap, Git: e.runner(), GitDir: dir,
			Quarantine: e.quarantine(dir, []string{tip, "^" + base}), Lines: []byte(line(base, tip, main)),
		}
		if err := push.Commit(t.Context(), req); !errors.Is(err, manifest.ErrRefPolicy) {
			t.Fatalf("signed push: %v, want the storage refusal", err)
		}
		retry := push.Recheck(req, []*margitv1.RefUpdate{update(base, tip, main)}, nil)
		newer := proto.CloneOf(snap.Manifest)
		newer.Seq++
		if err := retry(t.Context(), snap.Manifest, newer); err != nil {
			t.Fatalf("active signer: %v", err)
		}
		s.Suspend(t)
		if err := retry(t.Context(), snap.Manifest, newer); !errors.Is(err, admission.ErrDenied) {
			t.Errorf("suspended signer: %v, want denial", err)
		}
	})
}
