package wal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// casStore calls before ahead of each manifest Put of the writer, with its number,
// and keeps the condition and body of the last one.
type casStore struct {
	*slowStore
	before func(n int)

	n    int
	cond objectstore.Condition
	body []byte
}

func (s *casStore) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if key != manifest.Key(reviewRepo) {
		return s.slowStore.Put(ctx, key, body, size, cond)
	}
	b, err := io.ReadAll(body)
	if err != nil {
		return "", err
	}
	s.n, s.cond, s.body = s.n+1, cond, b
	if s.before != nil {
		s.before(s.n)
	}
	return s.slowStore.Put(ctx, key, bytes.NewReader(b), size, cond)
}

// downGets fails every Get of the manifest while down is set.
type downGets struct {
	objectstore.Getter
	down bool
}

func (g *downGets) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	if g.down && key == manifest.Key(reviewRepo) {
		return nil, errors.New("store is down")
	}
	return g.Getter.Get(ctx, key, v)
}

// resize makes m encode to exactly size bytes, checksum included. Packs take most
// of it, as in a repository whose compaction is behind, and one long ref the rest.
func resize(t *testing.T, m *margitv1.Manifest, size int) {
	t.Helper()
	pad := &margitv1.Ref{Name: []byte("refs/heads/p" + strings.Repeat("p", 200)), Oid: oldOID}
	m.Packs = nil
	m.Refs = append(slices.DeleteFunc(m.GetRefs(), func(r *margitv1.Ref) bool { return bytes.HasPrefix(r.GetName(), []byte("refs/heads/p")) }), pad)

	object := func(i int, suffix string) *margitv1.ObjectRef {
		return &margitv1.ObjectRef{Key: fmt.Sprintf("repos/%s/packs/%026d%s", reviewRepo, i, suffix), Size: 1000, Sha384: make([]byte, 48)}
	}
	pack := func(i int) *margitv1.Pack {
		return &margitv1.Pack{Data: object(i, ".pack"), Index: object(i, ".idx")}
	}
	per := proto.Size(&margitv1.Manifest{Packs: []*margitv1.Pack{pack(0)}})
	for i := range (size - manifest.Size(m) - per) / per {
		m.Packs = append(m.Packs, pack(i))
	}
	pad.Name = append(pad.Name, bytes.Repeat([]byte("p"), size-manifest.Size(m))...)
	if got := manifest.Size(m); got != size {
		t.Fatalf("built a manifest of %d bytes, want %d", got, size)
	}
}

// sizedSnapshot is indexedSnapshot with a stored manifest of size bytes. Its index
// also has otherPullRequestID with a version that alice registered and bob may
// approve.
func sizedSnapshot(t *testing.T, size int) (*casStore, *Writer, manifest.Snapshot) {
	t.Helper()
	s, w, snap := indexedSnapshot(t)
	r := registration()
	r.FirstVersion.SourceOid = newOID
	p, err := reviewindex.PullRequestRecord(otherPullRequestID, r.GetPullRequest())
	if err != nil {
		t.Fatal(err)
	}
	v, err := reviewindex.VersionRecord(otherPullRequestID, firstVersionID, 3, r.GetFirstVersion())
	if err != nil {
		t.Fatal(err)
	}
	setRef(t, snap.Manifest, 1, newOID)
	snap = commitRecords(t, s, w, snap, p, v, introducer(t, 3, newOID, carol))
	s.puts, s.stored = map[string]int{}, nil
	m := proto.CloneOf(snap.Manifest)
	resize(t, m, size)
	snap = storeReview(t, s.Store, m)
	if n := len(storedManifest(t, s)); n != size {
		t.Fatalf("stored a manifest of %d bytes, want %d", n, size)
	}
	c := &casStore{slowStore: s}
	w.s = c
	return c, w, snap
}

func storedManifest(t *testing.T, s objectstore.Getter) []byte {
	t.Helper()
	return readObject(t, s, manifest.Key(reviewRepo))
}

// fill commits another entry on the stored manifest, which is then at the cap.
func fill(t *testing.T, s *casStore) manifest.Snapshot {
	t.Helper()
	back, err := manifest.Read(t.Context(), s.Store, reviewRepo)
	if err != nil {
		t.Fatal(err)
	}
	m, err := nextManifest(back.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	m.Review.ThroughSeq = m.GetSeq()
	resize(t, m, MaxManifestSize)
	return storeReview(t, s.Store, m)
}

// compaction replaces the stored manifest with one that names fewer packs, at the
// same seq and with the same state.
func compaction(t *testing.T, s *casStore) manifest.Snapshot {
	t.Helper()
	back, err := manifest.Read(t.Context(), s.Store, reviewRepo)
	if err != nil {
		t.Fatal(err)
	}
	m := proto.CloneOf(back.Manifest)
	m.WriterToken, m.Packs = writerToken(), m.GetPacks()[:1]
	b, err := manifest.Encode(reviewRepo, m)
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.Store.Put(t.Context(), manifest.Key(reviewRepo), bytes.NewReader(b), int64(len(b)), objectstore.IfMatch(back.Version))
	if err != nil {
		t.Fatal(err)
	}
	return manifest.Snapshot{Manifest: m, Version: v}
}

type commitFunc func(ctx context.Context, w *Writer, snap manifest.Snapshot) (manifest.Snapshot, error)

// sizedApproval approves the version that sizedSnapshot registers.
func sizedApproval(id string, withdrawalSeq uint64) *margitv1.Approve {
	r := approval(id, withdrawalSeq)
	r.PullRequestId = otherPullRequestID
	return r
}

// cappedCommits returns a function for each registration body and for an approval.
func cappedCommits() map[string]commitFunc {
	actor := Actor{Subject: registerer, AccountID: alice}
	return map[string]commitFunc{
		"pull request": func(ctx context.Context, w *Writer, snap manifest.Snapshot) (manifest.Snapshot, error) {
			return w.RegisterPullRequest(ctx, actor, reviewRepo, snap, registration(), nil)
		},
		"version": func(ctx context.Context, w *Writer, snap manifest.Snapshot) (manifest.Snapshot, error) {
			r := &margitv1.RegisterVersion{PullRequestId: pullRequestID, VersionId: laterVersionID, Version: registeredVersion()}
			return w.RegisterVersion(ctx, actor, reviewRepo, snap, r, nil)
		},
		"approval": func(ctx context.Context, w *Writer, snap manifest.Snapshot) (manifest.Snapshot, error) {
			if _, err := w.Approve(ctx, reviewer, reviewRepo, snap, podMarker, sizedApproval(approveID, 0), proposed); err != nil {
				return manifest.Snapshot{}, err
			}
			return manifest.Read(ctx, w.guard.g, reviewRepo)
		},
	}
}

// growth returns how many bytes a commit adds to the manifest.
func growth(t *testing.T, register commitFunc) int {
	t.Helper()
	const small = 100_000
	s, w, snap := sizedSnapshot(t, small)
	if _, err := register(t.Context(), w, snap); err != nil {
		t.Fatal(err)
	}
	n := len(storedManifest(t, s)) - small
	if n <= 0 {
		t.Fatalf("the commit adds %d bytes, want more than none", n)
	}
	return n
}

// checkTooLarge checks that a commit was refused for the size of the
// manifest, after the writer stored the entry and its nodes and before a CAS.
func checkTooLarge(t *testing.T, s *casStore, before []byte, err error) {
	t.Helper()
	if err != ErrManifestTooLarge { //nolint:errorlint // It is returned unwrapped.
		t.Errorf("got %v, want ErrManifestTooLarge", err)
	}
	if s.n != 0 || !bytes.Equal(storedManifest(t, s), before) {
		t.Errorf("sent %d CAS requests, want none and an unchanged manifest", s.n)
	}
	stored := map[string]bool{}
	for _, key := range s.stored {
		stored[strings.Split(key, "/")[2]] = true
	}
	if want := map[string]bool{"review": true, "wal": true}; !maps.Equal(stored, want) {
		t.Errorf("stored objects under %v, want %v", stored, want)
	}
}

// A registration or an approval may write a manifest of exactly the cap and none of a byte more.
func TestRegisterManifestSize(t *testing.T) {
	for name, register := range cappedCommits() {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fits := MaxManifestSize - growth(t, register)

				s, w, snap := sizedSnapshot(t, fits)
				got, err := register(t.Context(), w, snap)
				if err != nil {
					t.Fatal(err)
				}
				checkStoredManifest(t, s, got)
				if n := len(storedManifest(t, s)); n != MaxManifestSize || s.n != 1 {
					t.Errorf("stored %d bytes with %d CAS requests, want %d with one", n, s.n, MaxManifestSize)
				}

				for _, size := range []int{fits + 1, MaxManifestSize, MaxManifestSize + 1000} {
					s, w, snap := sizedSnapshot(t, size)
					before := storedManifest(t, s)
					_, err := register(t.Context(), w, snap)
					checkTooLarge(t, s, before, err)
				}
			})
		})
	}
}

// A refused registration or approval stays refused with the same IDs until something makes room.
func TestRegisterAfterRefusal(t *testing.T) {
	for name, register := range cappedCommits() {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := sizedSnapshot(t, MaxManifestSize)
				before := storedManifest(t, s)
				for range 2 {
					_, err := register(t.Context(), w, snap)
					checkTooLarge(t, s, before, err)
				}
				got, err := register(t.Context(), w, compaction(t, s))
				if err != nil {
					t.Fatal(err)
				}
				checkStoredManifest(t, s, got)
			})
		})
	}
}

// The writer sends one CAS and reports a conflict. The caller's next attempt is
// checked against the manifest that won, not the one that the first attempt read.
func TestRegisterManifestSizeAfterConflict(t *testing.T) {
	for name, register := range cappedCommits() {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fits := MaxManifestSize - growth(t, register)
				for name, tc := range map[string]struct {
					write func(t *testing.T, s *casStore) manifest.Snapshot
					want  error
				}{
					"filled":    {fill, ErrManifestTooLarge},
					"compacted": {compaction, nil},
				} {
					s, w, snap := sizedSnapshot(t, fits)
					var newer manifest.Snapshot
					s.before = func(n int) {
						if n == 1 {
							newer = tc.write(t, s)
						}
					}
					if _, err := register(t.Context(), w, snap); !errors.Is(err, ErrConflict) || errors.Is(err, ErrManifestTooLarge) || s.n != 1 {
						t.Fatalf("%s: got %v after %d CAS requests, want ErrConflict after one", name, err, s.n)
					}

					s.n, s.stored, s.before = 0, nil, nil
					before := storedManifest(t, s)
					got, err := register(t.Context(), w, newer)
					if tc.want != nil {
						checkTooLarge(t, s, before, err)
						continue
					}
					if err != nil {
						t.Fatalf("%s: %v", name, err)
					}
					checkStoredManifest(t, s, got)
				}
			})
		})
	}
}

// A registration or an approval that landed without a reply is found again at the
// cap, and isn't refused as too large. A repeated approval gets its receipt.
func TestRegisteredAtManifestSize(t *testing.T) {
	for name, register := range cappedCommits() {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := sizedSnapshot(t, MaxManifestSize-growth(t, register))
				gets := &downGets{Getter: s}
				w.guard.g = gets
				s.before = func(int) { gets.down = true }
				s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(reviewRepo), Times: 1, Fault: fake.DropResponse()})
				if _, err := register(t.Context(), w, snap); !errors.Is(err, ErrUnknownOutcome) || errors.Is(err, ErrManifestTooLarge) {
					t.Fatalf("got %v, want ErrUnknownOutcome", err)
				}
				gets.down = false

				before := storedManifest(t, s)
				if len(before) != MaxManifestSize {
					t.Fatalf("stored %d bytes, want %d", len(before), MaxManifestSize)
				}
				back, err := w.guard.Read(t.Context(), reviewRepo)
				if err != nil {
					t.Fatal(err)
				}
				s.puts = map[string]int{}
				want := reviewindex.ErrRegistered
				if name == "approval" {
					want = nil
				}
				if _, err := register(t.Context(), w, back); !errors.Is(err, want) {
					t.Errorf("got %v, want %v", err, want)
				}
				if len(s.puts) != 0 || !bytes.Equal(storedManifest(t, s), before) {
					t.Errorf("sent %v, want nothing and an unchanged manifest", s.puts)
				}
			})
		})
	}
}

// A refusal follows a CAS with an unknown outcome only on a newer manifest, where
// that CAS can no longer land.
func TestRegisterManifestSizeAfterUnknown(t *testing.T) {
	for name, register := range cappedCommits() {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := sizedSnapshot(t, MaxManifestSize-growth(t, register))
				s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(reviewRepo), Times: casResends + 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
				if _, err := register(t.Context(), w, snap); !errors.Is(err, ErrUnknownOutcome) || errors.Is(err, ErrManifestTooLarge) {
					t.Fatalf("got %v, want ErrUnknownOutcome", err)
				}
				if s.n != casResends+1 {
					t.Fatalf("sent %d CAS requests, want %d", s.n, casResends+1)
				}
				held, cond := s.body, s.cond

				newer := fill(t, s)
				s.n, s.stored = 0, nil
				before := storedManifest(t, s)
				_, err := register(t.Context(), w, newer)
				checkTooLarge(t, s, before, err)
				if _, err := s.Store.Put(t.Context(), manifest.Key(reviewRepo), bytes.NewReader(held), int64(len(held)), cond); !errors.Is(err, objectstore.ErrPreconditionFailed) {
					t.Errorf("the held CAS = %v, want ErrPreconditionFailed", err)
				}
			})
		})
	}
}

// The cap stops no settings change, as before registrations had one.
func TestSettingsIgnoreManifestSize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w, snap := sizedSnapshot(t, MaxManifestSize)
		got, err := w.SetVisibility(t.Context(), Actor{}, reviewRepo, snap, margitv1.Visibility_VISIBILITY_PUBLIC)
		if err != nil {
			t.Fatal(err)
		}
		if got, err = w.SetDefaultBranch(t.Context(), Actor{}, reviewRepo, got, refName(1)); err != nil {
			t.Fatal(err)
		}
		checkStoredManifest(t, s, got)
		if n := len(storedManifest(t, s)); n <= MaxManifestSize {
			t.Errorf("stored %d bytes, want more than %d", n, MaxManifestSize)
		}
	})
}

// A lookup that fails keeps no node, so that the next one doesn't fail on the same
// damaged bytes.
func TestReviewReadsLookupError(t *testing.T) {
	key, err := reviewindex.PullRequestKey(pullRequestID)
	if err != nil {
		t.Fatal(err)
	}
	for name, size := range map[string]int{"kept": 0, "over the limit": maxReviewReads} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := indexedSnapshot(t)
				reads := w.ReviewReads()
				reads.size = size
				s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/review/*", Times: 1, Fault: fake.Corrupt()})
				if _, _, err := reads.Lookup(t.Context(), reviewRepo, snap.Manifest, key); !errors.Is(err, reviewindex.ErrNode) {
					t.Fatalf("Lookup = %v, want ErrNode", err)
				}
				if len(reads.nodes)+len(reads.overflow) != 0 || reads.lookingUp {
					t.Errorf("%d nodes kept and %d over the limit, looking up %t, want none", len(reads.nodes), len(reads.overflow), reads.lookingUp)
				}
				if _, found, err := reads.Lookup(t.Context(), reviewRepo, snap.Manifest, key); err != nil || found {
					t.Errorf("Lookup after the error = %t, %v, want no record", found, err)
				}
			})
		})
	}
}
