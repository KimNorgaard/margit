//go:build e2e && perf

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	// GC judges by an observation more than 7 days old, and by it only nodes that
	// are at least 7 days older still (docs/adr/0094-review-node-retention.md). Each
	// margin here is a day, so a run of a few hours stays on the same side.
	seedOldest   = 20 * 24 * time.Hour
	seedYoungest = 16 * 24 * time.Hour
	seedObserved = 8 * 24 * time.Hour

	// The first 8 of the 16 characters after the time in the ULID of a seeded node.
	// The rest is a number. A pod draws them at random, so its nodes don't match.
	seedLiveTag = "SEEDN0DE"
	seedDeadTag = "DEADN0DE"

	// How many nodes are uploaded at a time, which also bounds those in memory.
	seedUploads = 32
)

// gcSeedStore is what gcSeed needs of a bucket.
type gcSeedStore interface {
	waltest.Store
	objectstore.Lister
	objectstore.Deleter
}

// gcSeed gives a repository the review nodes that a GC run starts from.
type gcSeed struct {
	// marker is the review marker of the repository, and account the one that the
	// added introducers name.
	repoID, marker, account string
	signer                  wal.Signer

	// The nodes of the index, and those that nothing names.
	live, dead int

	// The time that the ages of the nodes and of the observation count back from.
	now time.Time
}

// store replaces the review index of the repository with one of g.live nodes that has
// all of its records, adds g.dead unreachable nodes, and stores an observation of the
// new index. It then deletes the nodes of the old index, so review/ has exactly these
// nodes. Only their ULIDs are old, not their LastModified.
//
// No pod may run meanwhile. The bucket must not have been seeded before.
func (g gcSeed) store(t *testing.T, s gcSeedStore) manifest.Snapshot {
	t.Helper()
	snap, err := manifest.Read(t.Context(), s, g.repoID)
	if err != nil {
		t.Fatal(err)
	}
	var old []string
	for e, err := range s.List(t.Context(), g.prefix(), "") {
		if err != nil {
			t.Fatal(err)
		}
		old = append(old, e.Key)
	}

	root, err := g.upload(t.Context(), s, reviewRecords(t, s, g.repoID, snap.Manifest), snap.Manifest.GetSeq())
	if err != nil {
		t.Fatal(err)
	}
	snap = waltest.SetReviewRoot(t, s, g.signer, g.repoID, snap, root)
	g.observe(t, s, snap.Manifest.GetReview())

	for _, key := range old {
		if err := s.Delete(t.Context(), key); err != nil {
			t.Fatal(err)
		}
	}
	return snap
}

// upload stores the nodes and returns the root of the index once the store has all of
// them. The live ones keep the records of seed and have introducers at seq.
//
// The unreachable nodes are copies of live ones and spread evenly among them in key
// order, so every batch of GC has some. After an error or when ctx ends, upload starts
// no others and returns once those it started have ended.
func (g gcSeed) upload(ctx context.Context, s objectstore.Putter, seed map[string]*margitv1.ReviewRecord, seq uint64) (*margitv1.ObjectRef, error) {
	uploads, ctx := errgroup.WithContext(ctx)
	uploads.SetLimit(seedUploads)
	n, live, dead := 0, 0, 0
	put := func(tag string, b []byte) (string, error) {
		if err := context.Cause(ctx); err != nil {
			return "", err
		}
		key := g.prefix() + g.nodeID(n, tag)
		n++
		uploads.Go(func() error {
			// Go can wait for a slot, and ctx can end meanwhile.
			if err := context.Cause(ctx); err != nil {
				return err
			}
			if _, err := s.Put(ctx, key, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
				return fmt.Errorf("upload %s: %w", key, err)
			}
			return nil
		})
		return key, nil
	}
	b := &treeBuilder{repoID: g.repoID, seed: seed, account: g.account, seq: seq, store: func(b []byte) (string, error) {
		for ; dead < childrenEnd(live, g.dead, g.live); dead++ {
			if _, err := put(seedDeadTag, b); err != nil {
				return "", err
			}
		}
		live++
		return put(seedLiveTag, b)
	}}
	root, err := b.build(g.live)

	// The error of a failed upload is also why the builder stopped.
	if err := uploads.Wait(); err != nil {
		return nil, err
	}
	return root, err
}

// observe stores a valid observation of review.
func (g gcSeed) observe(t *testing.T, s objectstore.Putter, review *margitv1.ReviewState) {
	t.Helper()
	keys, err := token.LoadKeys(tokenKeyDir)
	if err != nil {
		t.Fatal(err)
	}
	id := ulid.New(g.now.Add(-seedObserved))
	record, err := token.SealObservation(keys[tokenKeyID(t)], g.repoID, id, g.marker, review)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(t.Context(), "repos/"+g.repoID+"/review-observations/"+id, bytes.NewReader(record), int64(len(record)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
}

func (g gcSeed) prefix() string { return "repos/" + g.repoID + "/review/" }

// nodeID returns the ULID of the n-th node, counted from 0. They are in order.
func (g gcSeed) nodeID(n int, tag string) string {
	step := (seedOldest - seedYoungest) / time.Duration(g.live+g.dead)
	at := g.now.Add(-seedOldest + time.Duration(n)*step)
	return fmt.Sprintf("%s%s%08d", ulid.New(at)[:10], tag, n)
}

// seededGarbage counts the unreachable nodes of a gcSeed that are left in repoID. It
// leaves out nodes that later pushes replaced, and keeps no keys.
func seededGarbage(ctx context.Context, s objectstore.Lister, repoID string) (int, error) {
	_, n, err := storedNodes(ctx, s, repoID)
	return n, err
}

// storedNodes counts all review nodes in repoID, and those of them that seededGarbage
// counts.
func storedNodes(ctx context.Context, s objectstore.Lister, repoID string) (all, seeded int, err error) {
	prefix := "repos/" + repoID + "/review/"
	for e, err := range s.List(ctx, prefix, "") {
		if err != nil {
			return 0, 0, err
		}
		all++
		if id := strings.TrimPrefix(e.Key, prefix); ulid.Valid(id) && id[10:18] == seedDeadTag {
			seeded++
		}
	}
	return all, seeded, nil
}

// uploadGauge is a store that counts the review nodes being uploaded.
type uploadGauge struct {
	*fake.Store
	running, most, started atomic.Int64

	// early is set if a manifest was sent while nodes were being uploaded.
	early atomic.Bool

	// stop, if set, is called by upload number stopAt, which fails if it returns an
	// error.
	stopAt int64
	stop   func() error
}

func (u *uploadGauge) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if strings.HasSuffix(key, "/manifest") && u.running.Load() > 0 {
		u.early.Store(true)
	}
	if strings.Contains(key, "/review/") {
		started, n := u.started.Add(1), u.running.Add(1)
		defer u.running.Add(-1)
		for most := u.most.Load(); n > most && !u.most.CompareAndSwap(most, n); most = u.most.Load() {
		}
		if u.stop != nil && started == u.stopAt {
			if err := u.stop(); err != nil {
				return "", err
			}
		}
	}
	return u.Store.Put(ctx, key, body, size, cond)
}

// newGCSeed returns a repository with review enabled and three refs, and a seed for it
// whose dates are right once seedOldest has passed.
func newGCSeed(t *testing.T, live, dead int) (*enableHost, *uploadGauge, gcSeed) {
	t.Helper()
	h := newEnableHost(t)
	if _, err := h.enable(enableMarker); err != nil {
		t.Fatal(err)
	}
	markers := map[string]string{h.repo: enableMarker}
	h.push("refs/heads/a", markers)
	h.push("refs/heads/b", markers)

	// A delay keeps uploads running at the same time.
	h.live.Add(fake.Rule{Op: fake.OpPut, Key: "repos/" + h.repo + "/review/*", Fault: fake.Delay(time.Millisecond)})
	return h, &uploadGauge{Store: h.live}, gcSeed{
		repoID: h.repo, marker: enableMarker, account: perfID(1), signer: h.b.signer,
		live: live, dead: dead, now: time.Now().Add(seedOldest),
	}
}

// GC with the settings of a pod deletes exactly the unreachable nodes, also after a
// push into the seeded index.
func TestReviewGCSeed(t *testing.T) {
	for _, tc := range []struct{ live, dead int }{{100, 0}, {100, 1}, {500, 197}, {66, 200}} {
		t.Run(fmt.Sprintf("%d live %d dead", tc.live, tc.dead), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, s, g := newGCSeed(t, tc.live, tc.dead)
				before := reviewRecords(t, h.live, h.repo, h.read().Manifest)
				snap := g.store(t, s)
				if s.early.Load() || s.most.Load() != seedUploads {
					t.Errorf("up to %d uploads at a time, want %d, and none during the commit: %t", s.most.Load(), seedUploads, !s.early.Load())
				}

				// h.read checks the signed root.
				m := h.read().Manifest
				if !proto.Equal(m, snap.Manifest) {
					t.Fatalf("manifest %v, want %v", m, snap.Manifest)
				}
				after := reviewRecords(t, h.live, h.repo, m)
				for key, r := range before {
					if !proto.Equal(after[key], r) {
						t.Errorf("record %v became %v", r, after[key])
					}
				}

				nodes, tree := h.list("review/"), h.tree()
				if len(nodes) != tc.live+tc.dead || len(tree) != tc.live {
					t.Fatalf("%d nodes with %d in the index, want %d with %d", len(nodes), len(tree), tc.live+tc.dead, tc.live)
				}
				live, dead := 0, 0
				for _, key := range nodes {
					id := strings.TrimPrefix(key, g.prefix())
					if age := g.now.Sub(ulid.Time(id)); !ulid.Valid(id) || age > seedOldest || age <= seedYoungest {
						t.Errorf("node %s is %s old", id, age)
					}
					if _, found := slices.BinarySearch(tree, key); !found {
						dead++
						continue
					}
					if want := childrenEnd(live, tc.dead, tc.live); dead != want {
						t.Fatalf("%d unreachable nodes sort before live node %d, want %d", dead, live, want)
					}
					live++
				}

				observations := h.list("review-observations/")
				if len(observations) != 1 {
					t.Fatalf("observations %q, want one", observations)
				}
				keys, err := token.LoadKeys(tokenKeyDir)
				if err != nil {
					t.Fatal(err)
				}
				id := strings.TrimPrefix(observations[0], "repos/"+h.repo+"/review-observations/")
				if r, err := token.OpenObservation(keys, h.repo, id, enableMarker, getObject(t, h.live, observations[0])); err != nil || !proto.Equal(r, m.GetReview()) {
					t.Errorf("the observation records %v, %v, want %v", r, err, m.GetReview())
				}

				// The store dates the nodes at the start of this wait.
				time.Sleep(seedOldest)
				h.push("refs/heads/c", map[string]string{h.repo: enableMarker})
				pushed := len(h.list("review/")) - len(nodes)
				if pushed < 1 {
					t.Fatal("the push stored no nodes")
				}
				garbage := func(want int) {
					t.Helper()
					all, n, err := storedNodes(t.Context(), h.live, h.repo)
					if err != nil || n != want || all != tc.live+pushed+want {
						t.Errorf("%d nodes left with %d seeded unreachable ones, %v, want %d with %d", all, n, err, tc.live+pushed+want, want)
					}
				}
				garbage(tc.dead)
				if err := h.gc(enableMarker, nil); err != nil {
					t.Fatal(err)
				}
				garbage(0)

				// The nodes that the push replaced are in the observed index.
				left := h.list("review/")
				if len(left) != tc.live+pushed {
					t.Errorf("GC left %d nodes, want %d", len(left), tc.live+pushed)
				}
				for _, key := range tree {
					if _, found := slices.BinarySearch(left, key); !found {
						t.Errorf("GC deleted live node %s", key)
					}
				}
				h.tree()
			})
		})
	}
}

// A failed upload or a canceled context gives no root, and an upload that waits for a
// slot at that moment never starts.
func TestReviewGCSeedStops(t *testing.T) {
	const live, dead, stopAt = 500, 200, 300
	errStore := errors.New("store is down")
	for name, want := range map[string]error{"upload fails": errStore, "canceled": context.Canceled} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, s, g := newGCSeed(t, live, dead)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var running, started int64
				s.stopAt, s.stop = stopAt, func() error {
					// After this, every slot is taken and the next upload waits for one.
					synctest.Wait()
					running, started = s.running.Load(), s.started.Load()
					if errors.Is(want, context.Canceled) {
						cancel()
						return nil
					}
					return errStore
				}
				root, err := g.upload(ctx, s, treeSeed(t, 1), 5)
				if root != nil || !errors.Is(err, want) {
					t.Errorf("got %v, %v, want %v", root, err, want)
				}
				if n := s.running.Load(); n != 0 {
					t.Errorf("%d uploads still run", n)
				}
				if running != seedUploads {
					t.Errorf("%d uploads ran at the stop, want %d", running, seedUploads)
				}
				if n := s.started.Load(); n != started {
					t.Errorf("%d uploads started after the stop, want none", n-started)
				}
			})
		})
	}
}

// On a real store, a pod accepts the seeded index and pushes into it.
func TestReviewGCSeedPush(t *testing.T) {
	const live, dead = 500, 200
	isolate(t)
	seed := newCrashSeed(t).review(t)
	bucket, store := seed.store(t)
	holdMaintenance(t, store)
	gcSeed{
		repoID: seed.repoID, marker: crashMarker, account: perfID(1), signer: seed.signer,
		live: live, dead: dead, now: time.Now(),
	}.store(t, store)
	addr, _, _ := startPod(t, bucket, s3Endpoint(), "-review-markers-file="+seed.markers)
	mustGit(t, seed.work, "push", "-q", seed.url(addr), seed.next+":refs/heads/main")

	snap, err := guardFor(store, seed.signer).Read(t.Context(), seed.repoID)
	if err != nil {
		t.Fatal(err)
	}
	m, nodes := snap.Manifest, 0
	if err := reviewindex.WalkParallel(t.Context(), store, reviewindex.Tree{RepoID: seed.repoID, ManifestVersion: m.GetSchemaVersion(), Review: m.GetReview()}, func(string) error {
		nodes++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := refTips(m)["refs/heads/main"]; got != seed.next || m.GetReview().GetThroughSeq() != m.GetSeq() || nodes < live {
		t.Errorf("main is at %s and the index has %d nodes through seq %d of %d, want %s and a complete index of at least %d", got, nodes, m.GetReview().GetThroughSeq(), m.GetSeq(), seed.next, live)
	}
	if n, err := seededGarbage(t.Context(), store, seed.repoID); err != nil || n != dead {
		t.Errorf("%d seeded unreachable nodes, %v, want %d", n, err, dead)
	}
}
