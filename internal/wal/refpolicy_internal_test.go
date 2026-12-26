package wal

import (
	"errors"
	"testing"

	"github.com/KimNorgaard/margit/internal/manifest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// The writer signs no policy hash yet, so its exported methods refuse a manifest
// with a ref policy before any upload, in every schema version.
func TestWriterRefusesRefPolicy(t *testing.T) {
	for version, want := range map[uint32]error{1: manifest.ErrCorrupt, 2: manifest.ErrCorrupt, 3: manifest.ErrCorrupt, 4: manifest.ErrSchemaVersion} {
		s, w, snap := reviewSnapshot(t)
		if version == manifest.ReviewSchemaVersion {
			// Without valid review state, version 3 would be refused for that.
			snap.Manifest.Review = withReview(t, snap.Manifest, 1).GetReview()
		}
		snap.Manifest.SchemaVersion = version
		snap.Manifest.RefPolicy = &margitv1.RefPolicy{Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV"}
		snap.Manifest.Refs = []*margitv1.Ref{{Name: refName(1), Oid: oldOID}}

		updates := []*margitv1.RefUpdate{{Ref: []byte("refs/heads/main"), NewOid: "1111111111111111111111111111111111111111"}}
		if _, err := w.Push(t.Context(), Actor{}, reviewRepo, snap, updates, nil, nil); !errors.Is(err, want) {
			t.Errorf("version %d: Push = %v, want %v", version, err, want)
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
