package reviewindex_test

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const nodePrefix = "repos/" + idA + "/review/"

var (
	refKey1 = []byte("\x02" + strings.Repeat("a", 48))
	refKey2 = []byte("\x02" + strings.Repeat("b", 48))
	refKey3 = []byte("\x02" + strings.Repeat("c", 48))
)

func leaf(records ...*margitv1.ReviewRecord) *margitv1.ReviewNode {
	return &margitv1.ReviewNode{SchemaVersion: 1, RepoId: idA, Records: records}
}

func record(key []byte, seq uint64, value string) *margitv1.ReviewRecord {
	return &margitv1.ReviewRecord{Key: key, Seq: seq, Value: []byte(value)}
}

func refRecord(key []byte) *margitv1.ReviewRecord { return record(key, 1, "") }

// refKeys returns n ref keys in order. The first is first, and the others differ
// from it only in the last byte.
func refKeys(first []byte, n int) [][]byte {
	keys := make([][]byte, n)
	for i := range keys {
		keys[i] = bytes.Clone(first)
		keys[i][len(first)-1] += byte(i)
	}
	return keys
}

func branch(level uint64, firstKeys ...[]byte) *margitv1.ReviewNode {
	n := &margitv1.ReviewNode{SchemaVersion: 1, RepoId: idA, Level: level}
	for _, key := range firstKeys {
		n.Children = append(n.Children, &margitv1.ReviewChild{
			FirstKey: key,
			Node:     &margitv1.ObjectRef{Key: nodePrefix + idB, Size: 100, Sha384: make([]byte, 48)},
		})
	}
	return n
}

func encode(tb testing.TB, n *margitv1.ReviewNode) []byte {
	tb.Helper()
	b, err := proto.Marshal(n)
	if err != nil {
		tb.Fatal(err)
	}
	return b
}

func decodeRoot(tb testing.TB, n *margitv1.ReviewNode) *reviewindex.Node {
	tb.Helper()
	got, err := reviewindex.DecodeRoot(encode(tb, n), idA)
	if err != nil {
		tb.Fatal(err)
	}
	return got
}

func TestDecodeRoot(t *testing.T) {
	pullRequest := made(reviewindex.PullRequestKey(idA)).key
	n := decodeRoot(t, leaf(record(refKey1, math.MaxUint64, ""), record(pullRequest, 0, "opaque")))
	if n.Level != 0 || len(n.Children) != 0 || len(n.Records) != 2 {
		t.Fatalf("leaf = %+v", n)
	}
	if r := n.Records[0]; !bytes.Equal(r.Key, refKey1) || r.Seq != math.MaxUint64 || len(r.UncheckedValue) != 0 {
		t.Errorf("record 0 = %+v", r)
	}
	if r := n.Records[1]; !bytes.Equal(r.Key, pullRequest) || r.Seq != 0 || string(r.UncheckedValue) != "opaque" {
		t.Errorf("record 1 = %+v", r)
	}

	// The index of a repository without refs is an empty leaf.
	if n := decodeRoot(t, leaf()); len(n.Records) != 0 {
		t.Errorf("empty leaf = %+v", n)
	}
	for _, level := range []uint64{1, 8} {
		n := decodeRoot(t, branch(level, refKey1, refKey2))
		if n.Level != level || len(n.Records) != 0 || len(n.Children) != 2 || !bytes.Equal(n.Children[1].GetFirstKey(), refKey2) {
			t.Errorf("branch of level %d = %+v", level, n)
		}
	}
}

// Each kind of record has a sequence and a value, or lacks one of them.
func TestRecordFields(t *testing.T) {
	for name, tt := range map[string]struct {
		key        result
		seq, value bool
	}{
		"introducer":        {made(reviewindex.IntroducerKey(oid, idA)), true, false},
		"ref":               {made(reviewindex.RefKey([]byte("refs/heads/main"))), true, false},
		"pull request":      {made(reviewindex.PullRequestKey(idA)), false, true},
		"version":           {made(reviewindex.VersionKey(idA, idB)), true, true},
		"approval":          {made(reviewindex.ApprovalKey(idA, idB, idC)), true, true},
		"withdrawal":        {made(reviewindex.WithdrawalKey(idA, idB, idC)), true, true},
		"account operation": {made(reviewindex.AccountOperationKey(idA, idB)), true, true},
		"forge operation":   {made(reviewindex.ForgeOperationKey("forge", idA)), true, true},
		"check result":      {made(reviewindex.CheckResultKey(oid, "ci", "serviceaccount:ci")), true, true},
	} {
		for _, seq := range []uint64{0, 1} {
			for _, value := range []string{"", "x"} {
				_, err := reviewindex.DecodeRoot(encode(t, leaf(record(tt.key.key, seq, value))), idA)
				if valid := (seq > 0) == tt.seq && (value != "") == tt.value; valid != (err == nil) {
					t.Errorf("%s with seq %d and value %q: %v", name, seq, value, err)
				}
			}
		}
	}
}

// A zero seq or an empty value on the wire counts as an absent field. Marshal
// never writes either, so the test appends the raw bytes.
func TestRecordZeroFields(t *testing.T) {
	zeroSeq := []byte{0x10, 0x00}
	emptyValue := []byte{0x1a, 0x00}
	pullRequest := made(reviewindex.PullRequestKey(idA)).key
	version := made(reviewindex.VersionKey(idA, idB)).key

	for name, tt := range map[string]struct {
		record *margitv1.ReviewRecord
		extra  []byte
		ok     bool
	}{
		"pull request with zero seq": {record(pullRequest, 0, "x"), zeroSeq, true},
		"ref with empty value":       {record(refKey1, 1, ""), emptyValue, true},
		"version with zero seq":      {record(version, 0, "x"), zeroSeq, false},
		"version with empty value":   {record(version, 1, ""), emptyValue, false},
	} {
		r := append(encodeRecord(t, tt.record), tt.extra...)
		b := protowire.AppendTag(encode(t, leaf()), 4, protowire.BytesType)
		b = protowire.AppendBytes(b, r)
		n, err := reviewindex.DecodeRoot(b, idA)
		if !tt.ok {
			if n != nil || !errors.Is(err, reviewindex.ErrNode) {
				t.Errorf("%s: got %+v, %v, want ErrNode", name, n, err)
			}
			continue
		}
		if err != nil || len(n.Records) != 1 {
			t.Errorf("%s: got %+v, %v, want one record", name, n, err)
			continue
		}
		if got := n.Records[0]; got.Seq != tt.record.GetSeq() || !bytes.Equal(got.UncheckedValue, tt.record.GetValue()) {
			t.Errorf("%s: got %+v, want the record without the field", name, got)
		}
	}
}

func TestNodeLimits(t *testing.T) {
	version := made(reviewindex.VersionKey(idA, idB)).key

	// A record of 4,096 bytes has 61 for its tags, lengths, key and sequence.
	largest := record(version, 1, strings.Repeat("x", 4<<10-60))
	if got := proto.Size(largest); got != 4<<10 {
		t.Fatalf("record has %d bytes", got)
	}
	decodeRoot(t, leaf(largest))
	largest.Value = append(largest.Value, 'x')
	if _, err := reviewindex.DecodeRoot(encode(t, leaf(largest)), idA); !errors.Is(err, reviewindex.ErrNode) {
		t.Errorf("record of 4,097 bytes: %v", err)
	}

	// The fifth record fills the node to the byte.
	n := leaf()
	for i := range 5 {
		key := made(reviewindex.VersionKey(idA, fmt.Sprintf("%s%d", idB[:25], i))).key
		n.Records = append(n.Records, record(key, 1, strings.Repeat("x", 3200)))
	}
	last := n.GetRecords()[4]
	last.Value = append(last.Value, bytes.Repeat([]byte("x"), 16<<10-proto.Size(n))...)
	if got := proto.Size(n); got != 16<<10 {
		t.Fatalf("node has %d bytes", got)
	}
	decodeRoot(t, n)
	last.Value = append(last.Value, 'x')
	if _, err := reviewindex.DecodeRoot(encode(t, n), idA); !errors.Is(err, reviewindex.ErrNode) {
		t.Errorf("node of 16,385 bytes: %v", err)
	}
}

// Decoding keeps the last value of a field that occurs twice, but the first one
// counts toward the size of the record.
func TestRecordSizeAsEncoded(t *testing.T) {
	last := encodeRecord(t, record(made(reviewindex.VersionKey(idA, idB)).key, 1, "x"))
	for _, tt := range []struct {
		size int
		ok   bool
	}{{4 << 10, true}, {4<<10 + 1, false}, {5000, false}} {
		// The tag and length of the first value take 3 bytes.
		r := protowire.AppendTag(nil, 3, protowire.BytesType)
		r = protowire.AppendBytes(r, make([]byte, tt.size-len(last)-3))
		r = append(r, last...)
		if len(r) != tt.size {
			t.Fatalf("record has %d bytes, want %d", len(r), tt.size)
		}
		b := encode(t, leaf(refRecord(refKey1)))
		b = protowire.AppendBytes(protowire.AppendTag(b, 4, protowire.BytesType), r)
		n, err := reviewindex.DecodeRoot(b, idA)
		if tt.ok != (err == nil) || (!tt.ok && !errors.Is(err, reviewindex.ErrNode)) {
			t.Errorf("record of %d bytes: got %+v, %v", tt.size, n, err)
		}
	}
}

func encodeRecord(tb testing.TB, r *margitv1.ReviewRecord) []byte {
	tb.Helper()
	b, err := proto.Marshal(r)
	if err != nil {
		tb.Fatal(err)
	}
	return b
}

// The low 32 bits of each number are valid.
func TestNumbersOver32Bits(t *testing.T) {
	for name, tt := range map[string]struct {
		n     *margitv1.ReviewNode
		field protowire.Number
		value uint64
	}{
		"version": {leaf(), 1, 1<<32 + 1},
		"leaf":    {leaf(refRecord(refKey1)), 3, 1 << 32},
		"branch":  {branch(1, refKey1), 3, 1<<32 + 1},
	} {
		// The last value of a field wins.
		b := protowire.AppendTag(encode(t, tt.n), tt.field, protowire.VarintType)
		b = protowire.AppendVarint(b, tt.value)
		if n, err := reviewindex.DecodeRoot(b, idA); n != nil || !errors.Is(err, reviewindex.ErrNode) {
			t.Errorf("%s: got %+v, %v, want ErrNode", name, n, err)
		}
	}
}

func TestDecodeRootInvalid(t *testing.T) {
	version := func(v uint64) *margitv1.ReviewNode {
		n := leaf()
		n.SchemaVersion = v
		return n
	}
	repo := func(id string) *margitv1.ReviewNode {
		n := leaf()
		n.RepoId = id
		return n
	}
	both := func(level uint64) *margitv1.ReviewNode {
		n := branch(level, refKey2)
		n.Records = leaf(refRecord(refKey1)).GetRecords()
		return n
	}
	child := func(change func(*margitv1.ReviewChild)) *margitv1.ReviewNode {
		n := branch(1, refKey1, refKey2)
		change(n.GetChildren()[1])
		return n
	}
	ref := func(change func(*margitv1.ObjectRef)) *margitv1.ReviewNode {
		return child(func(c *margitv1.ReviewChild) { change(c.GetNode()) })
	}
	refWithKey := func(key string) *margitv1.ReviewNode {
		return ref(func(r *margitv1.ObjectRef) { r.Key = key })
	}

	for name, n := range map[string]*margitv1.ReviewNode{
		"no fields":           {},
		"version 0":           version(0),
		"version 2":           version(2),
		"no repository":       repo(""),
		"other repository":    repo(idB),
		"level 9":             branch(9, refKey1),
		"highest level":       branch(math.MaxUint64, refKey1),
		"leaf with children":  branch(0, refKey1),
		"leaf with both":      both(0),
		"branch with both":    both(1),
		"empty branch":        branch(1),
		"record without key":  leaf(refRecord(nil)),
		"invalid record key":  leaf(refRecord(refKey1[:48])),
		"equal records":       leaf(refRecord(refKey1), refRecord(refKey1)),
		"unsorted records":    leaf(refRecord(refKey2), refRecord(refKey1)),
		"child without key":   branch(1, nil),
		"invalid child key":   branch(1, refKey1[:48]),
		"equal children":      branch(1, refKey1, refKey1),
		"unsorted children":   branch(1, refKey2, refKey1),
		"child without node":  child(func(c *margitv1.ReviewChild) { c.Node = nil }),
		"empty object key":    refWithKey(""),
		"other repo's node":   refWithKey("repos/" + idB + "/review/" + idC),
		"pack as node":        refWithKey("repos/" + idA + "/packs/" + idB + ".pack"),
		"prefix only":         refWithKey(nodePrefix),
		"lowercase node ID":   refWithKey(nodePrefix + strings.ToLower(idB)),
		"suffix after node":   refWithKey(nodePrefix + idB + "/x"),
		"object of 0 bytes":   ref(func(r *margitv1.ObjectRef) { r.Size = 0 }),
		"object over 16 KiB":  ref(func(r *margitv1.ObjectRef) { r.Size = 16<<10 + 1 }),
		"object of max size":  ref(func(r *margitv1.ObjectRef) { r.Size = math.MaxUint64 }),
		"no digest":           ref(func(r *margitv1.ObjectRef) { r.Sha384 = nil }),
		"digest of 47 bytes":  ref(func(r *margitv1.ObjectRef) { r.Sha384 = make([]byte, 47) }),
		"digest of 49 bytes":  ref(func(r *margitv1.ObjectRef) { r.Sha384 = make([]byte, 49) }),
		"digest in hex":       ref(func(r *margitv1.ObjectRef) { r.Sha384 = make([]byte, 96) }),
		"later record is bad": leaf(refRecord(refKey1), refRecord(refKey2), refRecord(nil)),
	} {
		if got, err := reviewindex.DecodeRoot(encode(t, n), idA); got != nil || !errors.Is(err, reviewindex.ErrNode) {
			t.Errorf("%s: got %+v, %v, want ErrNode", name, got, err)
		}
	}

	// The object may have the largest size that a node can have.
	decodeRoot(t, ref(func(r *margitv1.ObjectRef) { r.Size = 16 << 10 }))

	// A node can't match a repository ID that isn't a ULID.
	if _, err := reviewindex.DecodeRoot(encode(t, repo("x")), "x"); !errors.Is(err, reviewindex.ErrNode) {
		t.Errorf("invalid repository ID: %v", err)
	}
	if _, err := reviewindex.DecodeRoot([]byte{0xff}, idA); !errors.Is(err, reviewindex.ErrNode) {
		t.Errorf("not protobuf: %v", err)
	}
}

func TestCheckRef(t *testing.T) {
	ref := func(key string, size uint64, digest int) *margitv1.ObjectRef {
		return &margitv1.ObjectRef{Key: key, Size: size, Sha384: make([]byte, digest)}
	}
	for _, size := range []uint64{1, 16384} {
		if err := reviewindex.CheckRef(ref(nodePrefix+idB, size, 48), idA); err != nil {
			t.Errorf("size %d: %v", size, err)
		}
	}
	for name, tc := range map[string]struct {
		ref  *margitv1.ObjectRef
		repo string
	}{
		"nil":                {nil, idA},
		"other repository":   {ref(nodePrefix+idB, 1, 48), idB},
		"invalid repository": {ref("repos/x/review/"+idB, 1, 48), "x"},
		"invalid node ID":    {ref(nodePrefix+"x", 1, 48), idA},
		"size 0":             {ref(nodePrefix+idB, 0, 48), idA},
		"size over 16 KiB":   {ref(nodePrefix+idB, 16385, 48), idA},
		"short digest":       {ref(nodePrefix+idB, 1, 47), idA},
	} {
		if err := reviewindex.CheckRef(tc.ref, tc.repo); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestUnknownFields(t *testing.T) {
	unknown := protowire.AppendVarint(protowire.AppendTag(nil, 99, protowire.VarintType), 1)

	// seq and size are varints, so these decode as unknown fields.
	wrongType := protowire.AppendBytes(protowire.AppendTag(nil, 2, protowire.BytesType), []byte("x"))

	for _, extra := range [][]byte{unknown, wrongType} {
		inRecord := leaf(refRecord(refKey1), refRecord(refKey2))
		inRecord.GetRecords()[1].ProtoReflect().SetUnknown(extra)
		inRef := branch(1, refKey1, refKey2)
		inRef.GetChildren()[1].GetNode().ProtoReflect().SetUnknown(extra)
		inChild := branch(1, refKey1, refKey2)
		inChild.GetChildren()[1].ProtoReflect().SetUnknown(unknown)
		inNode := leaf()
		inNode.ProtoReflect().SetUnknown(unknown)

		for name, n := range map[string]*margitv1.ReviewNode{
			"node": inNode, "record": inRecord, "child": inChild, "object reference": inRef,
		} {
			if _, err := reviewindex.DecodeRoot(encode(t, n), idA); !errors.Is(err, reviewindex.ErrNode) {
				t.Errorf("%s with unknown field %x: %v", name, extra, err)
			}
		}
	}
}

func TestDecodeChild(t *testing.T) {
	pullRequest := made(reviewindex.PullRequestKey(idA)).key
	root := decodeRoot(t, branch(2, refKey1, refKey3))
	middle, err := root.DecodeChild(0, encode(t, branch(1, append(refKeys(refKey1, 29), refKey2)...)))
	if err != nil {
		t.Fatal(err)
	}
	for name, tt := range map[string]struct {
		parent *reviewindex.Node
		i      int
		child  *margitv1.ReviewNode
		ok     bool
	}{
		"before the next child":     {middle, 0, leaf(refRecord(refKey1)), true},
		"reaches the next child":    {middle, 0, leaf(refRecord(refKey1), refRecord(middle.Children[1].GetFirstKey())), false},
		"last child":                {middle, 29, leaf(refRecord(refKey2)), true},
		"reaches the parent's end":  {middle, 29, leaf(refRecord(refKey2), refRecord(refKey3)), false},
		"no end":                    {root, 1, branch(1, append(refKeys(refKey3, 29), pullRequest)...), true},
		"branch reaches next child": {root, 0, branch(1, append(refKeys(refKey1, 29), refKey3)...), false},
		"later first key":           {root, 0, branch(1, refKeys(refKey2, 30)...), false},
		"earlier first key":         {root, 1, branch(1, append(refKeys(refKey2, 29), refKey3)...), false},
		"empty leaf":                {middle, 0, leaf(), false},
		"same level":                {root, 0, branch(2, refKeys(refKey1, 30)...), false},
		"level skipped":             {root, 0, leaf(refRecord(refKey1)), false},
		"branch of 29 children":     {root, 0, branch(1, refKeys(refKey1, 29)...), false},
		"branch of 30 children":     {root, 0, branch(1, refKeys(refKey1, 30)...), true},
	} {
		n, err := tt.parent.DecodeChild(tt.i, encode(t, tt.child))
		if tt.ok != (err == nil) || tt.ok != (n != nil) || (!tt.ok && !errors.Is(err, reviewindex.ErrNode)) {
			t.Errorf("%s: got %+v, %v", name, n, err)
		}
	}

	other := branch(1, refKeys(refKey1, 30)...)
	other.RepoId = idB
	if _, err := root.DecodeChild(0, encode(t, other)); !errors.Is(err, reviewindex.ErrNode) {
		t.Errorf("child of another repository: %v", err)
	}
}

func TestDecodeChildIndex(t *testing.T) {
	root := decodeRoot(t, branch(1, refKey1, refKey2))
	child := encode(t, leaf(refRecord(refKey2)))
	if _, err := root.DecodeChild(1, child); err != nil {
		t.Fatal(err)
	}
	for _, i := range []int{math.MinInt, -2, -1, 2, 3, math.MaxInt} {
		if n, err := root.DecodeChild(i, child); n != nil || !errors.Is(err, reviewindex.ErrNode) {
			t.Errorf("child %d: got %+v, %v, want ErrNode", i, n, err)
		}
	}
	if _, err := decodeRoot(t, leaf()).DecodeChild(0, child); !errors.Is(err, reviewindex.ErrNode) {
		t.Errorf("child of a leaf: %v, want ErrNode", err)
	}
}

func TestNodeErrorsOmitInput(t *testing.T) {
	const secret = "S3CRET"
	badRepo := leaf()
	badRepo.RepoId = secret
	badVersion := leaf()
	badVersion.SchemaVersion = 987654
	badRef := branch(1, refKey1)
	badRef.GetChildren()[0].Node.Key = secret
	badSize := branch(1, refKey1)
	badSize.GetChildren()[0].Node.Size = 987654

	for name, b := range map[string][]byte{
		"repository": encode(t, badRepo),
		"version":    encode(t, badVersion),
		"level":      encode(t, branch(987654, refKey1)),
		"key":        encode(t, leaf(refRecord([]byte(secret)))),
		"kind":       encode(t, leaf(refRecord([]byte{250}))),
		"child key":  encode(t, branch(1, []byte(secret))),
		"object key": encode(t, badRef),
		"size":       encode(t, badSize),
		"not UTF-8":  protowire.AppendString(protowire.AppendTag(nil, 2, protowire.BytesType), secret+"\xff"),
	} {
		_, err := reviewindex.DecodeRoot(b, idA)
		if !errors.Is(err, reviewindex.ErrNode) {
			t.Errorf("%s: got %v, want ErrNode", name, err)
			continue
		}
		for _, s := range []string{secret, "987654", "250"} {
			if strings.Contains(err.Error(), s) {
				t.Errorf("%s: error repeats its input: %v", name, err)
			}
		}
	}
}

// Empty messages allocate the most memory for their encoded size.
func TestDecodeAllocs(t *testing.T) {
	emptyChild := []byte{0x2a, 0x02, 0x12, 0x00}
	for name, tt := range map[string]struct {
		b     []byte
		limit int64
	}{
		"empty records":  {bytes.Repeat([]byte{0x22, 0x00}, 8<<10), 2 << 20},
		"empty children": {bytes.Repeat(emptyChild, 4<<10), 2 << 20},
		"oversized":      {bytes.Repeat(emptyChild, 1<<20), 1 << 10},
	} {
		got := testing.Benchmark(func(b *testing.B) {
			b.Helper()
			for b.Loop() {
				_, _ = reviewindex.DecodeRoot(tt.b, idA)
			}
		})
		t.Logf("%s: %s, %s", name, got, got.MemString())
		if got.AllocedBytesPerOp() > tt.limit {
			t.Errorf("%s: decoding allocated %d bytes, want at most %d", name, got.AllocedBytesPerOp(), tt.limit)
		}
	}
}

func FuzzDecodeNode(f *testing.F) {
	parent := decodeRoot(f, branch(2, refKey1, refKey3))
	unknown := leaf()
	unknown.ProtoReflect().SetUnknown([]byte{0x98, 0x06, 0x01})
	for _, n := range []*margitv1.ReviewNode{
		leaf(), leaf(refRecord(refKey1), refRecord(refKey2)), leaf(refRecord(refKey2), refRecord(refKey1)),
		leaf(record(made(reviewindex.PullRequestKey(idA)).key, 0, "x")),
		branch(1, refKey1), branch(1, refKey1, refKey2), branch(1, refKey1, refKey3), branch(8, refKey1), unknown,
		branch(1, refKeys(refKey1, 29)...), branch(1, refKeys(refKey1, 30)...),
		leaf(record(automaticVersionRecord(nil).Key, 7, "x"), record(sourceMoveRecord(nil).Key, 7, "x")),
		branch(1, refKey1, automaticVersionRecord(nil).Key),
	} {
		f.Add(encode(f, n))
	}
	f.Add([]byte{0xff})
	f.Fuzz(func(t *testing.T, b []byte) {
		root, err := reviewindex.DecodeRoot(b, idA)
		if err != nil {
			if root != nil || !errors.Is(err, reviewindex.ErrNode) {
				t.Fatalf("DecodeRoot = %+v, %v, want ErrNode", root, err)
			}
		} else {
			checkNode(t, b, root)
		}

		// Version 5 adds two kinds and changes nothing else.
		root5, err5 := reviewindex.DecodeRootFor(b, idA, 5)
		if err5 != nil && (err == nil || root5 != nil || !errors.Is(err5, reviewindex.ErrNode)) {
			t.Fatalf("DecodeRootFor = %+v, %v, DecodeRoot = %v", root5, err5, err)
		}
		if err5 == nil && err != nil && !slices.ContainsFunc(nodeKeys(root5), func(key []byte) bool { return key[0] == 10 || key[0] == 11 }) {
			t.Fatalf("only DecodeRootFor accepted %+v, DecodeRoot = %v", root5, err)
		}

		child, childErr := parent.DecodeChild(0, b)
		if childErr != nil {
			if child != nil || !errors.Is(childErr, reviewindex.ErrNode) {
				t.Fatalf("DecodeChild = %+v, %v, want ErrNode", child, childErr)
			}
			return
		}
		keys := nodeKeys(child)
		if err != nil || child.Level != 1 || len(keys) < 30 || !bytes.Equal(keys[0], refKey1) || bytes.Compare(keys[len(keys)-1], refKey3) >= 0 {
			t.Fatalf("DecodeChild accepted %+v, DecodeRoot = %v", child, err)
		}
	})
}

func nodeKeys(n *reviewindex.Node) [][]byte {
	keys := make([][]byte, 0, len(n.Records)+len(n.Children))
	for _, r := range n.Records {
		keys = append(keys, r.Key)
	}
	for _, c := range n.Children {
		keys = append(keys, c.GetFirstKey())
	}
	return keys
}

// checkNode checks what a caller relies on in a decoded node.
func checkNode(t *testing.T, b []byte, n *reviewindex.Node) {
	t.Helper()
	if len(b) > 16<<10 || n.Level > 8 || (n.Level == 0) != (len(n.Children) == 0) || (n.Level > 0 && len(n.Records) > 0) {
		t.Fatalf("accepted %d bytes as %+v", len(b), n)
	}
	var prev []byte
	for _, key := range nodeKeys(n) {
		if reviewindex.CheckKey(key) != nil || bytes.Compare(prev, key) >= 0 {
			t.Fatalf("accepted key %q after %q", key, prev)
		}
		prev = key
	}
	for _, c := range n.Children {
		ref := c.GetNode()
		if !strings.HasPrefix(ref.GetKey(), nodePrefix) || ref.GetSize() == 0 || ref.GetSize() > 16<<10 || len(ref.GetSha384()) != 48 {
			t.Fatalf("accepted reference %v", ref)
		}
	}
}
