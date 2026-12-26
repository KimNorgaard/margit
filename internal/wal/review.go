package wal

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// reviewPrefix separates review hashes from other SHA-384 digests.
const reviewPrefix = "margit.v1.Review\x00"

// maxReviewUploads is how many review nodes one commit attempt uploads at a
// time. See docs/adr/0089-review-index.md.
const maxReviewUploads = 32

// MaxIntroduced is how many commits a push that advances the review index may
// introduce. See docs/adr/0087-review-storage.md.
const MaxIntroduced = 1000

const (
	// maxReviewReads bounds the node bytes that one push keeps for its retries.
	// A large push can read more than this. Each attempt then reads the nodes
	// that weren't kept from the store again. It doesn't count the overflow of
	// reviewReads, which lasts for one attempt.
	maxReviewReads = 16 << 20

	// maxReviewNode is the largest object worth keeping, the size limit of a node.
	maxReviewNode = 16 << 10
)

// ErrReviewState means a manifest's review state is missing or invalid, so it
// has no hash.
var ErrReviewState = errors.New("wal: invalid review state")

// errReviewBatch means a commit attempt may not advance the review index with
// the entry and the batch it got.
var errReviewBatch = errors.New("wal: review index can't advance")

// restoredPrefix starts the marker of a repository after a restore. See
// docs/adr/0087-review-storage.md.
const restoredPrefix = "restored-"

// Review is what a push needs to advance a review index.
type Review struct {
	// Introduced returns every commit that updates introduce on m, the
	// manifest that one commit attempt replaces. It must not change either.
	// Only an attempt that advances the index calls it.
	Introduced func(ctx context.Context, m *margitv1.Manifest, updates []*margitv1.RefUpdate) ([]IntroducedCommit, error)
}

// batch returns the batch for one attempt to commit e on m, or nil if the
// attempt must leave m's review state as it is. That is so without review state,
// after a gap in the index and under a restored marker. m is the manifest of
// repoID. Only a push asks review for commits.
func (w *Writer) batch(ctx context.Context, repoID string, m *margitv1.Manifest, e *margitv1.Entry, review Review, reads *reviewReads) (*reviewBatch, error) { //nolint:revive // argument-limit: the arguments of prepareAttempt that it needs.
	if m.GetReview() == nil {
		return nil, nil
	}
	if err := manifest.CheckReview(repoID, m); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrReviewState, err)
	}
	marker := w.reviewMarkers[repoID]
	restored, ok := strings.CutPrefix(marker, restoredPrefix)
	if ok && ulid.Valid(restored) || m.GetReview().GetThroughSeq() != m.GetSeq() {
		return nil, nil
	}

	// prepareReview checks the marker too, but only after Introduced ran.
	if marker != m.GetReview().GetMarker() {
		return nil, fmt.Errorf("%w: the pod's marker isn't the manifest's", errReviewBatch)
	}
	if e.GetPush() == nil {
		return &reviewBatch{reads: reads}, nil
	}
	if review.Introduced == nil {
		return nil, fmt.Errorf("%w: nothing finds the introduced commits", errReviewBatch)
	}
	introduced, err := review.Introduced(ctx, m, e.GetPush().GetUpdates())
	if err != nil {
		return nil, err
	}
	return &reviewBatch{introduced: introduced, reads: reads}, nil
}

// IntroducedCommit is a commit that a push introduces.
type IntroducedCommit struct {
	OID string

	// Held is true if the repository already had the commit before the push,
	// though no ref reached it. The quarantine can hold it too. If the review
	// index has no introducer for such a commit, an earlier one is unknown.
	Held bool
}

// reviewBatch is what the caller of one commit attempt knows about its review
// records. Each attempt needs its own, because introducers depend on the
// manifest it replaces. Only reads is the same for all attempts of a push.
type reviewBatch struct {
	// introduced are all commits that a push introduces. Nothing here can tell
	// whether one is missing, so the caller answers for that. The attempt takes
	// the account that introduced them from its entry, and refuses more than
	// MaxIntroduced.
	introduced []IntroducedCommit

	// reads keeps the nodes that earlier attempts of the same push read. Nil
	// keeps nodes for this attempt only.
	reads *reviewReads
}

// reviewReads is a Getter for review nodes that keeps those it reads from g, up
// to maxReviewReads. It serves all attempts of one push, or one attempt, and
// nothing else shares it. Node keys are never reused, so kept bytes can't be
// stale.
//
// It checks only that a body has the size the store reports. reviewindex checks
// the bytes of every Get against the reference and key range that led to them,
// kept or not.
type reviewReads struct {
	g objectstore.Getter

	mu    sync.Mutex
	nodes map[string][]byte
	size  int

	// overflow holds the nodes that the lookup of one attempt read and nodes had
	// no room for, so that the update doesn't read them again. A lookup reads one
	// path for each of at most MaxIntroduced commits, and an index has at most 9
	// levels, so this is at most 8,001 nodes, or 125 MiB.
	overflow map[string][]byte

	// lookingUp is true while a lookup may add to overflow. The update may not,
	// because it reads each node once and nothing bounds its ref records.
	lookingUp bool
}

// Get implements objectstore.Getter for a caller that passes no version and
// needs none back. It reads the whole body itself, so that requestTimeout covers
// the body too. An object too large for a node is cut to one byte over the limit,
// which is still more than any reference allows, and isn't kept.
func (r *reviewReads) Get(ctx context.Context, key string, _ objectstore.Version) (*objectstore.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	b, ok := r.nodes[key]
	if !ok {
		b, ok = r.overflow[key]
	}
	r.mu.Unlock()
	if !ok {
		rctx, cancel := context.WithTimeout(ctx, requestTimeout)
		defer cancel()
		o, err := r.g.Get(rctx, key, "")
		if err != nil {
			return nil, err
		}
		defer func() { _ = o.Body.Close() }()
		if o.Size < 0 {
			return nil, fmt.Errorf("wal: review node %s: store reports size %d", key, o.Size)
		}

		// SizedBody refuses any other length, and one byte past the size is
		// enough for it to tell that the body is too long.
		b, err = io.ReadAll(io.LimitReader(objectstore.SizedBody(o.Body, o.Size), min(o.Size, maxReviewNode)+1))
		if err != nil {
			return nil, err
		}
		if len(b) <= maxReviewNode {
			r.keep(key, b)
		}
	}
	return &objectstore.Object{Body: io.NopCloser(bytes.NewReader(b)), Size: int64(len(b))}, nil
}

func (r *reviewReads) keep(key string, b []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.nodes[key]; ok {
		return
	}
	if r.size+len(b) > maxReviewReads {
		if r.lookingUp {
			if r.overflow == nil {
				r.overflow = map[string][]byte{}
			}
			r.overflow[key] = b
		}
		return
	}
	if r.nodes == nil {
		r.nodes = map[string][]byte{}
	}
	r.nodes[key] = b
	r.size += len(b)
}

// setLookingUp marks the start or the end of a lookup.
func (r *reviewReads) setLookingUp(on bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lookingUp = on
}

// release forgets the overflow.
func (r *reviewReads) release() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.overflow = nil
}

// drop forgets every node that later attempts could use.
func (r *reviewReads) drop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nodes, r.size = nil, 0
}

// ReviewHash returns the SHA-384 of the review state in m, the manifest of
// repoID, or ErrReviewState. See docs/adr/0089-review-index.md.
func ReviewHash(repoID string, m *margitv1.Manifest) ([]byte, error) {
	if err := manifest.CheckReview(repoID, m); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrReviewState, err)
	}

	r := m.GetReview()
	root := r.GetRoot()
	h := sha512.New384()
	h.Write([]byte(reviewPrefix))
	if err := writeField(h, []byte(r.GetMarker()), math.MaxUint32); err != nil {
		return nil, fmt.Errorf("marker: %w", err)
	}
	h.Write(binary.BigEndian.AppendUint64(nil, r.GetThroughSeq()))
	if err := writeField(h, []byte(root.GetKey()), math.MaxUint32); err != nil {
		return nil, fmt.Errorf("root key: %w", err)
	}
	h.Write(binary.BigEndian.AppendUint64(nil, root.GetSize()))
	h.Write(root.GetSha384())
	return h.Sum(nil), nil
}

// CheckReviewHash returns an error unless e, the entry at m's seq, signs the
// review state in m, or signs none and m has none. The error completes a
// sentence that starts with the entry.
func CheckReviewHash(repoID string, m *margitv1.Manifest, e *margitv1.Entry) error {
	signed := e.GetReviewSha384()
	if m.GetReview() == nil {
		if len(signed) > 0 {
			return errors.New("signs review state, and the manifest has none")
		}
		return nil
	}
	if len(signed) == 0 {
		return errors.New("signs no review state, and the manifest has some")
	}
	want, err := ReviewHash(repoID, m)
	if err != nil {
		return fmt.Errorf("signs review state, and the manifest's has no hash: %w", err)
	}
	if !bytes.Equal(signed, want) {
		return errors.New("signs other review state")
	}
	return nil
}

// prepareAttempt builds the review index of next, the manifest to commit on cur
// with e. If e is a push, it first finds the commits that e introduces on cur. It
// returns the nodes to upload before the entry, and none if e has no records or
// next must keep the review state of cur. Every attempt needs its own call, and
// it uploads nothing.
func (w *Writer) prepareAttempt(ctx context.Context, a Actor, repoID string, cur, next *margitv1.Manifest, e *margitv1.Entry, review Review, reads *reviewReads) ([]reviewindex.NewNode, error) { //nolint:revive // argument-limit: the arguments of attempt, and what a push keeps for its retries.
	b, err := w.batch(ctx, repoID, cur, e, review, reads)
	if err != nil || b == nil {
		return nil, err
	}
	e.Seq, e.RepoId, e.ActorAccountId = next.GetSeq(), repoID, a.AccountID
	return w.prepareReview(ctx, cur, next, e, b)
}

// prepareReview builds the review index of next, the manifest to commit on cur
// with e, from the index of cur, e and b. It sets next's review state and
// returns the nodes to upload before the entry. It uploads nothing, and changes
// next only if it succeeds. The caller got cur from the guard, which
// authenticates the root, and has set e's seq and repository.
//
// It refuses an index with a gap, a marker other than the one in cur, and a next
// that doesn't follow cur. A commit that must leave the index as it is, such as
// one under a restored marker, doesn't call it. See
// docs/adr/0087-review-storage.md.
func (w *Writer) prepareReview(ctx context.Context, cur, next *margitv1.Manifest, e *margitv1.Entry, b *reviewBatch) ([]reviewindex.NewNode, error) {
	if err := manifest.CheckReview(e.GetRepoId(), cur); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrReviewState, err)
	}
	r := cur.GetReview()
	switch {
	case r.GetThroughSeq() != cur.GetSeq():
		return nil, fmt.Errorf("%w: it ends at seq %d and the manifest is at %d", errReviewBatch, r.GetThroughSeq(), cur.GetSeq())
	case cur.GetSeq() == math.MaxUint64 || next.GetSeq() != cur.GetSeq()+1:
		return nil, fmt.Errorf("%w: seq %d doesn't follow %d", errReviewBatch, next.GetSeq(), cur.GetSeq())
	case w.reviewMarkers[e.GetRepoId()] != r.GetMarker():
		return nil, fmt.Errorf("%w: the pod's marker isn't the manifest's", errReviewBatch)
	}
	records, err := reviewRecords(e, b.introduced)
	if err != nil {
		return nil, err
	}

	// The lookup and the update share most of their nodes.
	reads := b.reads
	if reads == nil {
		reads = &reviewReads{g: w.guard.g}
	}
	defer reads.release()
	reads.setLookingUp(true)
	unknown, err := unknownIntroducers(ctx, reads, r, e, b.introduced)
	reads.setLookingUp(false)
	if err != nil {
		// The error can come from damaged bytes that reads kept.
		reads.drop()
		return nil, err
	}

	// Without records, Update returns the same root and sends no request.
	root, nodes, err := reviewindex.Update(ctx, reads, e.GetRepoId(), r.GetRoot(), r.GetThroughSeq(), append(records, unknown...))
	if err != nil {
		reads.drop()
		return nil, err
	}
	next.Review = &margitv1.ReviewState{Marker: r.GetMarker(), ThroughSeq: next.GetSeq(), Root: root}
	return nodes, nil
}

// reviewRecords returns the review records that need no look at the index, with e's
// seq. A push has one for each ref it updates or deletes, and one for each
// introduced commit, under the account in e or Unattributed if e has none. A
// settings change has none. A merge and any other body are refused, because their
// records would be lost, and so are more than MaxIntroduced commits.
func reviewRecords(e *margitv1.Entry, introduced []IntroducedCommit) ([]reviewindex.Record, error) {
	switch e.GetBody().(type) {
	case *margitv1.Entry_Push:
		if e.GetPush().GetMerge() != nil {
			return nil, fmt.Errorf("%w: a merge needs an operation record", errReviewBatch)
		}
	case *margitv1.Entry_SetDefaultBranch, *margitv1.Entry_SetVisibility, *margitv1.Entry_SetRefPolicy:
		if len(introduced) > 0 {
			return nil, fmt.Errorf("%w: introduced commits without a push", errReviewBatch)
		}
		return nil, nil
	default:
		return nil, fmt.Errorf("%w: unsupported entry body %T", errReviewBatch, e.GetBody())
	}

	if len(introduced) > MaxIntroduced {
		return nil, fmt.Errorf("%w: push introduces more than %d commits", errReviewBatch, MaxIntroduced)
	}
	updates := e.GetPush().GetUpdates()
	if len(updates) == 0 {
		return nil, fmt.Errorf("%w: push without ref updates", errReviewBatch)
	}
	account := e.GetActorAccountId()
	switch {
	case account == "":
		account = reviewindex.Unattributed
	case !ulid.Valid(account):
		// IntroducerKey accepts the literal Unattributed, which no
		// authenticated account has.
		return nil, fmt.Errorf("%w: invalid actor account ID", errReviewBatch)
	}
	records := make([]reviewindex.Record, 0, len(updates)+len(introduced))
	for _, c := range introduced {
		key, err := reviewindex.IntroducerKey(c.OID, account)
		if err != nil {
			return nil, err
		}
		records = append(records, reviewindex.Record{Key: key, Seq: e.GetSeq()})
	}
	for _, u := range updates {
		key, err := reviewindex.RefKey(u.GetRef())
		if err != nil {
			return nil, err
		}
		records = append(records, reviewindex.Record{Key: key, Seq: e.GetSeq()})
	}
	return records, nil
}

// unknownIntroducers returns an Unattributed record, with e's seq, for each
// introduced commit that the repository held without an introducer in the index
// of r. The account in e alone would hide that someone else can have introduced
// it before. Without an account in e, reviewRecords already returns these
// records.
func unknownIntroducers(ctx context.Context, g objectstore.Getter, r *margitv1.ReviewState, e *margitv1.Entry, introduced []IntroducedCommit) ([]reviewindex.Record, error) {
	if e.GetActorAccountId() == "" {
		return nil, nil
	}
	var held []string
	for _, c := range introduced {
		if c.Held {
			held = append(held, c.OID)
		}
	}
	recorded, err := reviewindex.RecordedCommits(ctx, g, e.GetRepoId(), r.GetRoot(), r.GetThroughSeq(), held)
	if err != nil {
		return nil, err
	}
	var records []reviewindex.Record
	for _, oid := range held {
		if recorded[oid] {
			continue
		}
		key, err := reviewindex.IntroducerKey(oid, reviewindex.Unattributed)
		if err != nil {
			return nil, err
		}
		records = append(records, reviewindex.Record{Key: key, Seq: e.GetSeq()})
	}
	return records, nil
}

// uploadReviewNodes writes the new nodes of one commit attempt create-only. It
// returns nil only when every node is stored, and the attempt must not upload
// its entry otherwise. The order doesn't matter, because no reader finds a node
// before the manifest names the root.
//
// The first failure stops the rest, and no upload is sent twice. Nodes that
// landed stay for GC. The caller's ctx bounds the attempt, and its start time
// for MaxCommitDelay must be from before this call.
func (w *Writer) uploadReviewNodes(ctx context.Context, nodes []reviewindex.NewNode) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	slots := make(chan struct{}, maxReviewUploads)
	var wg sync.WaitGroup
	for _, n := range nodes {
		slots <- struct{}{}

		// A failed upload cancels ctx before it frees its slot.
		if ctx.Err() != nil {
			break
		}
		wg.Go(func() {
			defer func() { <-slots }()
			rctx, rcancel := context.WithTimeout(ctx, requestTimeout)
			defer rcancel()
			if _, err := w.upload(rctx, n.Ref.GetKey(), bytes.NewReader(n.Bytes)); err != nil {
				cancel(err)
			}
		})
	}
	wg.Wait()

	// The first error, because later calls of cancel change nothing.
	return context.Cause(ctx)
}
