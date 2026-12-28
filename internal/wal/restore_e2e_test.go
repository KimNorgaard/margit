//go:build e2e

package wal_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"io"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/checkpoint"
	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/faultproxy"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/objectstore/s3"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	restoredMarker = "restored-01ARYZ6S41TSV4RRFFQ69G5FAW"
	otherBranch    = "refs/heads/other"
)

// restoreWrites change whatever state they find, so each can run at any point.
// The push doesn't say which commits it introduces, so it fails if it has to
// advance the review index.
var restoreWrites = []struct {
	name   string
	commit func(ctx context.Context, w *wal.Writer, snap manifest.Snapshot) (manifest.Snapshot, error)
}{
	{"push", func(ctx context.Context, w *wal.Writer, snap manifest.Snapshot) (manifest.Snapshot, error) {
		old, next := oidA, oidC
		if refsOf(snap.Manifest)[string(mainBranch)] == oidC {
			old, next = oidC, oidA
		}
		return w.Push(ctx, wal.Actor{}, repo, snap, move(old, next), nil, nil)
	}},
	{"default branch", func(ctx context.Context, w *wal.Writer, snap manifest.Snapshot) (manifest.Snapshot, error) {
		branch := []byte(otherBranch)
		if bytes.Equal(snap.Manifest.GetDefaultBranch(), branch) {
			branch = mainBranch
		}
		return w.SetDefaultBranch(ctx, wal.Actor{}, repo, snap, branch)
	}},
	{"visibility", func(ctx context.Context, w *wal.Writer, snap manifest.Snapshot) (manifest.Snapshot, error) {
		v := margitv1.Visibility_VISIBILITY_PUBLIC
		if snap.Manifest.GetVisibility() == v {
			v = margitv1.Visibility_VISIBILITY_PRIVATE
		}
		return w.SetVisibility(ctx, wal.Actor{}, repo, snap, v)
	}},
}

// restorePod returns the writer of a pod that starts with marker.
func restorePod(t *testing.T, s *s3.Store, marker string) *wal.Writer {
	t.Helper()
	return wal.NewWriter(s, guard(t, s), signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repo: marker})
}

// objects returns the content of every object in the bucket.
func objects(t *testing.T, s *s3.Store) map[string][]byte {
	t.Helper()
	all := map[string][]byte{}
	for e, err := range s.List(t.Context(), "", "") {
		if err != nil {
			t.Fatal(err)
		}
		o, err := s.Get(t.Context(), e.Key, "")
		if err != nil {
			t.Fatal(err)
		}
		all[e.Key], err = io.ReadAll(o.Body)
		_ = o.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	return all
}

// restoreObject stores b as it was in the backup.
func restoreObject(t *testing.T, s *s3.Store, key string, b []byte, cond objectstore.Condition) {
	t.Helper()
	if _, err := s.Put(t.Context(), key, bytes.NewReader(b), int64(len(b)), cond); err != nil {
		t.Fatal(err)
	}
}

// headPolicyHash returns the ref policy hash that the entry at m's seq signs, in
// hex, or "" if it signs none. After a compaction, the last checkpoint names that
// entry.
func headPolicyHash(t *testing.T, s *s3.Store, m *margitv1.Manifest) string {
	t.Helper()
	entries := m.GetEntries()
	if len(entries) == 0 {
		c, err := checkpoint.Read(t.Context(), s, repo, m.GetCheckpoint())
		if err != nil {
			t.Fatal(err)
		}
		entries = c.GetEntries()
	}
	_, e, err := wal.Read(t.Context(), s, signingtest.Verifier(t, fake.New(time.Now)), repo, entries[len(entries)-1])
	if err != nil {
		t.Fatal(err)
	}
	if e.GetSeq() != m.GetSeq() {
		t.Fatalf("last entry has seq %d, want %d", e.GetSeq(), m.GetSeq())
	}
	return hex.EncodeToString(e.GetRefPolicySha384())
}

// TestRestoreGapS3 restores a manifest or the bucket and commits each kind of
// write first, with its CAS reply lost. The review state must then stay as it
// was in the backup, also once the operator puts the old marker back. So must the
// ref policy of a version 4 manifest, with its revision and signed hash. See
// docs/adr/0087-review-storage.md and docs/adr/0093-ref-policy.md.
func TestRestoreGapS3(t *testing.T) {
	for _, restore := range []struct {
		name                    string
		enabled, bucket, policy bool
	}{
		{name: "manifest from before enabling"},
		{name: "manifest", enabled: true},
		{name: "bucket", enabled: true, bucket: true},
		{name: "version 4 manifest from before enabling", policy: true},
		{name: "version 4 manifest", enabled: true, policy: true},
		{name: "version 4 bucket", enabled: true, bucket: true, policy: true},
	} {
		for _, first := range restoreWrites {
			t.Run(restore.name+"/"+first.name, func(t *testing.T) {
				t.Parallel()
				p, s := newBucket(t)
				snap := setup(t, s)
				if _, err := restorePod(t, s, marker).Push(t.Context(), wal.Actor{}, repo, snap,
					[]*margitv1.RefUpdate{{Ref: []byte(otherBranch), NewOid: oidA}}, nil, nil); err != nil {
					t.Fatal(err)
				}
				var wantPolicy *margitv1.RefPolicy
				var wantHash string
				if restore.policy {
					wantPolicy, wantHash = checkedRules(), checkedRulesHash
					waltest.SetRefPolicy(t, s, signingtest.Signer(), repo, wantPolicy)
				}
				backup := objects(t, s)
				snap = waltest.EnableReview(t, s, signingtest.Signer(), repo, marker)
				if restore.enabled {
					backup = objects(t, s)
				}

				// The restore loses this push, which advances the index.
				lost, err := restorePod(t, s, marker).PushReview(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB), nil, nil, wal.Review{
					Introduced: func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]wal.IntroducedCommit, error) {
						return []wal.IntroducedCommit{{OID: oidB}}, nil
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				if restore.policy {
					// It also loses this change, which drops every rule.
					lost = waltest.SetRefPolicy(t, s, signingtest.Signer(), repo, &margitv1.RefPolicy{Revision: nextRevision})
				}
				if m := lost.Manifest; m.GetReview().GetThroughSeq() != m.GetSeq() {
					t.Fatalf("index ends at seq %d before the restore, want %d", m.GetReview().GetThroughSeq(), m.GetSeq())
				}

				if restore.bucket {
					p, s = newBucket(t)
					for key, b := range backup {
						restoreObject(t, s, key, b, objectstore.CreateOnly())
					}
				} else {
					restoreObject(t, s, manifest.Key(repo), backup[manifest.Key(repo)], objectstore.IfMatch(lost.Version))
				}
				old := read(t, s).Manifest
				if got := old.GetReview() != nil; got != restore.enabled {
					t.Fatalf("restored review state %v, want some: %t", old.GetReview(), restore.enabled)
				}
				if restore.policy && old.GetSchemaVersion() != manifest.RefPolicySchemaVersion {
					t.Fatalf("restored version %d, want %d", old.GetSchemaVersion(), manifest.RefPolicySchemaVersion)
				}
				seq := old.GetSeq()

				// check reads the manifest as a pod that starts now.
				check := func(step string) manifest.Snapshot {
					t.Helper()
					snap, err := guard(t, s).Read(t.Context(), repo)
					if err != nil {
						t.Fatalf("%s: %v", step, err)
					}
					m, r := snap.Manifest, old.GetReview()
					if m.GetSeq() != seq || m.GetSchemaVersion() != old.GetSchemaVersion() || !proto.Equal(m.GetReview(), r) {
						t.Fatalf("%s: version %d at seq %d with review state %v, want version %d at seq %d with %v",
							step, m.GetSchemaVersion(), m.GetSeq(), m.GetReview(), old.GetSchemaVersion(), seq, r)
					}
					if hash := headPolicyHash(t, s, m); !proto.Equal(m.GetRefPolicy(), wantPolicy) || hash != wantHash {
						t.Fatalf("%s: ref policy %v with signed hash %q, want %v with %q", step, m.GetRefPolicy(), hash, wantPolicy, wantHash)
					}
					if r != nil {
						if err := reviewindex.Walk(t.Context(), s, reviewindex.Tree{RepoID: repo, ManifestVersion: m.GetSchemaVersion(), Review: r}, func(string) error { return nil }); err != nil {
							t.Fatalf("%s: %v", step, err)
						}
					}
					return snap
				}
				fold := func(step string) {
					t.Helper()
					if _, err := compact.New(s, gitexectest.Runner(), t.TempDir(), time.Now).Compact(t.Context(), repo, seq, false); err != nil {
						t.Fatalf("%s: %v", step, err)
					}
					if n := len(check(step).Manifest.GetEntries()); n != 0 {
						t.Fatalf("%s: %d entries left, want none", step, n)
					}
				}

				// The first commit signs a new head entry, so a restore without its
				// old one has to fail here.
				restored := check("restore")

				p.Add(faultproxy.Rule{Op: faultproxy.OpPut, Key: manifest.Key(repo), Times: 1, Fault: faultproxy.DropResponse()})
				got, err := first.commit(t.Context(), restorePod(t, s, restoredMarker), restored)
				if err != nil {
					t.Fatalf("first write: %v", err)
				}
				if !slices.ContainsFunc(p.Log(), func(r faultproxy.Request) bool {
					return r.Op == faultproxy.OpPut && r.Key == manifest.Key(repo) && r.StoreStatus/100 == 2 && r.ClientStatus == 0
				}) {
					t.Fatal("no manifest CAS lost its reply")
				}
				seq++
				if stored := check("first write"); got.Version != stored.Version {
					t.Fatalf("first write returned version %q, want %q", got.Version, stored.Version)
				}

				w := restorePod(t, s, marker)
				fold("compaction under the old marker")
				for _, later := range restoreWrites {
					if _, err := later.commit(t.Context(), w, read(t, s)); err != nil {
						t.Fatalf("%s under the old marker: %v", later.name, err)
					}
					seq++
					check(later.name + " under the old marker")
				}
				fold("compaction of the later writes")
			})
		}
	}
}
