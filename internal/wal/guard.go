package wal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"

	"github.com/KimNorgaard/margit/internal/checkpoint"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/signing"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// ErrStateRefused means a manifest's seq is below one the pod accepted or
// committed, its state, review state or ref policy differs from the one its head
// entry signs, or it is corrupt.
var ErrStateRefused = errors.New("wal: manifest state refused")

// errForged marks a check that found the state doesn't match the signed log.
var errForged = errors.New("state doesn't match the signed log")

// Guard reads manifests for readers whose result is served or signed on, and
// refuses rolled-back or forged states. See
// docs/adr/0052-signed-state-hash.md.
type Guard struct {
	g objectstore.Getter
	v Verifier

	// Log and Refused are set before the first Read. Refused, if set, counts
	// refused manifests.
	Log     *slog.Logger
	Refused *metrics.Counter

	mu sync.Mutex
	// repos holds each repository's high-water seq and the last accepted
	// version. It lives until the pod stops.
	repos map[string]accepted
}

type accepted struct {
	seq     uint64
	version objectstore.Version
}

// NewGuard returns a Guard that reads through g and checks entry signatures
// with v.
func NewGuard(g objectstore.Getter, v Verifier) *Guard {
	return &Guard{g: g, v: v, Log: slog.New(slog.DiscardHandler), repos: map[string]accepted{}}
}

// HighWater returns the highest seq of repoID that the pod accepted or
// committed, or 0.
func (g *Guard) HighWater(repoID string) uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.repos[repoID].seq
}

// Committed raises the high-water seq of repoID after a CAS won at seq.
func (g *Guard) Committed(repoID string, seq uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if a := g.repos[repoID]; seq > a.seq {
		a.seq = seq
		g.repos[repoID] = a
	}
}

// Read reads the manifest of repoID. It returns ErrStateRefused when the
// manifest is corrupt, when its seq is below the high-water seq, or when the
// entry at its seq signs another state, review state or ref policy. A store
// error is returned as itself.
func (g *Guard) Read(ctx context.Context, repoID string) (manifest.Snapshot, error) {
	// A manifest committed or accepted before the GET started is visible to
	// it, so only a rollback reads lower.
	g.mu.Lock()
	last := g.repos[repoID]
	g.mu.Unlock()

	snap, err := manifest.Read(ctx, g.g, repoID)
	if errors.Is(err, manifest.ErrCorrupt) {
		// It has no seq to log.
		g.Log.ErrorContext(ctx, "manifest refused", "repo", repoID, "high_water_seq", last.seq, "error", err)
		g.Refused.Inc()
		return manifest.Snapshot{}, fmt.Errorf("%w: %w", ErrStateRefused, err)
	}
	if err != nil {
		return manifest.Snapshot{}, err
	}
	seq := snap.Manifest.GetSeq()
	if seq < last.seq {
		return manifest.Snapshot{}, g.refuse(repoID, seq, last.seq, errors.New("seq below the high-water seq"))
	}
	if snap.Version != last.version {
		if err := g.check(ctx, repoID, snap.Manifest); err != nil {
			if !refused(err) {
				return manifest.Snapshot{}, err
			}
			return manifest.Snapshot{}, g.refuse(repoID, seq, last.seq, err)
		}
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if a := g.repos[repoID]; seq >= a.seq {
		g.repos[repoID] = accepted{seq: seq, version: snap.Version}
	}
	return snap, nil
}

// check compares m's state, review state and ref policy with the hashes its head
// entry signs. An entry without a state hash passes only the state comparison.
func (g *Guard) check(ctx context.Context, repoID string, m *margitv1.Manifest) error {
	ref, err := g.head(ctx, repoID, m)
	if err != nil {
		return err
	}
	if ref == nil {
		return fmt.Errorf("%w: no entry at seq %d", errForged, m.GetSeq())
	}
	_, e, err := Read(ctx, g.g, g.v, repoID, ref)
	if err != nil {
		return err
	}

	if err := CheckAutomaticVersion(m, e); err != nil {
		return fmt.Errorf("%w: entry %s %w", errForged, ref.GetKey(), err)
	}
	if err := CheckReviewHash(repoID, m, e); err != nil {
		return fmt.Errorf("%w: entry %s %w", errForged, ref.GetKey(), err)
	}
	if err := CheckRefPolicyHash(m, e); err != nil {
		return fmt.Errorf("%w: entry %s %w", errForged, ref.GetKey(), err)
	}
	signed := e.GetStateSha384()
	if len(signed) == 0 {
		return nil
	}
	state, err := StateHash(m)
	if err != nil {
		// No entry can sign a state without a hash.
		return fmt.Errorf("%w: %w", errForged, err)
	}
	if !bytes.Equal(signed, state) {
		return fmt.Errorf("%w: entry %s signs another state", errForged, ref.GetKey())
	}
	return nil
}

// head finds the descriptor of the entry at m's seq in m's entries or its
// checkpoint chain, or returns nil.
func (g *Guard) head(ctx context.Context, repoID string, m *margitv1.Manifest) (*margitv1.ObjectRef, error) {
	prefix := entryPrefix(repoID, m.GetSeq())
	if ref := find(m.GetEntries(), prefix); ref != nil {
		return ref, nil
	}
	for ref := m.GetCheckpoint(); ref != nil; {
		c, err := checkpoint.Read(ctx, g.g, repoID, ref)
		if err != nil {
			return nil, err
		}
		if e := find(c.GetEntries(), prefix); e != nil {
			return e, nil
		}
		ref = c.GetPrevious()
	}
	return nil, nil
}

// find returns the last descriptor whose key has prefix, or nil.
func find(refs []*margitv1.ObjectRef, prefix string) *margitv1.ObjectRef {
	for _, r := range slices.Backward(refs) {
		if strings.HasPrefix(r.GetKey(), prefix) {
			return r
		}
	}
	return nil
}

// refused reports whether err from check means a forged state rather than a
// store failure or a canceled request. A manifest naming an object that
// doesn't exist is forged.
func refused(err error) bool {
	for _, target := range []error{
		errForged, ErrCorrupt, objectstore.ErrNotFound, signing.ErrSignature,
		checkpoint.ErrCorrupt, checkpoint.ErrSchemaVersion, checkpoint.ErrRepoID,
	} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

// refuse logs and counts a refusal. The error doesn't wrap cause, so a
// missing entry doesn't read as a missing manifest.
func (g *Guard) refuse(repoID string, seq, highWater uint64, cause error) error {
	g.Log.Error("manifest refused", "repo", repoID, "seq", seq, "high_water_seq", highWater, "error", cause)
	g.Refused.Inc()
	return fmt.Errorf("%w: %s at seq %d, high-water seq %d: %v", ErrStateRefused, repoID, seq, highWater, cause) //nolint:errorlint // See above.
}
