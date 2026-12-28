package reviewindex_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
)

// Create needs no order in its records, and splits the root as often as it takes.
func TestCreate(t *testing.T) {
	for _, tc := range []struct{ refs, minNodes int }{{0, 1}, {1, 1}, {1000, 3}, {20_000, 100}} {
		t.Run(fmt.Sprint(tc.refs), func(t *testing.T) {
			s := fake.New(nil)
			records := make([]reviewindex.Record, tc.refs)
			for i := range records {
				key, err := reviewindex.RefKey(fmt.Appendf(nil, "refs/heads/%d", i))
				if err != nil {
					t.Fatal(err)
				}
				records[i] = reviewindex.Record{Key: key, Seq: newSeq}
			}
			given := slices.Clone(records)
			root, nodes, err := reviewindex.Create(idA, records)
			if err != nil {
				t.Fatal(err)
			}
			if len(nodes) < tc.minNodes || !proto.Equal(nodes[len(nodes)-1].Ref, root) {
				t.Errorf("%d nodes, want at least %d with the root last", len(nodes), tc.minNodes)
			}
			upload(t, s, nodes)

			// Walk checks every node, and that each is in the tree once.
			walked := 0
			if err := reviewindex.Walk(t.Context(), s, tree(root, newSeq), func(string) error { walked++; return nil }); err != nil || walked != len(nodes) {
				t.Errorf("walked %d nodes, %v, want %d", walked, err, len(nodes))
			}
			for i, r := range given {
				if !slices.Equal(records[i].Key, r.Key) {
					t.Fatal("the caller's records changed")
				}
				if i%(tc.refs/50+1) != 0 {
					continue
				}
				if got, found, err := reviewindex.Lookup(t.Context(), s, tree(root, newSeq), r.Key); err != nil || !found || got.Seq != newSeq {
					t.Errorf("record %d: %v, %t, %v, want seq %d", i, got, found, err, newSeq)
				}
			}
		})
	}
}

func TestCreateRefused(t *testing.T) {
	r := newRefs(1)[0]
	for name, records := range map[string][]reviewindex.Record{
		"same key twice": {r, r},
		"no sequence":    {{Key: r.Key}},
		"invalid key":    {{Key: []byte{2}, Seq: newSeq}},
		"value":          {{Key: r.Key, Seq: newSeq, UncheckedValue: []byte("x")}},
	} {
		if root, nodes, err := reviewindex.Create(idA, records); root != nil || nodes != nil || !errors.Is(err, reviewindex.ErrNode) {
			t.Errorf("%s: Create = %v, %d nodes, %v, want ErrNode", name, root, len(nodes), err)
		}
	}
}
