package decide_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/usecases/push"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// pushLine pushes line, a ref update as git gives it to pre-receive, from d's pod.
// packs is a directory with the pack that git received, or an empty one. It may run
// outside the test's goroutine.
func pushLine(ctx context.Context, d decide.Decider, a wal.Actor, line, packs string) error {
	allow := authz.Func(func(context.Context, authn.Principal, authz.Action, authz.Resource) (bool, error) { return true, nil })
	return d.Cache.Write(ctx, repoID, func(gitDir string, snap manifest.Snapshot) error {
		quarantine := filepath.Join(gitDir, "objects", "tmp_objdir-incoming-test")
		defer func() { _ = os.RemoveAll(quarantine) }()
		if err := os.CopyFS(filepath.Join(quarantine, "pack"), os.DirFS(packs)); err != nil {
			return err
		}
		return push.Commit(ctx, push.Request{
			Git: d.Git, WAL: d.WAL, Admit: policy.New(allow), Refs: policy.RefChecker{},
			Principal: authn.Principal{Subject: a.Subject, TokenID: a.TokenID}, AccountID: a.AccountID,
			Org: "acme", Repo: "app", RepoID: repoID,
			Snapshot: snap, GitDir: gitDir, Quarantine: quarantine,
			Lines: []byte(line),
		})
	})
}

// Two people push one new commit to different branches from two pods, and both
// reach the CAS before either is sent. Only the winner introduced the commit. The
// loser's push goes through when it is sent again, and the loser may still approve
// the commit, even on the branch that they pushed.
func TestApproveAfterCompetingPushes(t *testing.T) {
	for name, tc := range map[string]struct{ winner, loser wal.Actor }{
		"bob wins":  {bob, dave},
		"dave wins": {dave, bob},
	} {
		t.Run(name, func(t *testing.T) {
			const winnerRef, loserRef = "refs/heads/winner", "refs/heads/loser"
			e := newEnv(t)
			commit := e.chain(e.base, 1)[0]
			line := func(ref string) string { return strings.Repeat("0", len(commit)) + " " + commit + " " + ref + "\n" }
			packs, noPacks := t.TempDir(), t.TempDir()
			git(t, e.src, commit+"\n^"+e.base+"\n", "pack-objects", "-q", "--revs", filepath.Join(packs, "pack"))

			// Each push also signals when it returns, so one that fails early can't block
			// the other.
			loserReady, winnerDone := make(chan struct{}), make(chan struct{})
			ready := sync.OnceFunc(func() { close(loserReady) })
			winnerPod := e.pod(func() { <-loserReady })
			loserPod := e.pod(func() { ready(); <-winnerDone })

			var won, lost error
			var wg sync.WaitGroup
			wg.Go(func() {
				defer close(winnerDone)
				won = pushLine(t.Context(), winnerPod, tc.winner, line(winnerRef), packs)
			})
			wg.Go(func() {
				defer ready()
				lost = pushLine(t.Context(), loserPod, tc.loser, line(loserRef), packs)
			})
			wg.Wait()

			// The loser's pod lacks the winner's pack, so it can't attribute a retry.
			if won != nil || !errors.Is(lost, wal.ErrConflict) {
				t.Fatalf("the pushes = %v and %v, want nil and ErrConflict", won, lost)
			}

			// The client now finds the commit on the winner's branch and sends no objects.
			if err := pushLine(t.Context(), loserPod, tc.loser, line(loserRef), noPacks); err != nil {
				t.Fatalf("the loser's push again: %v", err)
			}

			if _, err := e.w.RegisterPullRequest(t.Context(), alice, repoID, e.snapshot(), &margitv1.RegisterPullRequest{
				PullRequestId: pr2,
				PullRequest: &margitv1.ReviewPullRequest{
					OpenerAccountId: alice.AccountID, OpenerSubject: alice.Subject,
					SourceRef: []byte(loserRef), TargetRef: []byte(mainRef), FirstVersionId: v1,
				},
				FirstVersion: &margitv1.ReviewVersion{
					AuthorAccountId: alice.AccountID, AuthorSubject: alice.Subject,
					SourceOid: commit, TargetOid: e.target, MergeBase: e.base,
				},
			}, nil); err != nil {
				t.Fatal(err)
			}
			r := e.approval(op1, 0)
			r.PullRequestId, r.SourceRef, r.SourceOid = pr2, []byte(loserRef), commit
			d := e.pod(nil)
			if _, err := e.approve(d, tc.winner, r); !errors.Is(err, reviewindex.ErrApprovalRefused) || !strings.Contains(err.Error(), "introduced a proposed commit") {
				t.Errorf("the winner: Approve = %v, want a refusal for introducing the commit", err)
			}
			if _, err := e.approve(d, tc.loser, r); err != nil {
				t.Errorf("the loser: Approve = %v, want nil", err)
			}
		})
	}
}

// Carol introduced two commits and deletes the only branch that reaches them, and
// bob pushes them again to another branch. That makes bob an introducer too, also
// when the deletion wins the CAS and only bob's retry finds the branch gone.
func TestApproveAfterReintroduction(t *testing.T) {
	for name, tc := range map[string]struct {
		race     bool
		attempts int
	}{
		"deleted before the push": {race: false, attempts: 1},
		"deletion wins the CAS":   {race: true, attempts: 2},
	} {
		t.Run(name, func(t *testing.T) {
			const againRef = "refs/heads/again"
			e := newEnv(t)
			zero := strings.Repeat("0", len(e.source))
			packs, noPacks := t.TempDir(), t.TempDir()

			carolPod := e.pod(nil)
			var deleted error
			deleteDev := sync.OnceFunc(func() {
				deleted = pushLine(t.Context(), carolPod, carol, e.source+" "+zero+" "+devRef+"\n", noPacks)
			})
			attempts := 0
			bobPod := e.pod(func() { attempts++; deleteDev() })

			// While the branch exists, git finds the commits there and sends no objects.
			if !tc.race {
				deleteDev()
				git(t, e.src, e.source+"\n^"+e.base+"\n", "pack-objects", "-q", "--revs", filepath.Join(packs, "pack"))
			}
			err := pushLine(t.Context(), bobPod, bob, zero+" "+e.source+" "+againRef+"\n", packs)
			if deleted != nil || err != nil || attempts != tc.attempts {
				t.Fatalf("the deletion = %v, the push = %v after %d CASes, want nil, nil and %d", deleted, err, attempts, tc.attempts)
			}

			if _, err := e.w.RegisterPullRequest(t.Context(), alice, repoID, e.snapshot(), &margitv1.RegisterPullRequest{
				PullRequestId: pr2,
				PullRequest: &margitv1.ReviewPullRequest{
					OpenerAccountId: alice.AccountID, OpenerSubject: alice.Subject,
					SourceRef: []byte(againRef), TargetRef: []byte(mainRef), FirstVersionId: v1,
				},
				FirstVersion: &margitv1.ReviewVersion{
					AuthorAccountId: alice.AccountID, AuthorSubject: alice.Subject,
					SourceOid: e.source, TargetOid: e.target, MergeBase: e.base,
				},
			}, nil); err != nil {
				t.Fatal(err)
			}
			r := e.approval(op1, 0)
			r.PullRequestId, r.SourceRef = pr2, []byte(againRef)
			d := e.pod(nil)
			for who, a := range map[string]wal.Actor{"carol": carol, "bob": bob} {
				if _, err := e.approve(d, a, r); !errors.Is(err, reviewindex.ErrApprovalRefused) || !strings.Contains(err.Error(), "introduced a proposed commit") {
					t.Errorf("%s: Approve = %v, want a refusal for introducing the commits", who, err)
				}
			}
			if _, err := e.approve(d, dave, r); err != nil {
				t.Errorf("dave: Approve = %v, want nil", err)
			}
		})
	}
}
