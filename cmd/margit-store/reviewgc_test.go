package main

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/gc"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// reviewGCConfig parses the flags of a pod with marker for markerRepo, or
// without a marker file if marker is empty.
func reviewGCConfig(t *testing.T, marker string, extra ...string) config {
	t.Helper()
	args := append([]string{
		"-store=s3", "-bucket=b", "-signing-key-dir=" + keyDir, "-token-key-dir=" + tokenKeyDir,
		"-trusted-key-ids=" + strings.Join(trustedIDs(t), ","), "-cache-dir=" + t.TempDir(),
	}, extra...)
	if marker != "" {
		p := filepath.Join(t.TempDir(), "markers.json")
		if err := os.WriteFile(p, []byte(`{"`+markerRepo+`": "`+marker+`"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		args = append(args, "-review-markers-file="+p)
	}
	c, err := parseFlags(args, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestMaintainerAbandonedEnable checks that the maintenance of serve deletes the
// nodes of an abandoned enable with the configured markers, with and without an
// issue key, and keeps them when it can't show that review was never enabled.
func TestMaintainerAbandonedEnable(t *testing.T) {
	const initial = "initial-" + markerULID
	store := func(t *testing.T, s *fake.Store, key string, b []byte) {
		t.Helper()
		if err := s.Delete(t.Context(), key); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Put(t.Context(), key, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
			t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		marker  string
		issue   bool
		age     time.Duration
		change  func(t *testing.T, s *fake.Store, m *margitv1.Manifest)
		deleted bool
	}{
		"issue key":       {marker: initial, issue: true, age: gc.Retention + time.Second, deleted: true},
		"no issue key":    {marker: initial, age: gc.Retention + time.Second, deleted: true},
		"young":           {marker: initial, issue: true, age: gc.Retention - time.Hour},
		"no marker file":  {issue: true, age: gc.Retention + time.Second},
		"restored marker": {marker: "restored-" + markerULID, issue: true, age: gc.Retention + time.Second},
		"damaged entry": {marker: initial, issue: true, age: gc.Retention + time.Second, change: func(t *testing.T, s *fake.Store, m *margitv1.Manifest) {
			t.Helper()
			store(t, s, m.GetEntries()[0].GetKey(), []byte("x"))
		}},
		"unknown manifest version": {marker: initial, issue: true, age: gc.Retention + time.Second, change: func(t *testing.T, s *fake.Store, m *margitv1.Manifest) {
			t.Helper()
			m.SchemaVersion = manifest.AutomaticSchemaVersion + 1
			b, err := proto.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			store(t, s, manifest.Key(markerRepo), b)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			var extra []string
			if tc.issue {
				extra = append(extra, "-token-issue-key-id="+tokenKeyID(t))
			}
			c := reviewGCConfig(t, tc.marker, extra...)
			signer, keys, _, _, err := loadLocal(c)
			if err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				s := fake.New(time.Now)
				if _, err := signing.Publish(t.Context(), s, signer.PublicKeys()); err != nil {
					t.Fatal(err)
				}
				reg, log := metrics.NewRegistry(), slog.New(slog.DiscardHandler)
				guard, w := newWAL(s, signer, c, reg, log)
				snap, err := w.Create(t.Context(), wal.Actor{}, markerRepo, "acme", "app", []byte("refs/heads/main"))
				if err != nil {
					t.Fatal(err)
				}
				claim, err := names.Encode(&margitv1.NameClaim{SchemaVersion: names.SchemaVersion, RepoId: markerRepo})
				if err != nil {
					t.Fatal(err)
				}
				store(t, s, names.Key("acme", "app"), claim)
				node := "repos/" + markerRepo + "/review/" + markerULID
				store(t, s, node, []byte("x"))
				if tc.change != nil {
					tc.change(t, s, snap.Manifest)
				}
				time.Sleep(tc.age)

				ctx, cancel := context.WithCancel(t.Context())
				stop := startMaintenance(ctx, newMaintainer(s, compact.New(s, nil, t.TempDir(), time.Now), c, guard, reg, log, keys))
				synctest.Wait()
				cancel()
				stop()

				kept := false
				for e, err := range s.List(t.Context(), "repos/"+markerRepo+"/review", "") {
					if err != nil {
						t.Fatal(err)
					}
					if e.Key != node {
						t.Errorf("GC wrote %s", e.Key)
					}
					kept = kept || e.Key == node
				}
				if kept == tc.deleted {
					t.Errorf("GC kept the node: %t, want %t", kept, !tc.deleted)
				}
			})
		})
	}
}

// TestMaintainerReviewNodes checks that the maintenance of serve records the
// review state of a stored version 3, 4 or 5 manifest, and a window later deletes
// the nodes that a push replaced and no others. While the manifest is stored under a
// version whose review hash has the other prefix, it deletes and records nothing.
func TestMaintainerReviewNodes(t *testing.T) {
	policy := &margitv1.RefPolicy{Revision: markerULID}
	t.Run("version 3", func(t *testing.T) { maintainReviewNodes(t, nil, 3, 5) })
	t.Run("version 4", func(t *testing.T) { maintainReviewNodes(t, policy, 4, 5) })
	t.Run("version 5", func(t *testing.T) { maintainReviewNodes(t, nil, 5, 3) })
	t.Run("version 5 with a ref policy", func(t *testing.T) { maintainReviewNodes(t, policy, 5, 4) })
}

// maintainReviewNodes stores a manifest of the given version, and for one run a copy
// of it as version copied.
func maintainReviewNodes(t *testing.T, policy *margitv1.RefPolicy, version, copied uint32) {
	t.Helper()
	const marker = "initial-" + markerULID
	c := reviewGCConfig(t, marker, "-token-issue-key-id="+tokenKeyID(t))
	signer, keys, _, _, err := loadLocal(c)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		s := fake.New(time.Now)
		if _, err := signing.Publish(t.Context(), s, signer.PublicKeys()); err != nil {
			t.Fatal(err)
		}
		reg, log := metrics.NewRegistry(), slog.New(slog.DiscardHandler)
		guard, w := newWAL(s, signer, c, reg, log)
		if _, err := w.Create(t.Context(), wal.Actor{}, markerRepo, "acme", "app", []byte("refs/heads/main")); err != nil {
			t.Fatal(err)
		}
		claim, err := names.Encode(&margitv1.NameClaim{SchemaVersion: names.SchemaVersion, RepoId: markerRepo})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Put(t.Context(), names.Key("acme", "app"), bytes.NewReader(claim), int64(len(claim)), objectstore.CreateOnly()); err != nil {
			t.Fatal(err)
		}
		list := func(dir string) []string {
			t.Helper()
			var keys []string
			for e, err := range s.List(t.Context(), "repos/"+markerRepo+"/"+dir+"/", "") {
				if err != nil {
					t.Fatal(err)
				}
				keys = append(keys, e.Key)
			}
			return keys
		}

		snap := waltest.EnableReview(t, s, signer, markerRepo, marker)
		if policy != nil {
			snap = waltest.SetRefPolicy(t, s, signer, markerRepo, policy)
		}
		if version == manifest.AutomaticSchemaVersion {
			snap = waltest.RaiseVersion(t, s, signer, markerRepo)
		}
		snap, err = w.PushReview(t.Context(), wal.Actor{}, markerRepo, snap, []*margitv1.RefUpdate{{Ref: []byte("refs/heads/main"), NewOid: strings.Repeat("1", 40)}}, nil, nil, wal.Review{
			Introduced: func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]wal.IntroducedCommit, error) {
				return nil, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := snap.Manifest.GetSchemaVersion(); got != version {
			t.Fatalf("stored version %d, want %d", got, version)
		}
		live := snap.Manifest.GetReview().GetRoot().GetKey()
		stored := list("review")
		if len(stored) < 2 || !slices.Contains(stored, live) {
			t.Fatalf("nodes %q, want the live root %s and a replaced one", stored, live)
		}

		// Each run is a pod that starts after the last one stopped.
		maintain := func() {
			ctx, cancel := context.WithCancel(t.Context())
			stop := startMaintenance(ctx, newMaintainer(s, compact.New(s, nil, t.TempDir(), time.Now), c, guard, reg, log, keys))
			synctest.Wait()
			cancel()
			stop()
		}
		time.Sleep(gc.Retention + time.Hour)
		maintain()
		first := list("review-observations")
		if len(first) != 1 || !slices.Equal(list("review"), stored) {
			t.Fatalf("observations %q and nodes %q, want one and every node", first, list("review"))
		}
		time.Sleep(gc.Retention + time.Hour)

		// The run after this one deletes the replaced nodes at the same time of the
		// clock, so only the version keeps them here.
		storeAs := func(version uint32) {
			t.Helper()
			cur, err := manifest.Read(t.Context(), s, markerRepo)
			if err != nil {
				t.Fatal(err)
			}
			cur.Manifest.SchemaVersion = version
			b, err := manifest.Encode(markerRepo, cur.Manifest)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.Put(t.Context(), manifest.Key(markerRepo), bytes.NewReader(b), int64(len(b)), objectstore.IfMatch(cur.Version)); err != nil {
				t.Fatal(err)
			}
		}
		storeAs(copied)
		if _, err := guard.Read(t.Context(), markerRepo); !errors.Is(err, wal.ErrStateRefused) || !strings.Contains(err.Error(), "signs other review state") {
			t.Errorf("stored as version %d: Read = %v, want a refusal for the review hash", copied, err)
		}
		refused := guard.Refused.Value()
		maintain()
		if guard.Refused.Value() == refused {
			t.Errorf("stored as version %d: GC never read the manifest through the guard", copied)
		}
		if nodes, records := list("review"), list("review-observations"); !slices.Equal(nodes, stored) || !slices.Equal(records, first) {
			t.Errorf("stored as version %d: nodes %q and observations %q left, want %q and %q", copied, nodes, records, stored, first)
		}

		storeAs(version)
		maintain()
		if got := list("review"); !slices.Equal(got, []string{live}) {
			t.Errorf("nodes %q left, want only %s", got, live)
		}
		if got := list("review-observations"); len(got) != 1 || got[0] == first[0] {
			t.Errorf("observations %q left, want a new one instead of %q", got, first)
		}
		if got, err := guard.Read(t.Context(), markerRepo); err != nil || !proto.Equal(got.Manifest.GetReview(), snap.Manifest.GetReview()) {
			t.Errorf("review state %v, %v, want %v", got.Manifest.GetReview(), err, snap.Manifest.GetReview())
		}
	})
}

// TestReviewObservationsKeys checks that GC seals observations with the issue
// key and none without it, and opens those of every token key.
func TestReviewObservationsKeys(t *testing.T) {
	const id, marker = "01JF000000000000000000000B", "initial-" + markerULID
	dir := t.TempDir()
	keyIDs := make([]string, 2)
	for i := range keyIDs {
		secret := bytes.Repeat([]byte{byte(i + 1)}, 48)
		k, err := token.NewKey(secret)
		if err != nil {
			t.Fatal(err)
		}
		keyIDs[i] = k.ID
		if err := os.WriteFile(filepath.Join(dir, k.ID), secret, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	observations := func(extra ...string) (gc.Observations, token.Keys) {
		c := reviewGCConfig(t, marker, append(extra, "-token-key-dir="+dir)...)
		_, keys, _, _, err := loadLocal(c)
		if err != nil {
			t.Fatal(err)
		}
		return reviewObservations(c, wal.NewGuard(fake.New(time.Now), nil), keys), keys
	}
	review := &margitv1.ReviewState{Marker: marker, ThroughSeq: 1, Root: &margitv1.ObjectRef{
		Key: "repos/" + markerRepo + "/review/" + markerULID, Size: 1, Sha384: make([]byte, sha512.Size384),
	}}

	verify, _ := observations()
	if verify.Seal != nil {
		t.Error("GC records review state without an issue key")
	}
	for _, keyID := range keyIDs {
		o, keys := observations("-token-issue-key-id=" + keyID)
		record, err := o.Seal(markerRepo, id, marker, review)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := token.OpenObservation(token.Keys{keyID: keys[keyID]}, markerRepo, id, marker, record); err != nil {
			t.Errorf("not sealed with the issue key: %v", err)
		}
		if got, err := verify.Open(markerRepo, id, o.Markers[markerRepo], record); err != nil || !proto.Equal(got, review) {
			t.Errorf("Open = %v, %v, want the sealed review state", got, err)
		}
		if _, err := verify.Open(markerRepo2, id, marker, record); err == nil {
			t.Error("Open accepted the observation of another repository")
		}
	}
}
