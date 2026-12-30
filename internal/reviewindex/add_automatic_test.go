package reviewindex_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func versionedTree(root *margitv1.ObjectRef, through uint64, version uint32) reviewindex.Tree {
	tr := tree(root, through)
	tr.ManifestVersion = version
	return tr
}

// addedRecords returns the two records of a registration in the commit seq.
func addedRecords(t *testing.T, versionID string, seq uint64, v *margitv1.ReviewAutomaticVersion) []reviewindex.Record {
	t.Helper()
	ver, err := reviewindex.AutomaticVersionRecord(idC, versionID, seq, v)
	if err != nil {
		t.Fatal(err)
	}
	move, err := reviewindex.SourceMoveRecord(idC, seq, &margitv1.ReviewSourceMove{SourceSeq: v.GetSourceSeq()})
	if err != nil {
		t.Fatal(err)
	}
	return []reviewindex.Record{ver, move}
}

// The first registration raises an older index, and a later one keeps the version
// before it and advances the only source move. The old tree stays as it was.
func TestAddAutomaticVersion(t *testing.T) {
	for _, version := range []uint32{3, 4, 5} {
		s := fake.New(nil)
		old := versionedTree(putTree(t, s)[0], treeThrough, version)
		before, _, _ := indexRecords(t, s, old)

		first := automaticVersion()
		l := &keyLog{Getter: s}
		root, nodes, err := reviewindex.AddAutomaticVersion(t.Context(), l, old, idC, idB, first)
		if err != nil {
			t.Fatalf("version %d: %v", version, err)
		}
		if len(l.keys) != 3 || len(nodes) != 3 || !proto.Equal(nodes[2].Ref, root) {
			t.Errorf("version %d: %d requests and %d new nodes, want 3 of each with the root last", version, len(l.keys), len(nodes))
		}
		upload(t, s, nodes)
		tr := versionedTree(root, newSeq, 5)
		want := slices.Concat(before, addedRecords(t, idB, newSeq, first))
		if got, _, _ := indexRecords(t, s, tr); !slices.EqualFunc(got, want, sameRecord) {
			t.Errorf("version %d: %d records after the first registration, want the %d of before and the two new ones", version, len(got), len(before))
		}
		if _, _, err := walkTree(t, s, versionedTree(root, newSeq, 4)); !errors.Is(err, reviewindex.ErrNode) {
			t.Errorf("version %d: Walk of the new tree as version 4 = %v, want ErrNode", version, err)
		}

		later := automaticVersion()
		later.PreviousVersionId, later.SourceSeq = idB, newSeq
		root, nodes, err = reviewindex.AddAutomaticVersion(t.Context(), s, tr, idC, idA, later)
		if err != nil {
			t.Fatalf("version %d: later move: %v", version, err)
		}
		upload(t, s, nodes)
		added := addedRecords(t, idA, newSeq+1, later)
		want = slices.Concat(before, added[:1], addedRecords(t, idB, newSeq, first)[:1], added[1:])
		if got, _, _ := indexRecords(t, s, versionedTree(root, newSeq+1, 5)); !slices.EqualFunc(got, want, sameRecord) {
			t.Errorf("version %d: %d records after the later move, want %d", version, len(got), len(want))
		}
		if again, _, _ := indexRecords(t, s, old); !slices.EqualFunc(again, before, sameRecord) {
			t.Errorf("version %d: the old tree changed", version)
		}
	}
}

// Each pull request has a source move of its own.
func TestAddAutomaticVersionOtherPullRequest(t *testing.T) {
	s := fake.New(nil)
	other := slices.Clone(addedRecords(t, idB, 7, automaticVersion()))
	l := leaf()
	for i, r := range other {
		other[i].Key = bytes.Replace(r.Key, []byte(idC), []byte(idA), 1)
		l.Records = append(l.Records, record(other[i].Key, r.Seq, string(r.UncheckedValue)))
	}
	root, nodes, err := reviewindex.AddAutomaticVersion(t.Context(), s, versionedTree(putNode(t, s, l), 7, 5), idC, idB, automaticVersion())
	if err != nil {
		t.Fatal(err)
	}
	upload(t, s, nodes)
	added := addedRecords(t, idB, 8, automaticVersion())
	want := []reviewindex.Record{other[0], added[0], other[1], added[1]}
	if got, _, _ := indexRecords(t, s, versionedTree(root, 8, 5)); !slices.EqualFunc(got, want, sameRecord) {
		t.Errorf("got %d records, want both versions and both source moves", len(got))
	}
}

// The last leaf of the old index is full, so the two new records split it. In the
// deeper index the branch above it is full too, which splits it and adds a level.
func TestAddAutomaticVersionSplits(t *testing.T) {
	s := fake.New(nil)
	large := strings.Repeat("y", 4040)
	last := leaf()
	for i := range 4 {
		last.Records = append(last.Records, record(made(reviewindex.PullRequestKey(fmt.Sprintf("%026d", i))).key, 0, large))
	}
	lastRef := putNode(t, s, last)

	top := branch(1)
	for i := 0; ; i++ {
		l := leaf(record(numberedKey(i), 1, ""))
		child := &margitv1.ReviewChild{FirstKey: numberedKey(i), Node: putNode(t, s, l)}

		// Splitting the last leaf adds a child as large as the last one.
		next := &margitv1.ReviewChild{FirstKey: last.GetRecords()[0].GetKey(), Node: lastRef}
		grown := branch(1)
		grown.Children = slices.Concat(top.GetChildren(), []*margitv1.ReviewChild{child, next})
		if proto.Size(grown) > 16<<10 {
			top.Children = append(top.Children, next)
			break
		}
		top.Children = append(top.Children, child)
	}

	for name, tt := range map[string]struct {
		root  *margitv1.ObjectRef
		level uint64
		nodes int
	}{
		"leaf":   {lastRef, 1, 3},
		"branch": {putNode(t, s, top), 2, 5},
	} {
		for _, version := range []uint32{3, 4, 5} {
			old := versionedTree(tt.root, 7, version)
			before, _, _ := indexRecords(t, s, old)
			root, nodes, err := reviewindex.AddAutomaticVersion(t.Context(), s, old, idC, idB, automaticVersion())
			if err != nil {
				t.Fatalf("%s in version %d: %v", name, version, err)
			}
			upload(t, s, nodes)
			want := slices.Concat(before, addedRecords(t, idB, 8, automaticVersion()))
			got, _, level := indexRecords(t, s, versionedTree(root, 8, 5))
			if len(nodes) != tt.nodes || level != tt.level || !slices.EqualFunc(got, want, sameRecord) {
				t.Errorf("%s in version %d: %d new nodes, level %d and %d records, want %d, %d and %d", name, version, len(nodes), level, len(got), tt.nodes, tt.level, len(want))
			}
		}
	}
}

// Every refusal gives no nodes, and one about the arguments comes before any request.
func TestAddAutomaticVersionRefused(t *testing.T) {
	s := fake.New(nil)
	registered := addedRecords(t, idB, 7, automaticVersion())
	ver, move := record(registered[0].Key, 7, string(registered[0].UncheckedValue)), record(registered[1].Key, 7, string(registered[1].UncheckedValue))
	plain := putNode(t, s, leaf(refRecord(refKey1)))
	both := putNode(t, s, leaf(refRecord(refKey1), ver, move))
	badMove := putNode(t, s, leaf(refRecord(refKey1), record(move.GetKey(), 7, "x")))

	// The root names no new kind, so only the leaf shows that the version is wrong.
	hidden := branch(1, refKey1)
	hidden.Children[0].Node = both
	named := branch(1, refKey1, ver.GetKey())
	named.Children[0].Node = plain
	named.Children[1].Node = putNode(t, s, leaf(ver, move))
	missing := branch(1, refKey1)

	at := func(seq uint64) *margitv1.ReviewAutomaticVersion {
		v := automaticVersion()
		v.SourceSeq = seq
		return v
	}
	noClient := at(5)
	noClient.ForgeClientId = ""

	for name, tt := range map[string]struct {
		tree        reviewindex.Tree
		pullRequest string
		version     string
		v           *margitv1.ReviewAutomaticVersion
		want        error
		noRequest   bool
	}{
		"same version":         {versionedTree(both, 7, 5), idC, idB, at(6), reviewindex.ErrRegistered, false},
		"same move":            {versionedTree(both, 7, 5), idC, idA, afterB(at(5)), reviewindex.ErrRegistered, false},
		"earlier move":         {versionedTree(both, 7, 5), idC, idA, afterB(at(4)), reviewindex.ErrRegistered, false},
		"bad source move":      {versionedTree(badMove, 7, 5), idC, idB, at(6), reviewindex.ErrRecord, false},
		"version 5 leaf as 3":  {versionedTree(both, 7, 3), idC, idA, afterB(at(6)), reviewindex.ErrNode, false},
		"version 5 leaf as 4":  {versionedTree(both, 7, 4), idC, idA, afterB(at(6)), reviewindex.ErrNode, false},
		"version 5 child as 3": {versionedTree(putNode(t, s, hidden), 7, 3), idC, idA, afterB(at(6)), reviewindex.ErrNode, false},
		"version 5 child as 4": {versionedTree(putNode(t, s, hidden), 7, 4), idC, idA, afterB(at(6)), reviewindex.ErrNode, false},
		"version 5 key as 4":   {versionedTree(putNode(t, s, named), 7, 4), idC, idA, afterB(at(6)), reviewindex.ErrNode, false},
		"manifest version 2":   {versionedTree(plain, 7, 2), idC, idB, at(5), reviewindex.ErrNode, false},
		"manifest version 6":   {versionedTree(plain, 7, 6), idC, idB, at(5), reviewindex.ErrNode, false},
		"record past the end":  {versionedTree(both, 6, 5), idC, idA, afterB(at(6)), reviewindex.ErrNode, false},
		"missing child":        {versionedTree(putNode(t, s, missing), 7, 4), idC, idB, at(5), objectstore.ErrNotFound, false},
		"bad pull request ID":  {versionedTree(plain, 7, 4), "x", idB, at(5), reviewindex.ErrKey, true},
		"bad version ID":       {versionedTree(plain, 7, 4), idC, "", at(5), reviewindex.ErrKey, true},
		"no value":             {versionedTree(plain, 7, 4), idC, idB, nil, reviewindex.ErrRecord, true},
		"bad value":            {versionedTree(plain, 7, 4), idC, idB, noClient, reviewindex.ErrRecord, true},
		"follows itself":       {versionedTree(plain, 7, 4), idC, idA, at(5), reviewindex.ErrRecord, true},
		"move in this commit":  {versionedTree(plain, 7, 4), idC, idB, at(8), reviewindex.ErrRecord, true},
		"no review state":      {reviewindex.Tree{RepoID: idA, ManifestVersion: 4}, idC, idB, at(5), reviewindex.ErrRecord, true},
		"no root":              {versionedTree(nil, 7, 4), idC, idB, at(5), reviewindex.ErrNode, true},
		"no sequence left":     {versionedTree(plain, math.MaxUint64, 5), idC, idB, at(5), reviewindex.ErrNode, true},
	} {
		l := &keyLog{Getter: s}
		root, nodes, err := reviewindex.AddAutomaticVersion(t.Context(), l, tt.tree, tt.pullRequest, tt.version, tt.v)
		if root != nil || nodes != nil || !errors.Is(err, tt.want) {
			t.Errorf("%s: got %v, %d nodes, %v, want %v", name, root, len(nodes), err, tt.want)
		}
		if tt.noRequest && len(l.keys) != 0 {
			t.Errorf("%s: %d requests, want none", name, len(l.keys))
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if root, nodes, err := reviewindex.AddAutomaticVersion(ctx, s, versionedTree(putTree(t, s)[0], treeThrough, 4), idC, idB, automaticVersion()); root != nil || nodes != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: got %v, %d nodes, %v", root, len(nodes), err)
	}
}

// afterB makes v follow the version idB.
func afterB(v *margitv1.ReviewAutomaticVersion) *margitv1.ReviewAutomaticVersion {
	v.PreviousVersionId = idB
	return v
}
