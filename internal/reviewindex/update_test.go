package reviewindex_test

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// keyLog records the key of each request.
type keyLog struct {
	objectstore.Getter

	mu   sync.Mutex
	keys []string
}

func (l *keyLog) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	l.mu.Lock()
	l.keys = append(l.keys, key)
	l.mu.Unlock()
	return l.Getter.Get(ctx, key, v)
}

const newSeq = treeThrough + 1

func newRefs(keys ...int) []reviewindex.Record {
	records := make([]reviewindex.Record, len(keys))
	for i, k := range keys {
		records[i] = reviewindex.Record{Key: numberedKey(k), Seq: newSeq}
	}
	return records
}

// upload stores nodes under the keys in their references, and fails if one is
// taken or a reference doesn't match its node.
func upload(tb testing.TB, s *fake.Store, nodes []reviewindex.NewNode) {
	tb.Helper()
	for _, n := range nodes {
		sum := sha512.Sum384(n.Bytes)
		if err := reviewindex.CheckRef(n.Ref, idA); err != nil || n.Ref.GetSize() != uint64(len(n.Bytes)) || !bytes.Equal(n.Ref.GetSha384(), sum[:]) {
			tb.Fatalf("reference %v doesn't match its node: %v", n.Ref, err)
		}
		if _, err := s.Put(tb.Context(), n.Ref.GetKey(), bytes.NewReader(n.Bytes), int64(len(n.Bytes)), objectstore.CreateOnly()); err != nil {
			tb.Fatal(err)
		}
	}
}

// wantSeq looks up numberedKey(i) and expects a record with seq, or none if seq
// is 0.
func wantSeq(tb testing.TB, s *fake.Store, root *margitv1.ObjectRef, i int, seq uint64) {
	tb.Helper()
	r, found, err := reviewindex.Lookup(tb.Context(), s, tree(root, newSeq), numberedKey(i))
	if err != nil || found != (seq > 0) || r.Seq != seq {
		tb.Errorf("key %d: got seq %d, %t, %v, want seq %d", i, r.Seq, found, err, seq)
	}
}

// treeSeq is the sequence of numberedKey(i) in the tree of putTree, 0 if it has
// none.
func treeSeq(i int) uint64 {
	if i >= 2 && i <= treeThrough && i%2 == 0 {
		return uint64(i)
	}
	return 0
}

// Records that share a path share its reads and its new nodes, and the old tree
// stays as it was.
func TestUpdateSharedPaths(t *testing.T) {
	for name, tt := range map[string]struct {
		keys []int

		// The nodes on the paths to the keys.
		nodes int
	}{
		"replace one":              {[]int{2}, 3},
		"insert one":               {[]int{3}, 3},
		"same leaf":                {[]int{5, 3, 2, 4}, 3},
		"before the first key":     {[]int{1, 0}, 3},
		"after the last key":       {[]int{treeThrough + 5}, 3},
		"two leaves of a branch":   {[]int{2, 6}, 4},
		"gap between two leaves":   {[]int{5, 6}, 4},
		"gap between two branches": {[]int{121, 122}, 5},
		"both ends":                {[]int{treeThrough + 1, 0}, 5},
	} {
		s := fake.New(nil)
		root := putTree(t, s)[0]
		l := &keyLog{Getter: s}
		records := newRefs(tt.keys...)
		newRoot, nodes, err := reviewindex.Update(t.Context(), l, tree(root, treeThrough), records)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		slices.Sort(l.keys)
		if unique := len(slices.Compact(slices.Clone(l.keys))); len(l.keys) != tt.nodes || unique != tt.nodes {
			t.Errorf("%s: %d requests for %d nodes, want %d", name, len(l.keys), unique, tt.nodes)
		}
		if len(nodes) != tt.nodes || !proto.Equal(nodes[len(nodes)-1].Ref, newRoot) {
			t.Errorf("%s: %d new nodes, want %d with the root last", name, len(nodes), tt.nodes)
		}
		if !slices.EqualFunc(records, tt.keys, func(r reviewindex.Record, k int) bool { return bytes.Equal(r.Key, numberedKey(k)) }) {
			t.Errorf("%s: the caller's records changed", name)
		}

		upload(t, s, nodes)
		for i := range treeThrough + 10 {
			want := treeSeq(i)
			wantSeq(t, s, root, i, want)
			if slices.Contains(tt.keys, i) {
				want = newSeq
			}
			wantSeq(t, s, newRoot, i, want)
		}
	}
}

// Alice introduces a commit at seq 3, someone deletes its branch, and Alice
// introduces it again at seq 5. Her record keeps seq 3. Every other record of the
// second push gets seq 5, including Bob's for the same commit.
func TestUpdateKeepsFirstIntroducer(t *testing.T) {
	alice := made(reviewindex.IntroducerKey(oid, idA)).key
	bob := made(reviewindex.IntroducerKey(oid, idB)).key
	unattributed := made(reviewindex.IntroducerKey(oid, reviewindex.Unattributed)).key
	otherCommit := made(reviewindex.IntroducerKey(strings.Repeat("a", 40), idA)).key
	withdrawal := made(reviewindex.WithdrawalKey(idA, idB, idC)).key

	s := fake.New(nil)
	old := putNode(t, s, leaf(
		record(alice, 3, ""),
		record(unattributed, 2, ""),
		record(refKey1, 4, ""),
		record(withdrawal, 4, "old"),
	))
	records := []reviewindex.Record{
		{Key: withdrawal, Seq: 5, UncheckedValue: []byte("new")},
		{Key: refKey1, Seq: 5},
		{Key: otherCommit, Seq: 5},
		{Key: bob, Seq: 5},
		{Key: alice, Seq: 5},
	}
	l := &keyLog{Getter: s}
	root, nodes, err := reviewindex.Update(t.Context(), l, tree(old, 4), records)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.keys) != 1 {
		t.Errorf("%d requests, want 1", len(l.keys))
	}
	for _, r := range records {
		if r.Seq != 5 {
			t.Errorf("the caller's record %q changed to seq %d", r.Key, r.Seq)
		}
	}

	upload(t, s, nodes)
	for name, tt := range map[string]struct {
		key   []byte
		seq   uint64
		value string
	}{
		"same account":     {alice, 3, ""},
		"not in the batch": {unattributed, 2, ""},
		"other account":    {bob, 5, ""},
		"other commit":     {otherCommit, 5, ""},
		"ref":              {refKey1, 5, ""},
		"withdrawal":       {withdrawal, 5, "new"},
	} {
		r, found, err := reviewindex.Lookup(t.Context(), s, tree(root, 5), tt.key)
		if err != nil || !found || r.Seq != tt.seq || string(r.UncheckedValue) != tt.value {
			t.Errorf("%s: got seq %d, value %q, %t, %v, want seq %d, value %q", name, r.Seq, r.UncheckedValue, found, err, tt.seq, tt.value)
		}
	}

	// A known introducer is checked like a new one.
	for name, tt := range map[string]struct {
		records []reviewindex.Record
		want    error
	}{
		"given twice":  {[]reviewindex.Record{{Key: alice, Seq: 5}, {Key: alice, Seq: 5}}, reviewindex.ErrKey},
		"first seq":    {[]reviewindex.Record{{Key: alice, Seq: 3}}, reviewindex.ErrNode},
		"without seq":  {[]reviewindex.Record{{Key: alice}}, reviewindex.ErrNode},
		"with a value": {[]reviewindex.Record{{Key: alice, Seq: 5, UncheckedValue: []byte("x")}}, reviewindex.ErrNode},
	} {
		if _, _, err := reviewindex.Update(t.Context(), s, tree(old, 4), tt.records); !errors.Is(err, tt.want) {
			t.Errorf("%s: got %v, want %v", name, err, tt.want)
		}
	}
}

// A registration never changes, not even to the same values. A batch that would
// replace one changes nothing, whatever else it holds.
func TestUpdateRegistered(t *testing.T) {
	s := fake.New(nil)
	register := func(versionID string, seq uint64, v *margitv1.ReviewVersion) reviewindex.Record {
		t.Helper()
		r, err := reviewindex.VersionRecord(idC, versionID, seq, v)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	open := func(p *margitv1.ReviewPullRequest) reviewindex.Record {
		t.Helper()
		r, err := reviewindex.PullRequestRecord(idC, p)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	update := func(root *margitv1.ObjectRef, through uint64, records ...reviewindex.Record) *margitv1.ObjectRef {
		t.Helper()
		root, nodes, err := reviewindex.Update(t.Context(), s, tree(root, through), records)
		if err != nil {
			t.Fatal(err)
		}
		upload(t, s, nodes)
		return root
	}
	pr, first := open(pullRequest()), register(idB, newSeq, version())
	root := update(putTree(t, s)[0], treeThrough, pr, first)

	otherPR, otherVersion := pullRequest(), version()
	otherPR.OpenerAccountId = idB
	otherVersion.SourceOid = oid3
	for name, r := range map[string]reviewindex.Record{
		"same pull request":  pr,
		"other pull request": open(otherPR),
		"same version":       register(idB, newSeq+1, version()),
		"other version":      register(idB, newSeq+1, otherVersion),
	} {
		for _, records := range [][]reviewindex.Record{
			{r},
			{{Key: numberedKey(2), Seq: newSeq + 1}, register(idA, newSeq+1, version()), r},
		} {
			got, nodes, err := reviewindex.Update(t.Context(), s, tree(root, newSeq), records)
			if got != nil || nodes != nil || !errors.Is(err, reviewindex.ErrRegistered) {
				t.Errorf("%s in a batch of %d: got %v, %d nodes, %v, want ErrRegistered", name, len(records), got, len(nodes), err)
			}
		}
	}

	// A later version and a moved ref leave the registration as it is.
	second := register(idA, newSeq+1, otherVersion)
	ref := reviewindex.Record{Key: numberedKey(2), Seq: newSeq + 1}
	root = update(root, newSeq, second, ref)
	for name, want := range map[string]reviewindex.Record{
		"pull request":   pr,
		"first version":  first,
		"second version": second,
		"moved ref":      ref,
		"other ref":      {Key: numberedKey(4), Seq: 4},
	} {
		r, found, err := reviewindex.Lookup(t.Context(), s, tree(root, newSeq+1), want.Key)
		if err != nil || !found || r.Seq != want.Seq || !bytes.Equal(r.UncheckedValue, want.UncheckedValue) {
			t.Errorf("%s: got %+v, %t, %v, want %+v", name, r, found, err, want)
		}
	}
}

func TestUpdateNothing(t *testing.T) {
	l := &keyLog{Getter: fake.New(nil)}
	root := &margitv1.ObjectRef{Key: nodePrefix + idB}
	got, nodes, err := reviewindex.Update(t.Context(), l, tree(root, 1), nil)
	if got != root || nodes != nil || err != nil || len(l.keys) != 0 {
		t.Errorf("got %v, %d nodes, %v after %d requests", got, len(nodes), err, len(l.keys))
	}
}

// One batch can add more than one level.
func TestUpdateGrowsRoot(t *testing.T) {
	s := fake.New(nil)
	empty := putNode(t, s, leaf())
	const count = 20_000
	records := refRecords(count)
	for i := range records {
		records[i].Seq = 2
	}
	root, nodes, err := reviewindex.Update(t.Context(), s, tree(empty, 1), records)
	if err != nil {
		t.Fatal(err)
	}
	top, err := reviewindex.DecodeRoot(nodes[len(nodes)-1].Bytes, idA)
	if err != nil || top.Level != 2 {
		t.Fatalf("root = %+v, %v, want level 2", top, err)
	}

	// The new nodes hold every record once, in order.
	var got int
	for _, n := range nodes {
		m := &margitv1.ReviewNode{}
		if err := proto.Unmarshal(n.Bytes, m); err != nil {
			t.Fatal(err)
		}
		for _, r := range m.GetRecords() {
			if !bytes.Equal(r.GetKey(), numberedKey(got)) {
				t.Fatalf("record %d has another key", got)
			}
			got++
		}
	}
	if got != count {
		t.Errorf("new nodes hold %d records, want %d", got, count)
	}

	upload(t, s, nodes)
	for i := 0; i < count; i += 97 {
		wantSeq(t, s, root, i, 2)
	}
	wantSeq(t, s, root, count, 0)
}

// putFullPath stores a tree of the given level whose last path has only full
// nodes, and returns its root and a key after every other. The other nodes don't
// exist, so reading one fails.
func putFullPath(tb testing.TB, s *fake.Store, level int) (*margitv1.ObjectRef, []byte) {
	tb.Helper()
	all := largestChildren(tb, 1000)
	for _, c := range all {
		// The sizes of split nodes encode in one byte less than the largest one.
		c.Node.Size = 8 << 10
	}
	fanout := 1
	for ; len(pack(tb, root(1, nil, all[:fanout+1]))) == 1; fanout++ {
	}

	// The last first key of each branch is the first key of the node below it.
	start := level * (fanout - 1)
	l := leaf()
	for i := range 4 {
		l.Records = append(l.Records, record(operationKey(tb, start+i), 1, strings.Repeat("x", 3950)))
	}
	ref := putNode(tb, s, l)
	for n := 1; n <= level; n++ {
		start -= fanout - 1
		children := all[start : start+fanout]
		children[fanout-1] = &margitv1.ReviewChild{FirstKey: children[fanout-1].GetFirstKey(), Node: ref}
		ref = putNode(tb, s, &margitv1.ReviewNode{SchemaVersion: 1, RepoId: idA, Level: uint64(n), Children: children})
	}
	return ref, operationKey(tb, level*(fanout-1)+4)
}

// A split goes up through full branches, and is refused where it needs level 9.
func TestUpdateLevelLimit(t *testing.T) {
	for _, level := range []int{7, 8} {
		s := fake.New(nil)
		root, key := putFullPath(t, s, level)
		update := func(size int) (*margitv1.ObjectRef, []reviewindex.NewNode, error) {
			return reviewindex.Update(t.Context(), s, tree(root, 1), []reviewindex.Record{{Key: key, Seq: 2, UncheckedValue: make([]byte, size)}})
		}

		// The full leaf still takes a small record.
		if _, nodes, err := update(1); err != nil || len(nodes) != level+1 {
			t.Errorf("level %d: small record gives %d nodes, %v, want %d", level, len(nodes), err, level+1)
		}

		newRoot, nodes, err := update(3950)
		if level == 8 {
			if newRoot != nil || nodes != nil || !errors.Is(err, reviewindex.ErrNode) {
				t.Errorf("level 8: got %v, %d nodes, %v, want ErrNode", newRoot, len(nodes), err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		// Two parts at each of the eight levels, and a new root.
		if len(nodes) != 17 {
			t.Errorf("level 7: %d new nodes, want 17", len(nodes))
		}
		upload(t, s, nodes)
		if r, found, err := reviewindex.Lookup(t.Context(), s, tree(newRoot, 2), key); err != nil || !found || r.Seq != 2 {
			t.Errorf("level 7: got %+v, %t, %v", r, found, err)
		}
	}
}

func TestUpdateInvalidInput(t *testing.T) {
	s := fake.New(nil)
	good := putNode(t, s, leaf(refRecord(refKey1)))
	one := []reviewindex.Record{{Key: refKey2, Seq: 2}}
	pullRequest := made(reviewindex.PullRequestKey(idA)).key
	for name, tt := range map[string]struct {
		repo    string
		root    *margitv1.ObjectRef
		through uint64
		records []reviewindex.Record
		want    error
		gets    int
	}{
		"no root":            {idA, nil, 1, one, reviewindex.ErrNode, 0},
		"other repository":   {idB, good, 1, one, reviewindex.ErrNode, 0},
		"no through_seq":     {idA, good, 0, []reviewindex.Record{{Key: refKey2, Seq: 1}}, reviewindex.ErrNode, 0},
		"malformed key":      {idA, good, 1, []reviewindex.Record{{Key: refKey1[:48], Seq: 2}}, reviewindex.ErrKey, 0},
		"key given twice":    {idA, good, 1, []reviewindex.Record{one[0], {Key: refKey1, Seq: 2}, one[0]}, reviewindex.ErrKey, 0},
		"earlier seq":        {idA, good, 1, []reviewindex.Record{{Key: refKey2, Seq: 1}}, reviewindex.ErrNode, 0},
		"later seq":          {idA, good, 1, []reviewindex.Record{{Key: refKey2, Seq: 3}}, reviewindex.ErrNode, 0},
		"no seq left":        {idA, good, math.MaxUint64, one, reviewindex.ErrNode, 0},
		"no seq left for pr": {idA, good, math.MaxUint64, []reviewindex.Record{{Key: pullRequest, UncheckedValue: []byte("x")}}, reviewindex.ErrNode, 0},
		"ref without seq":    {idA, good, 1, []reviewindex.Record{{Key: refKey2}}, reviewindex.ErrNode, 1},
		"record over 4 KiB":  {idA, good, 1, []reviewindex.Record{{Key: pullRequest, UncheckedValue: make([]byte, 4<<10)}}, reviewindex.ErrNode, 1},
		"record sans value":  {idA, good, 1, []reviewindex.Record{{Key: pullRequest}}, reviewindex.ErrNode, 1},
		"value not expected": {idA, good, 1, []reviewindex.Record{{Key: refKey2, Seq: 2, UncheckedValue: []byte("x")}}, reviewindex.ErrNode, 1},
	} {
		l := &keyLog{Getter: s}
		tr := tree(tt.root, tt.through)
		tr.RepoID = tt.repo
		root, nodes, err := reviewindex.Update(t.Context(), l, tr, tt.records)
		if root != nil || nodes != nil || !errors.Is(err, tt.want) {
			t.Errorf("%s: got %v, %d nodes, %v, want %v", name, root, len(nodes), err, tt.want)
		}
		if len(l.keys) != tt.gets {
			t.Errorf("%s: %d requests, want %d", name, len(l.keys), tt.gets)
		}
	}
}

// One damaged node on any path fails the whole batch.
func TestUpdateDamagedNode(t *testing.T) {
	errStore := errors.New("store is down")
	for name, tt := range map[string]struct {
		fault fake.Fault
		want  error
	}{
		"missing":     {fake.Fail(objectstore.ErrNotFound), objectstore.ErrNotFound},
		"unavailable": {fake.Fail(errStore), errStore},
		"cut short":   {fake.Truncate(10), reviewindex.ErrNode},
		"flipped":     {fake.Corrupt(), reviewindex.ErrNode},
	} {
		for depth := range 3 {
			s := fake.New(nil)
			path := putTree(t, s)
			s.Add(fake.Rule{Op: fake.OpGet, Key: path[depth].GetKey(), Fault: tt.fault})
			root, nodes, err := reviewindex.Update(t.Context(), s, tree(path[0], treeThrough), newRefs(3, 7, treeThrough))
			if root != nil || nodes != nil || !errors.Is(err, tt.want) {
				t.Errorf("%s at depth %d: got %v, %d nodes, %v, want %v", name, depth, root, len(nodes), err, tt.want)
			}
		}
	}

	// These objects match the digests in their references.
	s := fake.New(nil)
	over := func(child *margitv1.ReviewNode) *margitv1.ObjectRef {
		top := branch(1, refKey1)
		top.GetChildren()[0].Node = putNode(t, s, child)
		return putNode(t, s, top)
	}
	for name, ref := range map[string]*margitv1.ObjectRef{
		"root past through_seq": putNode(t, s, leaf(record(refKey1, 2, ""))),
		"leaf past through_seq": over(leaf(record(refKey1, 2, ""))),
		"other first key":       over(leaf(refRecord(refKey2))),
		"wrong level":           over(branch(1, refKey1)),
	} {
		root, nodes, err := reviewindex.Update(t.Context(), s, tree(ref, 1), []reviewindex.Record{{Key: refKey1, Seq: 2}})
		if root != nil || nodes != nil || !errors.Is(err, reviewindex.ErrNode) {
			t.Errorf("%s: got %v, %d nodes, %v, want ErrNode", name, root, len(nodes), err)
		}
	}
}

// gate holds each request until open is called. It ignores ctx, so a request
// after a cancellation still counts.
type gate struct {
	objectstore.Getter

	mu      sync.Mutex
	total   int
	waiting []chan struct{}
}

func (g *gate) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	c := make(chan struct{})
	g.mu.Lock()
	g.total++
	g.waiting = append(g.waiting, c)
	g.mu.Unlock()
	<-c
	return g.Getter.Get(context.WithoutCancel(ctx), key, v)
}

// held returns how many requests wait at the gate, and how many ever arrived.
func (g *gate) held() (waiting, total int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.waiting), g.total
}

// open lets the waiting requests go, but no later ones.
func (g *gate) open() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, c := range g.waiting {
		close(c)
	}
	g.waiting = nil
}

// startUpdate changes all 60 leaves of the tree of putTree behind a gate. The
// result arrives in the returned channel.
func startUpdate(ctx context.Context, t *testing.T) (*gate, <-chan error) {
	t.Helper()
	s := fake.New(nil)
	root := putTree(t, s)[0]
	var keys []int
	for i := 3; i <= treeThrough; i += 4 {
		keys = append(keys, i)
	}
	g := &gate{Getter: s}
	done := make(chan error, 1)
	go func() {
		newRoot, nodes, err := reviewindex.Update(ctx, g, tree(root, treeThrough), newRefs(keys...))
		if err != nil && (newRoot != nil || nodes != nil) {
			t.Errorf("got %v and %d nodes with error %v", newRoot, len(nodes), err)
		}
		done <- err
	}()
	return g, done
}

// The 60 leaves need more than the 32 requests that may run at a time. Each
// request is held until no goroutine can go on, so the peak is exact.
func TestUpdateConcurrency(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g, done := startUpdate(t.Context(), t)
		var peak int
		for {
			synctest.Wait()
			waiting, _ := g.held()
			if waiting == 0 {
				break
			}
			peak = max(peak, waiting)
			g.open()
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if _, total := g.held(); total != 63 || peak != 32 {
			t.Errorf("%d requests with a peak of %d, want 63 with a peak of 32", total, peak)
		}
	})
}

// After a cancellation, the requests in progress end and no other starts.
func TestUpdateCanceled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		g, done := startUpdate(ctx, t)

		// The root, then the two branches.
		for range 2 {
			synctest.Wait()
			g.open()
		}
		synctest.Wait()
		waiting, before := g.held()
		cancel()
		g.open()
		synctest.Wait()
		left, total := g.held()
		if waiting != 32 || left != 0 || total != before {
			t.Errorf("%d requests at the cancellation, then %d more", waiting, total-before)
		}

		// Lets an update that did go on end.
		for left > 0 {
			g.open()
			synctest.Wait()
			left, _ = g.held()
		}
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("got %v, want context.Canceled", err)
		}
	})
}
