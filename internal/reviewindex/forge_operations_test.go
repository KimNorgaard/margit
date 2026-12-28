package reviewindex_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// operationID returns a ULID that sorts by i.
func operationID(i int) string { return fmt.Sprintf("01ARYZ6S41TSV4RRFFQ69G5%03d", i) }

func forgeKey(client string, i int) string { return "\x08" + client + "\x00" + operationID(i) }

// forgeRecords returns records of client with the operation IDs from up to to.
func forgeRecords(client string, from, to int) []*margitv1.ReviewRecord {
	var records []*margitv1.ReviewRecord
	for i := from; i <= to; i++ {
		records = append(records, record([]byte(forgeKey(client, i)), 1, "opaque"))
	}
	return records
}

// checkPages reads every page of client and expects the operations 1 to last.
func checkPages(t *testing.T, g objectstore.Getter, root *margitv1.ObjectRef, client string, last, limit int) { //nolint:revive // argument-limit: test helper.
	t.Helper()
	after := ""
	for next := 1; ; {
		got, more, err := reviewindex.ForgeOperations(t.Context(), g, tree(root, 1), client, after, limit)
		if err != nil {
			t.Fatalf("%s behind %q: %v", client, after, err)
		}
		want := min(limit, last-next+1)
		if len(got) != want || more != (next+want <= last) {
			t.Fatalf("%s behind %q: %d records, %t, want %d of %d", client, after, len(got), more, want, last)
		}
		for _, r := range got {
			if string(r.Key) != forgeKey(client, next) || r.Seq != 1 || string(r.UncheckedValue) != "opaque" {
				t.Fatalf("%s behind %q: got %+v, want operation %d", client, after, r, next)
			}
			next++
		}
		if !more {
			return
		}
		after = operationID(next - 1)
	}
}

// Every way to cut the records into leaves gives the same pages, and no page has a
// record of a client whose ID starts or sorts like the one asked for.
func TestForgeOperationsBoundaries(t *testing.T) {
	records := slices.Concat(
		[]*margitv1.ReviewRecord{refRecord(refKey1), record([]byte("\x07"+idA+idB), 1, "opaque")},
		forgeRecords("a", 1, 1), forgeRecords("ab", 1, 4), forgeRecords("ab-c", 1, 2), forgeRecords("b", 1, 1),
		[]*margitv1.ReviewRecord{record([]byte("\x09"+oid+strings.Repeat("x", 48)), 1, "opaque")},
	)
	for cuts := range 1 << (len(records) - 1) {
		s := fake.New(nil)
		top := &margitv1.ReviewNode{SchemaVersion: 1, RepoId: idA, Level: 1}
		start := 0
		for i := range records {
			if i == len(records)-1 || cuts>>i&1 == 1 {
				part := records[start : i+1]
				top.Children = append(top.Children, &margitv1.ReviewChild{FirstKey: part[0].GetKey(), Node: putNode(t, s, leaf(part...))})
				start = i + 1
			}
		}
		root := putNode(t, s, top)
		for client, last := range map[string]int{"a": 1, "ab": 4, "ab-c": 2, "b": 1, "0": 0, "aa": 0, "c": 0} {
			for limit := 1; limit <= 5; limit++ {
				checkPages(t, s, root, client, last, limit)
			}
		}
	}
}

// putForgeTree stores a root of level 2 over two branches of 30 leaves, with two
// records of "forge-1" in each leaf.
func putForgeTree(t *testing.T, s *fake.Store) *margitv1.ObjectRef {
	t.Helper()
	root := &margitv1.ReviewNode{SchemaVersion: 1, RepoId: idA, Level: 2}
	for b := range 2 {
		n := &margitv1.ReviewNode{SchemaVersion: 1, RepoId: idA, Level: 1}
		for l := range 30 {
			records := forgeRecords("forge-1", 60*b+2*l+1, 60*b+2*l+2)
			n.Children = append(n.Children, &margitv1.ReviewChild{FirstKey: records[0].GetKey(), Node: putNode(t, s, leaf(records...))})
		}
		root.Children = append(root.Children, &margitv1.ReviewChild{FirstKey: n.GetChildren()[0].GetFirstKey(), Node: putNode(t, s, n)})
	}
	return putNode(t, s, root)
}

// A page costs what it returns, wherever it starts in the index.
func TestForgeOperationsReads(t *testing.T) {
	s := fake.New(nil)
	root := putForgeTree(t, s)
	checkPages(t, s, root, "forge-1", 120, 7)

	for name, tt := range map[string]struct {
		client, after string
		limit         int
		records       int
		more          bool
		gets          int
	}{
		"first":           {"forge-1", "", 1, 1, true, 3},
		"whole leaf":      {"forge-1", "", 2, 2, true, 4},
		"from the middle": {"forge-1", operationID(31), 4, 4, true, 5},
		"next branch":     {"forge-1", operationID(60), 1, 1, true, 5},
		"last":            {"forge-1", operationID(119), 5, 1, false, 3},
		"behind the last": {"forge-1", operationID(120), 5, 0, false, 3},
		"not an operation": {
			"forge-1", "01ARYZ6S41TSV4RRFFQ69G500Z", 1, 1, true, 4,
		},
		"client before": {"a", "", 100, 0, false, 1},
		"client after":  {"z", "", 100, 0, false, 3},
	} {
		l := &keyLog{Getter: s}
		got, more, err := reviewindex.ForgeOperations(t.Context(), l, tree(root, 1), tt.client, tt.after, tt.limit)
		if err != nil || len(got) != tt.records || more != tt.more {
			t.Errorf("%s: %d records, %t, %v, want %d, %t", name, len(got), more, err, tt.records, tt.more)
		}
		if gets := checkReads(t, l); gets != tt.gets {
			t.Errorf("%s: %d requests, want %d", name, gets, tt.gets)
		}
	}

	empty := putNode(t, s, leaf())
	if got, more, err := reviewindex.ForgeOperations(t.Context(), s, tree(empty, 1), "forge-1", "", 1); len(got) != 0 || more || err != nil {
		t.Errorf("empty index: got %v, %t, %v", got, more, err)
	}
}

func TestForgeOperationsRefused(t *testing.T) {
	s := fake.New(nil)
	good := putForgeTree(t, s)
	for name, tt := range map[string]struct {
		repo          string
		root          *margitv1.ObjectRef
		through       uint64
		client, after string
		limit         int
		want          error
	}{
		"no client":        {idA, good, 1, "", "", 1, reviewindex.ErrKey},
		"invalid client":   {idA, good, 1, "forge-1\x00", "", 1, reviewindex.ErrKey},
		"invalid after":    {idA, good, 1, "forge-1", "secret", 1, reviewindex.ErrKey},
		"no limit":         {idA, good, 1, "forge-1", "", 0, nil},
		"other repository": {idB, good, 1, "forge-1", "", 1, reviewindex.ErrNode},
		"no root":          {idA, nil, 1, "forge-1", "", 1, reviewindex.ErrNode},
		"no through_seq":   {idA, good, 0, "forge-1", "", 1, reviewindex.ErrNode},
	} {
		g := &getter{Getter: s}
		tr := tree(tt.root, tt.through)
		tr.RepoID = tt.repo
		got, more, err := reviewindex.ForgeOperations(t.Context(), g, tr, tt.client, tt.after, tt.limit)
		if got != nil || more || err == nil || tt.want != nil && !errors.Is(err, tt.want) {
			t.Errorf("%s: got %v, %t, %v, want %v", name, got, more, err, tt.want)
		}
		if g.gets != 0 {
			t.Errorf("%s: %d requests, want none", name, g.gets)
		}
	}

	// A record from after the end of the index.
	late := putNode(t, s, leaf(record([]byte(forgeKey("forge-1", 1)), 2, "")))
	if got, _, err := reviewindex.ForgeOperations(t.Context(), s, tree(late, 1), "forge-1", "", 1); got != nil || !errors.Is(err, reviewindex.ErrNode) {
		t.Errorf("late record: got %v, %v, want ErrNode", got, err)
	}
}

// A page with an unreadable node isn't a shorter page.
func TestForgeOperationsUnreadableNode(t *testing.T) {
	for name, tt := range map[string]struct {
		fault fake.Fault
		want  error
	}{
		"missing": {fake.Fail(objectstore.ErrNotFound), objectstore.ErrNotFound},
		"flipped": {fake.Corrupt(), reviewindex.ErrNode},
	} {
		// The root, a branch and three leaves, the last of which holds the record that shows there are more.
		for i := range 5 {
			s := fake.New(nil)
			root := putForgeTree(t, s)
			l := &keyLog{Getter: s}
			if _, _, err := reviewindex.ForgeOperations(t.Context(), l, tree(root, 1), "forge-1", "", 5); err != nil || len(l.keys) != 5 {
				t.Fatalf("read %d nodes, %v, want 5", len(l.keys), err)
			}
			s.Add(fake.Rule{Op: fake.OpGet, Key: l.keys[i], Fault: tt.fault})
			got, more, err := reviewindex.ForgeOperations(t.Context(), s, tree(root, 1), "forge-1", "", 5)
			if got != nil || more || !errors.Is(err, tt.want) {
				t.Errorf("%s node %d: got %d records, %t, %v, want %v", name, i, len(got), more, err, tt.want)
			}
		}
	}

	s := fake.New(nil)
	root := putForgeTree(t, s)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, _, err := reviewindex.ForgeOperations(ctx, s, tree(root, 1), "forge-1", "", 5); got != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: got %v, %v", got, err)
	}
}

// The manifest's version decides whether a page can come from nodes that also hold
// automatic versions, and never what the page costs or holds.
func TestForgeOperationsManifestVersion(t *testing.T) {
	s := fake.New(nil)
	receipts := forgeRecords("forge-1", 1, 3)
	ver, move := record(automaticVersionRecord(nil).Key, 7, "x"), record(sourceMoveRecord(nil).Key, 7, "x")
	above := func(leaves ...*margitv1.ReviewNode) *margitv1.ObjectRef {
		n := branch(1)
		for _, l := range leaves {
			n.Children = append(n.Children, &margitv1.ReviewChild{FirstKey: l.GetRecords()[0].GetKey(), Node: putNode(t, s, l)})
		}
		return putNode(t, s, n)
	}

	for name, tt := range map[string]struct {
		root *margitv1.ObjectRef

		// The requests for each page of one receipt, and whether versions 3 and 4
		// allow the tree.
		gets  [3]int
		older bool
	}{
		"root leaf":      {putNode(t, s, leaf(append(receipts[:3:3], ver, move)...)), [3]int{1, 1, 1}, false},
		"first key":      {above(leaf(receipts...), leaf(ver), leaf(move)), [3]int{2, 2, 2}, false},
		"leaf below":     {above(leaf(receipts[0]), leaf(receipts[1], receipts[2], ver, move)), [3]int{3, 3, 2}, false},
		"no new records": {above(leaf(receipts[0]), leaf(receipts[1:]...)), [3]int{3, 3, 2}, true},
	} {
		for _, version := range []uint32{0, 1, 2, 3, 4, 5, 6} {
			tr := tree(tt.root, 7)
			tr.ManifestVersion = version
			after := ""
			for i, gets := range tt.gets {
				l := &keyLog{Getter: s}
				got, more, err := reviewindex.ForgeOperations(t.Context(), l, tr, "forge-1", after, 1)
				if version != 5 && (!tt.older || version != 3 && version != 4) {
					if got != nil || more || !errors.Is(err, reviewindex.ErrNode) {
						t.Errorf("%s in version %d: got %v, %t, %v, want ErrNode", name, version, got, more, err)
					}
					break
				}
				if err != nil || len(got) != 1 || string(got[0].Key) != forgeKey("forge-1", i+1) || more != (i < 2) {
					t.Fatalf("%s in version %d, page %d: got %+v, %t, %v", name, version, i, got, more, err)
				}
				if n := checkReads(t, l); n != gets {
					t.Errorf("%s in version %d, page %d: %d requests, want %d", name, version, i, n, gets)
				}
				after = operationID(i + 1)
			}
		}
	}

	// The new records follow the sequence rule too.
	tr := tree(putNode(t, s, leaf(receipts[0], ver)), 6)
	tr.ManifestVersion = 5
	if got, more, err := reviewindex.ForgeOperations(t.Context(), s, tr, "forge-1", "", 1); got != nil || more || !errors.Is(err, reviewindex.ErrNode) {
		t.Errorf("seq past the end: got %v, %t, %v, want ErrNode", got, more, err)
	}
}
