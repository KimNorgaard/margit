package reviewindex_test

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// getter counts the requests that reach the store.
type getter struct {
	objectstore.Getter
	gets int
}

func (g *getter) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	g.gets++
	return g.Getter.Get(ctx, key, v)
}

func putBytes(tb testing.TB, s *fake.Store, b []byte) *margitv1.ObjectRef {
	tb.Helper()
	key := nodePrefix + ulid.New(time.Now())
	if _, err := s.Put(tb.Context(), key, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		tb.Fatal(err)
	}
	sum := sha512.Sum384(b)
	return &margitv1.ObjectRef{Key: key, Size: uint64(len(b)), Sha384: sum[:]}
}

func putNode(tb testing.TB, s *fake.Store, n *margitv1.ReviewNode) *margitv1.ObjectRef {
	tb.Helper()
	return putBytes(tb, s, encode(tb, n))
}

// numberedKey returns a ref key that sorts by i.
func numberedKey(i int) []byte { return fmt.Appendf(nil, "\x02%048d", i) }

const (
	treeLeaves  = 60
	treeRecords = 2 * treeLeaves
	treeThrough = 2 * treeRecords
)

// putTree stores a root of level 2 over two branches of 30 leaves with two
// records each. The records have the keys 2, 4, up to treeThrough, and the key's
// number as seq. path holds the references to the root and to the branch and
// leaf that hold the first record.
func putTree(tb testing.TB, s *fake.Store) (path [3]*margitv1.ObjectRef) {
	tb.Helper()
	root := &margitv1.ReviewNode{SchemaVersion: 1, RepoId: idA, Level: 2}
	next := 2
	for range 2 {
		b := &margitv1.ReviewNode{SchemaVersion: 1, RepoId: idA, Level: 1}
		for range treeLeaves / 2 {
			l := leaf(record(numberedKey(next), uint64(next), ""), record(numberedKey(next+2), uint64(next+2), ""))
			b.Children = append(b.Children, &margitv1.ReviewChild{FirstKey: numberedKey(next), Node: putNode(tb, s, l)})
			next += 4
		}
		root.Children = append(root.Children, &margitv1.ReviewChild{FirstKey: b.GetChildren()[0].GetFirstKey(), Node: putNode(tb, s, b)})
		if path[1] == nil {
			path[1], path[2] = root.GetChildren()[0].GetNode(), b.GetChildren()[0].GetNode()
		}
	}
	path[0] = putNode(tb, s, root)
	return path
}

func TestLookup(t *testing.T) {
	s := fake.New(nil)
	root := putTree(t, s)[0]
	for i := range treeThrough + 3 {
		g := &getter{Getter: s}
		r, found, err := reviewindex.Lookup(t.Context(), g, tree(root, treeThrough), numberedKey(i))
		if err != nil {
			t.Fatalf("key %d: %v", i, err)
		}
		if want := i >= 2 && i <= treeThrough && i%2 == 0; found != want {
			t.Errorf("key %d: found = %t, want %t", i, found, want)
		}
		if found && (!bytes.Equal(r.Key, numberedKey(i)) || r.Seq != uint64(i)) {
			t.Errorf("key %d: got %+v", i, r)
		}
		// The root alone shows that a key before its first one is absent.
		want := 3
		if i < 2 {
			want = 1
		}
		if g.gets != want {
			t.Errorf("key %d: %d requests, want %d", i, g.gets, want)
		}
	}
}

func TestLookupRootLeaf(t *testing.T) {
	s := fake.New(nil)
	pullRequest := made(reviewindex.PullRequestKey(idA)).key
	full := putNode(t, s, leaf(refRecord(refKey1), record(pullRequest, 0, "opaque")))
	empty := putNode(t, s, leaf())

	r, found, err := reviewindex.Lookup(t.Context(), s, tree(full, 1), pullRequest)
	if err != nil || !found || !bytes.Equal(r.Key, pullRequest) || r.Seq != 0 || string(r.UncheckedValue) != "opaque" {
		t.Errorf("pull request: got %+v, %t, %v", r, found, err)
	}
	if r, found, err := reviewindex.Lookup(t.Context(), s, tree(empty, 1), pullRequest); found || err != nil {
		t.Errorf("empty index: got %+v, %t, %v", r, found, err)
	}
}

// Every one of these is refused before any request.
func TestLookupInvalidInput(t *testing.T) {
	s := fake.New(nil)
	good := putNode(t, s, leaf(refRecord(refKey1)))
	with := func(edit func(*margitv1.ObjectRef)) *margitv1.ObjectRef {
		ref := proto.CloneOf(good)
		edit(ref)
		return ref
	}
	unknown := with(func(r *margitv1.ObjectRef) {
		r.ProtoReflect().SetUnknown(protowire.AppendVarint(protowire.AppendTag(nil, 99, protowire.VarintType), 1))
	})

	for name, tt := range map[string]struct {
		repo    string
		root    *margitv1.ObjectRef
		through uint64
		key     []byte
		want    error
	}{
		"no root":            {idA, nil, 1, refKey1, reviewindex.ErrNode},
		"other repository":   {idB, good, 1, refKey1, reviewindex.ErrNode},
		"invalid repository": {"r", with(func(r *margitv1.ObjectRef) { r.Key = "repos/r/review/" + idB }), 1, refKey1, reviewindex.ErrNode},
		"other kind of object": {
			idA, with(func(r *margitv1.ObjectRef) { r.Key = "repos/" + idA + "/checkpoints/" + idB }), 1, refKey1, reviewindex.ErrNode,
		},
		"key with a path": {idA, with(func(r *margitv1.ObjectRef) { r.Key = nodePrefix + "../manifest" }), 1, refKey1, reviewindex.ErrNode},
		"size 0":          {idA, with(func(r *margitv1.ObjectRef) { r.Size = 0 }), 1, refKey1, reviewindex.ErrNode},
		"size 16,385":     {idA, with(func(r *margitv1.ObjectRef) { r.Size = 16<<10 + 1 }), 1, refKey1, reviewindex.ErrNode},
		"largest size":    {idA, with(func(r *margitv1.ObjectRef) { r.Size = math.MaxUint64 }), 1, refKey1, reviewindex.ErrNode},
		"short digest":    {idA, with(func(r *margitv1.ObjectRef) { r.Sha384 = r.GetSha384()[:47] }), 1, refKey1, reviewindex.ErrNode},
		"unknown field":   {idA, unknown, 1, refKey1, reviewindex.ErrNode},
		"no through_seq":  {idA, good, 0, refKey1, reviewindex.ErrNode},
		"no key":          {idA, good, 1, nil, reviewindex.ErrKey},
		"malformed key":   {idA, good, 1, refKey1[:48], reviewindex.ErrKey},
	} {
		g := &getter{Getter: s}
		tr := tree(tt.root, tt.through)
		tr.RepoID = tt.repo
		_, found, err := reviewindex.Lookup(t.Context(), g, tr, tt.key)
		if found || !errors.Is(err, tt.want) {
			t.Errorf("%s: got %t, %v, want %v", name, found, err, tt.want)
		}
		if g.gets != 0 {
			t.Errorf("%s: %d requests, want none", name, g.gets)
		}
	}
}

// A node that can't be read never looks like an absent record.
func TestLookupUnreadableNode(t *testing.T) {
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

			// Key 3 is absent, and the leaf that would hold it is the first one.
			for _, i := range []int{2, 3} {
				g := &getter{Getter: s}
				_, found, err := reviewindex.Lookup(t.Context(), g, tree(path[0], treeThrough), numberedKey(i))
				if found || !errors.Is(err, tt.want) {
					t.Errorf("%s at depth %d, key %d: got %t, %v, want %v", name, depth, i, found, err, tt.want)
					continue
				}
				if !errors.Is(tt.want, reviewindex.ErrNode) && errors.Is(err, reviewindex.ErrNode) {
					t.Errorf("%s at depth %d: %v is also ErrNode", name, depth, err)
				}
				if g.gets != depth+1 {
					t.Errorf("%s at depth %d: %d requests, want %d", name, depth, g.gets, depth+1)
				}
				if strings.Contains(err.Error(), string(numberedKey(i)[1:])) {
					t.Errorf("%s at depth %d: error repeats the key: %v", name, depth, err)
				}
			}
		}
	}

	s := fake.New(nil)
	root := putTree(t, s)[0]
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, found, err := reviewindex.Lookup(ctx, s, tree(root, treeThrough), numberedKey(2)); found || !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: got %t, %v", found, err)
	}
}

// These objects match the digests in their references.
func TestLookupMalformedNode(t *testing.T) {
	s := fake.New(nil)
	foreign := leaf(refRecord(refKey1))
	foreign.RepoId = idB
	// The digest matches, so only the size gives it away.
	wrongSize := putNode(t, s, leaf(refRecord(refKey1)))
	wrongSize.Size++
	over := func(level uint64, child *margitv1.ReviewNode) *margitv1.ObjectRef {
		root := branch(level, refKey1)
		root.GetChildren()[0].Node = putNode(t, s, child)
		return putNode(t, s, root)
	}

	for name, tt := range map[string]struct {
		root *margitv1.ObjectRef
		gets int
	}{
		"wrong size":              {wrongSize, 1},
		"not a node":              {putBytes(t, s, []byte{0xff}), 1},
		"other repository":        {putNode(t, s, foreign), 1},
		"child of other repo":     {over(1, foreign), 2},
		"child of wrong level":    {over(2, leaf(refRecord(refKey1))), 2},
		"child without the key":   {over(1, leaf(refRecord(refKey2))), 2},
		"empty child":             {over(1, leaf()), 2},
		"requested seq too high":  {putNode(t, s, leaf(record(refKey1, 6, ""))), 1},
		"seq too high beside key": {putNode(t, s, leaf(record(refKey1, 5, ""), record(refKey2, 6, ""))), 1},
		"seq too high in child":   {over(1, leaf(record(refKey1, 5, ""), record(refKey2, 6, ""))), 2},
	} {
		g := &getter{Getter: s}
		_, found, err := reviewindex.Lookup(t.Context(), g, tree(tt.root, 5), refKey1)
		if found || !errors.Is(err, reviewindex.ErrNode) {
			t.Errorf("%s: got %t, %v, want ErrNode", name, found, err)
		}
		if g.gets != tt.gets {
			t.Errorf("%s: %d requests, want %d", name, g.gets, tt.gets)
		}
	}
}

// endless is an object whose body never ends, or fails with err if it is set.
type endless struct {
	err    error
	read   int
	closed bool
}

func (e *endless) Get(context.Context, string, objectstore.Version) (*objectstore.Object, error) {
	return &objectstore.Object{Body: e, Size: 100}, nil
}

func (e *endless) Read(p []byte) (int, error) {
	if e.err != nil {
		return 0, e.err
	}
	e.read += len(p)
	return len(p), nil
}

func (e *endless) Close() error {
	e.closed = true
	return nil
}

var _ io.ReadCloser = (*endless)(nil)

func TestLookupBody(t *testing.T) {
	e := &endless{}
	ref := &margitv1.ObjectRef{Key: nodePrefix + idB, Size: 100, Sha384: make([]byte, 48)}
	_, found, err := reviewindex.Lookup(t.Context(), e, tree(ref, 1), refKey1)
	if found || !errors.Is(err, reviewindex.ErrNode) {
		t.Errorf("got %t, %v, want ErrNode", found, err)
	}
	if e.read != 101 || !e.closed {
		t.Errorf("read %d bytes, closed = %t, want 101 and true", e.read, e.closed)
	}

	e = &endless{err: io.ErrUnexpectedEOF}
	_, found, err = reviewindex.Lookup(t.Context(), e, tree(ref, 1), refKey1)
	if found || !errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, reviewindex.ErrNode) || !e.closed {
		t.Errorf("lost connection: got %t, %v, closed = %t", found, err, e.closed)
	}
}

// The manifest's version decides which keys a lookup takes and which nodes it
// accepts.
func TestLookupManifestVersion(t *testing.T) {
	s := fake.New(nil)
	automatic := automaticVersionRecord(marshal(t, automaticVersion()))
	mixed := putNode(t, s, leaf(refRecord(refKey1), record(automatic.Key, automatic.Seq, string(automatic.UncheckedValue))))
	old := putNode(t, s, leaf(refRecord(refKey1)))

	for name, tt := range map[string]struct {
		version uint32
		root    *margitv1.ObjectRef
		key     []byte
		found   bool
		want    error
		gets    int
	}{
		"automatic version":            {5, mixed, automatic.Key, true, nil, 1},
		"ref beside it":                {5, mixed, refKey1, true, nil, 1},
		"absent automatic version":     {5, old, automatic.Key, false, nil, 1},
		"unknown kind":                 {5, mixed, []byte("\x0c" + idC), false, reviewindex.ErrKey, 0},
		"version 3, automatic version": {3, old, automatic.Key, false, reviewindex.ErrKey, 0},
		"version 4, automatic version": {4, old, automatic.Key, false, reviewindex.ErrKey, 0},
		"version 3, ref beside it":     {3, mixed, refKey1, false, reviewindex.ErrNode, 1},
		"version 4, ref beside it":     {4, mixed, refKey1, false, reviewindex.ErrNode, 1},
		"version 4":                    {4, old, refKey1, true, nil, 1},
		"no version":                   {0, old, refKey1, false, reviewindex.ErrNode, 0},
		"version without an index":     {2, old, refKey1, false, reviewindex.ErrNode, 0},
		"unknown version":              {6, old, refKey1, false, reviewindex.ErrNode, 0},
	} {
		g := &getter{Getter: s}
		tr := tree(tt.root, 7)
		tr.ManifestVersion = tt.version
		r, found, err := reviewindex.Lookup(t.Context(), g, tr, tt.key)
		if found != tt.found || !errors.Is(err, tt.want) || found && !bytes.Equal(r.Key, tt.key) {
			t.Errorf("%s: got %+v, %t, %v, want %t, %v", name, r, found, err, tt.found, tt.want)
		}
		if g.gets != tt.gets {
			t.Errorf("%s: %d requests, want %d", name, g.gets, tt.gets)
		}
	}
}

func TestLookupVersion(t *testing.T) {
	person := record(made(reviewindex.VersionKey(idC, idB)).key, 7, string(marshal(t, version())))
	key := automaticVersionRecord(nil).Key
	automatic := record(key, 7, string(marshal(t, automaticVersion())))
	badPerson, badAutomatic := record(person.GetKey(), 7, "garbage"), record(key, 7, "garbage")

	for name, tt := range map[string]struct {
		version uint32
		records []*margitv1.ReviewRecord
		found   *margitv1.ReviewRecord
		want    error
		gets    int
	}{
		"version 3, person":        {3, []*margitv1.ReviewRecord{person}, person, nil, 1},
		"version 4, person":        {4, []*margitv1.ReviewRecord{person}, person, nil, 1},
		"version 5, person":        {5, []*margitv1.ReviewRecord{person}, person, nil, 2},
		"version 5, automatic":     {5, []*margitv1.ReviewRecord{automatic}, automatic, nil, 2},
		"version 4, neither":       {4, nil, nil, nil, 1},
		"version 5, neither":       {5, nil, nil, nil, 2},
		"version 4, automatic":     {4, []*margitv1.ReviewRecord{automatic}, nil, reviewindex.ErrNode, 1},
		"version 5, both":          {5, []*margitv1.ReviewRecord{person, automatic}, nil, reviewindex.ErrRecord, 2},
		"version 4, bad person":    {4, []*margitv1.ReviewRecord{badPerson}, nil, reviewindex.ErrRecord, 1},
		"version 5, bad person":    {5, []*margitv1.ReviewRecord{badPerson}, nil, reviewindex.ErrRecord, 1},
		"version 5, bad automatic": {5, []*margitv1.ReviewRecord{badAutomatic}, nil, reviewindex.ErrRecord, 2},
	} {
		s := fake.New(nil)
		g := &getter{Getter: s}
		tr := tree(putNode(t, s, leaf(tt.records...)), 7)
		tr.ManifestVersion = tt.version
		r, found, err := reviewindex.LookupVersion(t.Context(), g, tr, idC, idB)
		if found != (tt.found != nil) || !errors.Is(err, tt.want) || !bytes.Equal(r.Key, tt.found.GetKey()) || !bytes.Equal(r.UncheckedValue, tt.found.GetValue()) {
			t.Errorf("%s: got %+v, %t, %v, want %v, %v", name, r, found, err, tt.found, tt.want)
		}
		if g.gets != tt.gets {
			t.Errorf("%s: %d requests, want %d", name, g.gets, tt.gets)
		}
	}

	g := &getter{Getter: fake.New(nil)}
	for name, ids := range map[string][2]string{"pull request ID": {"", idB}, "version ID": {idC, ""}} {
		if _, found, err := reviewindex.LookupVersion(t.Context(), g, tree(nil, 7), ids[0], ids[1]); found || !errors.Is(err, reviewindex.ErrKey) || g.gets != 0 {
			t.Errorf("invalid %s: %t, %v after %d requests, want ErrKey and none", name, found, err, g.gets)
		}
	}
}

// An intact record of one kind doesn't hide that the path to the other can't be
// read.
func TestLookupVersionUnreadablePath(t *testing.T) {
	personKey := made(reviewindex.VersionKey(idC, idB)).key
	automatic := automaticVersionRecord(marshal(t, automaticVersion()))
	absentKey := []byte("\x0a" + idC + idA)
	value := string(marshal(t, version()))

	for name, tt := range map[string]struct {
		person, automatic *margitv1.ReviewRecord
	}{
		"person":    {record(personKey, 7, value), record(absentKey, 7, "x")},
		"automatic": {refRecord(refKey1), record(automatic.Key, 7, string(automatic.UncheckedValue))},
	} {
		for damaged := range 2 {
			for fault, want := range map[string]error{"missing": objectstore.ErrNotFound, "flipped": reviewindex.ErrNode} {
				s := fake.New(nil)
				root := branch(1, tt.person.GetKey(), tt.automatic.GetKey())
				for i, r := range []*margitv1.ReviewRecord{tt.person, tt.automatic} {
					root.GetChildren()[i].Node = putNode(t, s, leaf(r))
				}
				tr := tree(putNode(t, s, root), 7)
				tr.ManifestVersion = 5
				if _, found, err := reviewindex.LookupVersion(t.Context(), s, tr, idC, idB); !found || err != nil {
					t.Fatalf("%s, intact: %t, %v", name, found, err)
				}

				f := fake.Corrupt()
				if fault == "missing" {
					f = fake.Fail(objectstore.ErrNotFound)
				}
				s.Add(fake.Rule{Op: fake.OpGet, Key: root.GetChildren()[damaged].GetNode().GetKey(), Fault: f})
				if r, found, err := reviewindex.LookupVersion(t.Context(), s, tr, idC, idB); found || r.Key != nil || !errors.Is(err, want) {
					t.Errorf("%s, leaf %d %s: got %+v, %t, %v, want %v", name, damaged, fault, r, found, err, want)
				}
			}
		}
	}
}

// A read of a tree that CheckRoot returned gives the error of the root without
// another request, but its own checks of the input come first.
func TestCheckRoot(t *testing.T) {
	errStore := errors.New("store is down")
	for name, tc := range map[string]struct {
		fault *fake.Fault
		edit  func(tr *reviewindex.Tree)
		gets  int
		want  error
	}{
		"intact":           {gets: 1},
		"store down":       {fault: new(fake.Fail(errStore)), gets: 1, want: errStore},
		"damaged":          {fault: new(fake.Corrupt()), gets: 1, want: reviewindex.ErrNode},
		"other repository": {edit: func(tr *reviewindex.Tree) { tr.RepoID = idB }, want: reviewindex.ErrNode},
		"no sequence":      {edit: func(tr *reviewindex.Tree) { tr.Review.ThroughSeq = 0 }, want: reviewindex.ErrNode},
	} {
		t.Run(name, func(t *testing.T) {
			s := fake.New(nil)
			tr := tree(putNode(t, s, leaf(introducer(t, 1, idA))), 1)
			if tc.edit != nil {
				tc.edit(&tr)
			}
			if tc.fault != nil {
				s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/review/*", Times: 1, Fault: *tc.fault})
			}
			l := &keyLog{Getter: s}
			tr = reviewindex.CheckRoot(t.Context(), l, tr)
			if len(l.keys) != tc.gets {
				t.Errorf("%d requests, want %d", len(l.keys), tc.gets)
			}

			// The store is healthy again, so only the remembered error can fail these.
			l.keys = nil
			if _, err := reviewindex.RecordedCommits(t.Context(), l, tr, []string{commit(1)}); !errors.Is(err, tc.want) {
				t.Errorf("RecordedCommits = %v, want %v", err, tc.want)
			}
			if tc.want == nil {
				return
			}
			key, err := reviewindex.IntroducerKey(commit(2), idA)
			if err != nil {
				t.Fatal(err)
			}
			r := reviewindex.Record{Key: key, Seq: tr.Review.GetThroughSeq() + 1}
			if _, _, err := reviewindex.Update(t.Context(), l, tr, []reviewindex.Record{r}); !errors.Is(err, tc.want) {
				t.Errorf("Update = %v, want %v", err, tc.want)
			}
			if _, _, err := reviewindex.Update(t.Context(), l, tr, []reviewindex.Record{r, r}); !errors.Is(err, reviewindex.ErrKey) {
				t.Errorf("Update with a repeated record = %v, want %v", err, reviewindex.ErrKey)
			}
			if len(l.keys) != 0 {
				t.Errorf("%d requests after CheckRoot failed, want none", len(l.keys))
			}
		})
	}
}
