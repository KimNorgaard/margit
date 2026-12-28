package reviewindex_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func automaticVersion() *margitv1.ReviewAutomaticVersion {
	return &margitv1.ReviewAutomaticVersion{
		ForgeClientId:     "forge-1",
		PreviousVersionId: idA,
		SourceSeq:         5,
		SourceOid:         oid,
		TargetOid:         oid2,
		MergeBase:         oid3,
	}
}

func automaticVersionRecord(b []byte) reviewindex.Record {
	return reviewindex.Record{Key: []byte("\x0a" + idC + idB), Seq: 7, UncheckedValue: b}
}

func sourceMoveRecord(b []byte) reviewindex.Record {
	return reviewindex.Record{Key: []byte("\x0b" + idC), Seq: 7, UncheckedValue: b}
}

// The bytes will be stored, so they never change.
func TestAutomaticBytes(t *testing.T) {
	field := func(num byte, s string) string { return string([]byte{num<<3 | 2, byte(len(s))}) + s }

	r, err := reviewindex.AutomaticVersionRecord(idC, idB, 7, automaticVersion())
	want := field(1, "forge-1") + field(2, idA) + "\x18\x05" + field(4, oid) + field(5, oid2) + field(6, oid3)
	if err != nil || string(r.Key) != "\x0a"+idC+idB || r.Seq != 7 || string(r.UncheckedValue) != want {
		t.Errorf("AutomaticVersionRecord = %+v, %v, want value %q", r, err, want)
	}

	r, err = reviewindex.SourceMoveRecord(idC, 7, &margitv1.ReviewSourceMove{SourceSeq: 5})
	if err != nil || string(r.Key) != "\x0b"+idC || r.Seq != 7 || string(r.UncheckedValue) != "\x08\x05" {
		t.Errorf("SourceMoveRecord = %+v, %v", r, err)
	}
	if key, err := reviewindex.SourceMoveKey(idC); err != nil || string(key) != "\x0b"+idC {
		t.Errorf("SourceMoveKey = %q, %v", key, err)
	}
}

func TestAutomaticVersionValues(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*margitv1.ReviewAutomaticVersion)
		ok     bool
	}{
		"unchanged":        {func(*margitv1.ReviewAutomaticVersion) {}, true},
		"equal OIDs":       {func(v *margitv1.ReviewAutomaticVersion) { v.TargetOid, v.MergeBase = oid, oid }, true},
		"longest client":   {func(v *margitv1.ReviewAutomaticVersion) { v.ForgeClientId = strings.Repeat("z", 64) }, true},
		"first move":       {func(v *margitv1.ReviewAutomaticVersion) { v.SourceSeq = 2 }, true},
		"last move":        {func(v *margitv1.ReviewAutomaticVersion) { v.SourceSeq = 6 }, true},
		"no client":        {func(v *margitv1.ReviewAutomaticVersion) { v.ForgeClientId = "" }, false},
		"long client":      {func(v *margitv1.ReviewAutomaticVersion) { v.ForgeClientId = strings.Repeat("z", 65) }, false},
		"client as actor":  {func(v *margitv1.ReviewAutomaticVersion) { v.ForgeClientId = "forge:forge-1" }, false},
		"no previous":      {func(v *margitv1.ReviewAutomaticVersion) { v.PreviousVersionId = "" }, false},
		"bad previous":     {func(v *margitv1.ReviewAutomaticVersion) { v.PreviousVersionId = strings.ToLower(idA) }, false},
		"follows itself":   {func(v *margitv1.ReviewAutomaticVersion) { v.PreviousVersionId = idB }, false},
		"no move":          {func(v *margitv1.ReviewAutomaticVersion) { v.SourceSeq = 0 }, false},
		"move at creation": {func(v *margitv1.ReviewAutomaticVersion) { v.SourceSeq = 1 }, false},
		"move at commit":   {func(v *margitv1.ReviewAutomaticVersion) { v.SourceSeq = 7 }, false},
		"later move":       {func(v *margitv1.ReviewAutomaticVersion) { v.SourceSeq = math.MaxUint64 }, false},
		"no source":        {func(v *margitv1.ReviewAutomaticVersion) { v.SourceOid = "" }, false},
		"no target":        {func(v *margitv1.ReviewAutomaticVersion) { v.TargetOid = "" }, false},
		"no merge base":    {func(v *margitv1.ReviewAutomaticVersion) { v.MergeBase = "" }, false},
		"zero source":      {func(v *margitv1.ReviewAutomaticVersion) { v.SourceOid = strings.Repeat("0", 40) }, false},
		"uppercase target": {func(v *margitv1.ReviewAutomaticVersion) { v.TargetOid = strings.ToUpper(oid2) }, false},
		"unknown field":    {func(v *margitv1.ReviewAutomaticVersion) { v.ProtoReflect().SetUnknown([]byte{0x98, 0x06, 0x01}) }, false},
		"wrong wire type":  {func(v *margitv1.ReviewAutomaticVersion) { v.ProtoReflect().SetUnknown([]byte{0x08, 0x01}) }, false},
		"empty":            {func(v *margitv1.ReviewAutomaticVersion) { proto.Reset(v) }, false},
	} {
		v := automaticVersion()
		tt.change(v)
		r, err := reviewindex.AutomaticVersionRecord(idC, idB, 7, v)
		checkBuilt(t, name, r, err, tt.ok)

		got, err := reviewindex.DecodeAutomaticVersion(automaticVersionRecord(marshal(t, v)))
		if tt.ok != (err == nil) || tt.ok != proto.Equal(got, v) || err != nil && !errors.Is(err, reviewindex.ErrRecord) {
			t.Errorf("%s: DecodeAutomaticVersion = %v, %v", name, got, err)
		}
	}
}

func TestSourceMoveValues(t *testing.T) {
	unknown := &margitv1.ReviewSourceMove{SourceSeq: 5}
	unknown.ProtoReflect().SetUnknown([]byte{0x98, 0x06, 0x01})
	for name, tt := range map[string]struct {
		m  *margitv1.ReviewSourceMove
		ok bool
	}{
		"first move":       {&margitv1.ReviewSourceMove{SourceSeq: 2}, true},
		"last move":        {&margitv1.ReviewSourceMove{SourceSeq: 6}, true},
		"no move":          {&margitv1.ReviewSourceMove{}, false},
		"move at creation": {&margitv1.ReviewSourceMove{SourceSeq: 1}, false},
		"move at commit":   {&margitv1.ReviewSourceMove{SourceSeq: 7}, false},
		"later move":       {&margitv1.ReviewSourceMove{SourceSeq: math.MaxUint64}, false},
		"unknown field":    {unknown, false},
	} {
		r, err := reviewindex.SourceMoveRecord(idC, 7, tt.m)
		checkBuilt(t, name, r, err, tt.ok)

		got, err := reviewindex.DecodeSourceMove(sourceMoveRecord(marshal(t, tt.m)))
		if tt.ok != (err == nil) || tt.ok != proto.Equal(got, tt.m) || err != nil && !errors.Is(err, reviewindex.ErrRecord) {
			t.Errorf("%s: DecodeSourceMove = %v, %v", name, got, err)
		}
	}
}

func TestAutomaticRefused(t *testing.T) {
	move := &margitv1.ReviewSourceMove{SourceSeq: 5}
	_, badPullRequest := reviewindex.AutomaticVersionRecord("", idB, 7, automaticVersion())
	_, badVersion := reviewindex.AutomaticVersionRecord(idC, "", 7, automaticVersion())
	_, shifted := reviewindex.AutomaticVersionRecord(idC+idB[:1], idB[1:], 7, automaticVersion())
	_, badMove := reviewindex.SourceMoveRecord(strings.ToLower(idC), 7, move)
	_, badMoveKey := reviewindex.SourceMoveKey(idC + idB)
	for name, err := range map[string]error{"pull request ID": badPullRequest, "version ID": badVersion, "shifted IDs": shifted, "source move ID": badMove, "source move key": badMoveKey} {
		if !errors.Is(err, reviewindex.ErrKey) {
			t.Errorf("%s: %v, want ErrKey", name, err)
		}
	}

	_, nilVersion := reviewindex.AutomaticVersionRecord(idC, idB, 7, nil)
	_, noSeq := reviewindex.AutomaticVersionRecord(idC, idB, 0, automaticVersion())
	_, nilMove := reviewindex.SourceMoveRecord(idC, 7, nil)
	_, moveNoSeq := reviewindex.SourceMoveRecord(idC, 0, move)
	refused := map[string]error{"nil version": nilVersion, "version without a sequence": noSeq, "nil move": nilMove, "move without a sequence": moveNoSeq}

	ver, mov := marshal(t, automaticVersion()), marshal(t, move)
	for name, r := range map[string]reviewindex.Record{
		"zero record":        {},
		"version key":        {Key: []byte("\x04" + idC + idB), Seq: 7, UncheckedValue: ver},
		"without a sequence": {Key: automaticVersionRecord(nil).Key, UncheckedValue: ver},
		"short key":          {Key: []byte("\x0a" + idC), Seq: 7, UncheckedValue: ver},
		"long key":           {Key: []byte("\x0a" + idC + idB + idA), Seq: 7, UncheckedValue: ver},
		"lowercase key":      {Key: []byte("\x0a" + idC + strings.ToLower(idB)), Seq: 7, UncheckedValue: ver},
		"no value":           automaticVersionRecord(nil),
		"truncated":          automaticVersionRecord(ver[:len(ver)-1]),
		"person's version":   automaticVersionRecord(marshal(t, version())),
	} {
		_, refused["decode version, "+name] = reviewindex.DecodeAutomaticVersion(r)
	}
	for name, r := range map[string]reviewindex.Record{
		"zero record":        {},
		"pull request key":   {Key: []byte("\x03" + idC), Seq: 7, UncheckedValue: mov},
		"without a sequence": {Key: sourceMoveRecord(nil).Key, UncheckedValue: mov},
		"long key":           {Key: []byte("\x0b" + idC + idB), Seq: 7, UncheckedValue: mov},
		"no value":           sourceMoveRecord(nil),
		"truncated":          sourceMoveRecord(mov[:len(mov)-1]),
	} {
		_, refused["decode move, "+name] = reviewindex.DecodeSourceMove(r)
	}
	for name, err := range refused {
		if !errors.Is(err, reviewindex.ErrRecord) {
			t.Errorf("%s: %v, want ErrRecord", name, err)
		}
	}
}

// Decoding keeps the last value of a field that occurs twice, so the padding
// shows that the limit is on the stored record.
func TestAutomaticLimits(t *testing.T) {
	v := automaticVersion()
	v.ForgeClientId, v.SourceSeq = strings.Repeat("z", 64), math.MaxUint64-1
	r, err := reviewindex.AutomaticVersionRecord(idC, idB, math.MaxUint64, v)
	if err != nil || len(r.UncheckedValue) != 231 {
		t.Errorf("AutomaticVersionRecord = %d bytes, %v, want 231", len(r.UncheckedValue), err)
	}
	r, err = reviewindex.SourceMoveRecord(idC, math.MaxUint64, &margitv1.ReviewSourceMove{SourceSeq: math.MaxUint64 - 1})
	if err != nil || len(r.UncheckedValue) != 11 {
		t.Errorf("SourceMoveRecord = %d bytes, %v, want 11", len(r.UncheckedValue), err)
	}

	size := func(r reviewindex.Record) int {
		return proto.Size(&margitv1.ReviewRecord{Key: r.Key, Seq: r.Seq, Value: r.UncheckedValue})
	}
	padded := func(n int, valid []byte) []byte {
		b := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), []byte(strings.Repeat("a", n)))
		return append(b, valid...)
	}
	ver := marshal(t, automaticVersion())
	pad := 4096 - size(automaticVersionRecord(padded(1000, ver))) + 1000
	for _, tt := range []struct {
		size int
		ok   bool
	}{{4096, true}, {4097, false}} {
		r := automaticVersionRecord(padded(pad+tt.size-4096, ver))
		if size(r) != tt.size {
			t.Fatalf("record has %d bytes, want %d", size(r), tt.size)
		}
		if _, err := reviewindex.DecodeAutomaticVersion(r); (err == nil) != tt.ok || err != nil && !errors.Is(err, reviewindex.ErrRecord) {
			t.Errorf("record of %d bytes: %v", tt.size, err)
		}
	}

	// A varint of one byte repeats until the record is over the limit.
	move := sourceMoveRecord([]byte(strings.Repeat("\x08\x05", 2100)))
	if _, err := reviewindex.DecodeSourceMove(move); !errors.Is(err, reviewindex.ErrRecord) {
		t.Errorf("move record of %d bytes: %v, want ErrRecord", size(move), err)
	}
}

// Manifests up to version 4 can't have these records in their index, so every
// path into and out of a node that doesn't name version 5 refuses even valid ones.
func TestNodesRefuseAutomaticRecords(t *testing.T) {
	ver, err := reviewindex.AutomaticVersionRecord(idC, idB, 7, automaticVersion())
	if err != nil {
		t.Fatal(err)
	}
	move, err := reviewindex.SourceMoveRecord(idC, 7, &margitv1.ReviewSourceMove{SourceSeq: 5})
	if err != nil {
		t.Fatal(err)
	}
	for name, r := range map[string]reviewindex.Record{"automatic version": ver, "source move": move} {
		if err := reviewindex.CheckKey(r.Key); !errors.Is(err, reviewindex.ErrKey) {
			t.Errorf("%s: CheckKey = %v, want ErrKey", name, err)
		}

		leaf := marshal(t, &margitv1.ReviewNode{SchemaVersion: 1, RepoId: idA, Records: []*margitv1.ReviewRecord{
			{Key: r.Key, Seq: r.Seq, Value: r.UncheckedValue},
		}})
		if _, err := reviewindex.DecodeRoot(leaf, idA); !errors.Is(err, reviewindex.ErrNode) {
			t.Errorf("%s: DecodeRoot of a leaf = %v, want ErrNode", name, err)
		}
		branch := marshal(t, &margitv1.ReviewNode{SchemaVersion: 1, RepoId: idA, Level: 1, Children: []*margitv1.ReviewChild{
			{FirstKey: r.Key, Node: &margitv1.ObjectRef{Key: "repos/" + idA + "/review/" + idB, Size: 1, Sha384: make([]byte, 48)}},
		}})
		if _, err := reviewindex.DecodeRoot(branch, idA); !errors.Is(err, reviewindex.ErrNode) {
			t.Errorf("%s: DecodeRoot of a branch = %v, want ErrNode", name, err)
		}

		for _, version := range []uint32{3, 4} {
			for _, b := range [][]byte{leaf, branch} {
				if _, err := reviewindex.DecodeRootFor(b, idA, version); !errors.Is(err, reviewindex.ErrNode) {
					t.Errorf("%s: DecodeRootFor version %d = %v, want ErrNode", name, version, err)
				}
			}
		}

		s := fake.New(nil)
		root := putBytes(t, s, leaf)
		if _, _, err := reviewindex.Lookup(t.Context(), s, tree(root, 7), r.Key); !errors.Is(err, reviewindex.ErrKey) {
			t.Errorf("%s: Lookup of its key = %v, want ErrKey", name, err)
		}
		if _, found, err := reviewindex.Lookup(t.Context(), s, tree(root, 7), refKey1); found || !errors.Is(err, reviewindex.ErrNode) {
			t.Errorf("%s: Lookup beside it = %t, %v, want ErrNode", name, found, err)
		}
		if _, _, err := walk(t, s, root, 7); !errors.Is(err, reviewindex.ErrNode) {
			t.Errorf("%s: Walk = %v, want ErrNode", name, err)
		}

		n := reviewindex.NewRoot(idA)
		n.Records = []reviewindex.Record{r}
		if _, err := n.Pack(); !errors.Is(err, reviewindex.ErrNode) {
			t.Errorf("%s: Pack = %v, want ErrNode", name, err)
		}
		if _, _, err := reviewindex.Update(t.Context(), fake.New(time.Now), tree(nil, 6), []reviewindex.Record{r}); !errors.Is(err, reviewindex.ErrKey) {
			t.Errorf("%s: Update = %v, want ErrKey", name, err)
		}
	}
}

func decodeRootFor(tb testing.TB, n *margitv1.ReviewNode, version uint32) *reviewindex.Node {
	tb.Helper()
	got, err := reviewindex.DecodeRootFor(encode(tb, n), idA, version)
	if err != nil {
		tb.Fatalf("version %d: %v", version, err)
	}
	return got
}

// automaticKeys returns n keys of automatic versions of one pull request, in
// order. n is at most 32.
func automaticKeys(n int) [][]byte {
	keys := make([][]byte, n)
	for i := range keys {
		keys[i] = []byte("\x0a" + idC + idB[:25] + "0123456789ABCDEFGHJKMNPQRSTVWXYZ"[i:i+1])
	}
	return keys
}

func TestDecodeRootFor(t *testing.T) {
	ver, err := reviewindex.AutomaticVersionRecord(idC, idB, 7, automaticVersion())
	if err != nil {
		t.Fatal(err)
	}
	move, err := reviewindex.SourceMoveRecord(idC, 7, &margitv1.ReviewSourceMove{SourceSeq: 5})
	if err != nil {
		t.Fatal(err)
	}
	both := leaf(refRecord(refKey1), record(ver.Key, ver.Seq, string(ver.UncheckedValue)), record(move.Key, move.Seq, string(move.UncheckedValue)))
	n := decodeRootFor(t, both, 5)
	if len(n.Records) != 3 {
		t.Fatalf("leaf = %+v", n)
	}
	if v, err := reviewindex.DecodeAutomaticVersion(n.Records[1]); err != nil || !proto.Equal(v, automaticVersion()) {
		t.Errorf("automatic version = %v, %v", v, err)
	}
	if m, err := reviewindex.DecodeSourceMove(n.Records[2]); err != nil || m.GetSourceSeq() != 5 {
		t.Errorf("source move = %v, %v", m, err)
	}
	if n := decodeRootFor(t, branch(1, refKey1, ver.Key, move.Key), 5); len(n.Children) != 3 {
		t.Errorf("branch = %+v", n)
	}

	// Every version with an index can have the older kinds, and no other version
	// has an index that this code knows.
	for _, version := range []uint32{3, 4, 5} {
		decodeRootFor(t, leaf(refRecord(refKey1)), version)
	}
	for _, version := range []uint32{0, 1, 2, 6, math.MaxUint32} {
		if n, err := reviewindex.DecodeRootFor(encode(t, leaf()), idA, version); n != nil || !errors.Is(err, reviewindex.ErrNode) {
			t.Errorf("version %d: got %+v, %v, want ErrNode", version, n, err)
		}
	}
}

// The other rules for nodes stay the same in version 5.
func TestDecodeRootForInvalid(t *testing.T) {
	ver, move := automaticVersionRecord(nil).Key, sourceMoveRecord(nil).Key
	for name, n := range map[string]*margitv1.ReviewNode{
		"version without a sequence": leaf(record(ver, 0, "x")),
		"version without a value":    leaf(record(ver, 7, "")),
		"move without a sequence":    leaf(record(move, 0, "x")),
		"move without a value":       leaf(record(move, 7, "")),
		"short version key":          leaf(record(ver[:len(ver)-1], 7, "x")),
		"version key of one ID":      leaf(record([]byte("\x0a"+idC), 7, "x")),
		"lowercase version key":      leaf(record([]byte("\x0a"+idC+strings.ToLower(idB)), 7, "x")),
		"move key of two IDs":        leaf(record([]byte("\x0b"+idC+idB), 7, "x")),
		"kind 12":                    leaf(record([]byte("\x0c"+idC), 7, "x")),
		"child of kind 12":           branch(1, refKey1, []byte("\x0c"+idC)),
		"malformed child key":        branch(1, refKey1, ver[:len(ver)-1]),
		"wrong order":                leaf(record(move, 7, "x"), record(ver, 7, "x")),
		"key twice":                  leaf(record(ver, 7, "x"), record(ver, 7, "x")),
	} {
		if _, err := reviewindex.DecodeRootFor(encode(t, n), idA, 5); !errors.Is(err, reviewindex.ErrNode) {
			t.Errorf("%s: %v, want ErrNode", name, err)
		}
	}
}

// A child takes the record kinds from the root, however deep it is, and its
// range from its parent.
func TestDecodeChildAutomatic(t *testing.T) {
	keys := automaticKeys(31)
	move := sourceMoveRecord(nil).Key
	automatic := func(keys ...[]byte) *margitv1.ReviewNode {
		n := leaf()
		for _, key := range keys {
			n.Records = append(n.Records, record(key, 7, "x"))
		}
		return n
	}
	check := func(name string, parent *reviewindex.Node, i int, child *margitv1.ReviewNode, ok bool) {
		t.Helper()
		if n, err := parent.DecodeChild(i, encode(t, child)); ok != (err == nil) || ok != (n != nil) || !ok && !errors.Is(err, reviewindex.ErrNode) {
			t.Errorf("%s: got %+v, %v", name, n, err)
		}
	}

	root := decodeRootFor(t, branch(2, keys[0], move), 5)
	middle, err := root.DecodeChild(0, encode(t, branch(1, keys[:30]...)))
	if err != nil {
		t.Fatal(err)
	}
	check("version", middle, 0, automatic(keys[0]), true)
	check("reaches the next child", middle, 0, automatic(keys[0], keys[1]), false)
	check("other first key", middle, 1, automatic(keys[2]), false)
	check("last child", middle, 29, automatic(keys[29], keys[30]), true)
	check("reaches the parent's end", middle, 29, automatic(keys[29], move), false)
	check("branch reaches the next child", root, 0, branch(1, append(automaticKeys(29), move)...), false)
	check("level skipped", root, 0, automatic(keys[0]), false)

	// The first keys alone don't show that the last child holds other kinds.
	for version, ok := range map[uint32]bool{3: false, 4: false, 5: true} {
		root := decodeRootFor(t, branch(2, refKey1), version)
		check("branch with the new kinds", root, 0, branch(1, append(refKeys(refKey1, 29), keys[0])...), ok)
		middle, err := root.DecodeChild(0, encode(t, branch(1, refKeys(refKey1, 30)...)))
		if err != nil {
			t.Fatal(err)
		}
		mixed := automatic(keys[0], move)
		mixed.Records = append([]*margitv1.ReviewRecord{refRecord(refKeys(refKey1, 30)[29])}, mixed.GetRecords()...)
		check("leaf with the new kinds", middle, 29, mixed, ok)
	}
	check("DecodeRoot", decodeRoot(t, branch(1, refKey1)), 0, leaf(refRecord(refKey1), record(keys[0], 7, "x")), false)
}

// Nothing writes the new kinds yet, not even to an index that can have them.
func TestPackRefusesAutomaticRecords(t *testing.T) {
	ver := automaticVersionRecord(nil).Key
	for name, n := range map[string]*margitv1.ReviewNode{
		"leaf":   leaf(record(ver, 7, "x")),
		"branch": branch(1, refKey1, ver),
	} {
		if _, err := decodeRootFor(t, n, 5).Pack(); !errors.Is(err, reviewindex.ErrNode) {
			t.Errorf("%s: Pack = %v, want ErrNode", name, err)
		}
	}
}

// Whatever a decoder accepts, the writer accepts too and encodes to a value that
// decodes to the same message.
func FuzzDecodeAutomatic(f *testing.F) {
	unknown := automaticVersion()
	unknown.ProtoReflect().SetUnknown([]byte{0x98, 0x06, 0x01})
	ver := marshal(f, automaticVersion())
	for _, b := range [][]byte{nil, {0xff}, {0x08, 0x05}, {0x08, 0x05, 0x08, 0x06}, {0x08, 0x07}, ver, append(ver[:len(ver):len(ver)], ver...), ver[:len(ver)-1], marshal(f, unknown), make([]byte, 5000)} {
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		v, err := reviewindex.DecodeAutomaticVersion(automaticVersionRecord(b))
		if err != nil {
			if v != nil || !errors.Is(err, reviewindex.ErrRecord) {
				t.Fatalf("DecodeAutomaticVersion = %v, %v, want ErrRecord", v, err)
			}
		} else {
			r, err := reviewindex.AutomaticVersionRecord(idC, idB, 7, v)
			if err != nil {
				t.Fatalf("AutomaticVersionRecord refuses a decoded value: %v", err)
			}
			if again, err := reviewindex.DecodeAutomaticVersion(r); err != nil || !proto.Equal(again, v) || len(r.UncheckedValue) > 231 {
				t.Fatalf("second decoding = %v, %v, want %v", again, err, v)
			}
		}

		m, err := reviewindex.DecodeSourceMove(sourceMoveRecord(b))
		if err != nil {
			if m != nil || !errors.Is(err, reviewindex.ErrRecord) {
				t.Fatalf("DecodeSourceMove = %v, %v, want ErrRecord", m, err)
			}
			return
		}
		r, err := reviewindex.SourceMoveRecord(idC, 7, m)
		if err != nil {
			t.Fatalf("SourceMoveRecord refuses a decoded value: %v", err)
		}
		if again, err := reviewindex.DecodeSourceMove(r); err != nil || !proto.Equal(again, m) || len(r.UncheckedValue) > 11 {
			t.Fatalf("second decoding = %v, %v, want %v", again, err, m)
		}
	})
}

// indexRecords returns every record of tr in order, and the first keys of the
// branches below its root.
func indexRecords(t *testing.T, s *fake.Store, tr reviewindex.Tree) (records []reviewindex.Record, branches [][]byte, level uint64) {
	t.Helper()
	get := func(ref *margitv1.ObjectRef) []byte {
		t.Helper()
		o, err := s.Get(t.Context(), ref.GetKey(), "")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = o.Body.Close() }()
		b, err := io.ReadAll(o.Body)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	var collect func(n *reviewindex.Node)
	collect = func(n *reviewindex.Node) {
		records = append(records, n.Records...)
		for i, c := range n.Children {
			child, err := n.DecodeChild(i, get(c.GetNode()))
			if err != nil {
				t.Fatal(err)
			}
			if child.Level > 0 {
				branches = append(branches, c.GetFirstKey())
			}
			collect(child)
		}
	}
	root, err := reviewindex.DecodeRootFor(get(tr.Review.GetRoot()), idA, tr.ManifestVersion)
	if err != nil {
		t.Fatal(err)
	}
	collect(root)
	return records, branches, root.Level
}

func sameRecord(a, b reviewindex.Record) bool {
	return bytes.Equal(a.Key, b.Key) && a.Seq == b.Seq && bytes.Equal(a.UncheckedValue, b.UncheckedValue)
}

// putAutomaticTree stores a tree of level 1 and returns its root and records. The
// first leaf has a ref and automatic versions, and every other leaf has only
// automatic versions and source moves.
func putAutomaticTree(t *testing.T, s *fake.Store) (*margitv1.ObjectRef, []reviewindex.Record) {
	t.Helper()
	const leaves = 85
	large := strings.Repeat("x", 3900)
	records := make([]reviewindex.Record, 0, 4*leaves+2)
	top := branch(1)
	for i := range leaves {
		l := leaf()
		if i == 0 {
			l.Records = append(l.Records, refRecord(refKey1))
		}
		for j := range 4 {
			l.Records = append(l.Records, record(fmt.Appendf(nil, "\x0a%s%026d", idC, 4*i+j), 7, large))
		}
		if i == leaves-1 {
			l.Records = append(l.Records, record(sourceMoveRecord(nil).Key, 6, "move"))
		}
		for _, r := range l.GetRecords() {
			records = append(records, reviewindex.Record{Key: r.GetKey(), Seq: r.GetSeq(), UncheckedValue: r.GetValue()})
		}
		top.Children = append(top.Children, &margitv1.ReviewChild{FirstKey: l.GetRecords()[0].GetKey(), Node: putNode(t, s, l)})
	}
	return putNode(t, s, top), records
}

// An ordinary change in a version 5 index keeps every automatic version and source
// move as it was, also when it splits a leaf that has both old and new kinds, a
// branch above such leaves, and the root.
func TestUpdateKeepsAutomaticRecords(t *testing.T) {
	s := fake.New(nil)
	root, want := putAutomaticTree(t, s)
	tr := tree(root, 7)
	tr.ManifestVersion = 5

	large := bytes.Repeat([]byte("y"), 3900)
	many := make([]reviewindex.Record, 120)
	for i := range many {
		many[i] = reviewindex.Record{Key: made(reviewindex.PullRequestKey(fmt.Sprintf("%026d", i))).key, UncheckedValue: large}
	}
	for _, step := range []struct {
		name    string
		records []reviewindex.Record
		level   uint64
	}{
		{"replace beside the new kinds", []reviewindex.Record{{Key: refKey1, Seq: 8}}, 1},
		{"split the leaf and its branch", many, 2},
		{"change the deeper tree", []reviewindex.Record{{Key: refKey1, Seq: 10}, {Key: refKey2, Seq: 10}}, 2},
	} {
		next, nodes, err := reviewindex.Update(t.Context(), s, tr, step.records)
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		upload(t, s, nodes)
		tr.Review = &margitv1.ReviewState{Root: next, ThroughSeq: tr.Review.GetThroughSeq() + 1}
		if _, _, err := walkTree(t, s, tr); err != nil {
			t.Errorf("%s: Walk = %v", step.name, err)
		}

		for _, r := range step.records {
			want = slices.DeleteFunc(want, func(old reviewindex.Record) bool { return bytes.Equal(old.Key, r.Key) })
			want = append(want, r)
		}
		slices.SortFunc(want, func(a, b reviewindex.Record) int { return bytes.Compare(a.Key, b.Key) })
		got, branches, level := indexRecords(t, s, tr)
		if !slices.EqualFunc(got, want, sameRecord) {
			t.Errorf("%s: the index has %d records, want the %d of before and the change", step.name, len(got), len(want))
		}
		if level != step.level {
			t.Errorf("%s: root of level %d, want %d", step.name, level, step.level)
		}
		if step.level == 2 && !slices.ContainsFunc(branches, func(key []byte) bool { return key[0] == 0x0a }) {
			t.Errorf("%s: no branch below the root starts with an automatic version", step.name)
		}
	}
}

// Source moves sort last, so the changes of TestUpdateKeepsAutomaticRecords never
// reach their leaf. Here they share one with the changed records, which is first
// rewritten whole and then split between two source moves.
func TestUpdateRepacksSourceMoves(t *testing.T) {
	s := fake.New(nil)
	ver := record(automaticVersionRecord(nil).Key, 7, "version")
	l := leaf(refRecord(refKey1), ver)
	want := []reviewindex.Record{{Key: refKey1, Seq: 8}, {Key: ver.GetKey(), Seq: 7, UncheckedValue: ver.GetValue()}}
	for i := range 4 {
		r := record(fmt.Appendf(nil, "\x0b%026d", i), uint64(4+i), strings.Repeat(string(rune('a'+i)), 3900))
		l.Records = append(l.Records, r)
		want = append(want, reviewindex.Record{Key: r.GetKey(), Seq: r.GetSeq(), UncheckedValue: r.GetValue()})
	}
	tr := tree(putNode(t, s, l), 7)
	tr.ManifestVersion = 5

	update := func(records ...reviewindex.Record) []reviewindex.NewNode {
		t.Helper()
		root, nodes, err := reviewindex.Update(t.Context(), s, tr, records)
		if err != nil {
			t.Fatal(err)
		}
		upload(t, s, nodes)
		tr.Review = &margitv1.ReviewState{Root: root, ThroughSeq: tr.Review.GetThroughSeq() + 1}
		return nodes
	}

	nodes := update(reviewindex.Record{Key: refKey1, Seq: 8})
	if got, _, level := indexRecords(t, s, tr); len(nodes) != 1 || level != 0 || !slices.EqualFunc(got, want, sameRecord) {
		t.Errorf("rewrite: %d new nodes, level %d and %d records, want one leaf with the %d of before and the change", len(nodes), level, len(got), len(want))
	}

	added := make([]reviewindex.Record, 2)
	for i := range added {
		added[i] = reviewindex.Record{Key: made(reviewindex.PullRequestKey(fmt.Sprintf("%026d", i))).key, UncheckedValue: bytes.Repeat([]byte("y"), 3900)}
	}
	nodes = update(added...)
	want = slices.Insert(want, 1, added...)
	if got, _, level := indexRecords(t, s, tr); len(nodes) != 3 || level != 1 || !slices.EqualFunc(got, want, sameRecord) {
		t.Errorf("split: %d new nodes, level %d and %d records, want two leaves and a root with the %d of before and the change", len(nodes), level, len(got), len(want))
	}

	// The second leaf starts with the second source move, so the first leaf has the
	// other one beside the new records.
	root, err := reviewindex.DecodeRootFor(nodes[len(nodes)-1].Bytes, idA, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(root.Children) != 2 || !bytes.Equal(root.Children[1].GetFirstKey(), l.GetRecords()[3].GetKey()) {
		t.Errorf("split: children %v, want the second to start with the second source move", root.Children)
	}
}

// Update keeps the new kinds only in version 5, and adds or replaces them in none.
func TestUpdateRefusesAutomaticRecords(t *testing.T) {
	s := fake.New(nil)
	ver, move := record(automaticVersionRecord(nil).Key, 7, "x"), record(sourceMoveRecord(nil).Key, 7, "x")
	rootLeaf := putNode(t, s, leaf(refRecord(refKey1), ver, move))
	inLeaf := branch(1, refKey1)
	inLeaf.Children[0].Node = rootLeaf
	inFirstKey := branch(1, refKey1, ver.GetKey())
	inFirstKey.Children[0].Node = putNode(t, s, leaf(refRecord(refKey1)))
	inFirstKey.Children[1].Node = putNode(t, s, leaf(ver, move))
	ref := reviewindex.Record{Key: refKey1, Seq: 8}

	for name, root := range map[string]*margitv1.ObjectRef{
		"root leaf": rootLeaf, "leaf below": putNode(t, s, inLeaf), "first key": putNode(t, s, inFirstKey),
	} {
		for _, version := range []uint32{0, 1, 2, 3, 4, 5, 6} {
			tr := tree(root, 7)
			tr.ManifestVersion = version
			got, nodes, err := reviewindex.Update(t.Context(), s, tr, []reviewindex.Record{ref})
			if version == 5 {
				if err != nil || got == nil {
					t.Errorf("%s in version 5: %v", name, err)
				}
			} else if got != nil || nodes != nil || !errors.Is(err, reviewindex.ErrNode) {
				t.Errorf("%s in version %d: got %v, %d nodes, %v, want ErrNode", name, version, got, len(nodes), err)
			}

			// The key and value of the old record, a new key and a mixed batch.
			for _, records := range [][]reviewindex.Record{
				{{Key: ver.GetKey(), Seq: 8, UncheckedValue: ver.GetValue()}},
				{{Key: move.GetKey(), Seq: 8, UncheckedValue: move.GetValue()}},
				{{Key: []byte("\x0a" + idA + idB), Seq: 8, UncheckedValue: []byte("x")}},
				{ref, {Key: move.GetKey(), Seq: 8, UncheckedValue: []byte("y")}},
			} {
				l := &keyLog{Getter: s}
				got, nodes, err := reviewindex.Update(t.Context(), l, tr, records)
				if got != nil || nodes != nil || !errors.Is(err, reviewindex.ErrKey) || len(l.keys) != 0 {
					t.Errorf("%s in version %d: new record of kind %d gives %v, %d nodes, %v after %d requests, want ErrKey after none", name, version, records[len(records)-1].Key[0], got, len(nodes), err, len(l.keys))
				}
			}
		}
	}

	// The records that stay follow the sequence rule too.
	tr := tree(rootLeaf, 6)
	tr.ManifestVersion = 5
	if _, _, err := reviewindex.Update(t.Context(), s, tr, []reviewindex.Record{{Key: refKey1, Seq: 7}}); !errors.Is(err, reviewindex.ErrNode) {
		t.Errorf("seq past the end: %v, want ErrNode", err)
	}
}
