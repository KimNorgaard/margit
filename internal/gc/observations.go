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
	// key, turns observations off.
	Seal func(repoID, id, marker string, review *margitv1.ReviewState) ([]byte, error)

	// Open returns an error unless record is a valid observation id of repoID
	// under marker.
	Open func(repoID, id, marker string, record []byte) error
}

// WithObservations makes g record the review state of each named repository
// once a day, and returns g. It deletes no observation and no review node.
func (g *GC) WithObservations(o Observations) *GC {
	g.observations = o
	return g
}

// observe records the review state of the named repository id, unless it isn't
// usable or a valid observation is younger than observeEvery.
func (g *GC) observe(ctx context.Context, id string) error {
	o := g.observations
	marker := o.Markers[id]
	if o.Seal == nil || !strings.HasPrefix(marker, "initial-") {
		return nil
	}

	// The time comes from before the read, so an observation never claims that
	// a tree was current later than it was.
	at := g.now()
	snap, err := o.Read(ctx, id)
	if err != nil {
		return fmt.Errorf("gc: observe %s: %w", id, err)
	}
	r := snap.Manifest.GetReview()
	if r == nil || r.GetMarker() != marker || r.GetThroughSeq() != snap.Manifest.GetSeq() {
		return nil
	}
	observed, err := g.observedSince(ctx, id, marker, at.Add(-observeEvery))
	if err != nil || observed {
		return err
	}

	name := ulid.New(at)
	record, err := o.Seal(id, name, marker, r)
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

// observedSince reports whether repository id has a valid observation that the
// store took after since. It fails if it can't read one that might be.
func (g *GC) observedSince(ctx context.Context, id, marker string, since time.Time) (bool, error) {
	prefix := observationPrefix(id)
	for e, err := range g.s.List(ctx, prefix, "") {
		if err != nil {
			return false, fmt.Errorf("gc: list %s: %w", prefix, err)
		}
		name := strings.TrimPrefix(e.Key, prefix)
		if !ulid.Valid(name) || !e.LastModified.After(since) || e.Size > maxObservation {
			continue
		}

		// The object may have grown since the listing. Open refuses the extra byte.
		b, found, err := g.readMax(ctx, e.Key, maxObservation+1)
		if err != nil {
			return false, err
		}
		if !found {
			return false, fmt.Errorf("gc: read %s: %w after it was listed", e.Key, objectstore.ErrNotFound)
		}
		if g.observations.Open(id, name, marker, b) == nil {
			return true, nil
		}
	}
	return false, nil
}

func observationPrefix(id string) string { return "repos/" + id + "/review-observations/" }
