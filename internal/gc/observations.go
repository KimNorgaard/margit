package gc

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	// observeEvery is the age at which the newest valid observation of a
	// repository no longer stops GC from writing another.
	observeEvery = 24 * time.Hour

	// maxObservation is the largest object GC reads as an observation. Open
	// refuses anything larger.
	maxObservation = 1024
)

// Observations is what GC needs to record review trees. See
// docs/adr/0094-review-node-retention.md.
type Observations struct {
	// Markers maps repository IDs to the markers the pod is configured with.
	Markers map[string]string

	// Read returns the manifest of repoID. It must fail unless the manifest's
	// checksum is valid and the signed entry at its seq matches its review
	// state, as wal.Guard.Read does.
	Read func(ctx context.Context, repoID string) (manifest.Snapshot, error)

	// Seal returns the authenticated record of review. Nil, as without an issue
	// key, turns observations off. GC then deletes only the review nodes of an
	// abandoned enable, which need no observation.
	Seal func(repoID, id, marker string, review *margitv1.ReviewState) ([]byte, error)

	// Open returns the review state in record. It returns an error unless record
	// is a valid observation id of repoID under marker.
	Open func(repoID, id, marker string, record []byte) (*margitv1.ReviewState, error)
}

// WithObservations makes g record the review state of each named repository
// once a day and delete the review nodes that an observation older than the
// window shows as unreferenced, and returns g. A pass over the nodes that
// succeeds deletes that observation and the older ones. In a repository without
// review state, g deletes the nodes older than the window that an abandoned
// enable left.
func (g *GC) WithObservations(o Observations) *GC {
	g.observations = o
	return g
}

// observe records the review state of the named repository id, unless it isn't
// usable or a valid observation is younger than observeEvery.
func (g *GC) observe(ctx context.Context, id string) error {
	marker, ok := g.reviewMarker(id)
	if !ok || g.observations.Seal == nil {
		return nil
	}

	// The time comes from before the read, so an observation never claims that
	// a tree was current later than it was.
	at := g.now()
	m, err := g.usableReview(ctx, id, marker)
	if err != nil {
		return fmt.Errorf("gc: observe %s: %w", id, err)
	}
	if m == nil {
		return nil
	}
	observed, err := g.observedSince(ctx, id, marker, at.Add(-observeEvery))
	if err != nil || observed {
		return err
	}

	name := ulid.New(at)
	record, err := g.observations.Seal(id, name, marker, m.GetReview())
	if err != nil {
		return fmt.Errorf("gc: observe %s: %w", id, err)
	}

	// After a lost reply, the next run finds the observation or writes another.
	key := observationPrefix(id) + name
	if _, err := g.s.Put(ctx, key, bytes.NewReader(record), int64(len(record)), objectstore.CreateOnly()); err != nil {
		return fmt.Errorf("gc: write %s: %w", key, err)
	}
	g.log.InfoContext(ctx, "gc: recorded review state", "key", key)
	return nil
}

// reviewMarker returns the marker of repository id. ok is false if GC leaves the
// review state of the repository alone, as it does unless the marker is
// initial-<ulid>.
func (g *GC) reviewMarker(id string) (marker string, ok bool) {
	marker = g.observations.Markers[id]
	epoch, initial := strings.CutPrefix(marker, "initial-")
	return marker, initial && ulid.Valid(epoch)
}

// usableReview returns the manifest of repository id. It returns nil if the
// manifest has no review state, or one with a gap or a marker other than marker.
func (g *GC) usableReview(ctx context.Context, id, marker string) (*margitv1.Manifest, error) {
	snap, err := g.observations.Read(ctx, id)
	if err != nil {
		return nil, err
	}
	r := snap.Manifest.GetReview()
	if r.GetMarker() != marker || r.GetThroughSeq() != snap.Manifest.GetSeq() {
		return nil, nil
	}
	return snap.Manifest, nil
}

// observedSince reports whether repository id has a valid observation that the
// store took after since. It fails if it can't read one that might be.
func (g *GC) observedSince(ctx context.Context, id, marker string, since time.Time) (bool, error) {
	prefix := observationPrefix(id)
	for e, err := range g.listDated(ctx, prefix) {
		if err != nil {
			return false, err
		}
		name := strings.TrimPrefix(e.Key, prefix)
		if !ulid.Valid(name) || !e.LastModified.After(since) || e.Size > maxObservation {
			continue
		}

		review, err := g.openObservation(ctx, id, name, marker)
		if err != nil || review != nil {
			return err == nil, err
		}
	}
	return false, nil
}

// openObservation returns the review state in the listed observation name of
// repository id, or nil if it isn't valid.
func (g *GC) openObservation(ctx context.Context, id, name, marker string) (*margitv1.ReviewState, error) {
	key := observationPrefix(id) + name

	// The object may have grown since the listing. Open refuses the extra byte.
	b, found, err := g.readMax(ctx, key, maxObservation+1)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("gc: read %s: %w after it was listed", key, objectstore.ErrNotFound)
	}
	if review, err := g.observations.Open(id, name, marker, b); err == nil {
		return review, nil
	}
	return nil, nil
}

func observationPrefix(id string) string { return "repos/" + id + "/review-observations/" }
