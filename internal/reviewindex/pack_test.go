package reviewindex_test

import (
	"bytes"
	"crypto/sha512"
	"errors"
	"math"
	"runtime"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// operationKey returns a key of the largest size that sorts by i.
func operationKey(tb testing.TB, i int) []byte {
	tb.Helper()
	const digits = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	id := idA[:23] + string([]byte{digits[i>>10&31], digits[i>>5&31], digits[i&31]})
	key, err := reviewindex.ForgeOperationKey(strings.Repeat("z", 64), id)
	if err != nil {
		tb.Fatal(err)
	}
	return key
}

func refRecords(n int) []reviewindex.Record {
	records := make([]reviewindex.Record, n)
	for i := range records {
		records[i] = reviewindex.Record{Key: numberedKey(i), Seq: 1}
	}
	return records
}

// largestChildren returns n children with keys and references of the largest
// size.
func largestChildren(tb testing.TB, n int) []*margitv1.ReviewChild {
	tb.Helper()
	children := make([]*margitv1.ReviewChild, n)
	for i := range children {
		children[i] = &margitv1.ReviewChild{
			FirstKey: operationKey(tb, i),
			Node:     &margitv1.ObjectRef{Key: nodePrefix + idB, Size: 16 << 10, Sha384: make([]byte, 48)},
		}
	}
	return children
}

func root(level uint64, records []reviewindex.Record, children []*margitv1.ReviewChild) *reviewindex.Node {
	n := reviewindex.NewRoot(idA)
	n.Level, n.Records, n.Children = level, records, children
	return n
}

func pack(tb testing.TB, n *reviewindex.Node) []reviewindex.PackedNode {
	tb.Helper()
	parts, err := n.Pack()
	if err != nil {
		tb.Fatal(err)
	}
	return parts
}

// parent returns a root above parts, as a reader decodes it.
func parent(tb testing.TB, level uint64, parts []reviewindex.PackedNode) *reviewindex.Node {
	tb.Helper()
	children := make([]*margitv1.ReviewChild, len(parts))
	for i, p := range parts {
		sum := sha512.Sum384(p.Bytes)
		children[i] = &margitv1.ReviewChild{
			FirstKey: p.FirstKey,
			Node:     &margitv1.ObjectRef{Key: nodePrefix + idB, Size: uint64(len(p.Bytes)), Sha384: sum[:]},
		}
	}
	top := pack(tb, root(level, nil, children))
	if len(top) != 1 {
		tb.Fatalf("root has %d parts", len(top))
	}
	n, err := reviewindex.DecodeRoot(top[0].Bytes, idA)
	if err != nil {
		tb.Fatal(err)
	}
	return n
}

// decodeParts decodes each part as a reader does, below a root of its own.
func decodeParts(tb testing.TB, level uint64, parts []reviewindex.PackedNode) []*reviewindex.Node {
	tb.Helper()
	top := parent(tb, level+1, parts)
	nodes := make([]*reviewindex.Node, len(parts))
	for i, p := range parts {
		n, err := top.DecodeChild(i, p.Bytes)
		if err != nil {
			tb.Fatalf("part %d: %v", i, err)
		}
		nodes[i] = n
	}
	return nodes
}

func TestPackOne(t *testing.T) {
	empty := pack(t, reviewindex.NewRoot(idA))
	if len(empty) != 1 || empty[0].FirstKey != nil || !bytes.Equal(empty[0].Bytes, encode(t, leaf())) {
		t.Errorf("empty leaf = %+v", empty)
	}

	pullRequest := made(reviewindex.PullRequestKey(idA)).key
	want := encode(t, leaf(record(refKey1, 7, ""), record(pullRequest, 0, "opaque")))
	n, err := reviewindex.DecodeRoot(want, idA)
	if err != nil {
		t.Fatal(err)
	}
	if got := pack(t, n); len(got) != 1 || !bytes.Equal(got[0].FirstKey, refKey1) || !bytes.Equal(got[0].Bytes, want) {
		t.Errorf("leaf = %+v", got)
	}

	// A root can have fewer children than any other branch, at any level.
	for _, level := range []uint64{1, 8} {
		want := branch(level, refKey1)
		if got := pack(t, root(level, nil, want.GetChildren())); len(got) != 1 || !bytes.Equal(got[0].Bytes, encode(t, want)) {
			t.Errorf("branch of level %d = %+v", level, got)
		}
	}
}

func TestPackSizeLimit(t *testing.T) {
	n := leaf()
	for i := range 5 {
		n.Records = append(n.Records, record(operationKey(t, i), 1, strings.Repeat("x", 3150)))
	}
	last := n.GetRecords()[4]
	last.Value = append(last.Value, bytes.Repeat([]byte("x"), 16<<10-proto.Size(n))...)

	full := decodeRoot(t, n)
	if got := pack(t, full); len(got) != 1 || len(got[0].Bytes) != 16<<10 {
		t.Fatalf("full node has %d parts", len(got))
	}
	full.Records[4].UncheckedValue = append(full.Records[4].UncheckedValue, 'x')
	if got := decodeParts(t, 0, pack(t, full)); len(got) != 2 {
		t.Errorf("node of 16,385 bytes has %d parts, want 2", len(got))
	}
}

// Every part is valid below a root, and together they hold the same records.
func TestPackManyRecords(t *testing.T) {
	want := refRecords(5000)
	var got []reviewindex.Record
	parts := pack(t, root(0, want, nil))
	for i, n := range decodeParts(t, 0, parts) {
		if len(parts[i].Bytes) < 8000 {
			t.Errorf("part %d has only %d bytes", i, len(parts[i].Bytes))
		}
		got = append(got, n.Records...)
	}
	if !slices.EqualFunc(got, want, func(a, b reviewindex.Record) bool {
		return bytes.Equal(a.Key, b.Key) && a.Seq == b.Seq && len(a.UncheckedValue) == 0
	}) {
		t.Errorf("parts hold %d records, want the %d packed ones", len(got), len(want))
	}
}

// The cut goes by size, so it isn't at the middle record.
func TestPackSplitsBySize(t *testing.T) {
	// A record of 4,096 bytes, the most that one can have.
	large := reviewindex.Record{Seq: 1, UncheckedValue: make([]byte, 4<<10-99)}
	large.Key = operationKey(t, 0)
	if got := proto.Size(record(large.Key, 1, string(large.UncheckedValue))); got != 4<<10 {
		t.Fatalf("record has %d bytes", got)
	}

	for name, largeFirst := range map[string]bool{"large first": true, "large last": false} {
		records := make([]reviewindex.Record, 0, 104)
		for i := range 104 {
			r := reviewindex.Record{Key: operationKey(t, i), Seq: 1, UncheckedValue: []byte("x")}
			if largeFirst && i < 4 || !largeFirst && i >= 100 {
				r.UncheckedValue = large.UncheckedValue
			}
			records = append(records, r)
		}
		parts := pack(t, root(0, records, nil))
		if len(parts) != 2 {
			t.Fatalf("%s: %d parts, want 2", name, len(parts))
		}
		decodeParts(t, 0, parts)
		if diff := len(parts[0].Bytes) - len(parts[1].Bytes); max(diff, -diff) > 4<<10+3 {
			t.Errorf("%s: parts of %d and %d bytes", name, len(parts[0].Bytes), len(parts[1].Bytes))
		}
	}
}

// Children of the largest size leave the fewest in each part.
func TestPackBranchFanout(t *testing.T) {
	limit := 1
	for ; len(pack(t, root(1, nil, largestChildren(t, limit+1)))) == 1; limit++ {
	}
	for _, n := range []int{limit + 1, 2*limit + 1, 1000} {
		total := 0
		for i, p := range decodeParts(t, 1, pack(t, root(1, nil, largestChildren(t, n)))) {
			total += len(p.Children)
			if len(p.Children) < 30 {
				t.Errorf("%d children: part %d has %d", n, i, len(p.Children))
			}
		}
		if total != n {
			t.Errorf("parts hold %d children, want %d", total, n)
		}
	}
}

func TestPackLevelLimit(t *testing.T) {
	children := largestChildren(t, 100)
	if got := pack(t, root(7, nil, children)); len(got) != 2 {
		t.Errorf("level 7 has %d parts, want 2", len(got))
	}
	pack(t, root(8, nil, children[:30]))
	for name, n := range map[string]*reviewindex.Node{
		"split at level 8": root(8, nil, children),
		"level 9":          root(9, nil, children[:30]),
		"split at level 9": root(9, nil, children),
		"highest level":    root(math.MaxUint64, nil, children),
	} {
		if got, err := n.Pack(); got != nil || !errors.Is(err, reviewindex.ErrNode) {
			t.Errorf("%s: got %d parts, %v, want ErrNode", name, len(got), err)
		}
	}
}

// A decoded node keeps the range and the rules of its place in the tree.
func TestPackChild(t *testing.T) {
	top := decodeRoot(t, branch(1, refKey1, refKey3))
	child := func(records ...*margitv1.ReviewRecord) *reviewindex.Node {
		n, err := top.DecodeChild(0, encode(t, leaf(records...)))
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	n := child(refRecord(refKey1))
	n.Records = append(n.Records, reviewindex.Record{Key: refKey2, Seq: 2})
	pack(t, n)
	for name, records := range map[string][]reviewindex.Record{
		"empty leaf":         nil,
		"at the next child":  {{Key: refKey1, Seq: 1}, {Key: refKey3, Seq: 1}},
		"split past the end": append(refRecords(1000), reviewindex.Record{Key: refKey3, Seq: 1}),
	} {
		n := child(refRecord(refKey1))
		n.Records = records
		if got, err := n.Pack(); got != nil || !errors.Is(err, reviewindex.ErrNode) {
			t.Errorf("%s: got %d parts, %v, want ErrNode", name, len(got), err)
		}
	}

	b, err := decodeRoot(t, branch(2, refKey1)).DecodeChild(0, encode(t, branch(1, refKeys(refKey1, 30)...)))
	if err != nil {
		t.Fatal(err)
	}
	pack(t, b)
	b.Children = b.Children[:29]
	if got, err := b.Pack(); got != nil || !errors.Is(err, reviewindex.ErrNode) {
		t.Errorf("29 children: got %d parts, %v, want ErrNode", len(got), err)
	}
}

func TestPackInvalid(t *testing.T) {
	const secret = "S3CRET"
	unknown := protowire.AppendVarint(protowire.AppendTag(nil, 99, protowire.VarintType), 1)
	change := func(f func(*margitv1.ReviewChild)) *reviewindex.Node {
		children := largestChildren(t, 100)
		f(children[70])
		return root(1, nil, children)
	}

	// Equal keys on both sides of the cut are each valid in their own part.
	equal := refRecords(400)
	cut := len(decodeParts(t, 0, pack(t, root(0, equal, nil)))[0].Records)
	equal[cut].Key = equal[cut-1].Key

	unsorted := refRecords(1000)
	slices.Reverse(unsorted)
	largeRecord := func(size int) *reviewindex.Node {
		return root(0, append(refRecords(2), reviewindex.Record{Key: operationKey(t, 0), Seq: 1, UncheckedValue: make([]byte, size)}), nil)
	}

	badRepo := reviewindex.NewRoot(secret)
	notUTF8 := reviewindex.NewRoot(secret + "\xff")
	for name, n := range map[string]*reviewindex.Node{
		"zero node":                {},
		"invalid repository":       badRepo,
		"repository not UTF-8":     notUTF8,
		"leaf with children":       root(0, nil, branch(1, refKey1).GetChildren()),
		"full leaf with children":  root(0, refRecords(1000), branch(1, refKey1).GetChildren()),
		"branch with records":      root(1, refRecords(1), branch(1, refKey1).GetChildren()),
		"full branch with records": root(1, refRecords(1), largestChildren(t, 100)),
		"empty branch":             root(1, nil, nil),
		"equal keys at the cut":    root(0, equal, nil),
		"unsorted":                 root(0, unsorted, nil),
		"record over 4 KiB":        largeRecord(4 << 10),
		"record over 16 KiB":       largeRecord(16 << 10),
		"invalid key":              root(0, []reviewindex.Record{{Key: []byte(secret), Seq: 1}}, nil),
		"ref without sequence":     root(0, []reviewindex.Record{{Key: refKey1}}, nil),
		"nil child":                root(1, nil, []*margitv1.ReviewChild{nil}),
		"child without node":       change(func(c *margitv1.ReviewChild) { c.Node = nil }),
		"other repository's node":  change(func(c *margitv1.ReviewChild) { c.Node.Key = "repos/" + idB + "/review/" + idC }),
		"unknown field":            change(func(c *margitv1.ReviewChild) { c.ProtoReflect().SetUnknown(unknown) }),
	} {
		got, err := n.Pack()
		if got != nil || !errors.Is(err, reviewindex.ErrNode) {
			t.Errorf("%s: got %d parts, %v, want ErrNode", name, len(got), err)
			continue
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("%s: error repeats its input: %v", name, err)
		}
	}
}

// A key before the range of a node belongs to the sibling before it. Taking it
// would lower the node's first key and hide that sibling's later records.
func TestPackLowerBound(t *testing.T) {
	key := func(i int) []byte { return operationKey(t, i) }
	records := func(keys ...int) []reviewindex.Record {
		rs := make([]reviewindex.Record, len(keys))
		for i, k := range keys {
			rs[i] = reviewindex.Record{Key: key(k), Seq: 1, UncheckedValue: []byte("x")}
		}
		return rs
	}
	left := pack(t, root(0, records(10, 30), nil))[0]
	right := pack(t, root(0, records(50), nil))[0]
	top := parent(t, 1, []reviewindex.PackedNode{left, right})
	decodeChild := func(n *reviewindex.Node, i int, b []byte) *reviewindex.Node {
		t.Helper()
		c, err := n.DecodeChild(i, b)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	refused := func(name string, n *reviewindex.Node) {
		t.Helper()
		if got, err := n.Pack(); got != nil || !errors.Is(err, reviewindex.ErrNode) {
			t.Errorf("%s: got %d parts, %v, want ErrNode", name, len(got), err)
		}
	}

	n := decodeChild(top, 1, right.Bytes)
	n.Records = records(20, 50)
	refused("key of the first leaf", n)
	n.Records = nil
	for i := 20; i < 1000; i++ {
		n.Records = append(n.Records, records(i)...)
	}
	refused("key of the first leaf in a split", n)
	n.Records = records(50, 60)
	pack(t, n)
	n.Records = records(60)
	pack(t, n)

	// Changing the parent in place moves neither end of a decoded child.
	first := decodeChild(top, 0, left.Bytes)
	copy(top.Children[1].GetFirstKey(), key(20))
	n.Records = records(20, 50)
	refused("key of the first leaf after a change to the parent", n)
	first.Records = records(10, 30, 40)
	pack(t, first)
	copy(top.Children[1].GetFirstKey(), key(50))

	// The first leaf has no lower bound, and every record is still found after
	// its parent takes the new first key.
	first.Records = records(5, 10, 30)
	lowered := pack(t, first)[0]
	s := fake.New(nil)
	for i, p := range []reviewindex.PackedNode{lowered, right} {
		top.Children[i] = &margitv1.ReviewChild{FirstKey: p.FirstKey, Node: putBytes(t, s, p.Bytes)}
	}
	ref := putBytes(t, s, pack(t, top)[0].Bytes)
	for _, i := range []int{5, 10, 30, 50} {
		if _, found, err := reviewindex.Lookup(t.Context(), s, tree(ref, 1), key(i)); err != nil || !found {
			t.Errorf("lookup of %d = %t, %v", i, found, err)
		}
	}

	// A first child has the lower bound of its parent.
	all := largestChildren(t, 100)
	branches := []reviewindex.PackedNode{
		pack(t, root(1, nil, all[10:40]))[0],
		pack(t, root(1, nil, all[50:80]))[0],
	}
	upper := parent(t, 2, branches)
	leaf50 := pack(t, root(0, records(50), nil))[0].Bytes
	inner := decodeChild(decodeChild(upper, 1, branches[1].Bytes), 0, leaf50)
	inner.Records = records(45, 50)
	refused("first leaf of the second branch", inner)
	b := decodeChild(upper, 1, branches[1].Bytes)
	b.Children = all[45:80]
	refused("second branch", b)

	leaf10 := pack(t, root(0, records(10), nil))[0].Bytes
	inner = decodeChild(decodeChild(upper, 0, branches[0].Bytes), 0, leaf10)
	inner.Records = records(5, 10)
	pack(t, inner)
	b = decodeChild(upper, 0, branches[0].Bytes)
	b.Children = all[5:40]
	pack(t, b)
}

// An oversized item is refused before anything allocates its encoded form.
func TestPackOversizedAllocation(t *testing.T) {
	const size = 32 << 20
	child := largestChildren(t, 1)
	child[0].FirstKey = make([]byte, size)
	for name, n := range map[string]*reviewindex.Node{
		"record": root(0, append(refRecords(2), reviewindex.Record{Key: operationKey(t, 0), Seq: 1, UncheckedValue: make([]byte, size)}), nil),
		"child":  root(1, nil, child),
	} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		got, err := n.Pack()
		runtime.ReadMemStats(&after)
		if got != nil || !errors.Is(err, reviewindex.ErrNode) {
			t.Errorf("%s: got %d parts, %v, want ErrNode", name, len(got), err)
		}
		if n := after.TotalAlloc - before.TotalAlloc; n > size/8 {
			t.Errorf("%s: allocated %d bytes", name, n)
		}
	}
}
