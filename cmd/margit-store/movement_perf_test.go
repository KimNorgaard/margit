//go:build e2e && perf

package main

import (
	"bytes"
	"context"
	"crypto/sha512"
	"fmt"
	"iter"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/usecases/register"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const movementMarker = "initial-" + markerULID

// movementPerf is a version 5 review index in memory, and the movement of the
// current version of each pull request in it.
type movementPerf struct {
	store *fake.Store
	m     *margitv1.Manifest
	ids   []register.ID
	want  []register.Movement
}

// newMovementPerf stores the index that this history leaves:
//
//   - One push to a new repository creates a source branch for each pull request and one
//     target branch for all.
//   - Review is enabled.
//   - Pushes of at most wal.MaxIntroduced commits each bring history commits to the target.
//   - A person registers a first version of each pull request.
//   - One push moves the target and every second source by a commit each, and those pull
//     requests get an automatic version.
//   - A last push moves every fourth source by another commit.
func newMovementPerf(t *testing.T, pullRequests, history int) *movementPerf {
	t.Helper()
	// The repository is created at seq 1, without refs, and the initial push is seq 2.
	const enabled = 3
	registered := uint64(enabled + (history+wal.MaxIntroduced-1)/wal.MaxIntroduced + 1)
	moved := registered + uint64(pullRequests)
	last := moved + uint64(pullRequests+1)/2 + 1
	f := &movementPerf{store: fake.New(nil), m: &margitv1.Manifest{SchemaVersion: 5, Seq: last}}

	var records []*margitv1.ReviewRecord
	add := func(rec reviewindex.Record, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, &margitv1.ReviewRecord{Key: rec.Key, Seq: rec.Seq, Value: rec.UncheckedValue})
	}
	branch := func(name []byte, seq uint64, tip string) {
		t.Helper()
		key, err := reviewindex.RefKey(name)
		add(reviewindex.Record{Key: key, Seq: seq}, err)
		f.m.Refs = append(f.m.Refs, &margitv1.Ref{Name: name, Oid: tip})
	}
	oid := func(name string, n int) string {
		sum := sha512.Sum384(fmt.Appendf(nil, "%s %d", name, n))
		return fmt.Sprintf("%x", sum[:20])
	}

	account, subject, target := perfID(0), authn.HumanSubject("https://idp.example.com", "alice"), []byte("refs/heads/main")
	introduce := func(commit string, seq uint64) {
		t.Helper()
		key, err := reviewindex.IntroducerKey(commit, account)
		add(reviewindex.Record{Key: key, Seq: seq}, err)
	}
	for i := range history {
		introduce(oid("history", i), uint64(enabled+1+i/wal.MaxIntroduced))
	}
	oldTarget, newTarget := oid("history", history-1), oid("target", 0)
	introduce(newTarget, moved)
	branch(target, moved, newTarget)
	for i := range pullRequests {
		pr, version, source := perfID(i), perfID(pullRequests+i), fmt.Appendf(nil, "refs/heads/%04d", i)
		add(reviewindex.PullRequestRecord(pr, &margitv1.ReviewPullRequest{
			OpenerAccountId: account, OpenerSubject: subject, SourceRef: source, TargetRef: target, FirstVersionId: version,
		}))
		add(reviewindex.VersionRecord(pr, version, registered+uint64(i), &margitv1.ReviewVersion{
			AuthorAccountId: account, AuthorSubject: subject, SourceOid: oid("source", i), TargetOid: oldTarget, MergeBase: oid("base", 0),
		}))
		want := register.Movement{Source: register.RefMovement{Seq: enabled}, Target: register.RefMovement{Moved: true, Seq: moved}}
		tip := oid("source", i)

		if i%2 == 0 {
			first, seq := version, moved+1+uint64(i/2)
			version, tip = perfID(2*pullRequests+i), oid("pushed", i)
			introduce(tip, moved)
			add(reviewindex.AutomaticVersionRecord(pr, version, seq, &margitv1.ReviewAutomaticVersion{
				ForgeClientId: "forge", PreviousVersionId: first, SourceSeq: moved, SourceOid: tip, TargetOid: newTarget, MergeBase: oid("base", 0),
			}))
			add(reviewindex.SourceMoveRecord(pr, seq, &margitv1.ReviewSourceMove{SourceSeq: moved}))
			want.Source.Seq, want.Target.Moved = moved, false
		}
		if i%4 == 0 {
			tip, want.Source = oid("pushed again", i), register.RefMovement{Moved: true, Seq: last}
			introduce(tip, last)
		}
		branch(source, want.Source.Seq, tip)
		want.PullRequestID, want.VersionID = pr, version
		f.want = append(f.want, want)
		f.ids = append(f.ids, register.ID{RepositoryID: markerRepo, Marker: movementMarker, PullRequestID: pr, VersionID: version})
	}
	slices.SortFunc(f.m.GetRefs(), func(a, b *margitv1.Ref) int { return bytes.Compare(a.GetName(), b.GetName()) })
	f.m.Review = &margitv1.ReviewState{Marker: movementMarker, ThroughSeq: last, Root: f.putTree(t, records)}
	return f
}

// putTree stores an index of records with half-full nodes and returns its root. That is
// how a split leaves them, and time-ordered IDs never fill the left half again.
// reviewindex.Update can't build it, because it refuses automatic versions.
func (f *movementPerf) putTree(t *testing.T, records []*margitv1.ReviewRecord) *margitv1.ObjectRef {
	t.Helper()
	slices.SortFunc(records, func(a, b *margitv1.ReviewRecord) int { return bytes.Compare(a.GetKey(), b.GetKey()) })
	var parents []*margitv1.ReviewChild
	nodes := 0
	put := func(firstKey []byte, n *margitv1.ReviewNode) {
		t.Helper()
		n.SchemaVersion, n.RepoId = 1, markerRepo
		b, err := proto.Marshal(n)
		if err != nil {
			t.Fatal(err)
		}
		key, sum := "repos/"+markerRepo+"/review/"+ulid.New(time.Now()), sha512.Sum384(b)
		if _, err := f.store.Put(t.Context(), key, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
			t.Fatal(err)
		}
		parents = append(parents, &margitv1.ReviewChild{FirstKey: firstKey, Node: &margitv1.ObjectRef{Key: key, Size: uint64(len(b)), Sha384: sum[:]}})
		nodes++
	}
	for part := range halfFull(records) {
		put(part[0].GetKey(), &margitv1.ReviewNode{Records: part})
	}
	level := uint64(0)
	for len(parents) > 1 {
		children := parents
		parents = nil
		level++
		for part := range halfFull(children) {
			put(part[0].GetFirstKey(), &margitv1.ReviewNode{Level: level, Children: part})
		}
	}
	t.Logf("the index has %d records in %d nodes, and its root is at level %d", len(records), nodes, level)
	return parents[0].GetNode()
}

// halfFull cuts items into parts of about half the size limit of a node, 16 KiB.
func halfFull[M proto.Message](items []M) iter.Seq[[]M] {
	const half = 8 << 10
	return func(yield func([]M) bool) {
		total := 0
		for _, m := range items {
			total += proto.Size(m)
		}
		parts := max(1, (total+half/2)/half)
		start, size, part := 0, 0, 1
		for i, m := range items {
			size += proto.Size(m)
			if size*parts < part*total {
				continue
			}
			if !yield(items[start : i+1]) {
				return
			}
			start, part = i+1, part+1
		}
	}
}

// delayedGets counts Gets and delays each one.
type delayedGets struct {
	objectstore.Getter
	delay time.Duration
	n     atomic.Int64
}

func (g *delayedGets) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	g.n.Add(1)
	time.Sleep(g.delay)
	return g.Getter.Get(ctx, key, v)
}

// movementCost is what it took to look up every version once.
type movementCost struct {
	requests, gets, maxGets int64
	took, slowest           time.Duration
}

// lookUp looks up every version, size of them per request, one request after the other,
// and fails the test unless every answer is right.
func (f *movementPerf) lookUp(t *testing.T, size int, delay time.Duration) movementCost {
	t.Helper()
	g := &delayedGets{Getter: f.store, delay: delay}
	r := register.Registrar{WAL: wal.NewWriter(f.store, wal.NewGuard(g, nil), nil, time.Now).
		WithReviewMarkers(map[string]string{markerRepo: movementMarker})}
	var c movementCost
	want := f.want
	for ids := range slices.Chunk(f.ids, size) {
		before, start := g.n.Load(), time.Now()
		got, err := r.Movements(t.Context(), markerRepo, f.m, ids)
		took := time.Since(start)
		if err != nil || !slices.Equal(got, want[:len(ids)]) {
			t.Fatalf("Movements of %d versions from pull request %s: wrong answer or error %v", len(ids), ids[0].PullRequestID, err)
		}
		want = want[len(ids):]
		c.requests++
		c.maxGets = max(c.maxGets, g.n.Load()-before)
		c.took += took
		c.slowest = max(c.slowest, took)
	}
	c.gets = g.n.Load()
	return c
}

// simulate is lookUp on a clock that only the store delay advances, so its times are
// store waits without any processing, and the same in every run.
func (f *movementPerf) simulate(t *testing.T, size int, delay time.Duration) movementCost {
	t.Helper()
	var c movementCost
	synctest.Test(t, func(t *testing.T) { c = f.lookUp(t, size, delay) })
	return c
}

// The measurement checks its own answers. This runs it on a smaller index, which still has
// branches below its root, and checks that the simulated clock counts each delay and that
// a shared request saves reads.
func TestMovementLookups(t *testing.T) {
	const pullRequests, delay = 41, 20 * time.Millisecond
	f := newMovementPerf(t, pullRequests, 20_000)
	single, all := f.simulate(t, 1, delay), f.simulate(t, pullRequests, delay)
	for _, c := range []movementCost{single, all} {
		if want := time.Duration(c.gets) * delay; c.took != want {
			t.Errorf("%d reads took %s, want %s", c.gets, c.took, want)
		}
	}
	if single.requests != pullRequests || all.requests != 1 || all.gets >= single.gets {
		t.Errorf("one version per request took %+v, all in one %+v, want %d requests and one with fewer reads", single, all, pullRequests)
	}
	if c := f.lookUp(t, 10, 0); c.requests != 5 {
		t.Errorf("%d requests, want 5", c.requests)
	}
}

// The branch movement of 1,000 registered versions in an index with over 100,000
// introducer records, by the number of versions in one request. It covers only the lookups of
// (Registrar).Movements, in memory, so it needs no servers.
func TestPerfMovements(t *testing.T) {
	const history = 100_000
	f := newMovementPerf(t, reviewPullRequests, history)
	delay := storeDelay(t)
	t.Logf("simulated store delay %s", delay)
	t.Logf("| Versions per request | Requests | Node GETs | Node GETs per request, max | Store wait ms, simulated | Store wait per request, max ms, simulated | Processing ms, measured |")
	t.Logf("|---|---|---|---|---|---|---|")
	for _, size := range []int{1, 10, 25, 50, 100, 250, 500, reviewPullRequests} {
		c := f.simulate(t, size, delay)
		processing := f.lookUp(t, size, 0).took
		t.Logf("| %d | %d | %d | %d | %s | %s | %s |", size, c.requests, c.gets, c.maxGets, ms(c.took), ms(c.slowest), ms(processing))
	}
}
