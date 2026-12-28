package wal_test

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/checkpoint"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const checkpointID = "01JF0000000000000000000001"

// seeded creates the repository and pushes refs/heads/dev, so the manifest
// is at seq 2 with two signed entries.
func seeded(t *testing.T) (*fake.Store, *wal.Writer) {
	t.Helper()
	s := fake.New(nil)
	w := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock)
	if _, err := w.Create(t.Context(), wal.Actor{}, repo, "acme", "app", mainBranch); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Push(t.Context(), wal.Actor{}, repo, read(t, s), []*margitv1.RefUpdate{{Ref: []byte("refs/heads/dev"), NewOid: oidA}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	return s, w
}

// guard returns a guard that reads through g and trusts the test signer.
func guard(t *testing.T, g objectstore.Getter) *wal.Guard {
	t.Helper()
	return wal.NewGuard(g, signingtest.Verifier(t, fake.New(time.Now)))
}

func newGuard(t *testing.T, g objectstore.Getter) (*wal.Guard, *metrics.Counter) {
	t.Helper()
	gd := guard(t, g)
	gd.Refused = metrics.NewRegistry().Counter("margit_manifest_refused_total", "")
	return gd, gd.Refused
}

// forge rewrites the stored manifest with edit, as a bucket writer can.
func forge(t *testing.T, s *fake.Store, edit func(m *margitv1.Manifest)) {
	t.Helper()
	snap := read(t, s)
	m := proto.CloneOf(snap.Manifest)
	m.WriterToken = []byte("forged")
	edit(m)
	put(t, s, m, objectstore.IfMatch(snap.Version))
}

// fold moves the manifest's entries into a checkpoint, as compaction does.
// An empty entries list writes a checkpoint that folds nothing.
func fold(t *testing.T, s *fake.Store, id string, n int) {
	t.Helper()
	forge(t, s, func(m *margitv1.Manifest) {
		b, err := checkpoint.Encode(&margitv1.Checkpoint{
			SchemaVersion: checkpoint.SchemaVersion, RepoId: repo,
			Entries: m.GetEntries()[:n], Previous: m.GetCheckpoint(),
		})
		if err != nil {
			t.Fatal(err)
		}
		key := checkpoint.Key(repo, id)
		if _, err := s.Put(t.Context(), key, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
			t.Fatal(err)
		}
		m.Checkpoint = descriptor(key, b)
		m.Entries = m.GetEntries()[n:]
	})
}

// forgeCheckpoint moves the manifest's entries into the checkpoint c, so that
// only what is wrong with c refuses it. When damaged, the stored bytes differ
// from the descriptor.
func forgeCheckpoint(t *testing.T, s *fake.Store, c *margitv1.Checkpoint, damaged bool) {
	t.Helper()
	c.Entries = read(t, s).Manifest.GetEntries()
	b, err := proto.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	key := checkpoint.Key(repo, checkpointID)
	if _, err := s.Put(t.Context(), key, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	ref := descriptor(key, b)
	if damaged {
		ref.Sha384[0] ^= 1
	}
	forge(t, s, func(m *margitv1.Manifest) { m.Checkpoint, m.Entries = ref, nil })
}

func descriptor(key string, b []byte) *margitv1.ObjectRef {
	sum := sha512.Sum384(b)
	return &margitv1.ObjectRef{Key: key, Size: uint64(len(b)), Sha384: sum[:]}
}

func TestGuardRead(t *testing.T) {
	for name, tc := range map[string]struct {
		// before runs before the first Read, after between the two Reads.
		before, after func(t *testing.T, s *fake.Store, w *wal.Writer)
		refused       bool
	}{
		"unchanged": {},
		"newer commit": {after: func(t *testing.T, s *fake.Store, w *wal.Writer) {
			t.Helper()
			if _, err := w.SetVisibility(t.Context(), wal.Actor{}, repo, read(t, s), margitv1.Visibility_VISIBILITY_PUBLIC); err != nil {
				t.Fatal(err)
			}
		}},
		"compaction at the same seq": {after: func(t *testing.T, s *fake.Store, _ *wal.Writer) {
			t.Helper()
			rewrite(t, s)
		}},
		"head entry in a checkpoint": {before: func(t *testing.T, s *fake.Store, _ *wal.Writer) {
			t.Helper()
			fold(t, s, checkpointID, 2)
		}},
		"head entry behind an empty checkpoint": {before: func(t *testing.T, s *fake.Store, _ *wal.Writer) {
			t.Helper()
			fold(t, s, checkpointID, 2)
			fold(t, s, "01JF0000000000000000000002", 0)
		}},
		"head entry without a hash": {before: func(t *testing.T, s *fake.Store, _ *wal.Writer) {
			t.Helper()
			resign(t, s, func(e *margitv1.Entry) { e.StateSha384 = nil })
		}, after: func(t *testing.T, s *fake.Store, _ *wal.Writer) {
			t.Helper()
			forge(t, s, func(m *margitv1.Manifest) { m.Refs[0].Oid = oidC })
		}},
		"review hash": {after: func(t *testing.T, s *fake.Store, _ *wal.Writer) {
			t.Helper()
			resign(t, s, signReview)
		}, refused: true},
		"review hash with the head entry in a checkpoint": {after: func(t *testing.T, s *fake.Store, _ *wal.Writer) {
			t.Helper()
			resign(t, s, signReview)
			fold(t, s, checkpointID, 2)
		}, refused: true},
		"review hash without a state hash": {after: func(t *testing.T, s *fake.Store, _ *wal.Writer) {
			t.Helper()
			resign(t, s, func(e *margitv1.Entry) { signReview(e); e.StateSha384 = nil })
		}, refused: true},
		"ref policy hash": {after: func(t *testing.T, s *fake.Store, _ *wal.Writer) {
			t.Helper()
			resign(t, s, signRefPolicy)
		}, refused: true},
		"ref policy hash with the head entry in a checkpoint": {after: func(t *testing.T, s *fake.Store, _ *wal.Writer) {
			t.Helper()
			resign(t, s, signRefPolicy)
			fold(t, s, checkpointID, 2)
		}, refused: true},
		"ref policy hash without a state hash": {after: func(t *testing.T, s *fake.Store, _ *wal.Writer) {
			t.Helper()
			resign(t, s, func(e *margitv1.Entry) { signRefPolicy(e); e.StateSha384 = nil })
		}, refused: true},
		"lower seq": {after: func(t *testing.T, s *fake.Store, _ *wal.Writer) {
			t.Helper()
			forge(t, s, func(m *margitv1.Manifest) { m.Seq = 1; m.Entries = m.GetEntries()[:1]; m.Refs = nil })
		}, refused: true},
		"changed ref": {after: func(t *testing.T, s *fake.Store, _ *wal.Writer) {
			t.Helper()
			forge(t, s, func(m *margitv1.Manifest) { m.Refs[0].Oid = oidC })
		}, refused: true},
		"changed visibility": {after: func(t *testing.T, s *fake.Store, _ *wal.Writer) {
			t.Helper()
			forge(t, s, func(m *margitv1.Manifest) { m.Visibility = margitv1.Visibility_VISIBILITY_PUBLIC })
		}, refused: true},
		"changed default branch at a higher seq": {after: func(t *testing.T, s *fake.Store, w *wal.Writer) {
			t.Helper()
			if _, err := w.SetVisibility(t.Context(), wal.Actor{}, repo, read(t, s), margitv1.Visibility_VISIBILITY_PUBLIC); err != nil {
				t.Fatal(err)
			}
			forge(t, s, func(m *margitv1.Manifest) { m.DefaultBranch = []byte("refs/heads/dev") })
		}, refused: true},
		"missing head entry": {after: func(t *testing.T, s *fake.Store, _ *wal.Writer) {
			t.Helper()
			forge(t, s, func(m *margitv1.Manifest) { m.Seq = 3 })
		}, refused: true},
		"head entry missing from the store": {after: func(t *testing.T, s *fake.Store, _ *wal.Writer) {
			t.Helper()
			forge(t, s, func(m *margitv1.Manifest) { m.Entries[1].Key += "X"; m.Refs[0].Oid = oidC })
		}, refused: true},
		"changed state with the head entry in a checkpoint": {before: func(t *testing.T, s *fake.Store, _ *wal.Writer) {
			t.Helper()
			fold(t, s, checkpointID, 2)
		}, after: func(t *testing.T, s *fake.Store, _ *wal.Writer) {
			t.Helper()
			forge(t, s, func(m *margitv1.Manifest) { m.Refs[0].Oid = oidC })
		}, refused: true},
		"damaged checkpoint": {after: func(t *testing.T, s *fake.Store, _ *wal.Writer) {
			t.Helper()
			forgeCheckpoint(t, s, &margitv1.Checkpoint{SchemaVersion: checkpoint.SchemaVersion, RepoId: repo}, true)
		}, refused: true},
		"checkpoint of another repository": {after: func(t *testing.T, s *fake.Store, _ *wal.Writer) {
			t.Helper()
			forgeCheckpoint(t, s, &margitv1.Checkpoint{SchemaVersion: checkpoint.SchemaVersion, RepoId: "01JF0000000000000000000009"}, false)
		}, refused: true},
		"checkpoint with an unknown schema version": {after: func(t *testing.T, s *fake.Store, _ *wal.Writer) {
			t.Helper()
			forgeCheckpoint(t, s, &margitv1.Checkpoint{SchemaVersion: checkpoint.SchemaVersion + 1, RepoId: repo}, false)
		}, refused: true},
		"entry of another seq": {after: func(t *testing.T, s *fake.Store, _ *wal.Writer) {
			t.Helper()
			forge(t, s, func(m *margitv1.Manifest) {
				// The bytes of the entry at seq 1 under a key for seq 2.
				o, err := s.Get(t.Context(), m.GetEntries()[0].GetKey(), "")
				if err != nil {
					t.Fatal(err)
				}
				b, err := io.ReadAll(o.Body)
				_ = o.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				m.Entries[1] = putEntry(t, s, 2, b)
			})
		}, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			s, w := seeded(t)
			if tc.before != nil {
				tc.before(t, s, w)
			}
			g, refusals := newGuard(t, s)
			if _, err := g.Read(t.Context(), repo); err != nil {
				t.Fatalf("first Read: %v", err)
			}
			if tc.after != nil {
				tc.after(t, s, w)
			}
			want := read(t, s)
			got, err := g.Read(t.Context(), repo)
			if tc.refused {
				if !errors.Is(err, wal.ErrStateRefused) || errors.Is(err, objectstore.ErrNotFound) || refusals.Value() != 1 {
					t.Fatalf("got %v with %v refusals, want ErrStateRefused alone, counted once", err, refusals.Value())
				}

				// A forged high seq would make every later manifest a rollback.
				if g.HighWater(repo) != 2 {
					t.Fatalf("high-water seq %d after a refusal, want 2", g.HighWater(repo))
				}
				return
			}
			if err != nil {
				t.Fatalf("Read: %v", err)
			}
			if got.Version != want.Version || refusals.Value() != 0 {
				t.Fatalf("got version %s with %v refusals, want %s", got.Version, refusals.Value(), want.Version)
			}
			if g.HighWater(repo) != want.Manifest.GetSeq() {
				t.Fatalf("high-water seq %d, want %d", g.HighWater(repo), want.Manifest.GetSeq())
			}
		})
	}
}

// A pod that starts now refuses a manifest that lost its review state in a
// downgrade, because its head entry still signs that state. A version 4 manifest
// can lose it alone or together with its ref policy. Version 1 has no checksum
// that could show the change.
func TestGuardRefusesDowngrade(t *testing.T) {
	for _, tc := range []struct{ from, to uint32 }{
		{manifest.ReviewSchemaVersion, 1},
		{manifest.ReviewSchemaVersion, manifest.SchemaVersion},
		{manifest.RefPolicySchemaVersion, 1},
		{manifest.RefPolicySchemaVersion, manifest.SchemaVersion},
		{manifest.RefPolicySchemaVersion, manifest.RefPolicySchemaVersion},
	} {
		t.Run(fmt.Sprintf("version %d to %d", tc.from, tc.to), func(t *testing.T) {
			s, _ := seeded(t)
			snap := waltest.EnableReview(t, s, signingtest.Signer(), repo, "initial-01ARYZ6S41TSV4RRFFQ69G5FAV")
			if tc.from == manifest.RefPolicySchemaVersion {
				snap = waltest.SetRefPolicy(t, s, signingtest.Signer(), repo, threeRules())
			}
			if _, err := guard(t, s).Read(t.Context(), repo); err != nil {
				t.Fatalf("before the downgrade: %v", err)
			}

			m := proto.CloneOf(snap.Manifest)
			m.SchemaVersion, m.Review = tc.to, nil
			if tc.to != manifest.RefPolicySchemaVersion {
				m.RefPolicy = nil
			}
			b, err := proto.Marshal(m)
			if tc.to != 1 {
				b, err = manifest.Encode(repo, m)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.Put(t.Context(), manifest.Key(repo), bytes.NewReader(b), int64(len(b)), objectstore.IfMatch(snap.Version)); err != nil {
				t.Fatal(err)
			}

			// The manifest decodes, and its state is still the one that the head
			// entry signs.
			stored := read(t, s).Manifest
			if stored.GetSchemaVersion() != tc.to || stored.GetReview() != nil || !proto.Equal(stored.GetRefPolicy(), m.GetRefPolicy()) {
				t.Fatalf("stored manifest %v, want version %d without review state and with ref policy %v", stored, tc.to, m.GetRefPolicy())
			}
			head := stored.GetEntries()[len(stored.GetEntries())-1]
			_, e, err := wal.Read(t.Context(), s, signingtest.Verifier(t, fake.New(time.Now)), repo, head)
			if err != nil {
				t.Fatal(err)
			}
			state, err := wal.StateHash(stored)
			if err != nil {
				t.Fatal(err)
			}
			if len(e.GetReviewSha384()) == 0 || !bytes.Equal(e.GetStateSha384(), state) {
				t.Fatalf("head entry %v, want one that signs review state and the manifest's state", e)
			}
			if signs := len(e.GetRefPolicySha384()) > 0; signs != (tc.from == manifest.RefPolicySchemaVersion) {
				t.Fatalf("head entry signs a ref policy: %t, want it only from version 4", signs)
			}

			g, refusals := newGuard(t, s)
			if _, err := g.Read(t.Context(), repo); !errors.Is(err, wal.ErrStateRefused) || !strings.Contains(err.Error(), "signs review state, and the manifest has none") {
				t.Errorf("Read = %v, want a refusal for the missing review state", err)
			}
			if refusals.Value() != 1 || g.HighWater(repo) != 0 {
				t.Errorf("%v refusals and high-water seq %d, want 1 and 0", refusals.Value(), g.HighWater(repo))
			}
		})
	}
}

// A version 5 manifest stored as version 3 or 4, or the reverse, has the same refs,
// review state and ref policy, so only the review hash of its head entry shows the
// change. The entry is an ordinary push, which every release can decode.
func TestGuardRefusesVersion5StoredLower(t *testing.T) {
	for _, tc := range []struct {
		version, signed uint32
		policy, refused bool
	}{
		{manifest.ReviewSchemaVersion, manifest.ReviewSchemaVersion, false, false},
		{manifest.ReviewSchemaVersion, manifest.AutomaticSchemaVersion, false, true},
		{manifest.RefPolicySchemaVersion, manifest.RefPolicySchemaVersion, true, false},
		{manifest.RefPolicySchemaVersion, manifest.AutomaticSchemaVersion, true, true},
		{manifest.AutomaticSchemaVersion, manifest.AutomaticSchemaVersion, false, false},
		{manifest.AutomaticSchemaVersion, manifest.ReviewSchemaVersion, false, true},
		{manifest.AutomaticSchemaVersion, manifest.AutomaticSchemaVersion, true, false},
		{manifest.AutomaticSchemaVersion, manifest.RefPolicySchemaVersion, true, true},
	} {
		t.Run(fmt.Sprintf("version %d signed as %d, policy %t", tc.version, tc.signed, tc.policy), func(t *testing.T) {
			s, _ := seeded(t)
			snap := waltest.EnableReview(t, s, signingtest.Signer(), repo, "initial-01ARYZ6S41TSV4RRFFQ69G5FAV")
			if tc.policy {
				snap = waltest.SetRefPolicy(t, s, signingtest.Signer(), repo, threeRules())
			}
			if tc.version == manifest.AutomaticSchemaVersion {
				snap = waltest.RaiseVersion(t, s, signingtest.Signer(), repo)
			}
			m := proto.CloneOf(snap.Manifest)
			if m.GetSchemaVersion() != tc.version {
				t.Fatalf("stored version %d, want %d", m.GetSchemaVersion(), tc.version)
			}
			m.SchemaVersion = tc.signed
			hash, err := wal.ReviewHash(repo, m)
			if err != nil {
				t.Fatal(err)
			}
			resign(t, s, func(e *margitv1.Entry) {
				e.Body = &margitv1.Entry_Push{Push: &margitv1.Push{Updates: []*margitv1.RefUpdate{{Ref: []byte("refs/heads/dev"), NewOid: oidA}}}}
				e.ReviewSha384 = hash
			})

			g, refusals := newGuard(t, s)
			_, err = g.Read(t.Context(), repo)
			if !tc.refused {
				if err != nil || refusals.Value() != 0 {
					t.Errorf("Read = %v with %v refusals, want none", err, refusals.Value())
				}
				return
			}
			if !errors.Is(err, wal.ErrStateRefused) || !strings.Contains(err.Error(), "signs other review state") {
				t.Errorf("Read = %v, want a refusal for the review hash", err)
			}
			if refusals.Value() != 1 || g.HighWater(repo) != 0 {
				t.Errorf("%v refusals and high-water seq %d, want 1 and 0", refusals.Value(), g.HighWater(repo))
			}
		})
	}
}

// An automatic version at the head of a version 3 or 4 manifest is refused, even if the
// entry signs the review state of that version.
func TestGuardRefusesAutomaticVersion(t *testing.T) {
	for _, version := range []uint32{manifest.ReviewSchemaVersion, manifest.RefPolicySchemaVersion} {
		s, _ := seeded(t)
		waltest.EnableReview(t, s, signingtest.Signer(), repo, "initial-01ARYZ6S41TSV4RRFFQ69G5FAV")
		if version == manifest.RefPolicySchemaVersion {
			waltest.SetRefPolicy(t, s, signingtest.Signer(), repo, threeRules())
		}
		forge(t, s, func(m *margitv1.Manifest) {
			if m.GetSchemaVersion() != version {
				t.Fatalf("stored version %d, want %d", m.GetSchemaVersion(), version)
			}
			head := m.GetEntries()[len(m.GetEntries())-1]
			_, e, err := wal.Read(t.Context(), s, signingtest.Verifier(t, fake.New(time.Now)), repo, head)
			if err != nil {
				t.Fatal(err)
			}
			automatic := registerAutomatic()
			automatic.GetRegisterAutomaticVersion().Version.SourceSeq = 2
			e.Actor, e.ActorTokenId, e.ActorAccountId, e.RequestId, e.Body = automatic.GetActor(), "", "", requestID, automatic.GetBody()

			// Encode signs no automatic version.
			eb := marshal(t, e)
			sigs, err := signingtest.Signer().Sign(wal.Message(eb))
			if err != nil {
				t.Fatal(err)
			}
			m.Entries[len(m.GetEntries())-1] = putEntry(t, s, e.GetSeq(), marshal(t, &margitv1.SignedEntry{Entry: eb, Signatures: sigs}))
		})

		g, refusals := newGuard(t, s)
		want := fmt.Sprintf("registers an automatic version, and manifest version %d", version)
		if _, err := g.Read(t.Context(), repo); !errors.Is(err, wal.ErrStateRefused) || !strings.Contains(err.Error(), want) {
			t.Errorf("version %d: Read = %v, want a refusal with %q", version, err, want)
		}
		if refusals.Value() != 1 || g.HighWater(repo) != 0 {
			t.Errorf("version %d: %v refusals and high-water seq %d, want 1 and 0", version, refusals.Value(), g.HighWater(repo))
		}
	}
}

// signReview sets a review hash, as the entry of a repository with review
// enabled has.
func signReview(e *margitv1.Entry) { e.ReviewSha384 = bytes.Repeat([]byte{8}, 48) }

// signRefPolicy sets a ref policy hash, as the entry of a repository with a
// policy has.
func signRefPolicy(e *margitv1.Entry) { e.RefPolicySha384 = bytes.Repeat([]byte{10}, 48) }

// resign replaces the head entry with a signed copy that edit changed. The
// manifest's state stays the same.
func resign(t *testing.T, s *fake.Store, edit func(e *margitv1.Entry)) {
	t.Helper()
	forge(t, s, func(m *margitv1.Manifest) {
		head := m.GetEntries()[len(m.GetEntries())-1]
		_, e, err := wal.Read(t.Context(), s, signingtest.Verifier(t, fake.New(time.Now)), repo, head)
		if err != nil {
			t.Fatal(err)
		}
		edit(e)
		b, err := wal.Encode(e, signingtest.Signer())
		if err != nil {
			t.Fatal(err)
		}
		m.Entries[len(m.GetEntries())-1] = putEntry(t, s, e.GetSeq(), b)
	})
}

// putEntry stores b as a WAL object at seq and returns its descriptor.
func putEntry(t *testing.T, s objectstore.Putter, seq uint64, b []byte) *margitv1.ObjectRef {
	t.Helper()
	key := fmt.Sprintf("repos/%s/wal/%020d-01JF0000000000000000000009", repo, seq)
	if _, err := s.Put(t.Context(), key, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	return descriptor(key, b)
}

// TestGuardSkipsAcceptedVersion checks that a version the guard accepted
// needs no entry read.
func TestGuardSkipsAcceptedVersion(t *testing.T) {
	s, _ := seeded(t)
	g, _ := newGuard(t, s)
	if _, err := g.Read(t.Context(), repo); err != nil {
		t.Fatal(err)
	}
	s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/" + repo + "/wal/*", Fault: fake.Fail(errors.New("entry read"))})
	if _, err := g.Read(t.Context(), repo); err != nil {
		t.Fatalf("Read of the accepted version: %v", err)
	}
}

// TestGuardConcurrentCommit checks that a read which started before a commit
// raised the high-water seq accepts the older manifest it got.
func TestGuardConcurrentCommit(t *testing.T) {
	s, _ := seeded(t)
	var g *wal.Guard
	g, refusals := newGuard(t, getterFunc(func(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
		if key == manifest.Key(repo) {
			g.Committed(repo, 3)
		}
		return s.Get(ctx, key, v)
	}))
	if snap, err := g.Read(t.Context(), repo); err != nil || snap.Manifest.GetSeq() != 2 {
		t.Fatalf("got seq %d, %v, want seq 2", snap.Manifest.GetSeq(), err)
	}
	if g.HighWater(repo) != 3 || refusals.Value() != 0 {
		t.Fatalf("high-water seq %d with %v refusals, want 3 and none", g.HighWater(repo), refusals.Value())
	}
	if _, err := g.Read(t.Context(), repo); !errors.Is(err, wal.ErrStateRefused) {
		t.Fatalf("got %v, want ErrStateRefused once seq 3 was committed", err)
	}
}

func TestGuardCommitted(t *testing.T) {
	s, _ := seeded(t)
	g, _ := newGuard(t, s)
	g.Committed(repo, 5)
	g.Committed(repo, 4)
	if g.HighWater(repo) != 5 {
		t.Fatalf("high-water seq %d, want 5", g.HighWater(repo))
	}
	if _, err := g.Read(t.Context(), repo); !errors.Is(err, wal.ErrStateRefused) {
		t.Fatalf("got %v, want ErrStateRefused below a committed seq", err)
	}
}

// TestGuardStoreErrors checks that a failed read is returned as itself, so a
// caller can retry it, and isn't counted.
func TestGuardStoreErrors(t *testing.T) {
	errStore := errors.New("store down")
	for name, key := range map[string]string{
		"manifest":   manifest.Key(repo),
		"entry":      "repos/" + repo + "/wal/*",
		"checkpoint": checkpoint.Key(repo, checkpointID),
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := seeded(t)
			fold(t, s, checkpointID, 2)
			g, refusals := newGuard(t, s)
			s.Add(fake.Rule{Op: fake.OpGet, Key: key, Fault: fake.Fail(errStore)})
			if _, err := g.Read(t.Context(), repo); !errors.Is(err, errStore) || errors.Is(err, wal.ErrStateRefused) || refusals.Value() != 0 {
				t.Fatalf("got %v with %v refusals, want the store error alone", err, refusals.Value())
			}
		})
	}
}

// TestGuardVerifyErrors checks that a head entry whose signatures don't
// verify is a refusal, and that any other verifier error, such as a failed
// key set read, is returned as itself.
func TestGuardVerifyErrors(t *testing.T) {
	errKeySet := errors.New("key set read failed")
	for name, tc := range map[string]struct {
		err     error
		refused bool
	}{
		"bad signature": {fmt.Errorf("%w: untrusted key", signing.ErrSignature), true},
		"key set read":  {errKeySet, false},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := seeded(t)
			_, err := wal.NewGuard(s, failingVerifier{tc.err}).Read(t.Context(), repo)
			if errors.Is(err, wal.ErrStateRefused) != tc.refused || errors.Is(err, tc.err) == tc.refused {
				t.Fatalf("got %v, want %v refused: %v", err, tc.err, tc.refused)
			}
		})
	}
}

type failingVerifier struct{ err error }

func (f failingVerifier) Verify(context.Context, string, []byte, []*margitv1.Signature) error {
	return f.err
}

type getterFunc func(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error)

func (f getterFunc) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	return f(ctx, key, v)
}

// TestGuardFlippedBits flips each bit of a manifest. The guard refuses and
// counts every result, apart from an unknown schema version, which it returns
// as itself.
func TestGuardFlippedBits(t *testing.T) {
	s, _ := seeded(t)
	snap := read(t, s)
	good, err := manifest.Encode(repo, snap.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	version := snap.Version
	g, refused := newGuard(t, s)
	want := 0.0
	for i := range len(good) * 8 {
		b := bytes.Clone(good)
		b[i/8] ^= 1 << (i % 8)
		if version, err = s.Put(t.Context(), manifest.Key(repo), bytes.NewReader(b), int64(len(b)), objectstore.IfMatch(version)); err != nil {
			t.Fatal(err)
		}
		_, err := g.Read(t.Context(), repo)
		switch {
		case errors.Is(err, wal.ErrStateRefused):
			want++
		case !errors.Is(err, manifest.ErrSchemaVersion):
			t.Errorf("byte %d bit %d: got %v, want ErrStateRefused or ErrSchemaVersion", i/8, i%8, err)
		}
	}
	if got := refused.Value(); want == 0 || got != want {
		t.Errorf("counted %v refusals, want %v", got, want)
	}
}
