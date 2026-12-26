package push_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/usecases/push"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// refCheckFunc is a RefChecker.
type refCheckFunc func(context.Context, *margitv1.RefPolicy, []*margitv1.RefUpdate, admission.Ancestry) error

func (f refCheckFunc) CheckRefs(ctx context.Context, p *margitv1.RefPolicy, updates []*margitv1.RefUpdate, isAncestor admission.Ancestry) error {
	return f(ctx, p, updates, isAncestor)
}

// refChecker checks pushes against e.policy if it is set, and otherwise against
// the policy in the snapshot. Production code refuses every manifest with a
// policy, so only a fixture lets an allowed push commit.
func (e *env) refChecker() admission.RefChecker {
	return refCheckFunc(func(ctx context.Context, p *margitv1.RefPolicy, updates []*margitv1.RefUpdate, isAncestor admission.Ancestry) error {
		if e.policy != nil {
			p = e.policy
		}
		return policy.RefChecker{}.CheckRefs(ctx, p, updates, isAncestor)
	})
}

const (
	revisionA = "01ARYZ6S41TSV4RRFFQ69G5FAV"
	revisionB = "01ARYZ6S41TSV4RRFFQ69G5FAW"
)

// protect returns a policy with one rule per name, in the order given, which
// must be sorted.
func protect(revision string, approvals uint64, names ...string) *margitv1.RefPolicy {
	p := &margitv1.RefPolicy{Revision: revision}
	for _, n := range names {
		p.Rules = append(p.Rules, &margitv1.RefPolicyRule{Ref: []byte(n), RequiredApprovals: approvals})
	}
	return p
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
				e.policy = protect(revisionA, uint64(approvals), main, missing)
				before := e.manifest()
				err := e.push(tc.lines, tc.revs)
				e.policy = nil
				if approvals > tc.allowed {
					if !errors.Is(err, admission.ErrDenied) {
						t.Errorf("Commit = %v, want ErrDenied", err)
					}
					if e.manifest().Version != before.Version {
						t.Errorf("the refused push left refs %v", e.refs())
					}
					return
				}
				if err != nil || e.manifest().Version == before.Version {
					t.Fatalf("Commit = %v with refs %v, want a commit", err, e.refs())
				}
				e.reset(start)
			})
		}
	}
}

// reset pushes the refs back to want.
func (e *env) reset(want map[string]string) {
	e.t.Helper()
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

// protected returns the stored snapshot with p.
func (e *env) protected(p *margitv1.RefPolicy) manifest.Snapshot {
	e.t.Helper()
	snap := e.manifest()
	snap.Manifest = withPolicy(snap.Manifest, p)
	return snap
}

// withPolicy returns a copy of m with a copy of p, which can be invalid. The
// schema version is 4 with a policy and manifest.SchemaVersion without one.
func withPolicy(m *margitv1.Manifest, p *margitv1.RefPolicy) *margitv1.Manifest {
	m = proto.CloneOf(m)
	m.SchemaVersion, m.RefPolicy = manifest.SchemaVersion, proto.CloneOf(p)
	if p != nil {
		m.SchemaVersion = 4
	}
	return m
}

// The policy is the snapshot's. The WAL still refuses version 4, so a push that
// the policy allows ends there.
func TestRefPolicyOfSnapshot(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	c2 := e.commit()
	e.mustPush(line(zero, c1, "refs/heads/main"), []string{c1})
	before := e.manifest().Version
	for name, tc := range map[string]struct {
		policy *margitv1.RefPolicy
		lines  string
		want   error
	}{
		"allowed":        {protect(revisionA, 0, "refs/heads/main"), line(c1, c2, "refs/heads/main"), manifest.ErrSchemaVersion},
		"refused":        {protect(revisionA, 1, "refs/heads/main"), line(c1, c2, "refs/heads/main"), admission.ErrDenied},
		"invalid policy": {protect("", 0), line(c1, c2, "refs/heads/main"), manifest.ErrRefPolicy},
	} {
		if err := e.pushOn(e.protected(tc.policy), tc.lines, []string{c2, "^" + c1}); !errors.Is(err, tc.want) {
			t.Errorf("%s: Commit = %v, want %v", name, err, tc.want)
		}
	}
	if e.manifest().Version != before {
		t.Error("a push changed the manifest")
	}
}

// The check runs after Admit and git's object checks, so their refusals win.
func TestRefPolicyOrder(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	blob := git(t, e.src, "", "rev-parse", "HEAD:f1")
	e.policy = protect(revisionA, 1, "refs/heads/main")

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
			e.policy = protect(revisionA, 0, "refs/heads/main")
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
	e.policy = protect(revisionA, 0, "refs/heads/main")
	e.git = gitexectest.FailLaunch(t, "merge-base")

	err := e.push(line(c1, c2, "refs/heads/main"), []string{c2, "^" + c1})
	if err == nil || errors.Is(err, admission.ErrDenied) || errors.Is(err, push.ErrRefused) || !strings.Contains(err.Error(), "git-sandbox: ") {
		t.Errorf("Commit = %v, want the sandbox's error and no denial", err)
	}
	if got := e.refs()["refs/heads/main"]; got != c1 {
		t.Errorf("main = %s, want %s", got, c1)
	}
}

// A push that lost the CAS commits on the newer manifest only if that has the
// same policy revision. The stored manifests have no policy, because production
// code refuses one, so the test adds it to what the recheck compares.
func TestRetryRefPolicy(t *testing.T) {
	policyA := protect(revisionA, 0, "refs/heads/main")
	for name, tc := range map[string]struct {
		older, newer *margitv1.RefPolicy
		want         bool
	}{
		"no policy":                {nil, nil, true},
		"same revision":            {policyA, policyA, true},
		"other rules":              {policyA, protect(revisionB, 1, "refs/heads/main"), false},
		"equal rules, set again":   {policyA, protect(revisionB, 0, "refs/heads/main"), false},
		"first policy":             {nil, policyA, false},
		"first policy, no rules":   {nil, protect(revisionA, 0), false},
		"policy gone":              {policyA, nil, false},
		"invalid, without a value": {nil, &margitv1.RefPolicy{}, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			c1 := e.commit()
			e.mustPush(line(zero, c1, "refs/heads/main"), []string{c1})
			snap := e.manifest()
			e.mustPush(line(zero, c1, "refs/heads/dev"), []string{})

			rechecked := 0
			updates := []*margitv1.RefUpdate{update("", c1, "refs/heads/topic")}
			req := push.Request{Snapshot: snap}
			req.Snapshot.Manifest = withPolicy(snap.Manifest, tc.older)
			_, err := e.w.Push(t.Context(), wal.Actor{}, e.id, snap, updates, nil, func(older, newer *margitv1.Manifest) error {
				rechecked++
				return push.Recheck(req, updates, nil)(withPolicy(older, tc.older), withPolicy(newer, tc.newer))
			})
			if rechecked != 1 {
				t.Errorf("rechecked %d times, want 1", rechecked)
			}
			if tc.want && err != nil || !tc.want && !errors.Is(err, wal.ErrConflict) {
				t.Errorf("Push = %v, want a commit: %t, or else ErrConflict", err, tc.want)
			}
			if _, ok := e.refs()["refs/heads/topic"]; ok != tc.want {
				t.Errorf("the push landed: %t, want %t", ok, tc.want)
			}
		})
	}
}
