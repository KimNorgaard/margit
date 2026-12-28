package reviewindex_test

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// allResults reads every page of the results of oid, and checks that each holds limit
// records unless none follow.
func allResults(t *testing.T, g objectstore.Getter, root *margitv1.ObjectRef, oid string, limit int) []reviewindex.Record {
	t.Helper()
	var all []reviewindex.Record
	var after []byte
	for {
		got, more, err := reviewindex.CheckResults(t.Context(), g, tree(root, 1), oid, after, limit)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) > limit || more && len(got) != limit {
			t.Fatalf("page of %d results, more %t, with the limit %d", len(got), more, limit)
		}
		all = append(all, got...)
		if !more {
			return all
		}
		after = got[len(got)-1].Key
	}
}

// Every way to cut the records into leaves and pages gives the results of one commit in
// key order, without those of its neighbors or a record of another kind.
func TestCheckResults(t *testing.T) {
	results := func(oid string, contexts ...string) []*margitv1.ReviewRecord {
		records := make([]*margitv1.ReviewRecord, 0, len(contexts))
		for _, name := range contexts {
			key, err := reviewindex.CheckResultKey(oid, name, "serviceaccount:ci")
			if err != nil {
				t.Fatal(err)
			}
			records = append(records, record(key, 1, name))
		}
		return records
	}
	records := slices.Concat(
		[]*margitv1.ReviewRecord{introducer(t, 4, idA), refRecord(refKey1)},
		results(commit(3), "build"), results(commit(4), "build", "lint", "test"), results(commit(5), "build"),
	)
	slices.SortFunc(records, func(a, b *margitv1.ReviewRecord) int { return bytes.Compare(a.GetKey(), b.GetKey()) })
	want := map[string]int{commit(2): 0, commit(3): 1, commit(4): 3, commit(5): 1, commit(6): 0}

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
		for oid, n := range want {
			for limit := 1; limit <= 4; limit++ {
				got := allResults(t, s, root, oid, limit)
				if len(got) != n {
					t.Errorf("cuts %b, commit %s, limit %d: %d results, want %d", cuts, oid, limit, len(got), n)
				}
				for i, r := range got {
					if !bytes.HasPrefix(r.Key[1:], []byte(oid)) || i > 0 && bytes.Compare(got[i-1].Key, r.Key) >= 0 {
						t.Errorf("cuts %b, commit %s, limit %d: result %d has key %q", cuts, oid, limit, i, r.Key)
					}
				}
			}
		}
	}
}

// A page costs what it returns, however many results the commit has.
func TestCheckResultsReads(t *testing.T) {
	const leaves = 50
	s := fake.New(nil)
	keys := make([][]byte, 2*leaves)
	for i := range keys {
		var err error
		if keys[i], err = reviewindex.CheckResultKey(oid, fmt.Sprintf("check/%d", i), "serviceaccount:ci"); err != nil {
			t.Fatal(err)
		}
	}
	slices.SortFunc(keys, bytes.Compare)
	top := &margitv1.ReviewNode{SchemaVersion: 1, RepoId: idA, Level: 1}
	for pair := range slices.Chunk(keys, 2) {
		node := putNode(t, s, leaf(record(pair[0], 1, "a"), record(pair[1], 1, "b")))
		top.Children = append(top.Children, &margitv1.ReviewChild{FirstKey: pair[0], Node: node})
	}
	root := putNode(t, s, top)

	for name, tc := range map[string]struct {
		after       []byte
		limit, gets int
		want        int
		more        bool
	}{
		"first":      {nil, 4, 4, 4, true}, // The root, two leaves and the one that shows that more follow.
		"middle":     {keys[49], 4, 5, 4, true},
		"last":       {keys[97], 4, 3, 2, false},
		"behind all": {keys[99], 4, 2, 0, false},
	} {
		l := &keyLog{Getter: s}
		got, more, err := reviewindex.CheckResults(t.Context(), l, tree(root, 1), oid, tc.after, tc.limit)
		if err != nil || len(got) != tc.want || more != tc.more {
			t.Errorf("%s: %d results, %t, %v, want %d, %t", name, len(got), more, err, tc.want, tc.more)
		}
		if n := checkReads(t, l); n != tc.gets {
			t.Errorf("%s: %d requests, want %d", name, n, tc.gets)
		}
	}
	if got := allResults(t, s, root, oid, 7); len(got) != len(keys) {
		t.Errorf("%d results in all pages, want %d", len(got), len(keys))
	}
}

// A leaf that can't be read or is damaged leaves no partial answer.
func TestCheckResultsUnreadable(t *testing.T) {
	key := func(name string) []byte {
		k, err := reviewindex.CheckResultKey(oid, name, "serviceaccount:ci")
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	keys := [][]byte{key("build"), key("lint")}
	slices.SortFunc(keys, bytes.Compare)
	errDown := errors.New("down")
	for name, tc := range map[string]struct {
		fault fake.Fault
		want  error
	}{
		"unreadable": {fake.Fail(errDown), errDown},
		"damaged":    {fake.Corrupt(), reviewindex.ErrNode},
	} {
		s := fake.New(nil)
		first, last := putNode(t, s, leaf(record(keys[0], 1, "a"))), putNode(t, s, leaf(record(keys[1], 1, "b")))
		root := putNode(t, s, &margitv1.ReviewNode{SchemaVersion: 1, RepoId: idA, Level: 1, Children: []*margitv1.ReviewChild{
			{FirstKey: keys[0], Node: first}, {FirstKey: keys[1], Node: last},
		}})
		s.Add(fake.Rule{Op: fake.OpGet, Key: last.GetKey(), Fault: tc.fault})
		if got, more, err := reviewindex.CheckResults(t.Context(), s, tree(root, 1), oid, nil, 2); !errors.Is(err, tc.want) || got != nil || more {
			t.Errorf("%s: %v, %t, %v, want %v", name, got, more, err, tc.want)
		}
	}
	for _, invalid := range []string{"", oid[:39], oid + "0", "HEAD"} {
		if _, _, err := reviewindex.CheckResults(t.Context(), nil, tree(nil, 1), invalid, nil, 1); !errors.Is(err, reviewindex.ErrKey) {
			t.Errorf("commit %q: %v, want ErrKey", invalid, err)
		}
		if reviewindex.ValidCommit(invalid) {
			t.Errorf("ValidCommit(%q) = true", invalid)
		}
	}
	if !reviewindex.ValidCommit(oid) {
		t.Errorf("ValidCommit(%q) = false", oid)
	}
	other, err := reviewindex.CheckResultKey(commit(3), "build", "serviceaccount:ci")
	if err != nil {
		t.Fatal(err)
	}
	for _, after := range [][]byte{{}, keys[0][:41], other, append(slices.Clone(keys[0]), 'x')} {
		if _, _, err := reviewindex.CheckResults(t.Context(), nil, tree(nil, 1), oid, after, 1); !errors.Is(err, reviewindex.ErrKey) {
			t.Errorf("after %q: %v, want ErrKey", after, err)
		}
	}
	if _, _, err := reviewindex.CheckResults(t.Context(), nil, tree(nil, 1), oid, nil, 0); err == nil {
		t.Error("limit 0: got no error")
	}
}
