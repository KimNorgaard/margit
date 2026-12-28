//go:build e2e && perf

package main

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// reviewNodeSize is the most bytes that a node can have. See
// docs/adr/0089-review-index.md.
const reviewNodeSize = 16 << 10

// readLeaves reads the whole index of repoID and returns its leaves in key order,
// and how many branches are above them.
func readLeaves(t *testing.T, g objectstore.Getter, repoID string, m *margitv1.Manifest) (leaves []*margitv1.ReviewNode, branches int) {
	t.Helper()
	walkReview(t, g, repoID, m, func(n *margitv1.ReviewNode) {
		if n.GetLevel() > 0 {
			branches++
		} else {
			leaves = append(leaves, n)
		}
	})
	return leaves, branches
}

// leafOf returns the index of the leaf whose range has key, or -1 if key is before
// the first key of all leaves.
func leafOf(leaves []*margitv1.ReviewNode, key []byte) int {
	i, found := slices.BinarySearchFunc(leaves, key, func(n *margitv1.ReviewNode, key []byte) int {
		return bytes.Compare(n.GetRecords()[0].GetKey(), key)
	})
	if !found {
		i--
	}
	return i
}

// introducerRoom returns how many more introducer records of account with seq fit
// in each leaf, by index. It leaves out leaves whose range can have other records.
func introducerRoom(t *testing.T, leaves []*margitv1.ReviewNode, account string, seq uint64) map[int]int {
	t.Helper()
	key, err := reviewindex.IntroducerKey(strings.Repeat("1", 40), account)
	if err != nil {
		t.Fatal(err)
	}
	size := proto.Size(&margitv1.ReviewNode{Records: []*margitv1.ReviewRecord{{Key: key, Seq: seq}}})
	room := map[int]int{}
	for i := range len(leaves) - 1 {
		// Introducers are the first kind, so the leaf has only them if the next one
		// starts with one.
		if reviewindex.IsIntroducerKey(leaves[i+1].GetRecords()[0].GetKey()) {
			room[i] = (reviewNodeSize - proto.Size(leaves[i])) / size
		}
	}
	return room
}

// leafPlan says how many commits of account go into the range of each leaf, by
// index. A leaf without a number gets none.
type leafPlan struct {
	leaves  []*margitv1.ReviewNode
	account string
	commits map[int]int
}

// fillPlan plans to fill n of the leaves that only have introducers.
func fillPlan(t *testing.T, leaves []*margitv1.ReviewNode, account string, seq uint64, n int) leafPlan {
	t.Helper()
	room := introducerRoom(t, leaves, account, seq)
	if len(room) < n {
		t.Fatalf("%d leaves have only introducers, want at least %d", len(room), n)
	}
	for _, i := range slices.Sorted(maps.Keys(room))[n:] {
		delete(room, i)
	}
	return leafPlan{leaves, account, room}
}

// splitPlan plans one commit for each of n leaves that have no room for one more
// introducer.
func splitPlan(t *testing.T, leaves []*margitv1.ReviewNode, account string, seq uint64, n int) leafPlan {
	t.Helper()
	commits := map[int]int{}
	for i, room := range introducerRoom(t, leaves, account, seq) {
		if room == 0 && len(commits) < n {
			commits[i] = 1
		}
	}
	if len(commits) < n {
		t.Fatalf("%d leaves are full, want %d", len(commits), n)
	}
	return leafPlan{leaves, account, commits}
}

// commitsFor adds the commits of plan to the repository in dir, as a chain on top of
// base, and returns their IDs, oldest first. The trees are used in turn.
//
// A commit ID can't be chosen, so it tries messages until the ID is in the range of
// a leaf that still needs a commit.
func commitsFor(t *testing.T, dir, base string, trees []string, plan leafPlan) []string {
	t.Helper()
	left, n := maps.Clone(plan.commits), 0
	for _, c := range plan.commits {
		n += c
	}
	who := fmt.Sprintf("t <t@example.com> %d +0000", time.Now().Unix())
	var in bytes.Buffer
	oids := make([]string, 0, n)
	parent := base
	for nonce := 0; len(oids) < n; nonce++ {
		tree, message := trees[len(oids)%len(trees)], fmt.Sprint(nonce)
		body := fmt.Sprintf("tree %s\nparent %s\nauthor %s\ncommitter %s\n\n%s", tree, parent, who, who, message)
		sum := sha1.Sum(fmt.Appendf(nil, "commit %d\x00%s", len(body), body))
		oid := hex.EncodeToString(sum[:])
		key, err := reviewindex.IntroducerKey(oid, plan.account)
		if err != nil {
			t.Fatal(err)
		}
		i := leafOf(plan.leaves, key)
		if left[i] == 0 {
			continue
		}
		left[i]--
		fmt.Fprintf(&in, "commit refs/heads/planned\ncommitter %s\ndata %d\n%s\nfrom %s\nM 040000 %s \"\"\n", who, len(message), message, parent, tree)
		oids, parent = append(oids, oid), oid
	}
	if err := fastImport(t, dir, &in); err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(mustGit(t, dir, "rev-list", "--topo-order", "--reverse", base+"..refs/heads/planned")); !slices.Equal(got, oids) {
		t.Fatalf("git has %d commits that differ from the %d planned", len(got), len(oids))
	}
	return oids
}

// checkSplits returns an error unless after has two leaves in the range of each leaf
// that has a commit in plan, and one in the range of every other leaf. The first and
// last record of each must be in the same range.
func checkSplits(plan leafPlan, after []*margitv1.ReviewNode) error {
	parts := map[int]int{}
	for i, n := range after {
		records := n.GetRecords()
		first, last := leafOf(plan.leaves, records[0].GetKey()), leafOf(plan.leaves, records[len(records)-1].GetKey())
		if first != last {
			return fmt.Errorf("leaf %d of the result has records from the ranges of leaves %d to %d", i, first, last)
		}
		parts[first]++
	}
	for i := range plan.leaves {
		if want := 1 + plan.commits[i]; parts[i] != want {
			return fmt.Errorf("leaf %d became %d leaves, want %d", i, parts[i], want)
		}
	}
	if want := len(plan.leaves) + len(plan.commits); len(after) != want {
		return fmt.Errorf("%d leaves, want %d", len(after), want)
	}
	return nil
}

// The plan and the commits for it, on an index in memory. The commits are real, but
// no pod is involved.
func TestReviewLeafPlan(t *testing.T) {
	const introducers, full = 6000, 20
	account := perfID(0)
	s := fake.New(nil)
	put := func(ref *margitv1.ObjectRef, b []byte) {
		t.Helper()
		if _, err := s.Put(t.Context(), ref.GetKey(), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
			t.Fatal(err)
		}
	}
	packed, err := reviewindex.NewRoot(markerRepo).Pack()
	if err != nil {
		t.Fatal(err)
	}
	sum := sha512.Sum384(packed[0].Bytes)
	root := &margitv1.ObjectRef{Key: "repos/" + markerRepo + "/review/" + perfID(0), Size: uint64(len(packed[0].Bytes)), Sha384: sum[:]}
	put(root, packed[0].Bytes)
	m := &margitv1.Manifest{SchemaVersion: manifest.ReviewSchemaVersion, Review: &margitv1.ReviewState{Root: root, ThroughSeq: 1000}}
	commit := func(oids []string) {
		t.Helper()
		seq := m.GetReview().GetThroughSeq() + 1
		records := make([]reviewindex.Record, len(oids))
		for i, oid := range oids {
			key, err := reviewindex.IntroducerKey(oid, account)
			if err != nil {
				t.Fatal(err)
			}
			records[i] = reviewindex.Record{Key: key, Seq: seq}
		}
		root, nodes, err := reviewindex.Update(t.Context(), s, reviewindex.Tree{RepoID: markerRepo, ManifestVersion: m.GetSchemaVersion(), Review: m.GetReview()}, records)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range nodes {
			put(n.Ref, n.Bytes)
		}
		m.Review = &margitv1.ReviewState{Root: root, ThroughSeq: seq}
	}
	read := func() []*margitv1.ReviewNode {
		t.Helper()
		leaves, _ := readLeaves(t, &readOnce{Getter: s}, markerRepo, m)
		return leaves
	}

	random := make([]string, introducers)
	for i := range random {
		sum := sha1.Sum(fmt.Append(nil, i))
		random[i] = hex.EncodeToString(sum[:])
	}
	for c := range slices.Chunk(random, wal.MaxIntroduced) {
		commit(c)
	}

	dir := t.TempDir()
	mustGit(t, dir, "init", "-q")
	tree := mustGit(t, dir, "write-tree")
	base := mustGit(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit-tree", "-m", "base", tree)

	start := read()
	plan := fillPlan(t, start, account, 1001, full)
	fill := commitsFor(t, dir, base, []string{tree}, plan)
	for c := range slices.Chunk(fill, wal.MaxIntroduced) {
		commit(c)
	}
	before := read()
	if err := checkSplits(leafPlan{leaves: start}, before); err != nil {
		t.Fatalf("after filling the leaves: %v", err)
	}

	plan = splitPlan(t, before, account, 1001, full)
	oids := commitsFor(t, dir, fill[len(fill)-1], []string{tree}, plan)
	if len(oids) != full {
		t.Fatalf("%d commits, want %d", len(oids), full)
	}
	commit(oids)
	after := read()
	if err := checkSplits(plan, after); err != nil {
		t.Error(err)
	}
	if checkSplits(plan, before) == nil {
		t.Error("leaves that didn't split aren't found")
	}
	if checkSplits(leafPlan{leaves: before}, after) == nil {
		t.Error("leaves that split without a plan aren't found")
	}

	// The last leaf of one old range takes the first record of the next range. The
	// number of leaves that start in each range stays the same.
	i := slices.IndexFunc(after, func(n *margitv1.ReviewNode) bool { return leafOf(before, n.GetRecords()[0].GetKey()) == 1 })
	if i < 1 || len(after[i].GetRecords()) < 2 {
		t.Fatalf("leaf %d is the first in the second range, want one with a leaf before it and several records", i)
	}
	crossed, moved := slices.Clone(after), after[i].GetRecords()
	crossed[i-1] = &margitv1.ReviewNode{Records: append(slices.Clone(after[i-1].GetRecords()), moved[0])}
	crossed[i] = &margitv1.ReviewNode{Records: moved[1:]}
	if checkSplits(plan, crossed) == nil {
		t.Error("a leaf with records from two old ranges isn't found")
	}
}

func TestFastImportKeepsCommits(t *testing.T) {
	dir := t.TempDir()
	mustGit(t, dir, "init", "-q")
	mustGit(t, dir, "commit", "-q", "--allow-empty", "-m", "first")
	mustGit(t, dir, "branch", "planned")
	want := mustGit(t, dir, "rev-parse", "planned")
	if err := fastImport(t, dir, strings.NewReader("commit refs/heads/planned\ncommitter t <t@example.com> 1700000000 +0000\ndata 0\n")); err == nil {
		t.Error("a commit without the old ones replaced a branch")
	}
	if got := mustGit(t, dir, "rev-parse", "planned"); got != want {
		t.Errorf("the branch is at %s, want %s", got, want)
	}
}

// Git's variables can name another repository, for example when a hook runs the
// tests. That repository has the branches that the fixture creates.
func TestReviewFixtureIgnoresInheritedRepository(t *testing.T) {
	key, err := reviewindex.IntroducerKey(strings.Repeat("0", 39)+"1", perfID(0))
	if err != nil {
		t.Fatal(err)
	}
	plan := leafPlan{
		leaves:  []*margitv1.ReviewNode{{Records: []*margitv1.ReviewRecord{{Key: key}}}},
		account: perfID(0),
		commits: map[int]int{0: 2},
	}
	for name, add := range map[string]func(t *testing.T, dir, base, tree string){
		"history": func(t *testing.T, dir, base, _ string) {
			t.Helper()
			importCommits(t, dir, base, 2)
		},
		"planned": func(t *testing.T, dir, base, tree string) {
			t.Helper()
			commitsFor(t, dir, base, []string{tree}, plan)
		},
	} {
		t.Run(name, func(t *testing.T) {
			other := t.TempDir()
			mustGit(t, other, "init", "-q")
			mustGit(t, other, "commit", "-q", "--allow-empty", "-m", "other")
			mustGit(t, other, "branch", name)
			state := func() string {
				return mustGit(t, other, "for-each-ref") + "\n" + mustGit(t, other, "count-objects", "-v")
			}
			before := state()

			gitDir := filepath.Join(other, ".git")
			t.Setenv("GIT_DIR", gitDir)
			t.Setenv("GIT_WORK_TREE", other)
			t.Setenv("GIT_INDEX_FILE", filepath.Join(gitDir, "index"))
			t.Setenv("GIT_OBJECT_DIRECTORY", filepath.Join(gitDir, "objects"))
			dir := t.TempDir()
			mustGit(t, dir, "init", "-q")
			tree := mustGit(t, dir, "write-tree")
			add(t, dir, mustGit(t, dir, "commit-tree", "-m", "base", tree), tree)
			if after := state(); after != before {
				t.Errorf("the other repository changed from\n%s\nto\n%s", before, after)
			}
		})
	}
}

// One push of the most commits that a push may introduce, each of which goes into
// another leaf that has no room for it.
func TestPerfReviewFullLeaves(t *testing.T) {
	const (
		// Random commit IDs give about 1,100 leaves. At 150,000, some runs have fewer
		// than the 1,000 that the last push needs.
		introducers = 180_000
		branch      = "refs/heads/full"
	)
	r := newReviewPerf(t, introducers, wal.MaxIntroduced)
	dir, repoID, account := r.seed.work, r.seed.repoID, r.alice.accountID

	// Ordinary pushes fill the leaves, through a pod without store latency. No pod
	// compacts, as in newReviewPerf, and none adds requests to those of the last push.
	holdMaintenance(t, r.store)
	r.startPod(r.podFlags...)
	m := r.requests.manifest().Manifest
	leaves, _ := readLeaves(t, r.store, repoID, m)
	plan := fillPlan(t, leaves, account, m.GetSeq()+1, wal.MaxIntroduced)
	fill := commitsFor(t, dir, r.seed.base, []string{mustGit(t, dir, "rev-parse", r.seed.base+"^{tree}")}, plan)
	for c := range slices.Chunk(fill, wal.MaxIntroduced) {
		mustGit(t, dir, "push", "-q", r.url(0, "widgets"), c[len(c)-1]+":"+branch)
	}
	r.stopPods()
	if _, err := compact.New(r.store, gitexectest.Runner(), t.TempDir(), time.Now).Compact(t.Context(), repoID, math.MaxUint64, true); err != nil {
		t.Fatal(err)
	}
	r.checkIndex(introducers+1+len(fill), reviewPullRequests)

	before := r.requests.manifest().Manifest
	full, branches := readLeaves(t, r.store, repoID, before)
	seq, old := before.GetSeq()+1, fill[len(fill)-1]
	plan = splitPlan(t, full, account, seq, wal.MaxIntroduced)

	// Each commit changes a file, as in the pushes of TestPerfReview.
	trees := strings.Fields(mustGit(t, dir, append([]string{"log", "--no-walk=unsorted", "--format=%T"}, r.next...)...))
	oids := commitsFor(t, dir, old, trees, plan)
	if len(trees) != wal.MaxIntroduced || len(oids) != wal.MaxIntroduced {
		t.Fatalf("%d commits with %d trees, want %d of each", len(oids), len(trees), wal.MaxIntroduced)
	}
	tip := oids[len(oids)-1]

	// The branch already has a record, so the push adds only introducers.
	want, records := refTips(before), reviewRecords(t, r.store, repoID, before)
	want[branch] = tip
	key, err := reviewindex.RefKey([]byte(branch))
	if err != nil {
		t.Fatal(err)
	}
	if records[string(key)] == nil {
		t.Fatalf("the index has no record of %s", branch)
	}
	records[string(key)] = &margitv1.ReviewRecord{Key: key, Seq: seq}
	for _, oid := range oids {
		key, err := reviewindex.IntroducerKey(oid, account)
		if err != nil {
			t.Fatal(err)
		}
		records[string(key)] = &margitv1.ReviewRecord{Key: key, Seq: seq}
	}

	r.proxy, r.purl = startLatencyProxy(t, s3Endpoint(), storeDelay(t))
	r.startPod(r.podFlags...)
	r.warm()
	requests, start := r.proxy.total(), time.Now()
	mustGit(t, dir, "push", "-q", r.url(0, "widgets"), tip+":"+branch)
	took := time.Since(start)
	requests = r.proxy.total() - requests

	after := r.requests.manifest().Manifest
	if after.GetSeq() != seq {
		t.Fatalf("the manifest went from seq %d to %d, want one commit", before.GetSeq(), after.GetSeq())
	}
	if got := refTips(after); !maps.Equal(got, want) {
		t.Fatalf("the manifest has %d refs that differ from the %d expected", len(got), len(want))
	}
	_, entry, err := wal.Read(t.Context(), r.store, signing.NewVerifier(r.store, trustedIDs(t), nil), repoID, r.requests.entryAt(seq))
	if err != nil {
		t.Fatal(err)
	}
	if err := wal.CheckReviewHash(repoID, after, entry); err != nil {
		t.Fatalf("the entry %v", err)
	}
	updates := entry.GetPush().GetUpdates()
	if entry.GetSeq() != seq || entry.GetActorAccountId() != account || entry.GetPush().GetPack() == nil || len(updates) != 1 ||
		string(updates[0].GetRef()) != branch || updates[0].GetOldOid() != old || updates[0].GetNewOid() != tip {
		t.Fatalf("the entry isn't a push of %s from %s to %s with a pack by %s at seq %d: %v", branch, old, tip, account, seq, entry)
	}

	r.checkIndex(introducers+1+len(fill)+len(oids), reviewPullRequests)
	if got := reviewRecords(t, r.store, repoID, after); !sameReviewRecords(got, records) {
		t.Fatalf("the index has %d records that differ from the %d expected, the old ones and an introducer at seq %d for each commit", len(got), len(records), seq)
	}
	split, splitBranches := readLeaves(t, r.store, repoID, after)
	if err := checkSplits(plan, split); err != nil {
		t.Fatal(err)
	}

	t.Logf("store delay %s, %d commits filled the leaves", storeDelay(t), len(fill))
	t.Logf("| New commits | Full leaves split | Leaves before | Leaves after | Branches before | Branches after | Push ms | Store requests |")
	t.Logf("|---|---|---|---|---|---|---|---|")
	t.Logf("| %d | %d | %d | %d | %d | %d | %s | %d |", len(oids), len(plan.commits), len(full), len(split), branches, splitBranches, ms(took), requests)
}
