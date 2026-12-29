//go:build e2e

package main

import (
	"context"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/faultproxy"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"github.com/KimNorgaard/margit/pkg/api/reviewdigest"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"google.golang.org/protobuf/proto"
)

// settlement is a merge of the registered version or its cancellation, which share one
// binding and operation ID, and the entry it commits without what storage adds.
type settlement struct {
	by      registrant
	route   string
	binding storageapiv1.MergeBinding
	outcome storageapiv1.MergeReceiptOutcome

	// actor and accountID are those of the entry, and moved the ref update in it.
	actor, accountID string
	moved            []*margitv1.RefUpdate
	entry            *margitv1.Entry
}

// settlements returns the merge by a person under the operation ID op, and its
// cancellation.
func (by registrant) settlements(s *crashSeed, op string) (merge, cancellation settlement) {
	v := by.first(s).want
	b := &margitv1.MergeBinding{
		OperationId: op, Marker: v.Marker, ForgeClientId: "forge", RepoId: v.RepositoryId, PullRequestId: v.PullRequestId, VersionId: v.VersionId,
		SourceRef: v.SourceRefRaw, TargetRef: v.TargetRefRaw, SourceOid: v.SourceOid, TargetOid: v.TargetOid, MergeBase: v.MergeBase,
		ActorAccountId: by.accountID, ActorSubject: by.subject,
	}
	b.RequestDigest = reviewdigest.Merge(b)
	body := storageapiv1.MergeBinding{
		OperationId: op, RequestDigest: hex.EncodeToString(b.GetRequestDigest()), Marker: v.Marker, ForgeClientId: b.GetForgeClientId(),
		RepositoryId: v.RepositoryId, PullRequestId: v.PullRequestId, VersionId: v.VersionId,
		SourceRefRaw: v.SourceRefRaw, TargetRefRaw: v.TargetRefRaw, SourceOid: v.SourceOid, TargetOid: v.TargetOid, MergeBase: v.MergeBase,
		ActorAccountId: by.accountID, ActorSubject: by.subject,
	}
	moved := []*margitv1.RefUpdate{{Ref: v.TargetRefRaw, OldOid: v.TargetOid, NewOid: v.SourceOid}}
	merge = settlement{
		by: by, route: "merges", binding: body, outcome: storageapiv1.Committed,
		actor: by.subject, accountID: by.accountID, moved: moved,
		entry: &margitv1.Entry{Body: &margitv1.Entry_Push{Push: &margitv1.Push{Updates: moved, Merge: b}}},
	}
	cancellation = settlement{
		by: by, route: "merge-cancellations", binding: body, outcome: storageapiv1.Cancelled, //nolint:misspell,nolintlint // The API's spelling.
		actor: "forge:" + b.GetForgeClientId(),
		entry: &margitv1.Entry{Body: &margitv1.Entry_CancelMerge{CancelMerge: &margitv1.CancelMerge{Merge: b}}},
	}
	return merge, cancellation
}

// settle returns the request to the pod at addr. A cancellation has only the forge
// credential.
func (e *crashEnv) settle(s settlement, addr string) *http.Request {
	e.Helper()
	req := e.reviewRequest(s.by, addr, "", s.binding)
	req.URL.Path = "/-/api/v1/repos/acme/widgets/review/" + s.route
	if len(s.moved) == 0 {
		req.Header.Del("Authorization")
	}
	return req
}

// receipt returns the receipt of s, which committed at seq as the entry with the key
// entryKey.
func (s settlement) receipt(seq uint64, entryKey string) storageapiv1.MergeReceipt {
	return storageapiv1.MergeReceipt{Binding: s.binding, Outcome: s.outcome, Seq: seq, EntryKey: entryKey}
}

// entryAt returns the reference of the entry at seq, which no checkpoint holds.
func (e *crashEnv) entryAt(seq uint64) *margitv1.ObjectRef {
	e.Helper()
	m := e.manifest().Manifest
	refs := m.GetEntries()
	i := len(refs) - 1 - int(m.GetSeq()-seq)
	if seq > m.GetSeq() || i < 0 {
		e.Fatalf("the manifest at seq %d has no entry at %d", m.GetSeq(), seq)
	}
	return refs[i]
}

// checkSettled checks that the entry at seq is the one of s, by its actor.
func (e *crashEnv) checkSettled(s settlement, seq uint64) {
	e.Helper()
	_, got, err := wal.Read(e.Context(), e.store, signing.NewVerifier(e.store, trustedIDs(e.T), nil), e.seed.repoID, e.entryAt(seq))
	if err != nil {
		e.Fatal(err)
	}
	if got.GetSeq() != seq || got.GetActor() != s.actor || got.GetActorAccountId() != s.accountID {
		e.Fatalf("the entry has seq %d by %s of account %q, want %d by %s of %q", got.GetSeq(), got.GetActor(), got.GetActorAccountId(), seq, s.actor, s.accountID)
	}
	if !proto.Equal(got.GetPush(), s.entry.GetPush()) || !proto.Equal(got.GetCancelMerge(), s.entry.GetCancelMerge()) {
		e.Fatalf("the entry has %v, want %v", got, s.entry)
	}
}

// crashMerge kills a pod before and after the store applied each write of a merge and
// of its cancellation, or loses the store's reply to the CAS. The forge then sends the
// same request again, through the other pod if the first one is dead. Whichever of the
// two committed first, both get its receipt from then on, also after later pushes and a
// restart. The target branch needs an approval, and moves only if the merge won.
func crashMerge(t *testing.T, seed *crashSeed) {
	t.Helper()
	const (
		approveOp = "01JF00000000000000000000A1"
		mergeOp   = "01JF00000000000000000000A2"
	)
	s := *seed
	s.target = "refs/heads/topic"
	seed, bob := s.withVersion(t)
	merge, cancellation := bob.settlements(seed, mergeOp)
	for name, tc := range map[string]struct {
		first, second settlement

		// topic is what the target branch is at once first has committed.
		topic string
	}{
		"merge ":        {merge, cancellation, seed.next},
		"cancel merge ": {cancellation, merge, seed.base},
	} {
		for _, p := range reviewCrashes() {
			// A lost reply to an upload is the same for a registration.
			if p.lost && !p.landed {
				continue
			}
			t.Run(seed.name(name+p.name), func(t *testing.T) {
				t.Parallel()
				e := newCrashEnv(t, seed, "")
				seq := e.manifest().Manifest.GetSeq() + 1
				approval := bob.approve(seed, approveOp, 0, seq)
				e.checkAnswer(e.send(approval, e.second), approval.want)
				seq++
				e.startFilled()
				before := e.manifest().Manifest

				// The pod chooses the key of the entry, so the manifest gives it after the
				// answer.
				committed := func() any { return tc.first.receipt(seq, e.entryAt(seq).GetKey()) }
				addr := e.crashReview(p, e.settle(tc.first, e.addr), committed, tc.first.moved...)
				if !p.landed {
					e.checkAnswer(e.settle(tc.first, addr), committed)
					e.checkOneCommit(before, tc.first.moved...)
				}
				e.checkSettled(tc.first, seq)

				// Every later answer must have this key, whatever the manifest then names.
				entryKey := e.entryAt(seq).GetKey()

				// The other request has the same operation ID, so it gets the receipt too.
				other := tc.second
				other.outcome = tc.first.outcome
				answered := func(pods ...string) {
					t.Helper()
					start := time.Now()
					for _, pod := range pods {
						e.checkAnswer(e.settle(tc.first, pod), tc.first.receipt(seq, entryKey))
						e.checkAnswer(e.settle(other, pod), other.receipt(seq, entryKey))
					}
					e.checkNoWrites(start)
				}
				answered(addr)

				// A receipt outlives its version, which this push makes stale.
				mustGit(t, seed.work, "push", "-q", seed.url(e.second), seed.last+":refs/heads/dev")
				if p.lost {
					e.verify(seed.base)
				} else {
					e.recover(seed.base)
				}
				for branch, want := range map[string]string{"dev": seed.last, "topic": tc.topic} {
					if got := e.ref(branch); got != want {
						e.Fatalf("the manifest has %s at %q, want %s", branch, got, want)
					}
				}
				answered(e.second, e.addr)
			})
		}
	}
}

// relay forwards requests to endpoint and finishes them also after the client is
// gone, as a store does with a request that it already received. The fault proxy
// drops such a request.
func relay(t *testing.T, endpoint string) string {
	t.Helper()
	u, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(u)

		// The signature of the request covers the host.
		r.Out.Host = r.In.Host
	}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// ReverseProxy watches the connection itself if the context can't be canceled.
		ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
		defer cancel()
		proxy.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// waitCAS waits until p has settled a manifest CAS, and returns it.
func (e *crashEnv) waitCAS(p *faultproxy.Proxy) faultproxy.Request {
	e.Helper()
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		for _, r := range p.Log() {
			if r.Op == faultproxy.OpPut && r.Key == manifest.Key(e.seed.repoID) && r.IfMatch != "" {
				return r
			}
		}
	}
	e.Fatal("the manifest CAS wasn't settled in a minute")
	return faultproxy.Request{}
}

// restoreMerge holds the CAS of a merge until its pod has exited, and starts a pod
// with a restored- marker, as docs/adr/0087-review-storage.md describes it for a
// restore of only the forge database. If the CAS wasn't drained first, it commits
// despite the marker. A delayed request for the merge is refused either way.
//
// Storage never reads the forge database, and its restore changes nothing in the
// bucket. The test therefore has no database, and the unchanged manifest stands for
// the restore. It doesn't rehearse the provider's confirmation.
func restoreMerge(t *testing.T, seed *crashSeed) {
	t.Helper()
	const (
		approveOp = "01JF00000000000000000000A1"
		mergeOp   = "01JF00000000000000000000A2"
	)
	target := *seed
	target.target = "refs/heads/topic"
	seed, bob := target.withVersion(t)
	merge, _ := bob.settlements(seed, mergeOp)
	for name, drained := range map[string]bool{"drained": true, "undrained": false} {
		t.Run(seed.name("merge database restore "+name), func(t *testing.T) {
			t.Parallel()

			// The pods of this test get a marker file of their own.
			s := *seed
			e := newCrashEnv(t, &s, "")
			seq := e.manifest().Manifest.GetSeq() + 1
			approval := bob.approve(&s, approveOp, 0, seq)
			e.checkAnswer(e.send(approval, e.second), approval.want)
			seq++
			before := e.manifest()

			old := e.newProxy("child")
			endpoint, cas := old.URL(), e.hold(manifestCAS, false)
			release := make(chan struct{})
			free := sync.OnceFunc(func() { close(release) })
			if !drained {
				endpoint = relay(t, endpoint)
				cas.Fault = faultproxy.Delay(0)
				cas.Held = func() { e.held <- struct{}{}; <-release }
			}

			// The proxies can't close while they hold the request.
			t.Cleanup(free)
			old.Add(cas)
			e.child, e.addr = e.serve("", endpoint, e.cacheDir)
			req := e.settle(merge, e.addr)
			e.crashDuring(func() {
				if status, _, err := roundTrip(req); err == nil {
					e.Errorf("the pod answered %d", status)
				}
			})
			e.secondPod.kill(t)
			if drained {
				if r := e.waitCAS(old); r.StoreStatus != 0 {
					t.Fatalf("the store answered %d to the CAS, want it dropped", r.StoreStatus)
				}
			}
			if got := e.manifest().Version; got != before.Version {
				t.Fatalf("the manifest has version %q at the restore, want %q", got, before.Version)
			}

			s.markers = writeFile(t, "restored.json", `{"`+s.repoID+`": "restored-01JF000000000000000000000N"}`)
			e.startSecond()
			refused := func(step string) {
				t.Helper()
				start := time.Now()
				status, b, err := roundTrip(e.settle(merge, e.second))
				if err != nil || status != http.StatusConflict || !strings.Contains(string(b), `"merge_refused"`) || !strings.Contains(string(b), "review is unavailable") {
					t.Fatalf("%s: %d %s, %v, want 409 merge_refused because review is unavailable", step, status, b, err)
				}
				e.checkNoWrites(start)
				e.checkNoNodeReads(step, start)
			}
			refused("delayed merge")
			if got := e.manifest().Version; got != before.Version {
				t.Fatalf("the manifest has version %q after the refusal, want %q", got, before.Version)
			}

			if !drained {
				free()
				if r := e.waitCAS(old); r.StoreStatus != http.StatusOK {
					t.Fatalf("the store answered %d to the CAS, want 200", r.StoreStatus)
				}
				e.checkOneCommit(before.Manifest, merge.moved...)
				e.checkSettled(merge, seq)
				refused("delayed merge after the CAS")
			}
			e.verify(s.base)
			e.clone(e.second, s.base)
		})
	}
}
