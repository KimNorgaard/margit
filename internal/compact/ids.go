package compact

import (
	"bufio"
	"bytes"
	"container/heap"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/KimNorgaard/margit/internal/gitexec"
	"github.com/KimNorgaard/margit/internal/wal"
)

// idxMagic starts a version 2 pack index, the only version git writes by
// default.
var idxMagic = []byte{0xff, 't', 'O', 'c', 0, 0, 0, 2}

// ids reads the sorted object IDs of a version 2 pack index in order, so a
// check holds one ID per index in memory. See
// https://git-scm.com/docs/gitformat-pack.
type ids struct {
	name string
	f    *os.File
	r    *bufio.Reader
	left uint32
	cur  [20]byte
}

// openIDs opens idx and reads up to its first ID. It checks the index's
// checksum first, because a damaged ID in an old index would hide a lost
// object.
func openIDs(idx string) (*ids, error) {
	f, err := gitexec.Open(filepath.Dir(idx), filepath.Base(idx))
	if err != nil {
		return nil, err
	}
	x := &ids{name: filepath.Base(idx), f: f, r: bufio.NewReader(f)}
	if err := x.start(); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("compact: %s: %w", x.name, err)
	}
	return x, nil
}

func (x *ids) start() error {
	if err := wal.CheckSum(x.f); err != nil {
		return err
	}
	var head [8 + 256*4]byte
	if _, err := io.ReadFull(x.r, head[:]); err != nil {
		return err
	}
	if !bytes.Equal(head[:8], idxMagic) {
		return errors.New("not a version 2 pack index")
	}
	x.left = binary.BigEndian.Uint32(head[len(head)-4:])
	return nil
}

// next moves to the next ID and reports whether there was one. IDs that
// don't ascend mean a damaged index, which the check would also refuse as a
// missing object, but this error names the cause.
func (x *ids) next(first bool) (bool, error) {
	if x.left == 0 {
		return false, nil
	}
	prev := x.cur
	if _, err := io.ReadFull(x.r, x.cur[:]); err != nil {
		return false, fmt.Errorf("compact: %s: %w", x.name, err)
	}
	x.left--
	if !first && bytes.Compare(prev[:], x.cur[:]) >= 0 {
		return false, fmt.Errorf("compact: %s: object IDs out of order", x.name)
	}
	return true, nil
}

// missing returns the first ID of the old indexes that merged lacks,
// or nil. It merges the old indexes in order and walks the new one once.
func missing(old []*ids, merged *ids) ([]byte, error) {
	h := idHeap{}
	for _, x := range old {
		ok, err := x.next(true)
		if err != nil {
			return nil, err
		}
		if ok {
			h = append(h, x)
		}
	}
	heap.Init(&h)
	have, err := merged.next(true)
	if err != nil {
		return nil, err
	}
	for len(h) > 0 {
		want := h[0].cur
		for have && bytes.Compare(merged.cur[:], want[:]) < 0 {
			if have, err = merged.next(false); err != nil {
				return nil, err
			}
		}
		if !have || merged.cur != want {
			return bytes.Clone(want[:]), nil
		}
		ok, err := h[0].next(false)
		if err != nil {
			return nil, err
		}
		if ok {
			heap.Fix(&h, 0)
		} else {
			heap.Pop(&h)
		}
	}
	return nil, nil
}

// idHeap orders indexes by their current ID.
type idHeap []*ids

func (h idHeap) Len() int           { return len(h) }
func (h idHeap) Less(i, j int) bool { return bytes.Compare(h[i].cur[:], h[j].cur[:]) < 0 }
func (h idHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *idHeap) Push(x any) {
	if v, ok := x.(*ids); ok {
		*h = append(*h, v)
	}
}

func (h *idHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}
