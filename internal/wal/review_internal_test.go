package wal

import (
	"bytes"
	"context"
	"crypto/fips140"
	"crypto/sha1"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const reviewRepo = "01JF0000000000000000000000"

// slowStore holds each Put for the delay of its key, or for two seconds. It
// counts the Puts and lists the keys of those that succeeded, in order.
type slowStore struct {
	*fake.Store
	delay map[string]time.Duration

	mu           sync.Mutex
	active, peak int
	puts         map[string]int
	stored       []string
}

func (s *slowStore) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	s.mu.Lock()
	s.active++
	s.peak = max(s.peak, s.active)
	s.puts[key]++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.active--
		s.mu.Unlock()
	}()

	d, ok := s.delay[key]
	if !ok {
		d = 2 * time.Second
	}
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
	v, err := s.Store.Put(ctx, key, body, size, cond)
	if err == nil {
		s.mu.Lock()
		s.stored = append(s.stored, key)
		s.mu.Unlock()
	}
	return v, err
}

// newReviewUpload returns 100 nodes and a store that takes the first of them
// after one second.
func newReviewUpload() (*slowStore, *Writer, []reviewindex.NewNode) {
	nodes := make([]reviewindex.NewNode, 100)
	for i := range nodes {
		nodes[i] = reviewindex.NewNode{
			Ref:   &margitv1.ObjectRef{Key: "repos/" + reviewRepo + "/review/" + ulid.New(time.Now())},
			Bytes: []byte{byte(i)},
		}
	}
	s := &slowStore{
		Store: fake.New(time.Now),
		delay: map[string]time.Duration{nodes[0].Ref.GetKey(): time.Second},
		puts:  map[string]int{},
	}
	return s, NewWriter(s, NewGuard(s, nil), nil, time.Now), nodes
}

func readObject(t *testing.T, s objectstore.Getter, key string) []byte {
	t.Helper()
	o, err := s.Get(t.Context(), key, "")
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

func TestUploadReviewNodes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w, nodes := newReviewUpload()
		if err := w.uploadReviewNodes(t.Context(), nodes, &publication{}); err != nil {
			t.Fatal(err)
		}
		if len(s.puts) != len(nodes) || s.peak != 32 || s.active != 0 {
			t.Errorf("%d nodes sent with a peak of %d and %d left, want 100, 32 and 0", len(s.puts), s.peak, s.active)
		}
		for i, n := range nodes {
			if got := readObject(t, s, n.Ref.GetKey()); !bytes.Equal(got, n.Bytes) {
				t.Errorf("node %d holds %x, want %x", i, got, n.Bytes)
			}
		}
	})
}

// The first node fails while 31 others are in progress. Nothing else may start,
// and nothing may be sent again, even if the failed node landed.
func TestUploadReviewNodesFailure(t *testing.T) {
	errStore := errors.New("store refused")
	for name, tc := range map[string]struct {
		fault  *fake.Fault // nil for a key that is taken
		want   error
		stored []byte // what the key holds afterwards, nil for nothing
	}{
		"key taken":     {nil, objectstore.ErrPreconditionFailed, []byte("other")},
		"not sent":      {new(fake.Fail(errStore)), errStore, nil},
		"unknown":       {new(fake.Fail(objectstore.ErrUnknownOutcome)), objectstore.ErrUnknownOutcome, nil},
		"reply is lost": {new(fake.FailAfter(objectstore.ErrUnknownOutcome)), objectstore.ErrUnknownOutcome, []byte{0}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, nodes := newReviewUpload()
				key := nodes[0].Ref.GetKey()
				if tc.fault != nil {
					s.Add(fake.Rule{Op: fake.OpPut, Key: key, Fault: *tc.fault})
				} else if _, err := s.Store.Put(t.Context(), key, bytes.NewReader(tc.stored), int64(len(tc.stored)), objectstore.CreateOnly()); err != nil {
					t.Fatal(err)
				}

				if err := w.uploadReviewNodes(t.Context(), nodes, &publication{}); !errors.Is(err, tc.want) {
					t.Errorf("got %v, want %v", err, tc.want)
				}
				if len(s.puts) != 32 || s.puts[key] != 1 || s.active != 0 {
					t.Errorf("%d nodes sent, the failed one %d times, and %d left, want 32, 1 and 0", len(s.puts), s.puts[key], s.active)
				}
				if tc.stored == nil {
					if _, err := s.Get(t.Context(), key, ""); !errors.Is(err, objectstore.ErrNotFound) {
						t.Errorf("failed node: %v, want ErrNotFound", err)
					}
				} else if got := readObject(t, s, key); !bytes.Equal(got, tc.stored) {
					t.Errorf("failed node holds %x, want %x", got, tc.stored)
				}
			})
		})
	}
}

// A hung request ends after requestTimeout, also when ctx has no deadline.
func TestUploadReviewNodesTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w, nodes := newReviewUpload()
		s.delay[nodes[0].Ref.GetKey()] = time.Hour
		start := time.Now()
		err := w.uploadReviewNodes(t.Context(), nodes[:1], &publication{})
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != requestTimeout {
			t.Errorf("got %v after %v, want a timeout after %v", err, time.Since(start), requestTimeout)
		}
	})
}

func TestUploadReviewNodesCanceled(t *testing.T) {
	for name, tc := range map[string]struct {
		after time.Duration
		want  int
	}{
		"before":   {0, 0},
		"half way": {500 * time.Millisecond, 32},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, nodes := newReviewUpload()
				ctx, cancel := context.WithTimeout(t.Context(), tc.after)
				defer cancel()
				if err := w.uploadReviewNodes(ctx, nodes, &publication{}); !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("got %v, want context.DeadlineExceeded", err)
				}
				if len(s.puts) != tc.want || s.active != 0 {
					t.Errorf("%d nodes sent and %d left, want %d and 0", len(s.puts), s.active, tc.want)
				}
			})
		})
	}
}

// A commit that is canceled before its first node is sent is no publication.
func TestPublishCanceled(t *testing.T) {
	for name, tc := range map[string]struct {
		after time.Duration
		want  uint64
	}{
		"before":   {0, 0},
		"half way": {500 * time.Millisecond, 1},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, nodes := newReviewUpload()
				w.publishSeconds = metrics.NewRegistry().Histogram("publish", "Publish.", metrics.DefBuckets, "result")
				ctx, cancel := context.WithTimeout(t.Context(), tc.after)
				defer cancel()
				pub := &publication{}
				_, err := w.publish(ctx, reviewRepo, manifest.Snapshot{}, &margitv1.Manifest{}, "entry", nil, nodes, time.Now(), pub, false)
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("got %v, want context.DeadlineExceeded", err)
				}
				w.published(pub, err)
				if n := w.publishSeconds.Count("error"); n != tc.want || (len(s.puts) > 0) != (tc.want > 0) {
					t.Errorf("%d publications recorded after %d uploads, want %d", n, len(s.puts), tc.want)
				}
			})
		})
	}
}

// publishNodes commits an entry with 100 nodes on a new manifest. The entry
// takes one second and the manifest none, so either would land among the nodes
// if it didn't wait for them.
func publishNodes(t *testing.T, faults ...fake.Rule) (s *slowStore, nodes []reviewindex.NewNode, entryKey string, firstEntry time.Time, err error) {
	t.Helper()
	s, w, nodes := newReviewUpload()
	m := &margitv1.Manifest{SchemaVersion: manifest.SchemaVersion, WriterToken: writerToken(), Seq: 1, DefaultBranch: []byte("refs/heads/main")}
	b, err := manifest.Encode(reviewRepo, m)
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.Store.Put(t.Context(), manifest.Key(reviewRepo), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly())
	if err != nil {
		t.Fatal(err)
	}
	next, err := nextManifest(m)
	if err != nil {
		t.Fatal(err)
	}
	entryKey = entryPrefix(reviewRepo, 2) + ulid.New(time.Now())
	s.delay[entryKey], s.delay[manifest.Key(reviewRepo)] = time.Second, 0
	for _, r := range faults {
		s.Add(r)
	}

	snap := manifest.Snapshot{Manifest: m, Version: v}
	pub := &publication{retries: true}
	got, err := w.publish(t.Context(), reviewRepo, snap, next, entryKey, []byte("entry"), nodes, time.Now(), pub, true)
	stored, rerr := manifest.Read(t.Context(), s, reviewRepo)
	if rerr != nil {
		t.Fatal(rerr)
	}
	want := snap
	if err == nil {
		want = got
		if es := stored.Manifest.GetEntries(); len(es) != 1 || es[0].GetKey() != entryKey {
			t.Errorf("manifest lists entries %v, want only %s", es, entryKey)
		}
	}
	if stored.Version != want.Version {
		t.Errorf("manifest has version %s, want %s", stored.Version, want.Version)
	}
	return s, nodes, entryKey, pub.entry, err
}

func TestPublishNodesOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, nodes, entryKey, _, err := publishNodes(t)
		if err != nil {
			t.Fatal(err)
		}
		if len(s.stored) != len(nodes)+2 {
			t.Fatalf("%d objects stored, want %d nodes, the entry and the manifest", len(s.stored), len(nodes))
		}
		for _, n := range nodes {
			if !slices.Contains(s.stored[:len(nodes)], n.Ref.GetKey()) {
				t.Errorf("node %s wasn't stored before the entry", n.Ref.GetKey())
			}
		}
		if got, want := s.stored[len(nodes):], []string{entryKey, manifest.Key(reviewRepo)}; !slices.Equal(got, want) {
			t.Errorf("stored %q after the nodes, want %q", got, want)
		}
	})
}

// A failed upload stops the commit before the next step, also when the object
// landed. It is a definite failure and no conflict, so Push doesn't retry it.
func TestPublishNodesUploadFails(t *testing.T) {
	for name, tc := range map[string]struct {
		key     string
		sent    int // nodes and entry
		entries int
	}{
		"node":  {"repos/*/review/*", 32, 0},
		"entry": {"repos/*/wal/*", 101, 1},
	} {
		for fault, f := range map[string]fake.Fault{
			"key taken":     fake.Fail(objectstore.ErrPreconditionFailed),
			"unknown":       fake.Fail(objectstore.ErrUnknownOutcome),
			"reply is lost": fake.FailAfter(objectstore.ErrUnknownOutcome),
		} {
			t.Run(name+" "+fault, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s, _, entryKey, firstEntry, err := publishNodes(t, fake.Rule{Op: fake.OpPut, Key: tc.key, Times: 1, Fault: f})
					if err == nil || errors.Is(err, ErrUnknownOutcome) || errors.Is(err, ErrConflict) {
						t.Errorf("got %v, want a definite error", err)
					}
					if len(s.puts) != tc.sent || s.puts[entryKey] != tc.entries {
						t.Errorf("%d objects sent and the entry %d times, want %d and %d", len(s.puts), s.puts[entryKey], tc.sent, tc.entries)
					}
					if n := s.puts[manifest.Key(reviewRepo)]; n != 0 {
						t.Errorf("%d manifest CASes sent, want none", n)
					}
					if firstEntry.IsZero() != (tc.entries == 0) {
						t.Errorf("first entry upload at %v after %d uploads", firstEntry, tc.entries)
					}
				})
			})
		}
	}
}

// reviewSnapshot stores a version 2 manifest at seq 1 and returns it with a
// writer that signs entries.
func reviewSnapshot(t *testing.T) (*fake.Store, *Writer, manifest.Snapshot) {
	t.Helper()
	s := fake.New(time.Now)
	m := &margitv1.Manifest{SchemaVersion: manifest.SchemaVersion, WriterToken: writerToken(), Seq: 1, DefaultBranch: []byte("refs/heads/main")}
	b, err := manifest.Encode(reviewRepo, m)
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.Put(t.Context(), manifest.Key(reviewRepo), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly())
	if err != nil {
		t.Fatal(err)
	}
	return s, NewWriter(s, NewGuard(s, nil), signingtest.Signer(), time.Now), manifest.Snapshot{Manifest: m, Version: v}
}

// withReview returns a version 3 manifest to commit on m, with valid review
// state whose root has the digest byte root.
func withReview(t *testing.T, m *margitv1.Manifest, root byte) *margitv1.Manifest {
	t.Helper()
	next, err := nextManifest(m)
	if err != nil {
		t.Fatal(err)
	}
	next.SchemaVersion = 3
	next.Review = &margitv1.ReviewState{
		Marker:     "initial-01ARYZ6S41TSV4RRFFQ69G5FAV",
		ThroughSeq: 1,
		Root: &margitv1.ObjectRef{
			Key:    "repos/" + reviewRepo + "/review/01ARYZ6S41TSV4RRFFQ69G5FAW",
			Size:   100,
			Sha384: bytes.Repeat([]byte{root}, 48),
		},
	}
	return next
}

// countObjects also counts the manifest that reviewSnapshot stores.
func countObjects(t *testing.T, s *fake.Store) int {
	t.Helper()
	n := 0
	for _, err := range s.List(t.Context(), "", "") {
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
	return n
}

// One Entry goes through several attempts, as in a push that retries. Each
// stored entry must sign the review state of its own manifest, or its absence.
func TestAttemptSignsReview(t *testing.T) {
	s, w, snap := reviewSnapshot(t)
	w.guard = NewGuard(s, signingtest.Verifier(t, fake.New(time.Now)))

	// The caller's entry starts with a hash that no manifest here has.
	e := &margitv1.Entry{ReviewSha384: bytes.Repeat([]byte{8}, 48), Body: &margitv1.Entry_Push{Push: &margitv1.Push{}}}
	hashes := map[string]bool{}
	for _, root := range []byte{0, 1, 2} {
		next, err := nextManifest(snap.Manifest)
		if err != nil {
			t.Fatal(err)
		}
		if root > 0 {
			next = withReview(t, snap.Manifest, root)
		}
		if snap, _, err = w.attempt(t.Context(), Actor{}, reviewRepo, snap, next, time.Now(), e, newEntryKey(reviewRepo, next.GetSeq(), time.Now()), nil, nil, true); err != nil {
			t.Fatalf("root %d: attempt = %v", root, err)
		}

		// The guard compares the stored manifest with the stored entry.
		got, err := w.guard.Read(t.Context(), reviewRepo)
		if err != nil || got.Version != snap.Version {
			t.Errorf("root %d: guard read version %s, %v, want %s", root, got.Version, err, snap.Version)
		}
		hashes[string(e.GetReviewSha384())] = true
	}
	if len(hashes) != 3 || !hashes[""] {
		t.Errorf("%d different review hashes, want two and an empty one", len(hashes))
	}
}

// Invalid review state stops an attempt before the first upload, also when the
// reused entry holds a hash from a valid one.
func TestAttemptInvalidReview(t *testing.T) {
	for name, edit := range map[string]func(r *margitv1.ReviewState){
		"empty":              func(r *margitv1.ReviewState) { r.Reset() },
		"restored marker":    func(r *margitv1.ReviewState) { r.Marker = "restored-01ARYZ6S41TSV4RRFFQ69G5FAV" },
		"future through_seq": func(r *margitv1.ReviewState) { r.ThroughSeq = 3 },
		"no root":            func(r *margitv1.ReviewState) { r.Root = nil },
	} {
		t.Run(name, func(t *testing.T) {
			s, w, snap := reviewSnapshot(t)
			next := withReview(t, snap.Manifest, 1)
			signed, err := ReviewHash(reviewRepo, next)
			if err != nil {
				t.Fatal(err)
			}
			edit(next.GetReview())

			e := &margitv1.Entry{ReviewSha384: signed}
			if _, _, err := w.attempt(t.Context(), Actor{}, reviewRepo, snap, next, time.Now(), e, newEntryKey(reviewRepo, next.GetSeq(), time.Now()), nil, nil, true); !errors.Is(err, ErrReviewState) {
				t.Errorf("attempt = %v, want ErrReviewState", err)
			}
			if e.GetReviewSha384() != nil {
				t.Errorf("entry keeps the review hash %x", e.GetReviewSha384())
			}
			if n := countObjects(t, s); n != 1 {
				t.Errorf("%d objects stored, want only the manifest", n)
			}
		})
	}
}

// The writer's exported methods refuse a manifest before any upload if its
// schema version can't hold its review state, needs a ref policy too, or isn't
// known.
func TestWriterRefusesReview(t *testing.T) {
	for version, want := range map[uint32]error{1: manifest.ErrCorrupt, 2: manifest.ErrCorrupt, 4: manifest.ErrRefPolicy, 6: manifest.ErrSchemaVersion} {
		s, w, snap := reviewSnapshot(t)
		w = w.WithReviewMarkers(podMarkers(podMarker))
		snap.Manifest = withReview(t, snap.Manifest, 1)
		snap.Manifest.SchemaVersion = version
		snap.Manifest.Review.ThroughSeq = snap.Manifest.GetSeq()
		snap.Manifest.Refs = []*margitv1.Ref{{Name: refName(1), Oid: oldOID}}

		updates := []*margitv1.RefUpdate{{Ref: []byte("refs/heads/main"), NewOid: "1111111111111111111111111111111111111111"}}
		if _, err := w.Push(t.Context(), Actor{}, reviewRepo, snap, updates, nil, nil); !errors.Is(err, want) {
			t.Errorf("version %d: Push = %v, want %v", version, err, want)
		}
		review := Review{Introduced: func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]IntroducedCommit, error) {
			t.Errorf("version %d: looked for introduced commits", version)
			return nil, nil
		}}
		if _, err := w.PushReview(t.Context(), Actor{}, reviewRepo, snap, updates, nil, nil, review); !errors.Is(err, want) {
			t.Errorf("version %d: PushReview = %v, want %v", version, err, want)
		}
		if _, err := w.SetVisibility(t.Context(), Actor{}, reviewRepo, snap, margitv1.Visibility_VISIBILITY_PUBLIC); !errors.Is(err, want) {
			t.Errorf("version %d: SetVisibility = %v, want %v", version, err, want)
		}
		if _, err := w.SetDefaultBranch(t.Context(), Actor{}, reviewRepo, snap, refName(1)); !errors.Is(err, want) {
			t.Errorf("version %d: SetDefaultBranch = %v, want %v", version, err, want)
		}
		if n := countObjects(t, s); n != 1 {
			t.Errorf("version %d: %d objects stored, want only the manifest", version, n)
		}
	}
}

func refName(n int) []byte { return fmt.Appendf(nil, "refs/heads/%d", n) }

// refRecords returns a record at seq for each of the given ref numbers.
func refRecords(t *testing.T, seq uint64, refs ...int) []reviewindex.Record {
	t.Helper()
	records := make([]reviewindex.Record, len(refs))
	for i, n := range refs {
		key, err := reviewindex.RefKey(refName(n))
		if err != nil {
			t.Fatal(err)
		}
		records[i] = reviewindex.Record{Key: key, Seq: seq}
	}
	return records
}

// indexedRefs is how many refs indexedSnapshot has. Their records need more than
// one leaf.
const indexedRefs = 1000

const (
	oldOID = "1111111111111111111111111111111111111111"
	newOID = "2222222222222222222222222222222222222222"
)

// storeReview replaces the stored manifest with m, whose only entry becomes a new
// one that signs m's state, review state and any ref policy. It returns the
// snapshot.
func storeReview(t *testing.T, s *fake.Store, m *margitv1.Manifest) manifest.Snapshot {
	t.Helper()
	return storeHead(t, s, m, &margitv1.Entry{
		Body: &margitv1.Entry_EnableReview{EnableReview: &margitv1.EnableReview{Marker: m.GetReview().GetMarker()}},
	})
}

// storeHead is storeReview with e as the entry. It fills in the sequence, repository
// and hashes of e.
func storeHead(t *testing.T, s *fake.Store, m *margitv1.Manifest, e *margitv1.Entry) manifest.Snapshot {
	t.Helper()
	m = proto.CloneOf(m)

	// The guard checks only the signed root, so it would accept a broken index.
	if err := reviewindex.Walk(t.Context(), s, reviewindex.Tree{RepoID: reviewRepo, ManifestVersion: m.GetSchemaVersion(), Review: m.GetReview()}, func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}

	state, err := StateHash(m)
	if err != nil {
		t.Fatal(err)
	}
	review, err := ReviewHash(reviewRepo, m)
	if err != nil {
		t.Fatal(err)
	}
	var policy []byte
	if m.GetRefPolicy() != nil {
		if policy, err = RefPolicyHash(m.GetRefPolicy()); err != nil {
			t.Fatal(err)
		}
	}
	e.Seq, e.RepoId, e.StateSha384, e.ReviewSha384, e.RefPolicySha384 = m.GetSeq(), reviewRepo, state, review, policy

	eb, err := Encode(e, signingtest.Signer())
	if err != nil {
		t.Fatal(err)
	}
	w := NewWriter(s, NewGuard(s, nil), nil, time.Now)
	entry, err := w.upload(t.Context(), entryPrefix(reviewRepo, m.GetSeq())+ulid.New(time.Now()), bytes.NewReader(eb))
	if err != nil {
		t.Fatal(err)
	}
	m.Entries = []*margitv1.ObjectRef{entry}
	mb, err := manifest.Encode(reviewRepo, m)
	if err != nil {
		t.Fatal(err)
	}
	old, err := manifest.Read(t.Context(), s, reviewRepo)
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.Put(t.Context(), manifest.Key(reviewRepo), bytes.NewReader(mb), int64(len(mb)), objectstore.IfMatch(old.Version))
	if err != nil {
		t.Fatal(err)
	}
	return manifest.Snapshot{Manifest: m, Version: v}
}

// checkStoredManifest checks that the stored manifest is that of snap in version 3, or 4
// with a ref policy, and that a pod that starts now accepts it.
func checkStoredManifest(t *testing.T, s objectstore.Getter, snap manifest.Snapshot) {
	t.Helper()
	version := uint32(manifest.ReviewSchemaVersion)
	if snap.Manifest.GetRefPolicy() != nil {
		version = manifest.RefPolicySchemaVersion
	}
	checkStoredVersion(t, s, snap, version)
}

func checkStoredVersion(t *testing.T, s objectstore.Getter, snap manifest.Snapshot, version uint32) {
	t.Helper()
	got, err := NewGuard(s, signingtest.Verifier(t, fake.New(time.Now))).Read(t.Context(), reviewRepo)
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != snap.Version || !proto.Equal(got.Manifest, snap.Manifest) || got.Manifest.GetSchemaVersion() != version {
		t.Errorf("stored manifest %s = %v, want %s = %v in version %d", got.Version, got.Manifest, snap.Version, snap.Manifest, version)
	}
}

// indexedSnapshot returns a stored snapshot at seq 2 whose review index is
// complete and signed, a writer with its marker, and a store that is slow from
// then on.
func indexedSnapshot(t *testing.T) (*slowStore, *Writer, manifest.Snapshot) {
	t.Helper()
	f, _, snap := reviewSnapshot(t)
	s := &slowStore{Store: f, puts: map[string]int{}}
	w := NewWriter(s, NewGuard(s, signingtest.Verifier(t, fake.New(time.Now))), signingtest.Signer(), time.Now).WithReviewMarkers(podMarkers(podMarker))

	packed, err := reviewindex.NewRoot(reviewRepo).Pack()
	if err != nil {
		t.Fatal(err)
	}
	empty, err := w.upload(t.Context(), "repos/"+reviewRepo+"/review/"+ulid.New(time.Now()), bytes.NewReader(packed[0].Bytes))
	if err != nil {
		t.Fatal(err)
	}
	refs := make([]int, indexedRefs)
	live := make([]*margitv1.Ref, indexedRefs)
	for i := range refs {
		refs[i] = i
		live[i] = &margitv1.Ref{Name: refName(i), Oid: oldOID}
	}
	slices.SortFunc(live, func(a, b *margitv1.Ref) int { return bytes.Compare(a.GetName(), b.GetName()) })
	root, nodes, err := reviewindex.Update(t.Context(), s, reviewindex.Tree{RepoID: reviewRepo, ManifestVersion: manifest.ReviewSchemaVersion, Review: &margitv1.ReviewState{Root: empty, ThroughSeq: 1}}, refRecords(t, 2, refs...))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.uploadReviewNodes(t.Context(), nodes, &publication{}); err != nil {
		t.Fatal(err)
	}

	m := withReview(t, snap.Manifest, 1)
	m.Refs = live
	m.Review.ThroughSeq, m.Review.Root = 2, root
	snap = storeReview(t, f, m)
	s.puts, s.stored = map[string]int{}, nil
	return s, w, snap
}

const podMarker = "initial-01ARYZ6S41TSV4RRFFQ69G5FAV"

// podMarkers are the markers of a pod that has marker for reviewRepo, or none if
// it is empty. Another repository always has the marker of the test manifests.
func podMarkers(marker string) map[string]string {
	markers := map[string]string{"01ARYZ6S41TSV4RRFFQ69G5FZZ": podMarker}
	if marker != "" {
		markers[reviewRepo] = marker
	}
	return markers
}

func pushEntry(updates ...*margitv1.RefUpdate) *margitv1.Entry {
	return &margitv1.Entry{Body: &margitv1.Entry_Push{Push: &margitv1.Push{Updates: updates}}}
}

// moveRef updates one of the refs of indexedSnapshot.
func moveRef(n int) *margitv1.RefUpdate {
	return &margitv1.RefUpdate{Ref: refName(n), OldOid: oldOID, NewOid: newOID}
}

const (
	alice = "01ARYZ6S41TSV4RRFFQ69G5FA1"
	bob   = "01ARYZ6S41TSV4RRFFQ69G5FB2"
)

// introducer returns a record at seq for a commit and an account ID or
// Unattributed.
func introducer(t *testing.T, seq uint64, oid, account string) reviewindex.Record {
	t.Helper()
	key, err := reviewindex.IntroducerKey(oid, account)
	if err != nil {
		t.Fatal(err)
	}
	return reviewindex.Record{Key: key, Seq: seq}
}

// attemptReview prepares and runs one attempt to commit next on snap with e and b, as the
// account in e and a subject that never replaces a missing account. It checks
// that the attempt changed neither snap nor b.
func attemptReview(t *testing.T, w *Writer, snap manifest.Snapshot, next *margitv1.Manifest, e *margitv1.Entry, b reviewBatch) error { //nolint:revive // argument-limit: the arguments of attempt that vary.
	t.Helper()
	before := proto.CloneOf(snap.Manifest)
	introduced := slices.Clone(b.introduced)

	e.Seq, e.RepoId = next.GetSeq(), reviewRepo
	nodes, err := w.prepareReview(t.Context(), snap.Manifest, next, e, &b)
	if err == nil {
		_, _, err = w.attempt(t.Context(), Actor{Subject: "oidc-key:alice", AccountID: e.GetActorAccountId()}, reviewRepo, snap, next, time.Now(), e, newEntryKey(reviewRepo, next.GetSeq(), time.Now()), nodes, nil, true)
	}
	if !proto.Equal(snap.Manifest, before) {
		t.Error("the attempt changed the snapshot")
	}
	if !slices.Equal(b.introduced, introduced) {
		t.Error("the attempt changed the caller's commits")
	}
	return err
}

// checkSigned checks that next names one more entry than snap, and that it is
// stored and signs next's review state, and not that of snap.
func checkSigned(t *testing.T, s objectstore.Getter, snap manifest.Snapshot, next *margitv1.Manifest) {
	t.Helper()
	n := len(snap.Manifest.GetEntries())
	if len(next.GetEntries()) != n+1 {
		t.Fatalf("entries = %v, want %d", next.GetEntries(), n+1)
	}
	_, e, err := Read(t.Context(), s, signingtest.Verifier(t, fake.New(time.Now)), reviewRepo, next.GetEntries()[n])
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckReviewHash(reviewRepo, next, e); err != nil {
		t.Errorf("the entry %v", err)
	}
	if CheckReviewHash(reviewRepo, snap.Manifest, e) == nil {
		t.Error("the entry signs the old review state")
	}
}

// A push records every ref it creates, moves or deletes, with or without
// introducers from the caller. The entry signs the new root and is stored after
// every node of it.
func TestAttemptAdvancesReview(t *testing.T) {
	for name, oids := range map[string][]string{
		"refs only":        nil,
		"with introducers": {newOID, oldOID},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := indexedSnapshot(t)
				old := snap.Manifest.GetReview()
				var b reviewBatch
				for _, oid := range oids {
					b.introduced = append(b.introduced, IntroducedCommit{OID: oid})
				}

				// Neither the names nor the record keys are in order.
				changed := []int{7, 3, indexedRefs, 500}
				updates := []*margitv1.RefUpdate{
					moveRef(7),
					{Ref: refName(3), OldOid: oldOID},
					{Ref: refName(indexedRefs), NewOid: newOID},
					moveRef(500),
				}
				next, err := apply(snap.Manifest, updates)
				if err != nil {
					t.Fatal(err)
				}

				if err := attemptReview(t, w, snap, next, pushEntry(updates...), b); err != nil {
					t.Fatalf("attempt = %v", err)
				}
				r := next.GetReview()
				if r.GetMarker() != podMarker || r.GetThroughSeq() != 3 || r.GetRoot().GetKey() == old.GetRoot().GetKey() {
					t.Errorf("review state = %v, want a new root through seq 3", r)
				}
				checkSigned(t, s, snap, next)
				last := len(s.stored) - 2
				if last < 2 || !slices.Equal(s.stored[last:], []string{next.GetEntries()[1].GetKey(), manifest.Key(reviewRepo)}) || !slices.Contains(s.stored[:last], r.GetRoot().GetKey()) {
					t.Errorf("stored %q, want several nodes with the new root, then the entry and the manifest", s.stored)
				}

				for i := range indexedRefs + 1 {
					key := refRecords(t, 0, i)[0].Key
					want := uint64(2)
					if slices.Contains(changed, i) {
						want = 3
					}
					if got, found, err := reviewindex.Lookup(t.Context(), s, reviewTree(reviewRepo, next), key); err != nil || !found || got.Seq != want {
						t.Errorf("ref %d in the new index: seq %d, %t, %v, want seq %d", i, got.Seq, found, err, want)
					}
					if got, found, err := reviewindex.Lookup(t.Context(), s, reviewindex.Tree{RepoID: reviewRepo, ManifestVersion: next.GetSchemaVersion(), Review: old}, key); err != nil || found != (i < indexedRefs) || found && got.Seq != 2 {
						t.Errorf("ref %d in the old index: seq %d, %t, %v", i, got.Seq, found, err)
					}
				}
				for _, oid := range []string{oldOID, newOID} {
					want := slices.Contains(oids, oid)
					if got, found, err := reviewindex.Lookup(t.Context(), s, reviewTree(reviewRepo, next), introducer(t, 0, oid, reviewindex.Unattributed).Key); err != nil || found != want || found && got.Seq != 3 {
						t.Errorf("introducer of %s: seq %d, %t, %v, want found %t", oid, got.Seq, found, err, want)
					}
				}
				stored, err := manifest.Read(t.Context(), s, reviewRepo)
				if err != nil || !proto.Equal(stored.Manifest, next) {
					t.Fatalf("stored manifest = %v, %v, want %v", stored.Manifest, err, next)
				}
				checkStoredManifest(t, s, stored)
			})
		})
	}
}

// commitRecords stores and returns a commit after snap that adds records with its
// seq to the review index.
func commitRecords(t *testing.T, s *slowStore, w *Writer, snap manifest.Snapshot, records ...reviewindex.Record) manifest.Snapshot {
	t.Helper()
	newer, _ := commitNodes(t, s, w, snap, records...)
	return newer
}

// commitNodes is commitRecords, and also returns the new nodes.
func commitNodes(t *testing.T, s *slowStore, w *Writer, snap manifest.Snapshot, records ...reviewindex.Record) (manifest.Snapshot, []reviewindex.NewNode) {
	t.Helper()
	next, err := nextManifest(snap.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	r := snap.Manifest.GetReview()
	root, nodes, err := reviewindex.Update(t.Context(), s, reviewTree(reviewRepo, snap.Manifest), records)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.uploadReviewNodes(t.Context(), nodes, &publication{}); err != nil {
		t.Fatal(err)
	}
	next.Review = &margitv1.ReviewState{Marker: r.GetMarker(), ThroughSeq: next.GetSeq(), Root: root}
	return storeReview(t, s.Store, next), nodes
}

// checkIntroducers checks the seq of every introducer record that a commit can
// have in these tests. want leaves out the accounts without a record.
func checkIntroducers(t *testing.T, s objectstore.Getter, m *margitv1.Manifest, oid string, want map[string]uint64) {
	t.Helper()
	for _, account := range []string{alice, bob, reviewindex.Unattributed} {
		got, found, err := reviewindex.Lookup(t.Context(), s, reviewTree(reviewRepo, m), introducer(t, 0, oid, account).Key)
		if err != nil {
			t.Fatal(err)
		}
		if seq, ok := want[account]; found != ok || got.Seq != seq {
			t.Errorf("commit %.4s by %s: seq %d, %t, want seq %d, %t", oid, account, got.Seq, found, seq, ok)
		}
	}
}

// A push records its account for each commit it introduces, and also an unknown
// introducer if the repository held the commit without a record. No record that
// the index holds changes.
func TestAttemptAttributesCommits(t *testing.T) {
	oid := func(c string) string { return strings.Repeat(c, 40) }
	const none = reviewindex.Unattributed
	commits := []struct {
		IntroducedCommit
		before, byAlice, byNobody map[string]uint64
	}{
		{IntroducedCommit{oid("a"), false}, nil, map[string]uint64{alice: 4}, map[string]uint64{none: 4}},
		{IntroducedCommit{oid("b"), true}, nil, map[string]uint64{alice: 4, none: 4}, map[string]uint64{none: 4}},
		{IntroducedCommit{oid("c"), true}, map[string]uint64{bob: 3}, map[string]uint64{alice: 4, bob: 3}, map[string]uint64{bob: 3, none: 4}},
		{IntroducedCommit{oid("d"), true}, map[string]uint64{none: 3}, map[string]uint64{alice: 4, none: 3}, map[string]uint64{none: 3}},
		{IntroducedCommit{oid("e"), true}, map[string]uint64{alice: 3}, map[string]uint64{alice: 3}, map[string]uint64{alice: 3, none: 4}},
		{IntroducedCommit{oid("f"), true}, map[string]uint64{bob: 3, none: 3}, map[string]uint64{alice: 4, bob: 3, none: 3}, map[string]uint64{bob: 3, none: 3}},
	}
	for name, account := range map[string]string{"human": alice, "no account": ""} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := indexedSnapshot(t)
				var records []reviewindex.Record
				b := reviewBatch{}
				for _, c := range commits {
					for by, seq := range c.before {
						records = append(records, introducer(t, seq, c.OID, by))
					}
					b.introduced = append(b.introduced, c.IntroducedCommit)
				}
				snap = commitRecords(t, s, w, snap, records...)

				// Without reads from the caller, the attempt still shares nodes
				// between the lookup and the update.
				gets := &countedGets{Getter: s, gets: map[string]int{}}
				w.guard.g = gets
				updates := []*margitv1.RefUpdate{moveRef(1)}
				next, err := apply(snap.Manifest, updates)
				if err != nil {
					t.Fatal(err)
				}
				e := pushEntry(updates...)
				e.ActorAccountId = account

				if err := attemptReview(t, w, snap, next, e, b); err != nil {
					t.Fatalf("attempt = %v", err)
				}
				read := gets.take()
				checkSigned(t, s, snap, next)
				if read[snap.Manifest.GetReview().GetRoot().GetKey()] != 1 {
					t.Errorf("read %v, want the root once", read)
				}
				for key, n := range read {
					if n != 1 {
						t.Errorf("read %s %d times, want once", key, n)
					}
				}
				for _, c := range commits {
					want := c.byAlice
					if account == "" {
						want = c.byNobody
					}
					checkIntroducers(t, s, next, c.OID, want)
				}
			})
		})
	}
}

// A retry attributes the commits again on the newer manifest, where another push
// can have introduced one of them and deleted its branch.
func TestAttemptAttributesRetry(t *testing.T) {
	const none = reviewindex.Unattributed
	for name, tc := range map[string]struct {
		first, retry bool // Whether the repository held the commit.
		other        []string
		want         map[string]uint64
	}{
		"nothing changed":            {false, false, nil, map[string]uint64{alice: 4}},
		"now held by a known pusher": {false, true, []string{bob}, map[string]uint64{alice: 4, bob: 3}},
		"now held by an unknown one": {false, true, []string{none}, map[string]uint64{alice: 4, none: 3}},
		"now held without a record":  {false, true, nil, map[string]uint64{alice: 4, none: 4}},
		"no longer without a record": {true, true, []string{bob}, map[string]uint64{alice: 4, bob: 3}},
		"the same pusher":            {true, true, []string{alice, none}, map[string]uint64{alice: 3, none: 3}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := indexedSnapshot(t)
				updates := []*margitv1.RefUpdate{moveRef(1)}

				// Push passes the same entry and reads to every attempt.
				e := pushEntry(updates...)
				reads := &reviewReads{g: s}
				attempt := func(snap manifest.Snapshot, held bool, wantErr error) *margitv1.Manifest {
					t.Helper()
					next, err := apply(snap.Manifest, updates)
					if err != nil {
						t.Fatal(err)
					}
					a := Actor{AccountID: alice}
					r := Review{Introduced: func(_ context.Context, m *margitv1.Manifest, _ []*margitv1.RefUpdate) ([]IntroducedCommit, error) {
						if m != snap.Manifest {
							t.Errorf("looked for commits on seq %d, want the manifest that the attempt replaces", m.GetSeq())
						}
						return []IntroducedCommit{{OID: newOID, Held: held}}, nil
					}}
					nodes, err := w.prepareAttempt(t.Context(), a, reviewRepo, snap.Manifest, next, e, "", r, reads)
					if err != nil {
						t.Fatal(err)
					}
					if _, _, err := w.attempt(t.Context(), a, reviewRepo, snap, next, time.Now(), e, newEntryKey(reviewRepo, next.GetSeq(), time.Now()), nodes, nil, true); !errors.Is(err, wantErr) {
						t.Fatalf("attempt = %v, want %v", err, wantErr)
					}
					checkSigned(t, s, snap, next)
					return next
				}

				// The other push commits first, so the first attempt loses its CAS.
				records := refRecords(t, 3, 500)
				for _, account := range tc.other {
					records = append(records, introducer(t, 3, newOID, account))
				}
				newer := commitRecords(t, s, w, snap, records...)

				want := map[string]uint64{alice: 3}
				if tc.first {
					want[none] = 3
				}
				checkIntroducers(t, s, attempt(snap, tc.first, ErrConflict), newOID, want)
				checkIntroducers(t, s, attempt(newer, tc.retry, nil), newOID, tc.want)
			})
		})
	}
}

// A settings change has no records. It keeps the root and reads and writes no
// node, but it advances the seq of a complete index, or the next push would find
// a gap. It follows the same marker rules as a push, and keeps the version and any
// ref policy.
func TestSettingsAdvanceReview(t *testing.T) {
	const restored = "restored-01ARYZ6S41TSV4RRFFQ69G5FAV"
	newRules := []*margitv1.RefPolicyRule{{Ref: refName(2), RequiredApprovals: 3}}
	settings := map[string]func(ctx context.Context, w *Writer, snap manifest.Snapshot) (manifest.Snapshot, error){
		"visibility": func(ctx context.Context, w *Writer, snap manifest.Snapshot) (manifest.Snapshot, error) {
			return w.SetVisibility(ctx, Actor{AccountID: alice}, reviewRepo, snap, margitv1.Visibility_VISIBILITY_PUBLIC)
		},
		"default branch": func(ctx context.Context, w *Writer, snap manifest.Snapshot) (manifest.Snapshot, error) {
			return w.SetDefaultBranch(ctx, Actor{AccountID: alice}, reviewRepo, snap, refName(1))
		},
		"ref policy": func(ctx context.Context, w *Writer, snap manifest.Snapshot) (manifest.Snapshot, error) {
			return w.SetRefPolicy(ctx, Actor{AccountID: alice}, reviewRepo, snap, snap.Manifest.GetRefPolicy().GetRevision(), newRules)
		},
	}
	for name, tc := range map[string]struct {
		marker string
		seq    uint64 // of the snapshot, whose through_seq is 2
		want   uint64 // through_seq after the commit, 0 for a refusal
	}{
		"complete index":            {podMarker, 2, 3},
		"gap":                       {podMarker, 3, 2},
		"gap, no marker":            {"", 3, 2},
		"restored marker":           {restored, 2, 2},
		"restored marker and gap":   {restored, 3, 2},
		"no marker":                 {"", 2, 0},
		"other marker":              {"initial-01ARYZ6S41TSV4RRFFQ69G5FAX", 2, 0},
		"malformed restored marker": {"restored-", 2, 0},
	} {
		for setting, commit := range settings {
			for _, version := range []uint32{manifest.ReviewSchemaVersion, manifest.RefPolicySchemaVersion} {
				t.Run(fmt.Sprintf("%s/%s/version %d", name, setting, version), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						s, w, snap := indexedSnapshot(t)
						w = w.WithReviewMarkers(podMarkers(tc.marker))
						gets := &countedGets{Getter: s, gets: map[string]int{}}
						w.guard.g = gets
						snap.Manifest.Seq = tc.seq
						if version == manifest.RefPolicySchemaVersion {
							snap.Manifest.SchemaVersion = version
							snap.Manifest.RefPolicy = &margitv1.RefPolicy{
								Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV", Rules: []*margitv1.RefPolicyRule{{Ref: refName(1), RequiredApprovals: 1}},
							}
						}
						snap = storeReview(t, s.Store, snap.Manifest)
						before := proto.CloneOf(snap.Manifest)

						got, err := commit(t.Context(), w, snap)
						if !proto.Equal(snap.Manifest, before) {
							t.Error("the commit changed the snapshot")
						}
						if read := gets.take(); len(read) != 0 {
							t.Errorf("read %v, want nothing", read)
						}
						if tc.want == 0 {
							if !errors.Is(err, errReviewBatch) || errors.Is(err, ErrConflict) || errors.Is(err, ErrUnknownOutcome) {
								t.Errorf("commit = %v, want errReviewBatch and a definite error", err)
							}
							if len(s.puts) != 0 {
								t.Errorf("sent %v, want nothing", s.puts)
							}
							checkStoredManifest(t, s, snap)
							return
						}
						if err != nil {
							t.Fatal(err)
						}

						want := proto.CloneOf(before.GetReview())
						want.ThroughSeq = tc.want
						if !proto.Equal(got.Manifest.GetReview(), want) {
							t.Errorf("review state = %v, want %v", got.Manifest.GetReview(), want)
						}
						wantVersion, wantPolicy := version, before.GetRefPolicy()
						if setting == "ref policy" {
							wantVersion = manifest.RefPolicySchemaVersion
							wantPolicy = &margitv1.RefPolicy{Revision: got.Manifest.GetRefPolicy().GetRevision(), Rules: newRules}
						}
						if got.Manifest.GetSchemaVersion() != wantVersion || !proto.Equal(got.Manifest.GetRefPolicy(), wantPolicy) {
							t.Errorf("version %d with ref policy %v, want %d with %v", got.Manifest.GetSchemaVersion(), got.Manifest.GetRefPolicy(), wantVersion, wantPolicy)
						}
						if len(s.puts) != 2 || s.puts[got.Manifest.GetEntries()[1].GetKey()] != 1 || s.puts[manifest.Key(reviewRepo)] != 1 {
							t.Errorf("sent %v, want only the entry and the manifest", s.puts)
						}
						checkStoredManifest(t, s, got)
					})
				})
			}
		}
	}
}

// A writer keeps the markers it got, and the writer it was made from has none.
func TestWithReviewMarkers(t *testing.T) {
	_, plain, snap := reviewSnapshot(t)
	m := withReview(t, snap.Manifest, 1)
	m.Review.ThroughSeq = m.GetSeq()
	markers := podMarkers(podMarker)
	w := plain.WithReviewMarkers(markers)
	delete(markers, reviewRepo)

	e := &margitv1.Entry{Body: &margitv1.Entry_SetVisibility{SetVisibility: &margitv1.SetVisibility{}}}
	if b, err := w.batch(t.Context(), reviewRepo, m, e, Review{}, nil); err != nil || b == nil {
		t.Errorf("batch = %v, %v, want one after the caller changed its map", b, err)
	}
	if _, err := plain.batch(t.Context(), reviewRepo, m, e, Review{}, nil); !errors.Is(err, errReviewBatch) {
		t.Errorf("batch of the first writer = %v, want errReviewBatch", err)
	}
	if w.guard != plain.guard {
		t.Error("the writers have different guards")
	}
}

// A pod returns only the marker of the manifest, and none once review has ended. A
// mistake in its marker file isn't the end of review.
func TestReviewMarker(t *testing.T) {
	const restored = "restored-01ARYZ6S41TSV4RRFFQ69G5FAV"
	for name, tc := range map[string]struct {
		pod     string
		edit    func(*margitv1.Manifest)
		want    string
		wantErr error
	}{
		"same marker":               {pod: podMarker, want: podMarker},
		"no marker":                 {want: podMarker},
		"other marker":              {pod: "initial-01ARYZ6S41TSV4RRFFQ69G5FAX", want: podMarker},
		"malformed restored marker": {pod: "restored-", want: podMarker},
		"restored marker":           {pod: restored},
		"gap":                       {pod: podMarker, edit: func(m *margitv1.Manifest) { m.Seq++ }},
		"gap without a marker":      {edit: func(m *margitv1.Manifest) { m.Seq++ }},
		"not enabled":               {pod: podMarker, edit: func(m *margitv1.Manifest) { m.Review = nil }},
		"invalid state":             {pod: podMarker, edit: func(m *margitv1.Manifest) { m.Review.Root.Size = 0 }, wantErr: ErrReviewState},
		"invalid state, restored":   {pod: restored, edit: func(m *margitv1.Manifest) { m.Review.Root.Size = 0 }, wantErr: ErrReviewState},
	} {
		t.Run(name, func(t *testing.T) {
			_, w, snap := reviewSnapshot(t)
			m := withReview(t, snap.Manifest, 1)
			m.Review.ThroughSeq = m.GetSeq()
			if tc.edit != nil {
				tc.edit(m)
			}
			got, err := w.WithReviewMarkers(podMarkers(tc.pod)).ReviewMarker(reviewRepo, m)
			if got != tc.want || !errors.Is(err, tc.wantErr) {
				t.Errorf("ReviewMarker = %q, %v, want %q, %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

// A marker for a repository doesn't enable review when it is created.
func TestCreateIgnoresReviewMarker(t *testing.T) {
	for _, marker := range []string{podMarker, "restored-01ARYZ6S41TSV4RRFFQ69G5FAV"} {
		s := fake.New(time.Now)
		w := NewWriter(s, NewGuard(s, nil), signingtest.Signer(), time.Now).WithReviewMarkers(podMarkers(marker))
		snap, err := w.Create(t.Context(), Actor{}, reviewRepo, "acme", "app", []byte("refs/heads/main"))
		if err != nil {
			t.Fatalf("%s: %v", marker, err)
		}
		if m := snap.Manifest; m.GetReview() != nil || m.GetSchemaVersion() != manifest.SchemaVersion {
			t.Errorf("%s: manifest = %v, want version %d without review state", marker, m, manifest.SchemaVersion)
		}
	}
}

// An index that can't advance stops the attempt before the first upload, and
// the next manifest keeps its review state. The error is no conflict, so Push
// wouldn't retry it.
func TestAttemptReviewRefused(t *testing.T) {
	errStore := errors.New("store is down")
	for name, tc := range map[string]struct {
		edit   func(m *margitv1.Manifest, e *margitv1.Entry, b *reviewBatch)
		marker *string     // of the pod, nil for the manifest's
		seq    uint64      // of the next manifest, 0 for the one after the snapshot's
		fault  *fake.Fault // of a node read
		want   error
	}{
		"no body": {edit: func(_ *margitv1.Manifest, e *margitv1.Entry, _ *reviewBatch) { e.Body = nil }, want: errReviewBatch},
		"unsupported body": {edit: func(_ *margitv1.Manifest, e *margitv1.Entry, _ *reviewBatch) {
			e.Body = &margitv1.Entry_CreateRepository{}
		}, want: errReviewBatch},
		"pull request registration": {edit: func(_ *margitv1.Manifest, e *margitv1.Entry, _ *reviewBatch) {
			e.Body = &margitv1.Entry_RegisterPullRequest{}
		}, want: errReviewBatch},
		"version registration": {edit: func(_ *margitv1.Manifest, e *margitv1.Entry, _ *reviewBatch) {
			e.Body = &margitv1.Entry_RegisterVersion{}
		}, want: errReviewBatch},
		"approval":   {edit: func(_ *margitv1.Manifest, e *margitv1.Entry, _ *reviewBatch) { e.Body = &margitv1.Entry_Approve{} }, want: errReviewBatch},
		"withdrawal": {edit: func(_ *margitv1.Manifest, e *margitv1.Entry, _ *reviewBatch) { e.Body = &margitv1.Entry_Withdraw{} }, want: errReviewBatch},
		"merge": {edit: func(_ *margitv1.Manifest, e *margitv1.Entry, _ *reviewBatch) {
			e.GetPush().Merge = &margitv1.MergeBinding{}
		}, want: errReviewBatch},
		"cancellation": {edit: func(_ *margitv1.Manifest, e *margitv1.Entry, _ *reviewBatch) { e.Body = &margitv1.Entry_CancelMerge{} }, want: errReviewBatch},
		"check report": {edit: func(_ *margitv1.Manifest, e *margitv1.Entry, _ *reviewBatch) {
			e.Body = &margitv1.Entry_ReportCheck{}
		}, want: errReviewBatch},
		"push without refs": {edit: func(_ *margitv1.Manifest, e *margitv1.Entry, _ *reviewBatch) { e.GetPush().Updates = nil }, want: errReviewBatch},
		"repeated ref": {edit: func(_ *margitv1.Manifest, e *margitv1.Entry, _ *reviewBatch) {
			e.GetPush().Updates = append(e.GetPush().Updates, moveRef(1))
		}, want: reviewindex.ErrKey},
		"invalid ref": {edit: func(_ *margitv1.Manifest, e *margitv1.Entry, _ *reviewBatch) {
			e.GetPush().Updates[0].Ref = []byte("refs/heads/a..b")
		}, want: reviewindex.ErrKey},

		"literal unattributed as account": {edit: func(_ *margitv1.Manifest, e *margitv1.Entry, _ *reviewBatch) {
			e.ActorAccountId = reviewindex.Unattributed
		}, want: errReviewBatch},
		"malformed account": {edit: func(_ *margitv1.Manifest, e *margitv1.Entry, _ *reviewBatch) {
			e.ActorAccountId = strings.ToLower(alice)
		}, want: errReviewBatch},
		"malformed account without commits": {edit: func(_ *margitv1.Manifest, e *margitv1.Entry, b *reviewBatch) {
			e.ActorAccountId, b.introduced = "alice", nil
		}, want: errReviewBatch},
		"commit without an OID": {edit: func(_ *margitv1.Manifest, _ *margitv1.Entry, b *reviewBatch) { b.introduced[0].OID = "" }, want: reviewindex.ErrKey},
		"malformed held commit": {edit: func(_ *margitv1.Manifest, e *margitv1.Entry, b *reviewBatch) {
			e.ActorAccountId = alice
			b.introduced = append(b.introduced, IntroducedCommit{OID: "main", Held: true})
		}, want: reviewindex.ErrKey},
		"repeated commit": {edit: func(_ *margitv1.Manifest, _ *margitv1.Entry, b *reviewBatch) {
			b.introduced = append(b.introduced, b.introduced[0])
		}, want: reviewindex.ErrKey},
		"too many commits": {edit: func(_ *margitv1.Manifest, _ *margitv1.Entry, b *reviewBatch) {
			b.introduced = manyIntroduced(MaxIntroduced + 1)
		}, want: errReviewBatch},
		"commit both new and held": {edit: func(_ *margitv1.Manifest, e *margitv1.Entry, b *reviewBatch) {
			e.ActorAccountId = alice
			b.introduced = append(b.introduced, IntroducedCommit{OID: newOID, Held: true})
		}, want: reviewindex.ErrKey},
		"visibility with commits": {edit: func(_ *margitv1.Manifest, e *margitv1.Entry, _ *reviewBatch) {
			e.Body = &margitv1.Entry_SetVisibility{SetVisibility: &margitv1.SetVisibility{}}
		}, want: errReviewBatch},
		"default branch with commits": {edit: func(_ *margitv1.Manifest, e *margitv1.Entry, _ *reviewBatch) {
			e.Body = &margitv1.Entry_SetDefaultBranch{SetDefaultBranch: &margitv1.SetDefaultBranch{}}
		}, want: errReviewBatch},
		"ref policy with commits": {edit: func(_ *margitv1.Manifest, e *margitv1.Entry, _ *reviewBatch) {
			e.Body = &margitv1.Entry_SetRefPolicy{SetRefPolicy: &margitv1.SetRefPolicy{}}
		}, want: errReviewBatch},
		"automatic version with commits": {edit: func(_ *margitv1.Manifest, e *margitv1.Entry, _ *reviewBatch) {
			e.Body = &margitv1.Entry_RegisterAutomaticVersion{RegisterAutomaticVersion: automaticVersion(laterVersionID, firstVersionID, 2)}
		}, want: errReviewBatch},

		"no marker":       {marker: new(""), want: errReviewBatch},
		"restored marker": {marker: new("restored-01ARYZ6S41TSV4RRFFQ69G5FAV"), want: errReviewBatch},
		"other marker":    {marker: new("initial-01ARYZ6S41TSV4RRFFQ69G5FAX"), want: errReviewBatch},

		"gap":         {edit: func(m *margitv1.Manifest, _ *margitv1.Entry, _ *reviewBatch) { m.Review.ThroughSeq = 1 }, want: errReviewBatch},
		"same seq":    {seq: 2, want: errReviewBatch},
		"skipped seq": {seq: 4, want: errReviewBatch},

		// A settings change, because Update refuses the last seq only for records.
		"no seq left": {edit: func(m *margitv1.Manifest, e *margitv1.Entry, b *reviewBatch) {
			m.Seq, m.Review.ThroughSeq = math.MaxUint64, math.MaxUint64
			e.Body = &margitv1.Entry_SetVisibility{SetVisibility: &margitv1.SetVisibility{}}
			b.introduced = nil
		}, want: errReviewBatch},

		"not enabled":   {edit: func(m *margitv1.Manifest, _ *margitv1.Entry, _ *reviewBatch) { m.Review = nil }, want: ErrReviewState},
		"invalid state": {edit: func(m *margitv1.Manifest, _ *margitv1.Entry, _ *reviewBatch) { m.Review.Root.Size = 0 }, want: ErrReviewState},
		"missing node":  {fault: new(fake.Fail(objectstore.ErrNotFound)), want: objectstore.ErrNotFound},
		"damaged node":  {fault: new(fake.Corrupt()), want: reviewindex.ErrNode},
		"store down":    {fault: new(fake.Fail(errStore)), want: errStore},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := indexedSnapshot(t)
				e := pushEntry(moveRef(1), moveRef(2))
				b := reviewBatch{introduced: []IntroducedCommit{{OID: newOID}}}
				if tc.edit != nil {
					tc.edit(snap.Manifest, e, &b)
				}
				if tc.marker != nil {
					w = w.WithReviewMarkers(podMarkers(*tc.marker))
				}
				if tc.fault != nil {
					s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/review/*", Fault: *tc.fault})
				}
				next, err := nextManifest(snap.Manifest)
				if err != nil {
					t.Fatal(err)
				}
				if tc.seq != 0 {
					next.Seq = tc.seq
				}

				err = attemptReview(t, w, snap, next, e, b)
				if !errors.Is(err, tc.want) || errors.Is(err, ErrConflict) || errors.Is(err, ErrUnknownOutcome) {
					t.Errorf("attempt = %v, want %v and a definite error", err, tc.want)
				}
				if !proto.Equal(next.GetReview(), snap.Manifest.GetReview()) || len(next.GetEntries()) != len(snap.Manifest.GetEntries()) {
					t.Errorf("next has review state %v and entries %v, want those of the snapshot", next.GetReview(), next.GetEntries())
				}
				if len(s.puts) != 0 {
					t.Errorf("%d objects sent, want none", len(s.puts))
				}
			})
		})
	}
}

// Without review state, after a gap and under a restored marker, an attempt
// leaves the review state as it is and doesn't look for commits. Otherwise the
// pod's marker must be the manifest's.
func TestReviewBatch(t *testing.T) {
	const restored = "restored-01ARYZ6S41TSV4RRFFQ69G5FAV"
	errGit := errors.New("git failed")
	gap := func(m *margitv1.Manifest) { m.Review.ThroughSeq = 1 }
	for name, tc := range map[string]struct {
		marker string
		edit   func(m *margitv1.Manifest)
		none   bool  // Introduced is nil.
		git    error // Introduced returns it.
		skip   bool
		calls  int
		want   error
	}{
		"complete index":            {marker: podMarker, calls: 1},
		"not enabled":               {marker: podMarker, edit: func(m *margitv1.Manifest) { m.Review = nil }, skip: true},
		"not enabled, no marker":    {edit: func(m *margitv1.Manifest) { m.Review = nil }, skip: true},
		"gap":                       {marker: podMarker, edit: gap, skip: true},
		"gap, no marker":            {edit: gap, skip: true},
		"restored marker":           {marker: restored, skip: true},
		"restored marker and gap":   {marker: restored, edit: gap, skip: true},
		"no marker":                 {want: errReviewBatch},
		"other marker":              {marker: "initial-01ARYZ6S41TSV4RRFFQ69G5FAX", want: errReviewBatch},
		"malformed restored marker": {marker: "restored-", want: errReviewBatch},
		"no function":               {marker: podMarker, none: true, want: errReviewBatch},
		"git fails":                 {marker: podMarker, git: errGit, calls: 1, want: errGit},
		"invalid state":             {marker: podMarker, edit: func(m *margitv1.Manifest) { m.Review.ThroughSeq = 3 }, want: ErrReviewState},
		"invalid state, restored":   {marker: restored, edit: func(m *margitv1.Manifest) { m.Review.Root = nil }, want: ErrReviewState},
	} {
		t.Run(name, func(t *testing.T) {
			_, w, snap := reviewSnapshot(t)
			w = w.WithReviewMarkers(podMarkers(tc.marker))
			m := withReview(t, snap.Manifest, 1)
			m.Review.ThroughSeq = m.GetSeq()
			if tc.edit != nil {
				tc.edit(m)
			}
			updates := []*margitv1.RefUpdate{moveRef(1)}
			commits := []IntroducedCommit{{OID: newOID, Held: true}}
			calls := 0
			r := Review{Introduced: func(ctx context.Context, got *margitv1.Manifest, u []*margitv1.RefUpdate) ([]IntroducedCommit, error) {
				calls++
				if ctx != t.Context() || got != m || !slices.Equal(u, updates) {
					t.Errorf("called with %v and %v, want the attempt's manifest and updates", got, u)
				}
				return commits, tc.git
			}}
			if tc.none {
				r.Introduced = nil
			}

			reads := &reviewReads{}
			b, err := w.batch(t.Context(), reviewRepo, m, pushEntry(updates...), r, reads)
			if !errors.Is(err, tc.want) {
				t.Errorf("batch: %v, want %v", err, tc.want)
			}
			if calls != tc.calls {
				t.Errorf("looked for commits %d times, want %d", calls, tc.calls)
			}
			if (b == nil) != (tc.skip || tc.want != nil) {
				t.Fatalf("batch = %v", b)
			}
			if b != nil && (!slices.Equal(b.introduced, commits) || b.reads != reads) {
				t.Errorf("batch = %v, want the commits and reads of the push", b)
			}
		})
	}
}

// testPack returns a pack and an index that pass Upload's checks.
func testPack() *Pack {
	seal := func(s string) string {
		var h [sha1.Size]byte
		fips140.WithoutEnforcement(func() { h = sha1.Sum([]byte(s)) })
		return s + string(h[:])
	}
	data := seal("pack")
	return &Pack{Data: strings.NewReader(data), Index: strings.NewReader(seal("index" + data[len("pack"):]))}
}

// A push builds its review nodes once, before it uploads its pack, so a push
// that can't build them uploads nothing.
func TestPushPreparesReviewFirst(t *testing.T) {
	errGit := errors.New("git failed")
	found := func(context.Context) ([]IntroducedCommit, error) {
		return []IntroducedCommit{{OID: newOID, Held: true}}, nil
	}
	for name, tc := range map[string]struct {
		marker     string
		account    string
		introduced func(ctx context.Context) ([]IntroducedCommit, error)
		edit       func(m *margitv1.Manifest)
		fault      *fake.Fault // of a node read
		calls      int
		nodes      bool
		want       error
	}{
		"complete index":    {marker: podMarker, account: alice, introduced: found, calls: 1, nodes: true},
		"gap":               {account: alice, introduced: found, edit: func(m *margitv1.Manifest) { m.Seq++ }},
		"no marker":         {account: alice, introduced: found, want: errReviewBatch},
		"malformed account": {marker: podMarker, account: "alice", introduced: found, calls: 1, want: errReviewBatch},
		"missing node":      {marker: podMarker, account: alice, introduced: found, fault: new(fake.Fail(objectstore.ErrNotFound)), calls: 1, want: objectstore.ErrNotFound},
		"too many commits": {marker: podMarker, account: alice, introduced: func(context.Context) ([]IntroducedCommit, error) {
			return manyIntroduced(MaxIntroduced + 1), nil
		}, calls: 1, want: errReviewBatch},
		"git fails": {marker: podMarker, account: alice, introduced: func(context.Context) ([]IntroducedCommit, error) { return nil, errGit }, calls: 1, want: errGit},
		"git hangs": {marker: podMarker, account: alice, introduced: func(ctx context.Context) ([]IntroducedCommit, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}, calls: 1, want: context.DeadlineExceeded},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := indexedSnapshot(t)
				w = w.WithReviewMarkers(podMarkers(tc.marker))
				if tc.edit != nil {
					tc.edit(snap.Manifest)
					snap = storeReview(t, s.Store, snap.Manifest)
				}
				if tc.fault != nil {
					s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/review/*", Fault: *tc.fault})
				}
				gets := &countedGets{Getter: s, gets: map[string]int{}}
				w.guard.g = gets
				calls := 0
				r := Review{Introduced: func(ctx context.Context, m *margitv1.Manifest, _ []*margitv1.RefUpdate) ([]IntroducedCommit, error) {
					calls++
					if m != snap.Manifest || len(s.puts) != 0 {
						t.Errorf("looked for commits on seq %d after %d uploads, want the snapshot's and none", m.GetSeq(), len(s.puts))
					}
					return tc.introduced(ctx)
				}}

				got, err := w.PushReview(t.Context(), Actor{AccountID: tc.account}, reviewRepo, snap, []*margitv1.RefUpdate{moveRef(1)}, testPack(), noRecheck, r)
				if !errors.Is(err, tc.want) || errors.Is(err, ErrConflict) || errors.Is(err, ErrUnknownOutcome) {
					t.Errorf("push = %v, want %v and a definite error", err, tc.want)
				}
				if calls != tc.calls {
					t.Errorf("looked for commits %d times, want %d", calls, tc.calls)
				}
				for key, n := range gets.take() {
					if n != 1 {
						t.Errorf("read %s %d times, want once", key, n)
					}
				}
				if tc.want != nil {
					if len(s.puts) != 0 {
						t.Errorf("sent %v, want nothing", s.puts)
					}
					checkStoredManifest(t, s, snap)
					return
				}
				if err != nil {
					t.FailNow()
				}

				next := got.Manifest
				p, last := next.GetPacks()[0], len(s.stored)-2
				if want := []string{p.GetData().GetKey(), p.GetIndex().GetKey()}; last < 2 || !slices.Equal(s.stored[:2], want) {
					t.Fatalf("stored %q, want %q first", s.stored, want)
				}
				nodes := s.stored[2:last]
				if !slices.Equal(s.stored[last:], []string{next.GetEntries()[1].GetKey(), manifest.Key(reviewRepo)}) || len(nodes) > 0 != tc.nodes || tc.nodes && !slices.Contains(nodes, next.GetReview().GetRoot().GetKey()) {
					t.Errorf("stored %q after the pack, want new nodes: %t, and then the entry and the manifest", s.stored[2:], tc.nodes)
				}
				checkStoredManifest(t, s, got)
				_, e, err := Read(t.Context(), s, signingtest.Verifier(t, fake.New(time.Now)), reviewRepo, next.GetEntries()[1])
				if err != nil || !proto.Equal(e.GetPush().GetPack(), p) {
					t.Errorf("the entry has pack %v, %v, want %v", e.GetPush().GetPack(), err, p)
				}
				if tc.nodes {
					checkIntroducers(t, s, next, newOID, map[string]uint64{alice: 3, reviewindex.Unattributed: 3})
				} else if !proto.Equal(next.GetReview(), snap.Manifest.GetReview()) {
					t.Errorf("review state = %v, want it unchanged", next.GetReview())
				}
			})
		})
	}
}

// slowClose holds each object for delay when it is closed, whatever its context
// says.
type slowClose struct {
	objectstore.Getter
	delay time.Duration
}

func (s *slowClose) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	o, err := s.Getter.Get(ctx, key, v)
	if err == nil {
		o.Body = &slowCloseBody{ReadCloser: o.Body, delay: s.delay}
	}
	return o, err
}

type slowCloseBody struct {
	io.ReadCloser
	delay time.Duration
}

func (b *slowCloseBody) Close() error {
	time.Sleep(b.delay)
	synctest.Wait()
	return b.ReadCloser.Close()
}

// Nothing checks the context after the last node read, here of a root without
// children. A push whose preparation finishes past CommitTimeout still uploads
// nothing.
func TestPushPrepareOverrun(t *testing.T) {
	for name, tc := range map[string]struct {
		delay time.Duration
		want  error
	}{
		"just inside": {CommitTimeout - time.Nanosecond, nil},
		"overrun":     {CommitTimeout, context.DeadlineExceeded},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := indexedSnapshot(t)
				packed, err := reviewindex.NewRoot(reviewRepo).Pack()
				if err != nil {
					t.Fatal(err)
				}
				if snap.Manifest.Review.Root, err = w.upload(t.Context(), "repos/"+reviewRepo+"/review/"+ulid.New(time.Now()), bytes.NewReader(packed[0].Bytes)); err != nil {
					t.Fatal(err)
				}
				s.puts = map[string]int{}
				w.guard.g = &slowClose{Getter: s, delay: tc.delay}
				r := Review{Introduced: func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]IntroducedCommit, error) {
					return nil, nil
				}}
				_, err = w.PushReview(t.Context(), Actor{AccountID: alice}, reviewRepo, snap, []*margitv1.RefUpdate{moveRef(1)}, testPack(), noRecheck, r)
				if !errors.Is(err, tc.want) || errors.Is(err, ErrConflict) || errors.Is(err, ErrUnknownOutcome) {
					t.Errorf("push = %v, want %v and a definite error", err, tc.want)
				}
				if sent := len(s.puts) > 0; sent != (tc.want == nil) {
					t.Errorf("sent %v", s.puts)
				}
			})
		})
	}
}

func noRecheck(context.Context, *margitv1.Manifest, *margitv1.Manifest) error { return nil }

// The search for a retry's commits, which can download packs, ends ten seconds
// after the first entry upload. The push is then a conflict and signs no second entry.
func TestPushRetryPrepareDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w, snap := indexedSnapshot(t)
		none := Review{Introduced: func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]IntroducedCommit, error) {
			return nil, nil
		}}
		newer, err := w.PushReview(t.Context(), Actor{AccountID: bob}, reviewRepo, snap, []*margitv1.RefUpdate{{Ref: []byte("refs/heads/other"), NewOid: oldOID}}, nil, nil, none)
		if err != nil {
			t.Fatal(err)
		}
		s.puts = map[string]int{}

		calls := 0
		var waited time.Duration
		stuck := Review{Introduced: func(ctx context.Context, _ *margitv1.Manifest, _ []*margitv1.RefUpdate) ([]IntroducedCommit, error) {
			if calls++; calls == 1 {
				return nil, nil
			}
			start := time.Now()
			<-ctx.Done()
			waited = time.Since(start)
			return nil, ctx.Err()
		}}
		_, err = w.PushReview(t.Context(), Actor{AccountID: alice}, reviewRepo, snap, []*margitv1.RefUpdate{moveRef(1)}, nil, noRecheck, stuck)
		if !errors.Is(err, ErrConflict) || calls != 2 {
			t.Errorf("PushReview = %v after %d searches, want ErrConflict after 2", err, calls)
		}

		// The entry upload and the CAS took two of the ten seconds each.
		if waited != 6*time.Second {
			t.Errorf("the search ended after %v, want 6s", waited)
		}
		entries := 0
		for key := range s.puts {
			if strings.Contains(key, "/wal/") {
				entries++
			}
		}
		if entries != 1 {
			t.Errorf("the push sent %d entries, want 1", entries)
		}
		checkStoredManifest(t, s, newer)
	})
}

// A retry looks for its commits on the manifest it read back, from which
// another push deleted the only branch that reached the commit. If that fails,
// the push is a conflict. It sends no second entry, and the pack only once.
func TestPushRetryPreparesReview(t *testing.T) {
	errGit := errors.New("git failed")
	for name, tc := range map[string]struct {
		git   error
		fault *fake.Fault // of a node read
		text  error       // The conflict holds its text, and doesn't wrap it.
	}{
		"prepared":     {},
		"git fails":    {git: errGit, text: errGit},
		"missing node": {fault: new(fake.Fail(objectstore.ErrNotFound)), text: objectstore.ErrNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := indexedSnapshot(t)
				introduces := func(oids ...string) Review {
					return Review{Introduced: func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]IntroducedCommit, error) {
						commits := make([]IntroducedCommit, 0, len(oids))
						for _, oid := range oids {
							commits = append(commits, IntroducedCommit{OID: oid})
						}
						return commits, nil
					}}
				}
				other := []byte("refs/heads/other")
				newer, err := w.PushReview(t.Context(), Actor{AccountID: bob}, reviewRepo, snap, []*margitv1.RefUpdate{{Ref: other, NewOid: newOID}}, nil, nil, introduces(newOID))
				if err != nil {
					t.Fatal(err)
				}
				if newer, err = w.PushReview(t.Context(), Actor{AccountID: bob}, reviewRepo, newer, []*margitv1.RefUpdate{{Ref: other, OldOid: newOID}}, nil, nil, introduces()); err != nil {
					t.Fatal(err)
				}
				s.puts = map[string]int{}

				var back *margitv1.Manifest
				recheck := func(_ context.Context, _, newer *margitv1.Manifest) error {
					back = newer
					return nil
				}
				calls := 0
				r := Review{Introduced: func(_ context.Context, m *margitv1.Manifest, _ []*margitv1.RefUpdate) ([]IntroducedCommit, error) {
					calls++
					if calls == 1 {
						return []IntroducedCommit{{OID: newOID}}, nil
					}
					if m != back || !proto.Equal(m, newer.Manifest) {
						t.Errorf("looked for commits on seq %d, want the manifest without the deleted branch", m.GetSeq())
					}
					if tc.fault != nil {
						s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/review/*", Fault: *tc.fault})
					}
					return []IntroducedCommit{{OID: newOID, Held: true}}, tc.git
				}}

				got, err := w.PushReview(t.Context(), Actor{AccountID: alice}, reviewRepo, snap, []*margitv1.RefUpdate{moveRef(1)}, testPack(), recheck, r)
				if calls != 2 {
					t.Errorf("looked for commits %d times, want once for each attempt", calls)
				}
				sent := map[string]int{}
				for key, n := range s.puts {
					sent[strings.Split(key, "/")[2]] += n
				}
				if sent["review"] == 0 {
					t.Error("the first attempt sent no node")
				}
				delete(sent, "review")
				want := map[string]int{"packs": 2, "wal": 1, "manifest": 1}
				if tc.text != nil {
					if !errors.Is(err, ErrConflict) || errors.Is(err, tc.text) || !strings.Contains(err.Error(), tc.text.Error()) {
						t.Errorf("PushReview = %v, want ErrConflict with the text of %v", err, tc.text)
					}
					checkStoredManifest(t, s, newer)
				} else {
					want["wal"], want["manifest"] = 2, 2
					if err != nil {
						t.Fatal(err)
					}
					checkStoredManifest(t, s, got)
					checkIntroducers(t, s, got.Manifest, newOID, map[string]uint64{alice: 5, bob: 3})
				}
				if !maps.Equal(sent, want) {
					t.Errorf("sent %v, want %v", sent, want)
				}
			})
		})
	}
}

// A push that starts on version 2 loses its CAS to the commit that enables
// review, and reads version 3 back. Without the marker of that manifest it is a
// conflict, before it looks for commits or sends another object.
func TestPushRetryAfterEnable(t *testing.T) {
	for name, tc := range map[string]struct {
		marker string
		calls  int
		want   map[string]int
	}{
		"no marker":       {want: map[string]int{"packs": 2, "wal": 1, "manifest": 1}},
		"matching marker": {marker: podMarker, calls: 1, want: map[string]int{"packs": 2, "review": 1, "wal": 2, "manifest": 2}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f, _, snap := reviewSnapshot(t)
				s := &slowStore{Store: f, puts: map[string]int{}}
				w := NewWriter(s, NewGuard(s, signingtest.Verifier(t, fake.New(time.Now))), signingtest.Signer(), time.Now).WithReviewMarkers(podMarkers(tc.marker))
				packed, err := reviewindex.NewRoot(reviewRepo).Pack()
				if err != nil {
					t.Fatal(err)
				}
				m := withReview(t, snap.Manifest, 1)
				m.Review.ThroughSeq = m.GetSeq()
				if m.Review.Root, err = w.upload(t.Context(), "repos/"+reviewRepo+"/review/"+ulid.New(time.Now()), bytes.NewReader(packed[0].Bytes)); err != nil {
					t.Fatal(err)
				}
				enabled := storeReview(t, f, m)
				s.puts = map[string]int{}

				var back *margitv1.Manifest
				recheck := func(_ context.Context, _, newer *margitv1.Manifest) error {
					back = newer
					return nil
				}
				calls := 0
				r := Review{Introduced: func(_ context.Context, m *margitv1.Manifest, _ []*margitv1.RefUpdate) ([]IntroducedCommit, error) {
					calls++
					if m != back {
						t.Errorf("looked for commits on seq %d, want the manifest with review state", m.GetSeq())
					}
					return []IntroducedCommit{{OID: newOID}}, nil
				}}
				updates := []*margitv1.RefUpdate{{Ref: refName(1), NewOid: newOID}}

				got, err := w.PushReview(t.Context(), Actor{AccountID: alice}, reviewRepo, snap, updates, testPack(), recheck, r)
				if !proto.Equal(back, enabled.Manifest) {
					t.Errorf("rechecked on %v, want the manifest with review state", back)
				}
				if tc.marker == "" {
					if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), errReviewBatch.Error()) {
						t.Errorf("PushReview = %v, want ErrConflict with the text of %v", err, errReviewBatch)
					}
					checkStoredManifest(t, s, enabled)
				} else {
					if err != nil {
						t.Fatal(err)
					}
					checkStoredManifest(t, s, got)
					checkIntroducers(t, s, got.Manifest, newOID, map[string]uint64{alice: 3})
				}
				if calls != tc.calls {
					t.Errorf("looked for commits %d times, want %d", calls, tc.calls)
				}
				sent := map[string]int{}
				for key, n := range s.puts {
					sent[strings.Split(key, "/")[2]] += n
				}
				if !maps.Equal(sent, tc.want) {
					t.Errorf("sent %v, want %v", sent, tc.want)
				}
			})
		})
	}
}

// The guard refuses a version 3 manifest with a valid checksum, review state and
// head entry if its stored version only reads as 3 after truncation, or if it has
// a ref policy.
func TestGuardRefusesStoredVersion3(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(b []byte) []byte // of the manifest without its checksum
		want error
	}{
		"unchanged": {func(b []byte) []byte { return b }, nil},
		"version 4294967299": {func(b []byte) []byte {
			version := protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 4294967299)
			return append(version, b[2:]...)
		}, manifest.ErrSchemaVersion},
		"ref policy": {func(b []byte) []byte {
			policy, err := proto.Marshal(&margitv1.Manifest{RefPolicy: &margitv1.RefPolicy{Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV"}})
			if err != nil {
				t.Fatal(err)
			}
			return append(b, policy...)
		}, manifest.ErrCorrupt},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _, snap := indexedSnapshot(t)
				b := readObject(t, s, manifest.Key(reviewRepo))
				if !bytes.HasPrefix(b, []byte{0x08, 3}) {
					t.Fatalf("the manifest starts with %x, want version 3", b[:2])
				}
				b = tc.edit(b[:len(b)-50])
				sum := sha512.Sum384(b)
				b = append(append(b, 0x52, 0x30), sum[:]...)
				if _, err := s.Put(t.Context(), manifest.Key(reviewRepo), bytes.NewReader(b), int64(len(b)), objectstore.IfMatch(snap.Version)); err != nil {
					t.Fatal(err)
				}
				g := NewGuard(s, signingtest.Verifier(t, fake.New(time.Now)))
				if _, err := g.Read(t.Context(), reviewRepo); !errors.Is(err, tc.want) {
					t.Errorf("Read = %v, want %v", err, tc.want)
				}
			})
		})
	}
}

// A failed node upload stops the attempt before its entry.
func TestAttemptReviewUploadFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w, snap := indexedSnapshot(t)
		s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/review/*", Times: 1, Fault: fake.FailAfter(objectstore.ErrUnknownOutcome)})
		updates := []*margitv1.RefUpdate{moveRef(1), moveRef(2)}
		next, err := apply(snap.Manifest, updates)
		if err != nil {
			t.Fatal(err)
		}
		err = attemptReview(t, w, snap, next, pushEntry(updates...), reviewBatch{})
		if !errors.Is(err, objectstore.ErrUnknownOutcome) || errors.Is(err, ErrConflict) || errors.Is(err, ErrUnknownOutcome) {
			t.Errorf("attempt = %v, want the store's error as a definite one", err)
		}
		if len(next.GetEntries()) != len(snap.Manifest.GetEntries()) {
			t.Errorf("next names the entries %v, want only the snapshot's", next.GetEntries())
		}
		if len(s.puts) == 0 {
			t.Error("no node was sent")
		}
		for key := range s.puts {
			if !strings.HasPrefix(key, "repos/"+reviewRepo+"/review/") {
				t.Errorf("sent %s after a failed node", key)
			}
		}
	})
}

// The lookup of held commits reads the index by the version of the manifest that the
// commit replaces.
func TestUnknownIntroducersManifestVersion(t *testing.T) {
	recorded := introducer(t, 3, oldOID, bob)
	automatic := automaticRecord(t)
	held := []IntroducedCommit{{OID: oldOID, Held: true}, {OID: newOID, Held: true}}
	e := &margitv1.Entry{RepoId: reviewRepo, Seq: 8, ActorAccountId: alice}
	want := introducer(t, 8, newOID, reviewindex.Unattributed)

	for name, tc := range map[string]struct {
		version uint32
		records []reviewindex.Record
		want    error
	}{
		"version 3":            {version: 3, records: []reviewindex.Record{recorded}},
		"version 4":            {version: 4, records: []reviewindex.Record{recorded}},
		"version 5":            {version: 5, records: []reviewindex.Record{recorded}},
		"version 5, automatic": {version: 5, records: []reviewindex.Record{recorded, automatic}},
		"version 3, automatic": {version: 3, records: []reviewindex.Record{recorded, automatic}, want: reviewindex.ErrNode},
		"version 4, automatic": {version: 4, records: []reviewindex.Record{recorded, automatic}, want: reviewindex.ErrNode},
	} {
		t.Run(name, func(t *testing.T) {
			s := fake.New(time.Now)
			m := putLeaf(t, s, tc.version, tc.records...)
			got, err := unknownIntroducers(t.Context(), s, reviewTree(reviewRepo, m), e, held)
			if tc.want != nil {
				if got != nil || !errors.Is(err, tc.want) {
					t.Errorf("got %v, %v, want only the error %v", got, err, tc.want)
				}
				return
			}
			if err != nil || len(got) != 1 || !bytes.Equal(got[0].Key, want.Key) || got[0].Seq != want.Seq {
				t.Errorf("got %v, %v, want %v", got, err, want)
			}
		})
	}
}

// prepareReview passes on the version of the manifest it got, so a version that can't
// have an index stops a push with a held commit.
func TestPrepareReviewManifestVersion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, w, snap := indexedSnapshot(t)
		updates := []*margitv1.RefUpdate{moveRef(1)}
		next, err := apply(snap.Manifest, updates)
		if err != nil {
			t.Fatal(err)
		}
		e := pushEntry(updates...)
		e.Seq, e.RepoId, e.ActorAccountId = next.GetSeq(), reviewRepo, alice
		b := &reviewBatch{introduced: []IntroducedCommit{{OID: newOID, Held: true}}}
		for version, want := range map[uint32]error{2: reviewindex.ErrNode, 3: nil, 4: nil, 5: nil} {
			cur := proto.CloneOf(snap.Manifest)
			cur.SchemaVersion = version
			if _, err := w.prepareReview(t.Context(), cur, proto.CloneOf(next), e, b); !errors.Is(err, want) {
				t.Errorf("version %d: %v, want %v", version, err, want)
			}
		}
	})
}

// A push on a version 5 manifest keeps the records of an automatic version, and one on
// an older manifest refuses the index that has them.
func TestPrepareReviewKeepsAutomatic(t *testing.T) {
	automatic := automaticRecord(t)
	for version, want := range map[uint32]error{3: reviewindex.ErrNode, 4: reviewindex.ErrNode, 5: nil} {
		s := fake.New(time.Now)
		w := NewWriter(s, NewGuard(s, signingtest.Verifier(t, fake.New(time.Now))), signingtest.Signer(), time.Now).WithReviewMarkers(podMarkers(podMarker))
		cur := putLeaf(t, s, version, automatic)
		next := proto.CloneOf(cur)
		next.Seq++
		e := pushEntry(moveRef(1))
		e.Seq, e.RepoId, e.ActorAccountId = next.GetSeq(), reviewRepo, alice
		nodes, err := w.prepareReview(t.Context(), cur, next, e, &reviewBatch{})
		if want != nil {
			if nodes != nil || !errors.Is(err, want) || !proto.Equal(next.GetReview(), cur.GetReview()) {
				t.Errorf("version %d: got %d nodes, %v, want only the error %v", version, len(nodes), err, want)
			}
			continue
		}
		if err != nil || len(nodes) != 1 {
			t.Errorf("version %d: got %d nodes, %v, want 1", version, len(nodes), err)
			continue
		}
		n, err := reviewindex.DecodeRootFor(nodes[0].Bytes, reviewRepo, version)
		if err != nil || len(n.Records) != 2 {
			t.Errorf("version %d: new root = %+v, %v, want the ref and the old record", version, n, err)
			continue
		}
		if got := n.Records[1]; !bytes.Equal(got.Key, automatic.Key) || got.Seq != automatic.Seq || !bytes.Equal(got.UncheckedValue, automatic.UncheckedValue) {
			t.Errorf("version %d: kept %+v, want %+v", version, got, automatic)
		}
	}
}

// countedGets counts the Gets of each key.
type countedGets struct {
	objectstore.Getter

	mu   sync.Mutex
	gets map[string]int
}

func (c *countedGets) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	c.mu.Lock()
	c.gets[key]++
	c.mu.Unlock()
	return c.Getter.Get(ctx, key, v)
}

// take returns the counts so far and starts again from zero.
func (c *countedGets) take() map[string]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	gets := c.gets
	c.gets = map[string]int{}
	return gets
}

// A push that retries on a newer manifest reads only the nodes that the other
// push replaced, and builds the same index as one that reads all of them.
func TestAttemptReusesReviewReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w, snap := indexedSnapshot(t)
		gets := &countedGets{Getter: s, gets: map[string]int{}}
		reads := &reviewReads{g: gets}

		// The records of 20 refs are spread over the leaves.
		updates := make([]*margitv1.RefUpdate, 20)
		for i := range updates {
			updates[i] = moveRef(i)
		}
		e := pushEntry(updates...)
		attempt := func(snap manifest.Snapshot, wantErr error) (*margitv1.Manifest, map[string]int) {
			t.Helper()
			next, err := apply(snap.Manifest, updates)
			if err != nil {
				t.Fatal(err)
			}
			b := reviewBatch{introduced: []IntroducedCommit{{OID: newOID}}, reads: reads}
			if err := attemptReview(t, w, snap, next, e, b); !errors.Is(err, wantErr) {
				t.Fatalf("attempt = %v, want %v", err, wantErr)
			}
			checkSigned(t, s, snap, next)
			return next, gets.take()
		}

		// Another push has committed a ref that shares a leaf with this one, so
		// attempts on snap lose their CAS.
		const other = 500
		newer, nodes := commitNodes(t, s, w, snap, refRecords(t, 3, other)...)
		_, first := attempt(snap, ErrConflict)
		if len(first) < 3 {
			t.Fatalf("read %d nodes, want the root and several leaves", len(first))
		}
		for key, n := range first {
			if n != 1 {
				t.Errorf("read %s %d times, want once", key, n)
			}
		}
		if _, again := attempt(snap, ErrConflict); len(again) != 0 {
			t.Errorf("read %v again under the same root", again)
		}

		next, retry := attempt(newer, nil)
		want := map[string]int{}
		for _, n := range nodes {
			want[n.Ref.GetKey()] = 1
		}
		if len(want) != 2 || !maps.Equal(retry, want) {
			t.Errorf("the retry read %v, want only the new root and leaf %v", retry, want)
		}
		for i := range indexedRefs {
			seq := uint64(2)
			switch {
			case i < len(updates):
				seq = 4
			case i == other:
				seq = 3
			}
			got, found, err := reviewindex.Lookup(t.Context(), s, reviewTree(reviewRepo, next), refRecords(t, 0, i)[0].Key)
			if err != nil || !found || got.Seq != seq {
				t.Errorf("ref %d: seq %d, %t, %v, want seq %d", i, got.Seq, found, err, seq)
			}
		}

		// Another push has its own reads, so it starts from the store.
		reads = &reviewReads{g: gets}
		if _, fresh := attempt(newer, ErrConflict); len(fresh) != len(first) {
			t.Errorf("another push read %d nodes, want %d", len(fresh), len(first))
		}
	})
}

// Kept bytes pass the same checks as new ones, against the reference, range and
// sequence of the current attempt.
func TestReviewReadsStillChecked(t *testing.T) {
	for name, tc := range map[string]struct {
		edit       func(root *reviewindex.Node)
		throughSeq uint64
		want       error
	}{
		"same reference": {func(*reviewindex.Node) {}, 2, nil},
		"other digest":   {func(n *reviewindex.Node) { n.Children[0].Node.Sha384[0] ^= 1 }, 2, reviewindex.ErrNode},
		"other size":     {func(n *reviewindex.Node) { n.Children[0].Node.Size-- }, 2, reviewindex.ErrNode},
		"narrower range": {func(n *reviewindex.Node) {
			// The next child starts right after the first key of this one.
			next := bytes.Clone(n.Children[0].GetFirstKey())
			next[len(next)-1]++
			n.Children[1].FirstKey = next
		}, 2, reviewindex.ErrNode},
		"other first key":  {func(n *reviewindex.Node) { n.Children[0].FirstKey[len(n.Children[0].GetFirstKey())-1] ^= 1 }, 2, reviewindex.ErrNode},
		"earlier sequence": {func(*reviewindex.Node) {}, 1, reviewindex.ErrNode},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := indexedSnapshot(t)
				gets := &countedGets{Getter: s, gets: map[string]int{}}
				reads := &reviewReads{g: gets}
				root := snap.Manifest.GetReview().GetRoot()
				n, err := reviewindex.DecodeRoot(readObject(t, s, root.GetKey()), reviewRepo)
				if err != nil {
					t.Fatal(err)
				}
				leaf, key := n.Children[0].GetNode().GetKey(), bytes.Clone(n.Children[0].GetFirstKey())
				update := func(root *margitv1.ObjectRef, throughSeq uint64) error {
					_, _, err := reviewindex.Update(t.Context(), reads, reviewindex.Tree{RepoID: reviewRepo, ManifestVersion: snap.Manifest.GetSchemaVersion(), Review: &margitv1.ReviewState{Root: root, ThroughSeq: throughSeq}}, []reviewindex.Record{{Key: key, Seq: throughSeq + 1}})
					return err
				}
				if err := update(root, 2); err != nil {
					t.Fatal(err)
				}
				if got := gets.take(); got[leaf] != 1 {
					t.Fatalf("read %v, want the leaf %s", got, leaf)
				}

				tc.edit(n)
				packed, err := n.Pack()
				if err != nil {
					t.Fatal(err)
				}
				changed, err := w.upload(t.Context(), "repos/"+reviewRepo+"/review/"+ulid.New(time.Now()), bytes.NewReader(packed[0].Bytes))
				if err != nil {
					t.Fatal(err)
				}
				if err := update(changed, tc.throughSeq); !errors.Is(err, tc.want) {
					t.Errorf("Update = %v, want %v", err, tc.want)
				}
				if got := gets.take(); !maps.Equal(got, map[string]int{changed.GetKey(): 1}) {
					t.Errorf("read %v, want only the changed root", got)
				}
			})
		})
	}
}

// A preparation that fails leaves nothing for a later one to reuse. With a held
// commit, the lookup of its introducers fails first, and not the update.
func TestReviewReadsAfterError(t *testing.T) {
	errStore := errors.New("store is down")
	held := []IntroducedCommit{{OID: newOID, Held: true}}
	for name, tc := range map[string]struct {
		introduced []IntroducedCommit
		fault      *fake.Fault // nil to cancel instead
		cancel     bool
		want       error
	}{
		"failed":           {fault: new(fake.Fail(errStore)), want: errStore},
		"damaged":          {fault: new(fake.Corrupt()), want: reviewindex.ErrNode},
		"cut short":        {fault: new(fake.Truncate(10)), want: reviewindex.ErrNode},
		"canceled":         {cancel: true, want: context.Canceled},
		"lookup failed":    {introduced: held, fault: new(fake.Fail(errStore)), want: errStore},
		"lookup damaged":   {introduced: held, fault: new(fake.Corrupt()), want: reviewindex.ErrNode},
		"lookup cut short": {introduced: held, fault: new(fake.Truncate(10)), want: reviewindex.ErrNode},
		"lookup canceled":  {introduced: held, cancel: true, want: context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := indexedSnapshot(t)
				gets := &countedGets{Getter: s, gets: map[string]int{}}
				updates := []*margitv1.RefUpdate{moveRef(1), moveRef(2)}
				b := reviewBatch{introduced: tc.introduced, reads: &reviewReads{g: gets}}
				prepare := func(ctx context.Context) error {
					t.Helper()
					next, err := apply(snap.Manifest, updates)
					if err != nil {
						t.Fatal(err)
					}
					e := pushEntry(updates...)
					e.Seq, e.RepoId, e.ActorAccountId = next.GetSeq(), reviewRepo, alice
					_, err = w.prepareReview(ctx, snap.Manifest, next, e, &b)
					return err
				}

				// Also with nodes that an earlier attempt kept.
				if err := prepare(t.Context()); err != nil {
					t.Fatal(err)
				}
				want := gets.take()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.cancel {
					cancel()
				} else {
					b.reads.drop()
					s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/review/*", Times: 1, Fault: *tc.fault})
				}
				if err := prepare(ctx); !errors.Is(err, tc.want) {
					t.Fatalf("prepareReview = %v, want %v", err, tc.want)
				}
				if len(b.reads.nodes) != 0 {
					t.Errorf("%d nodes kept after the error, want none", len(b.reads.nodes))
				}

				gets.take()
				if err := prepare(t.Context()); err != nil {
					t.Errorf("prepareReview after the error = %v", err)
				}
				if got := gets.take(); !maps.Equal(got, want) {
					t.Errorf("read %v after the error, want %v", got, want)
				}
			})
		})
	}
}

// manyIntroduced returns n held commits.
func manyIntroduced(n int) []IntroducedCommit {
	commits := make([]IntroducedCommit, n)
	for i := range commits {
		commits[i] = IntroducedCommit{OID: fmt.Sprintf("%040x", i+1), Held: true}
	}
	return commits
}

// When a push has no room to keep nodes for its retries, an attempt still reads
// each node once. What the lookup read beyond the limit is gone when the
// preparation ends, also after an error.
func TestReviewReadsOverflow(t *testing.T) {
	errStore := errors.New("store is down")
	for name, tc := range map[string]struct {
		inUpdate bool // Whether a node that only the update reads fails, and not one of the lookup.
		cancel   bool // Cancel instead of failing the read.
		want     error
	}{
		"success":           {},
		"lookup fails":      {want: errStore},
		"lookup canceled":   {cancel: true, want: context.Canceled},
		"update fails":      {inUpdate: true, want: errStore},
		"update is stopped": {inUpdate: true, cancel: true, want: context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := indexedSnapshot(t)
				introduced := manyIntroduced(MaxIntroduced)
				before := make([]reviewindex.Record, 0, len(introduced))
				for _, c := range introduced {
					before = append(before, introducer(t, 3, c.OID, bob))
				}
				older := snap
				snap = commitRecords(t, s, w, snap, before...)

				// The lookup reads no leaf that holds only refs. The update reads the
				// last leaf for this ref.
				root := snap.Manifest.GetReview().GetRoot()
				n, err := reviewindex.DecodeRoot(readObject(t, s, root.GetKey()), reviewRepo)
				if err != nil {
					t.Fatal(err)
				}
				last := n.Children[len(n.Children)-1]
				ref := 0
				for bytes.Compare(refRecords(t, 0, ref)[0].Key, last.GetFirstKey()) < 0 {
					ref++
				}
				updates := []*margitv1.RefUpdate{moveRef(ref)}

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				gets := &countedGets{Getter: s, gets: map[string]int{}}
				reads := &reviewReads{g: gets}
				prepare := func(ctx context.Context, snap manifest.Snapshot) error {
					t.Helper()
					next, err := apply(snap.Manifest, updates)
					if err != nil {
						t.Fatal(err)
					}
					e := pushEntry(updates...)
					e.Seq, e.RepoId, e.ActorAccountId = next.GetSeq(), reviewRepo, alice
					_, err = w.prepareReview(ctx, snap.Manifest, next, e, &reviewBatch{introduced: introduced, reads: reads})
					return err
				}

				// The first attempt fills the space before it reads the last leaf, and
				// then another push commits.
				if err := prepare(t.Context(), older); err != nil {
					t.Fatal(err)
				}
				delete(reads.nodes, last.GetNode().GetKey())
				reads.size = maxReviewReads
				kept := maps.Clone(reads.nodes)
				gets.take()

				if tc.want != nil {
					failing := n.Children[0].GetNode().GetKey()
					if tc.inUpdate {
						failing = last.GetNode().GetKey()
					}
					fault := fake.Fail(errStore)
					if tc.cancel {
						fault = fake.Delay(time.Minute)
						time.AfterFunc(time.Second, cancel)
					}
					s.Add(fake.Rule{Op: fake.OpGet, Key: failing, Times: 1, Fault: fault})
				}
				if err := prepare(ctx, snap); !errors.Is(err, tc.want) {
					t.Fatalf("prepareReview = %v, want %v", err, tc.want)
				}
				read := gets.take()
				if read[root.GetKey()] != 1 || tc.want == nil && len(read) < 3 {
					t.Errorf("read %v, want the new root and several leaves", read)
				}
				if got := read[last.GetNode().GetKey()] == 1; got != (tc.want == nil || tc.inUpdate) {
					t.Errorf("read the last leaf: %t", got)
				}
				for key, n := range read {
					if n != 1 {
						t.Errorf("read %s %d times, want once", key, n)
					}
				}
				if reads.overflow != nil || reads.lookingUp {
					t.Errorf("%d nodes over the limit kept, looking up %t", len(reads.overflow), reads.lookingUp)
				}
				if tc.want != nil {
					if len(reads.nodes) != 0 || reads.size != 0 {
						t.Errorf("%d nodes of %d bytes kept after the error, want none", len(reads.nodes), reads.size)
					}
					return
				}
				if !maps.EqualFunc(reads.nodes, kept, bytes.Equal) || reads.size != maxReviewReads {
					t.Errorf("%d nodes kept, want the %d of the first attempt", len(reads.nodes), len(kept))
				}

				// Nothing over the limit is left for the next attempt.
				if err := prepare(ctx, snap); err != nil {
					t.Fatal(err)
				}
				if again := gets.take(); !maps.Equal(again, read) {
					t.Errorf("the next attempt read %v, want %v", again, read)
				}
			})
		})
	}
}

// Nodes that only the update reads never go over the limit, because nothing
// bounds how many refs a push has.
func TestReviewReadsUpdateOverflow(t *testing.T) {
	s := fake.New(time.Now)
	for _, key := range []string{"lookup", "update"} {
		if _, err := s.Put(t.Context(), key, strings.NewReader(key), int64(len(key)), objectstore.CreateOnly()); err != nil {
			t.Fatal(err)
		}
	}
	reads := &reviewReads{g: s, size: maxReviewReads}
	reads.setLookingUp(true)
	reads.Keep("lookup", readObject(t, reads, "lookup"))
	reads.setLookingUp(false)
	reads.Keep("update", readObject(t, reads, "update"))
	if len(reads.nodes) != 0 || len(reads.overflow) != 1 || reads.overflow["lookup"] == nil {
		t.Errorf("kept %d nodes and %d over the limit, want only the one of the lookup", len(reads.nodes), len(reads.overflow))
	}
}

// Past the limit, and for bytes that nothing has checked, every Get goes to the store.
func TestReviewReadsLimit(t *testing.T) {
	for name, tc := range map[string]struct {
		used, gets int
		unchecked  bool
	}{
		"last that fits": {maxReviewReads - maxReviewNode, 1, false},
		"no room":        {maxReviewReads - maxReviewNode + 1, 2, false},
		"unchecked":      {0, 2, true},
	} {
		t.Run(name, func(t *testing.T) {
			s := fake.New(time.Now)
			body := bytes.Repeat([]byte{1}, maxReviewNode)
			if _, err := s.Put(t.Context(), "node", bytes.NewReader(body), int64(len(body)), objectstore.CreateOnly()); err != nil {
				t.Fatal(err)
			}
			gets := &countedGets{Getter: s, gets: map[string]int{}}
			reads := &reviewReads{g: gets, size: tc.used}
			for range 2 {
				got := readObject(t, reads, "node")
				if !bytes.Equal(got, body) {
					t.Errorf("got %d other bytes, want %d", len(got), len(body))
				}
				if !tc.unchecked {
					reads.Keep("node", got)
				}
			}
			if n := gets.take()["node"]; n != tc.gets {
				t.Errorf("%d reads from the store, want %d", n, tc.gets)
			}
		})
	}
}

// sizedGetter returns body under a reported size, and records what was read.
type sizedGetter struct {
	body   []byte
	size   int64
	read   int
	closed bool
}

func (g *sizedGetter) Get(context.Context, string, objectstore.Version) (*objectstore.Object, error) {
	g.read, g.closed = 0, false
	return &objectstore.Object{Body: &sizedGetterBody{g: g, r: bytes.NewReader(g.body)}, Size: g.size}, nil
}

type sizedGetterBody struct {
	g *sizedGetter
	r io.Reader
}

func (b *sizedGetterBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.g.read += n
	return n, err
}

func (b *sizedGetterBody) Close() error {
	b.g.closed = true
	return nil
}

// A body whose length isn't the reported size is refused after at most one byte
// past that size, closed, and never kept.
func TestReviewReadsWrongSize(t *testing.T) {
	long := bytes.Repeat([]byte{1}, 4*maxReviewNode)
	for name, tc := range map[string]struct {
		body    []byte
		size    int64
		maxRead int
	}{
		"negative":          {long, -1, 0},
		"negative, empty":   {nil, -1, 0},
		"smallest negative": {long, math.MinInt64, 0},
		"longer than zero":  {long, 0, 1},
		"longer":            {long, 10, 11},
		"longer than limit": {long, maxReviewNode, maxReviewNode + 1},
		"shorter":           {long[:9], 10, 9},
	} {
		t.Run(name, func(t *testing.T) {
			g := &sizedGetter{body: tc.body, size: tc.size}
			reads := &reviewReads{g: g}
			if o, err := reads.Get(t.Context(), "node", ""); err == nil {
				t.Errorf("Get = an object of size %d, want an error", o.Size)
			}
			if g.read > tc.maxRead {
				t.Errorf("read %d bytes, want at most %d", g.read, tc.maxRead)
			}
			if !g.closed {
				t.Error("the body is still open")
			}
			if len(reads.nodes) != 0 || reads.size != 0 {
				t.Errorf("kept %d nodes of %d bytes, want none", len(reads.nodes), reads.size)
			}

			// The next Get goes to the store again.
			g.body, g.size = []byte("intact"), 6
			if got := readObject(t, reads, "node"); string(got) != "intact" {
				t.Errorf("got %q after the error, want the intact body", got)
			}
		})
	}
}

// An object too large for a node is read to one byte past the limit and closed.
// What is left is still larger than any reference allows.
func TestReviewReadsTooLarge(t *testing.T) {
	g := &sizedGetter{body: bytes.Repeat([]byte{1}, 4*maxReviewNode), size: 4 * maxReviewNode}
	reads := &reviewReads{g: g}
	o, err := reads.Get(t.Context(), "node", "")
	if err != nil {
		t.Fatal(err)
	}
	if o.Size != maxReviewNode+1 || g.read != maxReviewNode+1 || !g.closed || len(reads.nodes) != 0 {
		t.Errorf("size %d after %d bytes, closed: %t, %d kept, want %d bytes, closed and none", o.Size, g.read, g.closed, len(reads.nodes), maxReviewNode+1)
	}
}

// slowBody holds the first Read of each body for delay, or until the context of
// its Get ends, as an HTTP body does.
type slowBody struct {
	objectstore.Getter
	delay  time.Duration
	closed bool
}

func (s *slowBody) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	o, err := s.Getter.Get(ctx, key, v)
	if err == nil {
		o.Body = &slowBodyReader{ReadCloser: o.Body, ctx: ctx, s: s}
	}
	return o, err
}

type slowBodyReader struct {
	io.ReadCloser
	ctx  context.Context //nolint:containedctx // An HTTP body keeps its request's context too.
	s    *slowBody
	done bool
}

func (b *slowBodyReader) Read(p []byte) (int, error) {
	if !b.done {
		b.done = true
		select {
		case <-b.ctx.Done():
		case <-time.After(b.s.delay):
		}
	}
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	return b.ReadCloser.Read(p)
}

func (b *slowBodyReader) Close() error {
	b.s.closed = true
	return b.ReadCloser.Close()
}

// A node read ends after requestTimeout, which the reply and the body share,
// also when ctx has no deadline. An object too large for a node is no exception.
func TestReviewReadsTimeout(t *testing.T) {
	const over = requestTimeout + time.Second
	for name, tc := range map[string]struct {
		reply, body time.Duration
		size        int
		ok          bool
	}{
		"just inside":     {6 * time.Second, 4*time.Second - time.Nanosecond, 100, true},
		"slow reply":      {over, 0, 100, false},
		"slow body":       {0, over, 100, false},
		"slow together":   {6 * time.Second, 6 * time.Second, 100, false},
		"slow large body": {0, over, maxReviewNode + 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := fake.New(time.Now)
				want := bytes.Repeat([]byte{1}, tc.size)
				if _, err := s.Put(t.Context(), "node", bytes.NewReader(want), int64(len(want)), objectstore.CreateOnly()); err != nil {
					t.Fatal(err)
				}
				s.Add(fake.Rule{Op: fake.OpGet, Fault: fake.DelayReply(tc.reply)})
				g := &slowBody{Getter: s, delay: tc.body}
				reads := &reviewReads{g: g}

				start := time.Now()
				o, err := reads.Get(t.Context(), "node", "")
				took := time.Since(start)
				if g.closed != (tc.reply < requestTimeout) {
					t.Errorf("body closed: %t", g.closed)
				}
				if !tc.ok {
					if !errors.Is(err, context.DeadlineExceeded) || took != requestTimeout || len(reads.nodes) != 0 {
						t.Errorf("Get = %v after %v with %d kept, want a timeout after %v and none", err, took, len(reads.nodes), requestTimeout)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if got, err := io.ReadAll(o.Body); err != nil || !bytes.Equal(got, want) {
					t.Errorf("read %d bytes, %v, want %d", len(got), err, len(want))
				}
			})
		})
	}
}
