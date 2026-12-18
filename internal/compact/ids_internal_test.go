package compact

import (
	"bytes"
	"container/heap"
	"crypto/sha1"
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// writeIndex writes a version 2 pack index that names oids in the given
// order, with zeroed CRCs and offsets.
func writeIndex(t *testing.T, oids ...[20]byte) string {
	t.Helper()
	var b bytes.Buffer
	b.Write(idxMagic)
	var fanout [256]uint32
	for _, o := range oids {
		for i := int(o[0]); i < 256; i++ {
			fanout[i]++
		}
	}
	_ = binary.Write(&b, binary.BigEndian, fanout)
	for _, o := range oids {
		b.Write(o[:])
	}
	b.Write(make([]byte, 8*len(oids)+20))
	sum := sha1.Sum(b.Bytes())
	b.Write(sum[:])
	path := filepath.Join(t.TempDir(), "pack.idx")
	if err := os.WriteFile(path, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func oid(n uint32) [20]byte {
	var o [20]byte
	binary.BigEndian.PutUint32(o[:], n)
	return o
}

func run(t *testing.T, old [][][20]byte, merged [][20]byte) ([]byte, error) {
	t.Helper()
	var xs []*ids
	for _, o := range append(old, merged) {
		x, err := openIDs(writeIndex(t, o...))
		if err != nil {
			return nil, err
		}
		t.Cleanup(func() { _ = x.f.Close() })
		xs = append(xs, x)
	}
	return missing(xs[:len(xs)-1], xs[len(xs)-1])
}

func TestMissing(t *testing.T) {
	a, b, c, d := oid(1), oid(2), oid(3<<24), oid(4<<24)
	for name, tc := range map[string]struct {
		old  [][][20]byte
		new  [][20]byte
		want []byte
	}{
		"all kept":                 {[][][20]byte{{a, c}, {b, d}}, [][20]byte{a, b, c, d}, nil},
		"an object in two packs":   {[][][20]byte{{a, c}, {a, c}}, [][20]byte{a, c}, nil},
		"more objects than before": {[][][20]byte{{b}}, [][20]byte{a, b, c}, nil},
		"no old objects":           {[][][20]byte{{}}, [][20]byte{a}, nil},
		"first missing":            {[][][20]byte{{a, c}, {b}}, [][20]byte{b, c}, a[:]},
		"middle missing":           {[][][20]byte{{a, c}, {b}}, [][20]byte{a, c}, b[:]},
		"last missing":             {[][][20]byte{{a, d}, {b}}, [][20]byte{a, b, c}, d[:]},
		"new index empty":          {[][][20]byte{{a}}, nil, a[:]},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := run(t, tc.old, tc.new)
			if err != nil || !bytes.Equal(got, tc.want) {
				t.Fatalf("missing = %x, %v, want %x", got, err, tc.want)
			}
		})
	}
}

// An index whose IDs don't ascend is damaged, and the check refuses it, as
// damage or as a missing object.
func TestMissingOutOfOrder(t *testing.T) {
	a, b := oid(1), oid(2)
	for name, tc := range map[string]struct {
		old [][][20]byte
		new [][20]byte
	}{
		"old":       {[][][20]byte{{b, a}}, [][20]byte{a, b}},
		"new":       {[][][20]byte{{a, b}}, [][20]byte{b, a, b}},
		"duplicate": {[][][20]byte{{a, a}}, [][20]byte{a}},
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := run(t, tc.old, tc.new); err == nil && got == nil {
				t.Fatal("missing accepted the indexes")
			}
		})
	}
}

func TestOpenIDsRefused(t *testing.T) {
	good, err := os.ReadFile(writeIndex(t, oid(1)))
	if err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func([]byte) []byte{
		"version 1": func(b []byte) []byte {
			b[7] = 1
			sum := sha1.Sum(b[:len(b)-20])
			return append(b[:len(b)-20], sum[:]...)
		},
		"damaged":   func(b []byte) []byte { b[8+256*4] ^= 1; return b },
		"truncated": func(b []byte) []byte { return b[:100] },
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "pack.idx")
			if err := os.WriteFile(path, edit(bytes.Clone(good)), 0o600); err != nil {
				t.Fatal(err)
			}
			if x, err := openIDs(path); err == nil {
				_ = x.f.Close()
				t.Fatal("openIDs accepted the index")
			}
		})
	}
}

// The check's memory doesn't grow with the number of objects. It reads 6 MiB
// of IDs.
func TestMissingStreams(t *testing.T) {
	all := make([][20]byte, 0, 100_000)
	for i := range uint32(100_000) {
		all = append(all, oid(i*41))
	}
	paths := []string{writeIndex(t, all[:50_000]...), writeIndex(t, all[50_000:]...), writeIndex(t, all...)}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	allocs := testing.AllocsPerRun(1, func() {
		xs := make([]*ids, 0, len(paths))
		for _, p := range paths {
			x, err := openIDs(p)
			if err != nil {
				t.Fatal(err)
			}
			xs = append(xs, x)
		}
		if got, err := missing(xs[:2], xs[2]); got != nil || err != nil {
			t.Fatalf("missing = %x, %v", got, err)
		}
		for _, x := range xs {
			_ = x.f.Close()
		}
	})
	runtime.ReadMemStats(&after)
	if allocs > 200 {
		t.Fatalf("%v allocations for 100,000 objects", allocs)
	}

	// AllocsPerRun runs the function twice.
	if n := after.TotalAlloc - before.TotalAlloc; n > 2*256<<10 {
		t.Fatalf("%d bytes allocated for 100,000 objects", n)
	}
}

// idHeap orders indexes by their current ID, as heap.Push needs.
func TestIDHeapPush(t *testing.T) {
	h := idHeap{}
	for _, n := range []uint32{3, 1, 2} {
		heap.Push(&h, &ids{cur: oid(n)})
	}
	for _, want := range []uint32{1, 2, 3} {
		x, ok := heap.Pop(&h).(*ids)
		if !ok || x.cur != oid(want) {
			t.Fatalf("popped %v, want %x", x, oid(want))
		}
	}
}
