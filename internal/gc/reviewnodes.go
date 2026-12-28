package gc

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// reviewBatch is how many candidates GC holds in memory at a time.
const reviewBatch = 1_000_000

// observation is a valid observation that is older than the window.
type observation struct {
	id     string
	review *margitv1.ReviewState
}

// before is the time that a node must be older than to be a candidate. No
// commit can still name such a node unless the observed tree does.
func (o *observation) before() time.Time { return ulid.Time(o.id).Add(-Retention) }

// nodeRange holds the node IDs from first up to but not including end. An empty
// end means no upper limit.
type nodeRange struct{ first, end string }

func (r nodeRange) has(node string) bool {
	return node >= r.first && (r.end == "" || node < r.end)
}

// reviewNodes deletes the review nodes of the named repository id that neither
// the current tree nor the newest observation older than the window names. After
// an error it starts no other batch, and what it deleted before stays deleted.
// A pass without an error ends with retireObservations, also if no node was old
// enough to judge. A repository without review state goes to abandonedNodes.
func (g *GC) reviewNodes(ctx context.Context, id string) error {
	marker, ok := g.reviewMarker(id)
	if !ok {
		return nil
	}
	snap, err := g.observations.Read(ctx, id)
	if err != nil {
		return fmt.Errorf("gc: review nodes of %s: %w", id, err)
	}
	if snap.Manifest.GetReview() == nil {
		return g.abandonedNodes(ctx, id, snap.Manifest)
	}
	if g.observations.Seal == nil {
		return nil
	}

	seen, err := g.oldObservation(ctx, id, marker)
	if err != nil || seen == nil {
		return err
	}
	log := g.log.With("repo", id, "observation", seen.id)
	err = g.deleteBatches(ctx, log, id, seen.before(), func(r nodeRange) (map[[26]byte]bool, error) {
		return g.unreferenced(ctx, id, seen, r)
	})
	if err != nil {
		return err
	}
	return g.retireObservations(ctx, id, seen)
}

// abandonedNodes deletes the review nodes of repository id that are older than
// the window. m is its manifest, which Observations.Read accepted without review
// state, so only a review enable that never committed can have left them.
//
// Run fixed the window before m was read. An enable sends its CAS at most
// wal.MaxCommitDelay after its first upload, but the store can apply it later.
// The nodes of one that commits after the read are still younger than the window
// if that delay and the clock difference together stay below the other 6 days.
func (g *GC) abandonedNodes(ctx context.Context, id string, m *margitv1.Manifest) error {
	if !manifest.Checked(m) {
		return fmt.Errorf("gc: review nodes of %s: %w", id, errUnchecked)
	}
	log := g.log.With("repo", id, "reason", "abandoned enable")
	return g.deleteBatches(ctx, log, id, g.cutoff, func(r nodeRange) (map[[26]byte]bool, error) {
		return g.rangeCandidates(ctx, id, g.cutoff, r)
	})
}

// deleteBatches splits the review nodes of repository id from before the given
// time into ranges, and deletes those that judge returns for each. It stops at
// the first range with an error.
func (g *GC) deleteBatches(ctx context.Context, log *slog.Logger, id string, before time.Time, judge func(nodeRange) (map[[26]byte]bool, error)) error {
	ranges, err := g.nodeRanges(ctx, id, before)
	if err != nil {
		return err
	}

	// A restart loses the pass, so a fixed start could keep GC from ever
	// reaching the later ranges.
	start := 0
	if len(ranges) > 0 {
		start = g.firstRange(len(ranges))
	}
	for i := range ranges {
		r := ranges[(start+i)%len(ranges)]
		deleted := 0
		dead, err := judge(r)
		if err == nil {
			deleted, err = g.deleteNodes(ctx, id, before, dead)
		}
		if err != nil {
			return fmt.Errorf("gc: review nodes of %s: %w", id, err)
		}
		log.InfoContext(ctx, "gc: finished batch of review nodes", "first", r.first, "deleted", deleted)
	}
	return nil
}

// retireObservations deletes seen and the observations of repository id with a
// lower ULID, valid or not, that are older than the window. It deletes nothing
// after a failed listing and stops at the first failed delete.
//
// seen goes last. An older observation that outlived it could name nodes that
// this pass deleted, and the next pass would fail to read its tree. One that the
// store applied late can still do that, until a newer one leaves the window.
func (g *GC) retireObservations(ctx context.Context, id string, seen *observation) error {
	prefix := observationPrefix(id)
	for after := ""; ; {
		// Anyone who can write to the bucket can store observations, so memory
		// holds a batch of names at a time.
		var batch [][26]byte
		for e, err := range g.listDated(ctx, prefix) {
			if err != nil {
				return err
			}
			name := strings.TrimPrefix(e.Key, prefix)
			if len(batch) < g.reviewBatch && ulid.Valid(name) && name > after && name <= seen.id && g.old(e.LastModified) {
				batch = append(batch, [26]byte([]byte(name)))
			}
		}
		for _, name := range batch {
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("gc: delete observations of %s: %w", id, err)
			}
			if err := g.delete(ctx, prefix+string(name[:])); err != nil {
				return err
			}
		}
		if len(batch) < g.reviewBatch {
			return nil
		}
		after = string(batch[len(batch)-1][:])
		if after == seen.id {
			return nil
		}
	}
}

// oldObservation returns the newest valid observation of repository id that is
// older than the window, or nil. It fails if it can't read one that might be.
func (g *GC) oldObservation(ctx context.Context, id, marker string) (*observation, error) {
	prefix := observationPrefix(id)
	var newest *observation

	// Anyone who can write to the bucket can store invalid records, so the names
	// aren't collected first. List is in key order, so the last valid one is the
	// newest.
	for e, err := range g.listDated(ctx, prefix) {
		if err != nil {
			return nil, err
		}
		name := strings.TrimPrefix(e.Key, prefix)
		if !ulid.Valid(name) || !g.old(e.LastModified) || e.Size > maxObservation {
			continue
		}
		review, err := g.openObservation(ctx, id, name, marker)
		if err != nil {
			return nil, err
		}
		if review != nil {
			newest = &observation{id: name, review: review}
		}
	}
	return newest, nil
}

// nodeRanges splits the candidates of repository id into ranges of g.reviewBatch.
// The ranges stay fixed for the pass, so a delete in one moves no other.
func (g *GC) nodeRanges(ctx context.Context, id string, before time.Time) ([]nodeRange, error) {
	var ranges []nodeRange
	n := 0
	err := g.nodeCandidates(ctx, id, before, func(node string) {
		if n%g.reviewBatch == 0 {
			if len(ranges) > 0 {
				ranges[len(ranges)-1].end = node
			}
			ranges = append(ranges, nodeRange{first: node})
		}
		n++
	})
	return ranges, err
}

// unreferenced returns the candidates in r that neither the current nor the
// observed tree names, each with the value false. After an error, none of them
// may be deleted.
func (g *GC) unreferenced(ctx context.Context, id string, seen *observation, r nodeRange) (map[[26]byte]bool, error) {
	// The manifest comes before the listing, so a node that a newer manifest
	// names was in this tree or is too young to be a candidate.
	current, err := g.usableReview(ctx, id, seen.review.GetMarker())
	if err != nil {
		return nil, err
	}
	if current == nil {
		return nil, errors.New("the current review state isn't usable")
	}
	if through := current.GetReview().GetThroughSeq(); through < seen.review.GetThroughSeq() {
		return nil, fmt.Errorf("the current review state ends at seq %d, before observation %s", through, seen.id)
	}

	dead, err := g.rangeCandidates(ctx, id, seen.before(), r)
	if err != nil {
		return nil, err
	}

	// An observation doesn't have the version of its manifest. The current one
	// allows every record that the observed tree can have, because a manifest that
	// reached version 5 keeps it.
	for _, review := range []*margitv1.ReviewState{current.GetReview(), seen.review} {
		tree := reviewindex.Tree{RepoID: id, ManifestVersion: current.GetSchemaVersion(), Review: review}
		err := reviewindex.WalkParallel(ctx, g.s, tree, func(key string) error {
			// WalkParallel refuses a reference whose key doesn't end in a ULID.
			delete(dead, [26]byte([]byte(strings.TrimPrefix(key, nodePrefix(id)))))
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return dead, nil
}

// rangeCandidates returns the candidates of repository id in r, each with the
// value false.
func (g *GC) rangeCandidates(ctx context.Context, id string, before time.Time, r nodeRange) (map[[26]byte]bool, error) {
	nodes := map[[26]byte]bool{}
	err := g.nodeCandidates(ctx, id, before, func(node string) {
		if r.has(node) {
			nodes[[26]byte([]byte(node))] = false
		}
	})
	if err != nil {
		return nil, err
	}
	return nodes, nil
}

// deleteNodes lists the review nodes again, deletes those in dead that are still
// candidates and returns how many it deleted. An operator may have restored one
// since the first listing. If the listing fails, it deletes nothing, and the pass
// ends even if dead is empty. It sets the value of each node it finds to true.
func (g *GC) deleteNodes(ctx context.Context, id string, before time.Time, dead map[[26]byte]bool) (int, error) {
	err := g.nodeCandidates(ctx, id, before, func(node string) {
		n := [26]byte([]byte(node))
		if _, ok := dead[n]; ok {
			dead[n] = true
		}
	})
	if err != nil {
		return 0, err
	}

	// A batch can have a million failures, so the log has each one and the error
	// only the first.
	var first, stopped error
	deleted, failed := 0, 0
	for n, listed := range dead {
		if !listed {
			continue
		}
		if err := ctx.Err(); err != nil {
			stopped = fmt.Errorf("delete: %w", err)
			break
		}
		if err := g.delete(ctx, nodePrefix(id)+string(n[:])); err != nil {
			g.log.ErrorContext(ctx, "gc: review node not deleted", "repo", id, "error", err)
			if first == nil {
				first = err
			}
			failed++
			continue
		}
		deleted++
	}
	if first != nil {
		first = fmt.Errorf("%d deletes failed, one with: %w", failed, first)
	}
	return deleted, errors.Join(first, stopped)
}

// nodeCandidates lists the review nodes of repository id and calls visit with
// the ID of each that the store took before the given time.
func (g *GC) nodeCandidates(ctx context.Context, id string, before time.Time, visit func(node string)) error {
	prefix := nodePrefix(id)
	for e, err := range g.listDated(ctx, prefix) {
		if err != nil {
			return err
		}
		if node := strings.TrimPrefix(e.Key, prefix); ulid.Valid(node) && e.LastModified.Before(before) {
			visit(node)
		}
	}
	return nil
}

// listDated lists prefix. It fails at an object without a LastModified, which
// would otherwise pass for an old one.
func (g *GC) listDated(ctx context.Context, prefix string) iter.Seq2[objectstore.Entry, error] {
	return func(yield func(objectstore.Entry, error) bool) {
		for e, err := range g.s.List(ctx, prefix, "") {
			if err == nil && e.LastModified.IsZero() {
				err = fmt.Errorf("%s has no LastModified", e.Key)
			}
			if err != nil {
				yield(objectstore.Entry{}, fmt.Errorf("gc: list %s: %w", prefix, err))
				return
			}
			if !yield(e, nil) {
				return
			}
		}
	}
}

func nodePrefix(id string) string { return "repos/" + id + "/review/" }
