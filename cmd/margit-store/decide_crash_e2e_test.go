//go:build e2e

package main

import (
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn/forgeclient"
	"github.com/KimNorgaard/margit/internal/faultproxy"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"google.golang.org/protobuf/proto"
)

// withVersion returns the seed, which has review state, with a pull request that
// alice pushed and registered, and bob, who may approve it.
func (s *crashSeed) withVersion(t *testing.T) (*crashSeed, registrant) {
	t.Helper()
	s, alice, bob := s.withAccounts(t)
	r := *s
	e := newCrashEnv(t, s, "")

	// Nobody can approve commits that a token without an account pushed.
	e.pushAs(alice, e.second, s.next, "dev")
	reg := alice.first(s)
	e.checkAnswer(e.reviewRequest(alice, e.second, reg.path, reg.body), reg.want)
	e.secondPod.kill(t)
	r.load(t, e.store)
	return &r, bob
}

// pushAs pushes commit to branch with a new access token of a person.
func (e *crashEnv) pushAs(by registrant, addr, commit, branch string) {
	e.Helper()
	tok, _ := accountToken(e.T, by.subject, time.Now(), "acme/widgets:write")
	mustGit(e.T, e.seed.work, "push", "-q", "http://person:"+tok+"@"+addr+"/acme/widgets.git", commit+":refs/heads/"+branch)
}

// verdict is a reviewer's request to approve the version or to withdraw their own
// approval, the receipt for it, and the entry without what storage adds.
type verdict struct {
	by    registrant
	path  string
	body  any
	want  storageapiv1.ReviewReceipt
	entry *margitv1.Entry
}

func (by registrant) receipt(s *crashSeed, op string, seq uint64) storageapiv1.ReviewReceipt {
	v := by.first(s).want
	return storageapiv1.ReviewReceipt{
		RepositoryId: s.repoID, Marker: crashMarker, OperationId: op,
		PullRequestId: v.PullRequestId, VersionId: v.VersionId, ReviewerAccountId: by.accountID, Seq: seq,
	}
}

// approve returns an approval that names the withdrawal at withdrawalSeq, or none if
// it is 0. It commits at seq.
func (by registrant) approve(s *crashSeed, op string, withdrawalSeq, seq uint64) verdict {
	v, want := by.first(s).want, by.receipt(s, op, seq)
	return verdict{
		by: by, path: "/" + v.PullRequestId + "/versions/" + v.VersionId + "/approvals", want: want,
		body: storageapiv1.ApproveRequest{
			RepositoryId: want.RepositoryId, Marker: want.Marker, OperationId: op,
			SourceRefRaw: v.SourceRefRaw, TargetRefRaw: v.TargetRefRaw,
			SourceOid: v.SourceOid, TargetOid: v.TargetOid, MergeBase: v.MergeBase, LatestWithdrawalSeq: &withdrawalSeq,
		},
		entry: &margitv1.Entry{Body: &margitv1.Entry_Approve{Approve: &margitv1.Approve{
			OperationId: op, PullRequestId: v.PullRequestId, VersionId: v.VersionId,
			SourceRef: v.SourceRefRaw, TargetRef: v.TargetRefRaw,
			SourceOid: v.SourceOid, TargetOid: v.TargetOid, MergeBase: v.MergeBase, LatestWithdrawalSeq: withdrawalSeq,
		}}},
	}
}

// withdraw returns the withdrawal that commits at seq.
func (by registrant) withdraw(s *crashSeed, op string, seq uint64) verdict {
	want := by.receipt(s, op, seq)
	return verdict{
		by: by, path: "/" + want.PullRequestId + "/versions/" + want.VersionId + "/withdrawals", want: want,
		body: storageapiv1.WithdrawRequest{
			RepositoryId: want.RepositoryId, Marker: want.Marker, OperationId: op, ReviewerAccountId: by.accountID,
		},
		entry: &margitv1.Entry{Body: &margitv1.Entry_Withdraw{Withdraw: &margitv1.Withdraw{
			OperationId: op, PullRequestId: want.PullRequestId, VersionId: want.VersionId, ReviewerAccountId: by.accountID,
		}}},
	}
}

// send returns the request to the pod at addr. It has no forge credential, which a
// reviewer doesn't need.
func (e *crashEnv) send(v verdict, addr string) *http.Request {
	e.Helper()
	req := e.reviewRequest(v.by, addr, v.path, v.body)
	req.Header.Del(forgeclient.Header)
	return req
}

// checkCommitted checks that the last entry is v at the seq of its receipt, and that
// it names the reviewer's account and login.
func (e *crashEnv) checkCommitted(v verdict) {
	e.Helper()
	refs := e.manifest().Manifest.GetEntries()
	_, got, err := wal.Read(e.Context(), e.store, signing.NewVerifier(e.store, trustedIDs(e.T), nil), e.seed.repoID, refs[len(refs)-1])
	if err != nil {
		e.Fatal(err)
	}
	if got.GetSeq() != v.want.Seq || got.GetActorAccountId() != v.by.accountID || got.GetActor() != v.by.subject {
		e.Fatalf("the last entry has seq %d by %s of account %s, want %d by %s of %s", got.GetSeq(), got.GetActor(), got.GetActorAccountId(), v.want.Seq, v.by.subject, v.by.accountID)
	}

	// verify compares what storage added with the records and the receipt.
	approve, withdraw := proto.CloneOf(got.GetApprove()), proto.CloneOf(got.GetWithdraw())
	if approve != nil {
		approve.RequestDigest, approve.Approval = nil, nil
	}
	if withdraw != nil {
		withdraw.RequestDigest, withdraw.Withdrawal = nil, nil
	}
	if !proto.Equal(approve, v.entry.GetApprove()) || !proto.Equal(withdraw, v.entry.GetWithdraw()) {
		e.Fatalf("the last entry has %v, want %v", got, v.entry)
	}
}

// crashDecide kills a pod before and after the store applied each write of an
// approval and of a withdrawal, or loses the store's reply to the CAS. The reviewer
// then sends the same request again, through the other pod if the first one is dead.
// It must have one receipt, and neither a replay nor a delayed approval may undo the
// withdrawal.
func crashDecide(t *testing.T, seed *crashSeed) {
	t.Helper()
	const (
		approveOp  = "01JF00000000000000000000A1"
		withdrawOp = "01JF00000000000000000000A2"
		delayedOp  = "01JF00000000000000000000A3"
		renewedOp  = "01JF00000000000000000000A4"
	)
	seed, bob := seed.withVersion(t)
	for _, name := range []string{"approve ", "withdraw "} {
		for _, p := range reviewCrashes() {
			// A lost reply to an upload is the same for a registration.
			if p.lost && !p.landed {
				continue
			}
			t.Run(seed.name(name+p.name), func(t *testing.T) {
				t.Parallel()
				e := newCrashEnv(t, seed, "")
				seq := e.manifest().Manifest.GetSeq()
				approval, withdrawal := bob.approve(seed, approveOp, 0, seq+1), bob.withdraw(seed, withdrawOp, seq+2)
				v := approval
				if name == "withdraw " {
					e.checkAnswer(e.send(approval, e.second), approval.want)
					v = withdrawal
				}
				e.startFilled()
				before := e.manifest().Manifest

				addr := e.crashReview(p, e.send(v, e.addr), v.want)
				if !p.landed {
					e.checkAnswer(e.send(v, addr), v.want)
					e.checkOneCommit(before)
				}
				e.checkCommitted(v)

				// The renewed approval below replaces the record of the first one.
				e.verify(seed.base)

				replay := time.Now()
				e.checkAnswer(e.send(v, addr), v.want)
				e.checkNoWrites(replay)

				if name == "approve " {
					e.checkAnswer(e.send(withdrawal, addr), withdrawal.want)
					e.checkCommitted(withdrawal)
				}
				replay = time.Now()
				e.checkAnswer(e.send(approval, addr), approval.want)
				e.checkRefused(e.send(bob.approve(seed, delayedOp, 0, 0), addr), http.StatusConflict, "decision_refused")
				e.checkNoWrites(replay)
				renewed := bob.approve(seed, renewedOp, withdrawal.want.Seq, seq+3)
				e.checkAnswer(e.send(renewed, addr), renewed.want)
				e.checkCommitted(renewed)

				if p.lost {
					e.verify(seed.base)
				} else {
					// It restarts the pod and moves main, which makes the version stale.
					e.recover(seed.base)
				}
				replay = time.Now()
				for _, pod := range []string{e.second, e.addr} {
					for _, v := range []verdict{approval, withdrawal, renewed} {
						e.checkAnswer(e.send(v, pod), v.want)
					}
				}
				e.checkNoWrites(replay)
			})
		}
	}
}

// checkUnavailable checks that the pod at addr takes no registration, approval or
// withdrawal, and neither reads a review node nor writes anything for one. The codes
// also cover other refusals, so it checks the message too.
func (e *crashEnv) checkUnavailable(step, addr string, reg registration, verdicts ...verdict) {
	e.Helper()
	start := time.Now()
	reqs := map[*http.Request]string{e.reviewRequest(registrant{reg.want.OpenerSubject, reg.want.OpenerAccountId}, addr, reg.path, reg.body): "registration_refused"}
	for _, v := range verdicts {
		reqs[e.send(v, addr)] = "decision_refused"
	}
	for req, code := range reqs {
		status, b, err := roundTrip(req)
		if err != nil {
			e.Fatalf("%s: %v", step, err)
		}
		var got storageapiv1.Error
		if err := json.Unmarshal(b, &got); err != nil || status != http.StatusConflict || got.Code == nil || *got.Code != code || !strings.Contains(string(b), "review is unavailable") {
			e.Fatalf("%s: %s: %d %s, %v, want 409 %s because review is unavailable", step, req.URL.Path, status, b, err, code)
		}
	}
	e.checkNoWrites(start)
	e.checkNoNodeReads(step, start)
}

// checkNoNodeReads checks that no pod has read a review node since start.
func (e *crashEnv) checkNoNodeReads(step string, start time.Time) {
	e.Helper()
	e.proxiesMu.Lock()
	defer e.proxiesMu.Unlock()
	for name, p := range e.proxies {
		for _, r := range p.Log() {
			if r.Start.After(start) && r.Op == faultproxy.OpGet && strings.HasPrefix(r.Key, "repos/"+e.seed.repoID+"/review/") {
				e.Fatalf("%s: %s read %s before the refusal", step, name, r.Key)
			}
		}
	}
}

// restoreDecide restores a manifest from before a withdrawal, a branch movement, and
// the push that introduced the proposed commit, as docs/adr/0087-review-storage.md
// describes it for the pods. In the last case bob pushes the same commit, which hides
// that alice introduced it. No pod may then take a decision, also after a restart or
// with the old marker. The test doesn't rehearse the provider's confirmation.
func restoreDecide(t *testing.T, seed *crashSeed) {
	t.Helper()
	const (
		approveOp  = "01JF00000000000000000000A1"
		withdrawOp = "01JF00000000000000000000A2"
		newOp      = "01JF00000000000000000000A3"
	)
	seed, alice, bob := seed.withAccounts(t)
	for name, tc := range map[string]struct {
		// lose makes the commit that the restore drops. Without it, the restore goes
		// back to before alice's push.
		lose func(e *crashEnv)

		// branch gets the proposed commit in the first push after the restore.
		branch string
	}{
		"withdrawal": {func(e *crashEnv) {
			v := bob.withdraw(e.seed, withdrawOp, e.manifest().Manifest.GetSeq()+1)
			e.checkAnswer(e.send(v, e.second), v.want)
		}, "again"},
		"branch movement": {func(e *crashEnv) { e.pushAs(alice, e.second, e.seed.last, "dev") }, "again"},
		"push":            {nil, "dev"},
	} {
		t.Run(seed.name("decide restore "+name), func(t *testing.T) {
			t.Parallel()

			// The pods of this test get a marker file of their own.
			s := *seed
			e := newCrashEnv(t, &s, "")
			e.startFilled()
			key := manifest.Key(s.repoID)
			backup := getObject(t, e.store, key)
			e.pushAs(alice, e.second, s.next, "dev")
			reg := alice.first(&s)
			e.checkAnswer(e.reviewRequest(alice, e.second, reg.path, reg.body), reg.want)
			approval := bob.approve(&s, approveOp, 0, e.manifest().Manifest.GetSeq()+1)
			e.checkAnswer(e.send(approval, e.second), approval.want)
			if tc.lose != nil {
				backup = getObject(t, e.store, key)
				tc.lose(e)
			}

			restart := func(markers string) {
				t.Helper()
				e.child.kill(t)
				e.secondPod.kill(t)
				s.markers = markers
				e.start()
				e.startSecond()
			}
			refuses := func(step string) {
				t.Helper()
				for _, addr := range []string{e.addr, e.second} {
					e.checkUnavailable(step, addr, bob.first(&s), approval, alice.approve(&s, newOp, 0, 0), bob.withdraw(&s, newOp, 0))
				}
			}
			e.child.kill(t)
			e.secondPod.kill(t)
			e.overwrite(key, backup)
			restored := writeFile(t, "restored.json", `{"`+s.repoID+`": "restored-01JF000000000000000000000N"}`)
			restart(restored)
			refuses("restored")

			before := e.manifest().Manifest
			e.pushAs(bob, e.addr, s.next, tc.branch)
			after := e.manifest().Manifest
			if e.ref(tc.branch) != s.next || after.GetSeq() != before.GetSeq()+1 || !proto.Equal(after.GetReview(), before.GetReview()) {
				t.Fatalf("the push left review state %v at seq %d, want %v at %d", after.GetReview(), after.GetSeq(), before.GetReview(), before.GetSeq()+1)
			}
			refuses("running pods")
			restart(restored)
			refuses("restarted pods")
			e.clone(e.addr, s.base)
			restart(seed.markers)
			refuses("restarted pods with the old marker")
			e.clone(e.addr, s.base)
		})
	}
}
