package storageapi_test

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// recording keeps the key of every GET.
type recording struct {
	*fake.Store
	keys []string
}

func (r *recording) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	r.keys = append(r.keys, key)
	return r.Store.Get(ctx, key, ifNoneMatch)
}

// reviewVerify is the repository of newVerifyEnv with a review index. m is a
// manifest with review state, which most tests don't store, so that they can
// damage it freely. The entry at its seq signs that state.
type reviewVerify struct {
	*verifyEnv
	m     *margitv1.Manifest
	nodes []string // The keys of all nodes, sorted.
	leaf  string   // The key of a node below the root.
}

// newReviewVerify builds an index that is complete up to through. With fold, a
// checkpoint holds the signed head entry.
func newReviewVerify(t *testing.T, through uint64, fold bool) *reviewVerify {
	t.Helper()
	v := &reviewVerify{verifyEnv: newVerifyEnv(t)}
	put := func(ref *margitv1.ObjectRef, b []byte) {
		t.Helper()
		if _, err := v.s.Put(t.Context(), ref.GetKey(), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
			t.Fatal(err)
		}
	}
	packed, err := reviewindex.NewRoot(v.id).Pack()
	if err != nil {
		t.Fatal(err)
	}
	sum := sha512.Sum384(packed[0].Bytes)
	empty := &margitv1.ObjectRef{Key: "repos/" + v.id + "/review/01JF000000000000000000000E", Size: uint64(len(packed[0].Bytes)), Sha384: sum[:]}
	put(empty, packed[0].Bytes)
	records := make([]reviewindex.Record, 1000)
	for i := range records {
		key, err := reviewindex.RefKey(fmt.Appendf(nil, "refs/heads/r%d", i))
		if err != nil {
			t.Fatal(err)
		}
		records[i] = reviewindex.Record{Key: key, Seq: through}
	}
	root, nodes, err := reviewindex.Update(t.Context(), v.s, reviewindex.Tree{RepoID: v.id, ManifestVersion: manifest.ReviewSchemaVersion, Review: &margitv1.ReviewState{Root: empty, ThroughSeq: through - 1}}, records)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range nodes {
		put(n.Ref, n.Bytes)
		v.nodes = append(v.nodes, n.Ref.GetKey())
		if n.Ref.GetKey() != root.GetKey() {
			v.leaf = n.Ref.GetKey()
		}
	}
	slices.Sort(v.nodes)
	if len(v.nodes) < 3 {
		t.Fatalf("%d nodes, want a root and several leaves", len(v.nodes))
	}

	v.m = proto.CloneOf(read(t, v.env, v.id).Manifest)
	review := &margitv1.ReviewState{Marker: "initial-01JF000000000000000000000M", ThroughSeq: through, Root: root}
	v.m.SchemaVersion, v.m.Review = manifest.ReviewSchemaVersion, review
	hash, err := wal.ReviewHash(v.id, v.m)
	if err != nil {
		t.Fatal(err)
	}
	v.resign(t, 0, func(e *margitv1.Entry) { e.ReviewSha384 = hash })
	if fold {
		v.m.SchemaVersion, v.m.Review = manifest.SchemaVersion, nil
		v.putManifest(t, v.m)
		if _, err := compact.New(v.s, gitexectest.Runner(), t.TempDir(), time.Now).Compact(t.Context(), v.id, v.m.GetSeq(), true); err != nil {
			t.Fatal(err)
		}
		v.m = proto.CloneOf(read(t, v.env, v.id).Manifest)
		if n := len(v.m.GetEntries()); n != 0 {
			t.Fatalf("%d entries left in the manifest, want none", n)
		}
		v.m.SchemaVersion, v.m.Review = manifest.ReviewSchemaVersion, review
	}
	return v
}

// resign replaces the entry that is below entries under the newest one in m with
// an edited and signed copy, and returns its key.
func (v *reviewVerify) resign(t *testing.T, below int, edit func(e *margitv1.Entry)) string {
	t.Helper()
	i := len(v.m.GetEntries()) - 1 - below
	_, e, err := wal.Read(t.Context(), v.s, signingtest.Verifier(t, fake.New(time.Now)), v.id, v.m.GetEntries()[i])
	if err != nil {
		t.Fatal(err)
	}
	edit(e)

	// putEntry has one key for each seq, and newReviewVerify can have used it.
	key := fmt.Sprintf("repos/%s/wal/%020d-01JF000000000000000000000Z", v.id, e.GetSeq())
	if err := v.s.Delete(t.Context(), key); err != nil {
		t.Fatal(err)
	}

	// Some tests sign an entry that wal.Encode refuses.
	raw, err := proto.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	v.m.Entries[i] = v.putSigned(t, e.GetSeq(), raw)
	return key
}

// chain runs verify's checks on m and returns the review nodes it read, sorted,
// and the number of all its GETs.
func (v *reviewVerify) chain(t *testing.T) (nodes []string, gets int, entries uint64, problems []storageapiv1.Problem, err error) {
	t.Helper()
	s := &recording{Store: v.s}
	entries, problems, err = storageapi.VerifyChain(t.Context(), storageapi.Config{
		Store: s, Verifier: signingtest.Verifier(t, fake.New(time.Now)),
	}, v.id, v.m)
	for _, key := range s.keys {
		if strings.Contains(key, "/review/") {
			nodes = append(nodes, key)
		}
	}
	slices.Sort(nodes)
	return nodes, len(s.keys), entries, problems, err
}

// TestVerifyReviewIndex reads every node of an intact index once, also when a
// checkpoint holds the head entry and when the index ends below the manifest.
func TestVerifyReviewIndex(t *testing.T) {
	for name, tc := range map[string]struct {
		through uint64
		fold    bool
	}{
		"direct":                      {through: 8},
		"in a checkpoint":             {through: 8, fold: true},
		"with a gap":                  {through: 5},
		"with a gap, in a checkpoint": {through: 5, fold: true},
	} {
		t.Run(name, func(t *testing.T) {
			v := newReviewVerify(t, tc.through, tc.fold)
			nodes, _, entries, problems, err := v.chain(t)
			if err != nil || len(problems) != 0 || entries != 8 {
				t.Errorf("%d entries, problems %v, error %v, want 8 and none", entries, problems, err)
			}
			if !slices.Equal(nodes, v.nodes) {
				t.Errorf("read nodes %q, want each of %q once", nodes, v.nodes)
			}
		})
	}
}

// TestVerifyReviewUnsigned reads no node unless the head entry that pods check
// signs the review state.
func TestVerifyReviewUnsigned(t *testing.T) {
	for name, tc := range map[string]struct {
		// change returns the keys of the problems to expect.
		change func(t *testing.T, v *reviewVerify) []string
	}{
		"no review hash": {func(t *testing.T, v *reviewVerify) []string {
			t.Helper()
			return []string{v.resign(t, 0, func(e *margitv1.Entry) { e.ReviewSha384 = nil })}
		}},
		"other root": {func(_ *testing.T, v *reviewVerify) []string {
			v.m.Review.Root.Key = v.leaf
			return []string{v.m.GetEntries()[len(v.m.GetEntries())-1].GetKey()}
		}},
		"other through_seq": {func(_ *testing.T, v *reviewVerify) []string {
			v.m.Review.ThroughSeq--
			return []string{v.m.GetEntries()[len(v.m.GetEntries())-1].GetKey()}
		}},
		"no review state": {func(_ *testing.T, v *reviewVerify) []string {
			v.m.Review = nil
			return []string{v.m.GetEntries()[len(v.m.GetEntries())-1].GetKey()}
		}},
		"signed one entry below only": {func(t *testing.T, v *reviewVerify) []string {
			t.Helper()
			var hash []byte
			key := v.resign(t, 0, func(e *margitv1.Entry) { hash, e.ReviewSha384 = e.GetReviewSha384(), nil })
			v.resign(t, 1, func(e *margitv1.Entry) { e.ReviewSha384 = hash })
			return []string{key}
		}},
		"damaged head entry": {func(t *testing.T, v *reviewVerify) []string {
			t.Helper()
			key := v.m.GetEntries()[len(v.m.GetEntries())-1].GetKey()
			v.overwrite(t, key, []byte("junk"))
			return []string{key}
		}},
		// Pods check the last entry at the manifest's seq, so the good one before
		// it doesn't count.
		"second head entry": {func(t *testing.T, v *reviewVerify) []string {
			t.Helper()
			last := proto.CloneOf(v.m.GetEntries()[len(v.m.GetEntries())-1])
			last.Key = last.GetKey()[:len(last.GetKey())-1] + "Y"
			v.m.Entries = append(v.m.GetEntries(), last)
			return []string{last.GetKey(), manifest.Key(v.id)}
		}},
		"second head entry without a ULID": {func(_ *testing.T, v *reviewVerify) []string {
			key := v.appendHead("%020d-junk")
			return []string{key, manifest.Key(v.id)}
		}},
		"only an unpadded head entry": {func(_ *testing.T, v *reviewVerify) []string {
			key := v.appendHead("%d-01JF000000000000000000000Y")
			n := len(v.m.GetEntries())
			v.m.Entries = slices.Delete(v.m.GetEntries(), n-2, n-1)
			return []string{key}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			v := newReviewVerify(t, 8, false)
			want := tc.change(t, v)
			slices.Sort(want)
			nodes, _, _, problems, err := v.chain(t)
			if got := problemKeys(problems); err != nil || !slices.Equal(got, want) {
				t.Errorf("problems %v, error %v, want problems %q", problems, err, want)
			}
			if len(nodes) != 0 {
				t.Errorf("read nodes %q, want none", nodes)
			}
		})
	}
}

// TestVerifyReviewAutomaticHead registers an automatic version at the head of a
// version 3 or 4 manifest, whose review state the entry signs. The guard refuses
// that manifest, so verify reads no node, and it still reads every entry.
func TestVerifyReviewAutomaticHead(t *testing.T) {
	for _, version := range []uint32{manifest.ReviewSchemaVersion, manifest.RefPolicySchemaVersion} {
		v := newReviewVerify(t, 8, false)
		v.m.SchemaVersion = version
		oid := strings.Repeat("c", 40)
		head := v.resign(t, 0, func(e *margitv1.Entry) {
			e.Actor, e.ActorTokenId, e.ActorAccountId, e.RequestId = "forge:client-7", "", "", "01ARYZ6S41TSV4RRFFQ69G5FB2"
			e.Body = &margitv1.Entry_RegisterAutomaticVersion{RegisterAutomaticVersion: &margitv1.RegisterAutomaticVersion{
				PullRequestId: pullRequestID, VersionId: "01ARYZ6S41TSV4RRFFQ69G5FC3",
				Version: &margitv1.ReviewAutomaticVersion{
					ForgeClientId: "client-7", PreviousVersionId: "01ARYZ6S41TSV4RRFFQ69G5FC1", SourceSeq: e.GetSeq() - 1,
					SourceOid: oid, TargetOid: oid, MergeBase: oid,
				},
			}}
			if err := wal.CheckReviewHash(v.id, v.m, e); err != nil {
				t.Fatalf("version %d: the entry %v, want a matching hash", version, err)
			}
		})

		nodes, _, entries, problems, err := v.chain(t)
		want := fmt.Sprintf("registers an automatic version, and manifest version %d", version)
		if err != nil || entries != 8 || len(problems) == 0 || problems[0].Key != head || !strings.Contains(problems[0].Message, want) {
			t.Errorf("version %d: %d entries, problems %v, error %v, want 8 and %q for %s first", version, entries, problems, err, want, head)
		}
		if len(nodes) != 0 {
			t.Errorf("version %d: read nodes %q, want none", version, nodes)
		}
	}
}

// appendHead adds a copy of the last descriptor in m under a key whose name has
// the given format for the manifest's seq, and returns the key. It has no object.
func (v *reviewVerify) appendHead(format string) string {
	last := proto.CloneOf(v.m.GetEntries()[len(v.m.GetEntries())-1])
	last.Key = "repos/" + v.id + "/wal/" + fmt.Sprintf(format, v.m.GetSeq())
	v.m.Entries = append(v.m.GetEntries(), last)
	return last.GetKey()
}

// TestVerifyReviewMalformedHead puts a descriptor with a wrongly padded seq after
// the head entry. Pods skip it, so verify reports it and still checks the index.
func TestVerifyReviewMalformedHead(t *testing.T) {
	for name, format := range map[string]string{
		"unpadded":          "%d-01JF000000000000000000000Y",
		"padded too far":    "%021d-01JF000000000000000000000Y",
		"padded too little": "%019d-01JF000000000000000000000Y",
	} {
		t.Run(name, func(t *testing.T) {
			v := newReviewVerify(t, 8, false)
			want := []string{v.appendHead(format), manifest.Key(v.id)}
			slices.Sort(want)
			v.s.Add(fake.Rule{Op: fake.OpGet, Key: v.leaf, Times: 1, Fault: fake.Fail(objectstore.ErrNotFound)})
			_, _, _, problems, err := v.chain(t)
			if got := problemKeys(problems); err != nil || !slices.Contains(got, v.leaf) {
				t.Errorf("problems %v, error %v, want one for the missing node %s", problems, err, v.leaf)
			}

			nodes, _, _, problems, err := v.chain(t)
			if got := problemKeys(problems); err != nil || !slices.Equal(got, want) {
				t.Errorf("problems %v, error %v, want problems %q", problems, err, want)
			}
			if !slices.Equal(nodes, v.nodes) {
				t.Errorf("read nodes %q, want each of %q once", nodes, v.nodes)
			}
		})
	}
}

func problemKeys(ps []storageapiv1.Problem) []string {
	return problems(&storageapiv1.VerifyReport{Problems: ps})
}

// TestVerifyReviewNode damages the root or a leaf. A damaged node is a problem
// under its own key and hides none of the entries. A store error is no problem.
// The stored manifest names no node, so a missing one is a problem even when the
// current manifest no longer names it.
func TestVerifyReviewNode(t *testing.T) {
	errStore := errors.New("store is down")
	v := newReviewVerify(t, 8, false)
	for name, tc := range map[string]struct {
		fault fake.Fault
		fails bool
	}{
		"missing":     {fault: fake.Fail(objectstore.ErrNotFound)},
		"cut short":   {fault: fake.Truncate(10)},
		"flipped":     {fault: fake.Corrupt()},
		"unavailable": {fault: fake.Fail(errStore), fails: true},
	} {
		for where, key := range map[string]string{"root": v.m.GetReview().GetRoot().GetKey(), "leaf": v.leaf} {
			v.s.Add(fake.Rule{Op: fake.OpGet, Key: key, Times: 1, Fault: tc.fault})
			_, _, entries, problems, err := v.chain(t)
			if tc.fails {
				if !errors.Is(err, errStore) || len(problems) != 0 {
					t.Errorf("%s %s: problems %v, error %v, want only the store's error", name, where, problems, err)
				}
				continue
			}
			if err != nil || entries != 8 || len(problems) != 1 || problems[0].Key != key || !strings.HasPrefix(problems[0].Message, "review index: ") {
				t.Errorf("%s %s: %d entries, problems %v, error %v, want 8 and one problem for %s", name, where, entries, problems, err, key)
			}
		}
	}
}

// TestVerifyReviewManifestVersion checks an index that has the source move of a
// pull request. Only version 5 allows it, and no writer stores one yet. If the head entry signs a hash with the other prefix, or the
// manifest's version has no hash, verify reports that entry and reads no node.
func TestVerifyReviewManifestVersion(t *testing.T) {
	v := newReviewVerify(t, 8, false)
	move, err := reviewindex.SourceMoveRecord("01JF000000000000000000000Q", 8, &margitv1.ReviewSourceMove{SourceSeq: 2})
	if err != nil {
		t.Fatal(err)
	}
	put := func(id string, n *margitv1.ReviewNode) *margitv1.ObjectRef {
		t.Helper()
		b, err := proto.Marshal(n)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha512.Sum384(b)
		ref := &margitv1.ObjectRef{Key: "repos/" + v.id + "/review/" + id, Size: uint64(len(b)), Sha384: sum[:]}
		if _, err := v.s.Put(t.Context(), ref.GetKey(), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
			t.Fatal(err)
		}
		return ref
	}
	refs, err := reviewindex.RefKey([]byte("refs/heads/main"))
	if err != nil {
		t.Fatal(err)
	}
	first := put("01JF000000000000000000000F", &margitv1.ReviewNode{SchemaVersion: 1, RepoId: v.id, Records: []*margitv1.ReviewRecord{
		{Key: refs, Seq: 8}, {Key: move.Key, Seq: move.Seq, Value: move.UncheckedValue},
	}})
	root := put("01JF000000000000000000000G", &margitv1.ReviewNode{SchemaVersion: 1, RepoId: v.id, Level: 1, Children: []*margitv1.ReviewChild{
		{FirstKey: refs, Node: first},
	}})
	v.m.Review.Root = root

	both := []string{first.GetKey(), root.GetKey()}
	for _, tc := range []struct {
		version, signed uint32
		nodes, problems []string // The head entry is the only problem if nodes is nil.
	}{
		{3, 3, both, []string{first.GetKey()}},
		{4, 4, both, []string{first.GetKey()}},
		{5, 5, both, nil},
		{version: 3, signed: 5},
		{version: 4, signed: 5},
		{version: 5, signed: 3},
		{version: 5, signed: 4},
		{version: 6, signed: 5},
	} {
		v.m.SchemaVersion = tc.signed
		hash, err := wal.ReviewHash(v.id, v.m)
		if err != nil {
			t.Fatal(err)
		}
		head := v.resign(t, 0, func(e *margitv1.Entry) { e.ReviewSha384 = hash })
		if tc.nodes == nil {
			tc.problems = []string{head}
		}

		v.m.SchemaVersion = tc.version
		nodes, _, entries, problems, err := v.chain(t)
		if got := problemKeys(problems); err != nil || entries != 8 || !slices.Equal(got, tc.problems) {
			t.Errorf("version %d, signed as %d: %d entries, problems %v, error %v, want 8 and problems %q", tc.version, tc.signed, entries, problems, err, tc.problems)
		}
		if !slices.Equal(nodes, tc.nodes) {
			t.Errorf("version %d, signed as %d: read nodes %q, want each of %q once", tc.version, tc.signed, nodes, tc.nodes)
		}
	}
}

// TestVerifyWithoutReview sends one GET for each entry and checkpoint when the
// manifest has no review state.
func TestVerifyWithoutReview(t *testing.T) {
	e := newVerifyEnv(t)
	v := &reviewVerify{verifyEnv: e, m: read(t, e.env, e.id).Manifest}
	_, gets, entries, problems, err := v.chain(t)
	if err != nil || len(problems) != 0 || entries != 8 || gets != 10 {
		t.Errorf("%d GETs, %d entries, problems %v, error %v, want 10, 8 and none", gets, entries, problems, err)
	}
}

// TestVerifyStoredReview verifies stored manifests of versions 3 to 5 through the
// API, before and after the root is damaged. It then stores each one with review
// state under a version whose review hash has the other prefix.
func TestVerifyStoredReview(t *testing.T) {
	for name, tc := range map[string]struct {
		review, policy  bool
		version, copied uint32 // The stored version, and that of the copy.
		seq             uint64
	}{
		"review":                      {review: true, version: 3, copied: 5, seq: 8},
		"ref policy":                  {policy: true, version: 4, seq: 9},
		"review and ref policy":       {review: true, policy: true, version: 4, copied: 5, seq: 9},
		"version 5":                   {review: true, version: 5, copied: 3, seq: 9},
		"version 5 with a ref policy": {review: true, policy: true, version: 5, copied: 4, seq: 10},
	} {
		t.Run(name, func(t *testing.T) {
			v := newReviewVerify(t, 8, false)
			if !tc.review {
				v.m.SchemaVersion, v.m.Review = manifest.SchemaVersion, nil
				v.resign(t, 0, func(e *margitv1.Entry) { e.ReviewSha384 = nil })
			}
			v.putManifest(t, v.m)
			if tc.policy {
				v.m = waltest.SetRefPolicy(t, v.s, signingtest.Signer(), v.id, mainPolicy("01JF000000000000000000000P", 1)).Manifest
			}
			if tc.version == manifest.AutomaticSchemaVersion {
				v.m = waltest.RaiseVersion(t, v.s, signingtest.Signer(), v.id).Manifest
			}
			if got := v.m.GetSchemaVersion(); got != tc.version {
				t.Fatalf("stored version %d, want %d", got, tc.version)
			}
			if rep := v.report(t); rep.Seq != tc.seq || rep.Entries != tc.seq || rep.Packs != 2 || len(rep.Problems) != 0 {
				t.Errorf("report %v, want %d entries, 2 packs and no problem", rep, tc.seq)
			}
			if !tc.review {
				return
			}
			root := v.m.GetReview().GetRoot().GetKey()
			v.overwrite(t, root, []byte("junk"))
			if got := problems(v.report(t)); !slices.Equal(got, []string{root}) {
				t.Errorf("problems with %q, want only the root %s", got, root)
			}

			// A walk starts at the root, so without a problem for the damaged root
			// verify read no node.
			v.m.SchemaVersion = tc.copied
			v.putManifest(t, v.m)
			head := v.m.GetEntries()[len(v.m.GetEntries())-1].GetKey()
			want := []storageapiv1.Problem{{Key: head, Message: "the entry signs other review state"}}
			if rep := v.report(t); rep.Entries != tc.seq || !slices.Equal(rep.Problems, want) {
				t.Errorf("stored as version %d: report %v, want %d entries and problems %v", tc.copied, rep, tc.seq, want)
			}
		})
	}
}
