package gc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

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

// reviewNodes logs the review nodes of the named repository id that neither the
// current tree nor the newest observation older than the window names. It
// deletes nothing.
func (g *GC) reviewNodes(ctx context.Context, id string) error {
	marker, ok := g.reviewMarker(id)
	if !ok {
		return nil
	}
	seen, err := g.oldObservation(ctx, id, marker)
	if err != nil || seen == nil {
		return err
	}
	ranges, err := g.nodeRanges(ctx, id, seen)
	if err != nil {
		return err
	}
	if len(ranges) == 0 {
		return nil
	}

	// A restart loses the pass, so a fixed start could keep GC from ever
	// reaching the later ranges.
	start := g.firstRange(len(ranges))
	for i := range ranges {
		r := ranges[(start+i)%len(ranges)]
		dead, err := g.unreferenced(ctx, id, seen, r)
		if err != nil {
			return fmt.Errorf("gc: review nodes of %s: %w", id, err)
		}
		for node := range dead {
			g.log.DebugContext(ctx, "gc: review node is unreferenced", "key", nodePrefix(id)+string(node[:]))
		}
		g.log.InfoContext(ctx, "gc: checked review nodes", "repo", id, "observation", seen.id, "first", r.first, "unreferenced", len(dead))
	}
	return nil
}

// oldObservation returns the newest valid observation of repository id that is
// older than the window, or nil. It fails if it can't read one that might be.
func (g *GC) oldObservation(ctx context.Context, id, marker string) (*observation, error) {
	prefix := observationPrefix(id)
	var newest *observation

	// Anyone who can write to the bucket can store invalid records, so the names
	// aren't collected first. List is in key order, so the last valid one is the
	// newest.
	// ponytail: one GET per old observation in each run, until GC deletes them.
	for e, err := range g.s.List(ctx, prefix, "") {
		if err != nil {
			return nil, fmt.Errorf("gc: list %s: %w", prefix, err)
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
func (g *GC) nodeRanges(ctx context.Context, id string, seen *observation) ([]nodeRange, error) {
	var ranges []nodeRange
	n := 0
	err := g.nodeCandidates(ctx, id, seen, func(node string) {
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
// observed tree names. After an error, none of them may be deleted.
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
	if current.GetThroughSeq() < seen.review.GetThroughSeq() {
		return nil, fmt.Errorf("the current review state ends at seq %d, before observation %s", current.GetThroughSeq(), seen.id)
	}

	dead := map[[26]byte]bool{}
	err = g.nodeCandidates(ctx, id, seen, func(node string) {
		if r.has(node) {
			dead[[26]byte([]byte(node))] = true
		}
	})
	if err != nil {
		return nil, err
	}
	for _, tree := range []*margitv1.ReviewState{current, seen.review} {
		err := reviewindex.WalkParallel(ctx, g.s, id, tree.GetRoot(), tree.GetThroughSeq(), func(key string) error {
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

// nodeCandidates lists the review nodes of repository id and calls visit with
// the ID of each that is old enough to judge by seen.
func (g *GC) nodeCandidates(ctx context.Context, id string, seen *observation, visit func(node string)) error {
	prefix := nodePrefix(id)
	for e, err := range g.s.List(ctx, prefix, "") {
		if err != nil {
			return fmt.Errorf("gc: list %s: %w", prefix, err)
		}
		if node := strings.TrimPrefix(e.Key, prefix); ulid.Valid(node) && e.LastModified.Before(seen.before()) {
			visit(node)
		}
	}
	return nil
}

func nodePrefix(id string) string { return "repos/" + id + "/review/" }
