package manifest

import (
	"context"
	"fmt"
	"io"

	"github.com/KimNorgaard/margit/internal/objectstore"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Snapshot is a manifest and the store version it was read at. Every
// operation reads through one snapshot.
type Snapshot struct {
	Manifest *margitv1.Manifest
	Version  objectstore.Version
}

// Key returns the manifest's key for a repository ID.
func Key(repoID string) string {
	return "repos/" + repoID + "/manifest"
}

// Read reads and decodes a repository's manifest.
func Read(ctx context.Context, g objectstore.Getter, repoID string) (Snapshot, error) {
	o, err := g.Get(ctx, Key(repoID), "")
	if err != nil {
		return Snapshot{}, fmt.Errorf("manifest: read %s: %w", repoID, err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(o.Body)
	if err != nil {
		return Snapshot{}, fmt.Errorf("manifest: read %s: %w", repoID, err)
	}
	m, err := Decode(repoID, b)
	if err != nil {
		return Snapshot{}, fmt.Errorf("manifest: read %s: %w", repoID, err)
	}
	return Snapshot{Manifest: m, Version: o.Version}, nil
}
