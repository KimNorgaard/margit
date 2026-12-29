//go:build e2e

package main

import (
	"bytes"
	"encoding/json/v2"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/faultproxy"
	"github.com/KimNorgaard/margit/internal/manifest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"google.golang.org/protobuf/proto"
)

// topicNeeds returns p with another number of approvals for a merge into topic.
func topicNeeds(p *margitv1.RefPolicy, approvals uint64) *margitv1.RefPolicy {
	p = proto.CloneOf(p)
	for _, r := range p.GetRules() {
		if string(r.GetRef()) == "refs/heads/topic" {
			r.RequiredApprovals = approvals
		}
	}
	return p
}

// apiPolicy returns p as the API shows it.
func apiPolicy(p *margitv1.RefPolicy) storageapiv1.RefPolicy {
	revision := p.GetRevision()
	out := storageapiv1.RefPolicy{Revision: &revision}
	for _, r := range p.GetRules() {
		ref, approvals := string(r.GetRef()), r.GetRequiredApprovals()
		rule := storageapiv1.RefPolicyRule{Ref: &ref, RefRaw: r.GetRef(), RequiredApprovals: &approvals}
		if len(r.GetRequiredChecks()) > 0 {
			checks := make([]storageapiv1.RequiredCheck, 0, len(r.GetRequiredChecks()))
			for _, c := range r.GetRequiredChecks() {
				checks = append(checks, storageapiv1.RequiredCheck{Context: c.GetContext(), Reporter: c.GetReporter()})
			}
			rule.RequiredChecks = &checks
		}
		out.Rules = append(out.Rules, rule)
	}
	return out
}

// putPolicy returns an admin's request to the pod at addr. It sends the rules of p and
// expects the revision of p.
func (e *crashEnv) putPolicy(tok, addr string, p *margitv1.RefPolicy) *http.Request {
	e.Helper()
	b, err := json.Marshal(apiPolicy(p))
	if err != nil {
		e.Fatal(err)
	}
	req, err := http.NewRequestWithContext(e.Context(), http.MethodPut, "http://"+addr+"/-/api/v1/repos/acme/widgets/ref-policy", bytes.NewReader(b))
	if err != nil {
		e.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	return req
}

// policySet returns the answer to a PUT of p that commits on before. It checks that the
// commit gave the policy a fresh revision and changed nothing else, and makes the policy
// that of the seed, which must be the test's own.
func (e *crashEnv) policySet(before *margitv1.Manifest, p *margitv1.RefPolicy) func() any {
	return func() any {
		e.Helper()
		got, want := e.manifest().Manifest, proto.CloneOf(before)
		n, revision := len(before.GetEntries()), got.GetRefPolicy().GetRevision()
		if len(got.GetEntries()) != n+1 || revision == before.GetRefPolicy().GetRevision() {
			e.Fatalf("the manifest has %d entries and policy revision %s, want %d and a fresh one", len(got.GetEntries()), revision, n+1)
		}
		want.RefPolicy = proto.CloneOf(p)
		want.RefPolicy.Revision = revision
		want.Seq++
		want.Review.ThroughSeq = want.GetSeq()
		want.Entries = append(want.Entries, got.GetEntries()[n])

		// Every write has its own token and checksum.
		want.WriterToken, want.Sha384 = got.GetWriterToken(), got.GetSha384()
		if !proto.Equal(got, want) {
			e.Fatalf("the PUT left policy %v at seq %d with review state %v, want only %v at %d with %v", got.GetRefPolicy(), got.GetSeq(), got.GetReview(), want.GetRefPolicy(), want.GetSeq(), want.GetReview())
		}
		e.seed.policy = want.GetRefPolicy()
		return apiPolicy(e.seed.policy)
	}
}

// checkConflict sends a PUT of a policy and checks that it is refused and writes nothing.
func (e *crashEnv) checkConflict(req *http.Request) {
	e.Helper()
	start := time.Now()
	status, b, err := roundTrip(req)
	checkPolicyConflict(e.T, policyReply{status, b, err})
	e.checkNoWrites(start)
}

func checkPolicyConflict(t *testing.T, r policyReply) {
	t.Helper()
	if r.err != nil || r.status != http.StatusConflict || !strings.Contains(string(r.body), "read the ref policy again") {
		t.Fatalf("PUT of the policy: %d %s, %v, want 409 that says to read it again", r.status, r.body, r.err)
	}
}

func checkMergeRefused(t *testing.T, r policyReply) {
	t.Helper()
	if r.err != nil || r.status != http.StatusConflict || !strings.Contains(string(r.body), `"merge_refused"`) || !strings.Contains(string(r.body), "requires 2 approvals, and 1 count") {
		t.Fatalf("merge: %d %s, %v, want 409 merge_refused for one approval of two", r.status, r.body, r.err)
	}
}

type policyReply struct {
	status int
	body   []byte
	err    error
}

// sendHeld sends req to the child and returns once the proxy holds its manifest CAS.
// finish lets the CAS go to the store and returns the answer to req.
func (e *crashEnv) sendHeld(req *http.Request) (finish func() policyReply) {
	e.Helper()
	release := make(chan struct{})
	free := sync.OnceFunc(func() { close(release) })

	// The proxy can't close while it holds the request.
	e.Cleanup(free)
	cas := manifestCAS
	cas.Times, cas.Fault = 1, faultproxy.Delay(0)
	cas.Held = func() { e.held <- struct{}{}; <-release }
	e.proxy.Add(cas)

	answer := make(chan policyReply, 1)
	go func() {
		status, b, err := roundTrip(req)
		answer <- policyReply{status, b, err}
	}()
	select {
	case <-e.held:
	case r := <-answer:
		e.Fatalf("%s: %d %s, %v before its CAS", req.URL.Path, r.status, r.body, r.err)
	case <-time.After(time.Minute):
		e.Fatalf("%s sent no CAS in a minute", req.URL.Path)
	}
	return func() policyReply { free(); return <-answer }
}

// checkCASes checks what the store answered to each manifest CAS of the child. After a
// refused one, the child must have read the manifest back before it answered, and it must
// have deleted nothing of the repository. Call it right after that answer. A merge reads
// the manifest again before a retry, so only a refused PUT proves the read-back itself.
func (e *crashEnv) checkCASes(want ...int) {
	e.Helper()
	key := manifest.Key(e.seed.repoID)
	log := e.proxy.Log()
	var got []int
	for _, r := range log {
		if r.Op == faultproxy.OpDelete && strings.HasPrefix(r.Key, "repos/"+e.seed.repoID+"/") {
			e.Fatalf("the child deleted %s", r.Key)
		}
		if r.Op != faultproxy.OpPut || r.Key != key || r.IfMatch == "" {
			continue
		}
		got = append(got, r.StoreStatus)

		// The log is in order of completion, so only the times show that a read
		// started after the refusal.
		if r.StoreStatus == http.StatusPreconditionFailed && !slices.ContainsFunc(log, func(back faultproxy.Request) bool {
			return back.Op == faultproxy.OpGet && back.Key == key && back.StoreStatus == http.StatusOK && !back.Start.Before(r.End)
		}) {
			e.Fatal("the child didn't read the manifest back after a refused CAS")
		}
	}
	if !slices.Equal(got, want) {
		e.Fatalf("the store answered %v to the CASes of the child, want %v", got, want)
	}
}

// racePolicy lets a PUT of a policy through one pod race a merge through the other, as
// docs/adr/0093-ref-policy.md requires. The CAS of one is held until the other has
// committed, so it is lost. A merge then follows the new policy, and a PUT is refused.
func racePolicy(t *testing.T, seed *crashSeed) {
	t.Helper()
	const (
		approveOp = "01JF00000000000000000000A1"
		mergeOp   = "01JF00000000000000000000A2"
	)
	target := *seed
	target.target = "refs/heads/topic"
	seed, bob := target.withVersion(t)
	merge, _ := bob.settlements(seed, mergeOp)

	// start returns the environment of a race, whose seed is its own, with one approval,
	// and the token of an admin.
	start := func(t *testing.T) (*crashEnv, string) {
		t.Helper()
		s := *seed
		e := newCrashEnv(t, &s, "")
		approval := bob.approve(&s, approveOp, 0, e.manifest().Manifest.GetSeq()+1)
		e.checkAnswer(e.send(approval, e.second), approval.want)
		e.startFilled()
		return e, storeToken(t, e.bucket, "admin", "acme/*:admin")
	}

	// settled checks that both pods answer the merge with the receipt of its entry at seq.
	settled := func(e *crashEnv, seq uint64, entryKey string) {
		e.Helper()
		start := time.Now()
		for _, addr := range []string{e.addr, e.second} {
			e.checkAnswer(e.settle(merge, addr), merge.receipt(seq, entryKey))
		}
		e.checkNoWrites(start)
	}

	for name, tc := range map[string]struct {
		approvals uint64
		refused   bool
	}{
		"needs more":  {approvals: 2, refused: true},
		"equal rules": {approvals: 1},
		"needs less":  {approvals: 0},
	} {
		t.Run(seed.name("put overtakes merge "+name), func(t *testing.T) {
			t.Parallel()
			e, admin := start(t)
			finish := e.sendHeld(e.settle(merge, e.addr))
			before, p := e.manifest().Manifest, topicNeeds(e.seed.policy, tc.approvals)
			e.checkAnswer(e.putPolicy(admin, e.second, p), e.policySet(before, p))
			set := e.manifest()

			got := finish()
			seq, entryKey := set.Manifest.GetSeq()+1, ""
			refused := func() {
				t.Helper()
				start := time.Now()
				for _, addr := range []string{e.addr, e.second} {
					status, b, err := roundTrip(e.settle(merge, addr))
					checkMergeRefused(t, policyReply{status, b, err})
				}
				e.checkNoWrites(start)
			}
			if tc.refused {
				checkMergeRefused(t, got)
				e.checkCASes(http.StatusPreconditionFailed)
				if e.manifest().Version != set.Version {
					t.Fatal("the refused merge changed the manifest")
				}
				refused()
			} else {
				if got.err != nil || got.status != http.StatusOK {
					t.Fatalf("merge: %d %s, %v, want 200", got.status, got.body, got.err)
				}
				e.checkCASes(http.StatusPreconditionFailed, http.StatusOK)
				e.checkOneCommit(set.Manifest, merge.moved...)
				e.checkSettled(merge, seq)
				entryKey = e.entryAt(seq).GetKey()
				var receipt storageapiv1.MergeReceipt
				if err := json.Unmarshal(got.body, &receipt); err != nil {
					t.Fatal(err)
				}
				if want := merge.receipt(seq, entryKey); !reflect.DeepEqual(receipt, want) {
					t.Fatalf("the retried merge answered %+v, want %+v", receipt, want)
				}
				settled(e, seq, entryKey)
			}
			e.child.kill(t)
			e.recover(seed.base)
			if tc.refused {
				refused()
			} else {
				settled(e, seq, entryKey)
			}
		})
	}

	t.Run(seed.name("merge overtakes put"), func(t *testing.T) {
		t.Parallel()
		e, admin := start(t)
		stricter := topicNeeds(e.seed.policy, 2)
		finish := e.sendHeld(e.putPolicy(admin, e.addr, stricter))
		before := e.manifest().Manifest
		seq := before.GetSeq() + 1
		e.checkAnswer(e.settle(merge, e.second), func() any { return merge.receipt(seq, e.entryAt(seq).GetKey()) })
		entryKey, merged := e.entryAt(seq).GetKey(), e.manifest()

		checkPolicyConflict(t, finish())
		e.checkCASes(http.StatusPreconditionFailed)
		if e.manifest().Version != merged.Version {
			t.Fatal("the refused PUT changed the manifest")
		}
		e.checkOneCommit(before, merge.moved...)
		e.checkSettled(merge, seq)
		e.verify(seed.base)

		// The merge kept the revision, so the same request commits now. The new rule
		// would refuse the merge, but doesn't undo it.
		e.checkAnswer(e.putPolicy(admin, e.addr, stricter), e.policySet(merged.Manifest, stricter))
		settled(e, seq, entryKey)
		e.child.kill(t)
		e.recover(seed.base)
		settled(e, seq, entryKey)
	})
}

// crashPolicy kills a pod before and after the store applied the entry and the manifest
// CAS of a PUT of a policy, or loses the store's reply to one. The admin then sends the
// same request again, through the other pod if the first one is dead. The rules must
// commit once, and after another change of the rules the same request must be refused.
func crashPolicy(t *testing.T, seed *crashSeed) {
	t.Helper()
	for _, p := range reviewCrashes() {
		// A policy change uploads no review node.
		if p.rule.Key == nodePut.Key {
			continue
		}
		t.Run(seed.name("put "+p.name), func(t *testing.T) {
			t.Parallel()
			s := *seed
			e := newCrashEnv(t, &s, "")
			e.startFilled()
			admin := storeToken(t, e.bucket, "admin", "acme/*:admin")
			before, first, second := e.manifest(), s.policy, topicNeeds(s.policy, 2)

			set := e.policySet(before.Manifest, second)
			addr := e.sendFault(p, e.putPolicy(admin, e.addr, second), set)
			if !p.landed {
				if e.manifest().Version != before.Version {
					t.Fatal("the manifest changed without a commit")
				}
				e.checkAnswer(e.putPolicy(admin, addr, second), set)
			}
			want := set()

			// The request now names an old revision, but its rules are the stored ones.
			replay := time.Now()
			e.checkAnswer(e.putPolicy(admin, addr, second), want)
			e.checkNoWrites(replay)
			e.verify(s.base)

			back := topicNeeds(s.policy, 1)
			e.checkAnswer(e.putPolicy(admin, addr, back), e.policySet(e.manifest().Manifest, back))
			if s.policy.GetRevision() == first.GetRevision() {
				t.Fatal("the first rules have their first revision again")
			}
			e.checkConflict(e.putPolicy(admin, addr, second))

			e.child.kill(t)
			e.recover(s.base)
			for _, pod := range []string{e.second, e.addr} {
				e.checkConflict(e.putPolicy(admin, pod, second))
			}
		})
	}
}
