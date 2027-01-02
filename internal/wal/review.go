package wal

import (
	"bytes"
	"cmp"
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

// The prefixes separate review hashes from other SHA-384 digests, and those of a
// version 5 manifest from those of versions 3 and 4. A version 5 manifest stored
// as an older version therefore doesn't match its head entry. See
// docs/adr/0114-version-five-review-hash.md.
const (
	reviewPrefix   = "margit.v1.Review\x00"
	reviewV5Prefix = "margit.v1.ReviewV5\x00"
)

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
	// reviewReads, which has its own limits and lasts for one attempt.
	maxReviewReads = 16 << 20

	// maxReviewNode is the largest object worth keeping, the size limit of a node.
	maxReviewNode = 16 << 10

	// maxPushOverflow bounds the overflow of a push. Its lookup reads one path for
	// each of at most MaxIntroduced commits. An index has at most 9 levels and the
	// paths share the root, so a push never reaches the limit.
	maxPushOverflow = (8*MaxIntroduced + 1) * maxReviewNode

	// maxRegisterOverflow bounds the overflow of a registration, whose caller can
	// look up any number of keys, and of an approval, a withdrawal, a merge, a merge
	// cancellation or a check report. It has room for seven paths of 9 full nodes. A
	// person's registration looks up at most three, a check report one, and the others at
	// most four, or six for a merge in the browser, which reads the registration too. An
	// automatic version looks up eight, and the update reads a node without room again.
	maxRegisterOverflow = 1 << 20
)

// ErrReviewState means a manifest's review state is missing or invalid, so it
// has no hash.
var ErrReviewState = errors.New("wal: invalid review state")

// ErrReviewUnavailable means that a repository takes no review operation, or none
// with the marker that a request names.
var ErrReviewUnavailable = errors.New("wal: review unavailable")

// ErrReviewEnabled means that a repository already has review state, which nothing
// replaces.
var ErrReviewEnabled = errors.New("wal: review already enabled")

// errReviewBatch means a commit attempt may not advance the review index with
// the entry and the batch it got.
var errReviewBatch = errors.New("wal: review index can't advance")

// restoredPrefix starts the marker of a repository after a restore. See
// docs/adr/0087-review-storage.md.
const restoredPrefix = "restored-"

// CheckReview returns an error unless a review operation on m, the manifest of
// repoID, may go on. The marker that the request names, the pod's and the one in m
// must be the same, and the index must be complete. The caller got m from the
// guard, and checks again for each manifest that it replaces. See
// docs/adr/0087-review-storage.md.
func (w *Writer) CheckReview(repoID string, m *margitv1.Manifest, marker string) error {
	r := m.GetReview()
	if r == nil {
		return fmt.Errorf("%w: not enabled", ErrReviewUnavailable)
	}
	if err := manifest.CheckReview(repoID, m); err != nil {
		return fmt.Errorf("%w: %w", ErrReviewState, err)
	}
	switch {
	case w.reviewMarkers[repoID] != r.GetMarker():
		return fmt.Errorf("%w: the pod's marker isn't the manifest's", ErrReviewUnavailable)
	case marker != r.GetMarker():
		return fmt.Errorf("%w: the request's marker isn't the manifest's", ErrReviewUnavailable)
	case r.GetThroughSeq() != m.GetSeq():
		return fmt.Errorf("%w: the index is incomplete", ErrReviewUnavailable)
	}
	return nil
}

// ReviewMarker returns the marker in m, the manifest of repoID, or "" if m has no
// review state or review has ended there for good. A pod without a marker, or with
// another initial- marker, refuses review operations but still returns the one in
// m, so that a mistake in its marker file doesn't look like the end of review. The
// caller got m from the guard.
func (w *Writer) ReviewMarker(repoID string, m *margitv1.Manifest) (string, error) {
	if m.GetReview() == nil {
		return "", nil
	}
	if err := manifest.CheckReview(repoID, m); err != nil {
		return "", fmt.Errorf("%w: %w", ErrReviewState, err)
	}
	if w.reviewEnded(repoID, m) {
		return "", nil
	}
	return m.GetReview().GetMarker(), nil
}

// reviewEnded reports whether no commit may advance the index of m again, because
// the pod has a restored- marker or the index has a gap. m has valid review state.
// See docs/adr/0087-review-storage.md.
func (w *Writer) reviewEnded(repoID string, m *margitv1.Manifest) bool {
	restored, ok := strings.CutPrefix(w.reviewMarkers[repoID], restoredPrefix)
	return ok && ulid.Valid(restored) || m.GetReview().GetThroughSeq() != m.GetSeq()
}

// EnableReview turns on review storage on top of snap, with the writer's marker for
// repoID. One CAS commits the entry and an index with a record for each ref in snap,
// at the new seq. The index has no introducers, so earlier commits stay unattributed.
//
// It gives ErrReviewEnabled if snap has review state, and ErrReviewUnavailable if the
// writer has no initial- marker for repoID. Both come before any upload. It can't
// tell whether the repository was ever restored, or whether accounts are on, so the
// caller answers for both. It never retries, and an attempt that doesn't commit can
// leave nodes, which GC deletes. See docs/adr/0087-review-storage.md and
// docs/adr/0089-review-index.md.
func (w *Writer) EnableReview(ctx context.Context, a Actor, repoID string, snap manifest.Snapshot) (manifest.Snapshot, error) {
	fail := func(err error) (manifest.Snapshot, error) {
		return manifest.Snapshot{}, fmt.Errorf("wal: enable review in %s: %w", repoID, err)
	}
	if err := checkVersion(repoID, snap); err != nil {
		return manifest.Snapshot{}, err
	}
	if r := snap.Manifest.GetReview(); r != nil {
		return fail(fmt.Errorf("%w with marker %s", ErrReviewEnabled, r.GetMarker()))
	}
	marker := w.reviewMarkers[repoID]
	if err := manifest.CheckMarker(marker); err != nil {
		return fail(fmt.Errorf("%w: configured %w", ErrReviewUnavailable, err))
	}
	next, err := nextManifest(snap.Manifest)
	if err != nil {
		return fail(err)
	}

	records := make([]reviewindex.Record, len(next.GetRefs()))
	for i, r := range next.GetRefs() {
		key, err := reviewindex.RefKey(r.GetName())
		if err != nil {
			return fail(err)
		}
		records[i] = reviewindex.Record{Key: key, Seq: next.GetSeq()}
	}
	root, nodes, err := reviewindex.Create(repoID, records)
	if err != nil {
		return fail(err)
	}

	// A ref policy keeps its higher version.
	next.SchemaVersion = max(next.GetSchemaVersion(), manifest.ReviewSchemaVersion)
	next.Review = &margitv1.ReviewState{Marker: marker, ThroughSeq: next.GetSeq(), Root: root}
	if err := manifest.Validate(repoID, next); err != nil {
		return fail(err)
	}

	ctx, cancel := context.WithTimeout(ctx, CommitTimeout)
	defer cancel()
	start := w.now()
	e := &margitv1.Entry{Body: &margitv1.Entry_EnableReview{EnableReview: &margitv1.EnableReview{Marker: marker}}}
	got, _, err := w.attempt(ctx, a, repoID, snap, next, start, e, newEntryKey(repoID, next.GetSeq(), start), nodes, nil, false)
	return got, err
}

// RegisterPullRequest commits r on top of snap and adds its two records to the
// review index. The caller has checked the tips, the merge base and the limits
// against snap. a must be the opener and the author. An ID that is already
// registered gives reviewindex.ErrRegistered, also in a manifest at the size cap,
// and a registration that would grow the manifest past it gives
// ErrManifestTooLarge. It never retries, so after ErrConflict the caller checks
// everything again on a newer snapshot. reads are those of the caller's checks, or
// nil.
func (w *Writer) RegisterPullRequest(ctx context.Context, a Actor, repoID string, snap manifest.Snapshot, r *margitv1.RegisterPullRequest, reads *ReviewReads) (manifest.Snapshot, error) { //nolint:revive // argument-limit: as SetVisibility, ADR 0089 adds the reads.
	return w.register(ctx, a, repoID, snap, &margitv1.Entry{Body: &margitv1.Entry_RegisterPullRequest{RegisterPullRequest: r}}, reads)
}

// RegisterVersion is RegisterPullRequest for a later version. The caller has also
// checked that the index of snap holds the pull request.
func (w *Writer) RegisterVersion(ctx context.Context, a Actor, repoID string, snap manifest.Snapshot, r *margitv1.RegisterVersion, reads *ReviewReads) (manifest.Snapshot, error) { //nolint:revive // argument-limit: as RegisterPullRequest.
	return w.register(ctx, a, repoID, snap, &margitv1.Entry{Body: &margitv1.Entry_RegisterVersion{RegisterVersion: r}}, reads)
}

func (w *Writer) register(ctx context.Context, a Actor, repoID string, snap manifest.Snapshot, e *margitv1.Entry, reads *ReviewReads) (manifest.Snapshot, error) { //nolint:revive // argument-limit: as RegisterPullRequest.
	if err := checkVersion(repoID, snap); err != nil {
		return manifest.Snapshot{}, err
	}

	// Where this fails, batch can leave the index as it is, and the entry would
	// commit without its records.
	if err := w.CheckReview(repoID, snap.Manifest, snap.Manifest.GetReview().GetMarker()); err != nil {
		return manifest.Snapshot{}, fmt.Errorf("wal: register in %s: %w", repoID, err)
	}
	next, err := nextManifest(snap.Manifest)
	if err != nil {
		return manifest.Snapshot{}, err
	}
	if reads == nil {
		reads = w.ReviewReads()
	}
	return w.commitEntry(ctx, a, repoID, snap, next, w.now(), e, &reads.reviewReads)
}

// Review is what each commit attempt of a push asks its caller.
type Review struct {
	// Authorize, if set, decides whether an attempt may replace m. It runs once
	// per attempt, after the uploads and before the first manifest CAS, and not
	// again when that CAS is resent. An error ends the push without a CAS for the
	// attempt, and PushReview returns it unwrapped. It is never retried, even if it
	// wraps ErrConflict, because only a manifest read back after a CAS proves a conflict.
	// The context bounds it to 10 seconds, or to what is left of the retry window, and
	// an answer at or past that deadline refuses the push.
	// See docs/adr/0147-checked-write-access.md.
	Authorize func(ctx context.Context, m *margitv1.Manifest) error

	// Introduced returns every commit that updates introduce on m, the
	// manifest that one commit attempt replaces. It must not change either.
	// The attempt reads the root of the review index while it runs.
	// Only an attempt that advances the index calls it.
	Introduced func(ctx context.Context, m *margitv1.Manifest, updates []*margitv1.RefUpdate) ([]IntroducedCommit, error)
}

// batch returns the batch for one attempt to commit e on m, or nil if the
// attempt must leave m's review state as it is. That is so without review state,
// after a gap in the index and under a restored marker. m is the manifest of
// repoID. Only a push that is no merge asks review for commits.
func (w *Writer) batch(ctx context.Context, repoID string, m *margitv1.Manifest, e *margitv1.Entry, review Review, reads *reviewReads) (*reviewBatch, error) { //nolint:revive // argument-limit: the arguments of prepareAttempt that it needs.
	if m.GetReview() == nil {
		return nil, nil
	}
	if err := manifest.CheckReview(repoID, m); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrReviewState, err)
	}
	if w.reviewEnded(repoID, m) {
		return nil, nil
	}

	// prepareReview checks the marker too, but only after Introduced ran.
	if w.reviewMarkers[repoID] != m.GetReview().GetMarker() {
		return nil, fmt.Errorf("%w: the pod's marker isn't the manifest's", errReviewBatch)
	}
	// A merge introduces no commit, because Merge checks that the source branch in m
	// reaches them all.
	if e.GetPush() == nil || e.GetPush().GetMerge() != nil {
		return &reviewBatch{reads: reads}, nil
	}
	if review.Introduced == nil {
		return nil, fmt.Errorf("%w: nothing finds the introduced commits", errReviewBatch)
	}
	return introducedBatch(ctx, reviewTree(repoID, m), m, e, review, reads)
}

// introducedBatch asks review for the commits of the push in e and reads the root of
// t, the index of m, at the same time. Every such push needs the root, whatever
// commits it introduces. An error of the root waits in the batch, because those of
// review and of the records come first. If review fails, the read is canceled and has
// ended before this returns.
func introducedBatch(ctx context.Context, t reviewindex.Tree, m *margitv1.Manifest, e *margitv1.Entry, review Review, reads *reviewReads) (*reviewBatch, error) { //nolint:revive // argument-limit: as batch.
	b := &reviewBatch{reads: reads}
	var wg sync.WaitGroup
	defer wg.Wait()
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if reads != nil && reads.g != nil {
		// The root counts as a node of the lookup, so it is kept for this attempt
		// even when there is no room for later ones.
		reads.setLookingUp(true)
		defer reads.setLookingUp(false)
		wg.Go(func() {
			root := reviewindex.CheckRoot(rctx, reads, t)
			b.tree = &root
		})
	}

	var err error
	if b.introduced, err = review.Introduced(ctx, m, e.GetPush().GetUpdates()); err != nil {
		cancel()
		wg.Wait()
		if reads != nil {
			reads.release()
		}
		return nil, err
	}
	wg.Wait()
	return b, nil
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

	// entryKey is the key that the attempt's entry will have. Only an approval, a
	// withdrawal, a merge and a merge cancellation need it, for the receipt.
	entryKey string

	// reads keeps the nodes that earlier attempts of the same push read. Nil
	// keeps nodes for this attempt only.
	reads *reviewReads

	// tree is the index after CheckRoot, or nil if nothing has read its root yet.
	tree *reviewindex.Tree
}

// reviewReads is a Getter for review nodes that keeps those it reads from g, up
// to maxReviewReads. It serves all attempts of one request, or one attempt, and
// nothing else shares it. Node keys are never reused, so kept bytes can't be stale.
//
// It checks only that a body has the size the store reports. reviewindex checks
// the bytes of every Get against the reference and key range that led to them,
// kept or not, and calls Keep only for those with the right digest. An error alone
// couldn't show that a node is damaged, because a check that ends early can hide it.
type reviewReads struct {
	g objectstore.Getter

	mu    sync.Mutex
	nodes map[string][]byte
	size  int

	// overflow holds the nodes that the lookups of one attempt read and nodes had
	// no room for, so that the update doesn't read them again. Past maxOverflow
	// bytes, or maxPushOverflow if that is 0, a node isn't kept, and the update
	// reads it from the store.
	overflow     map[string][]byte
	overflowSize int
	maxOverflow  int

	// lookingUp is true while a lookup may add to overflow. The update may not,
	// because it reads each node once and nothing bounds its ref records.
	lookingUp bool
}

// Get implements objectstore.Getter for a caller that passes no version and
// needs none back. It reads the whole body itself, so that requestTimeout covers
// the body too. An object too large for a node is cut to one byte over the limit,
// which is still more than any reference allows. Get keeps nothing itself.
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
	}
	return &objectstore.Object{Body: io.NopCloser(bytes.NewReader(b)), Size: int64(len(b))}, nil
}

// Keep keeps b, the bytes of the node key, which match a reference to it.
func (r *reviewReads) Keep(key string, b []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.nodes[key]; ok {
		return
	}
	if r.size+len(b) > maxReviewReads {
		r.keepOverflow(key, b)
		return
	}
	if r.nodes == nil {
		r.nodes = map[string][]byte{}
	}
	r.nodes[key] = b
	r.size += len(b)
}

// keepOverflow is Keep for a node that nodes has no room for. The caller holds mu.
func (r *reviewReads) keepOverflow(key string, b []byte) {
	if _, ok := r.overflow[key]; ok || !r.lookingUp {
		return
	}
	if r.overflowSize+len(b) > cmp.Or(r.maxOverflow, maxPushOverflow) {
		return
	}
	if r.overflow == nil {
		r.overflow = map[string][]byte{}
	}
	r.overflow[key] = b
	r.overflowSize += len(b)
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
	r.overflow, r.overflowSize = nil, 0
}

// drop forgets every node that later attempts could use.
func (r *reviewReads) drop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nodes, r.size = nil, 0
}

// ReviewReads reads review nodes for one registration, approval, withdrawal, merge, merge
// cancellation or check report, from its checks to its commit, and again if the caller retries, or
// for all lookups of one request that only reads. Every Get has its own timeout, and nodes
// are kept as for a push. It must not outlive the request.
type ReviewReads struct{ reviewReads }

// ReviewReads returns a ReviewReads that has read nothing yet.
func (w *Writer) ReviewReads() *ReviewReads {
	return &ReviewReads{reviewReads{g: w.guard.g, maxOverflow: maxRegisterOverflow}}
}

// Lookup is reviewindex.Lookup in the index of m. The commit changes the nodes on
// the same path, so up to maxRegisterOverflow of them are kept for it even past
// maxReviewReads. The first lookups get that room, so those of the registration's own
// keys belong before any others. An error drops every node, so the next lookup reads
// its whole path from the store.
func (r *ReviewReads) Lookup(ctx context.Context, repoID string, m *margitv1.Manifest, key []byte) (reviewindex.Record, bool, error) {
	r.setLookingUp(true)
	defer r.setLookingUp(false)
	rec, found, err := reviewindex.Lookup(ctx, r, reviewTree(repoID, m), key)
	if err != nil {
		r.drop()
		r.release()
	}
	return rec, found, err
}

// LookupVersion is reviewindex.LookupVersion in the index of m. It keeps and drops
// nodes as Lookup does.
func (r *ReviewReads) LookupVersion(ctx context.Context, repoID string, m *margitv1.Manifest, pullRequestID, versionID string) (reviewindex.Record, bool, error) {
	r.setLookingUp(true)
	defer r.setLookingUp(false)
	rec, found, err := reviewindex.LookupVersion(ctx, r, reviewTree(repoID, m), pullRequestID, versionID)
	if err != nil {
		r.drop()
		r.release()
	}
	return rec, found, err
}

// reviewTree returns the index of m, the manifest of repoID.
func reviewTree(repoID string, m *margitv1.Manifest) reviewindex.Tree {
	return reviewindex.Tree{RepoID: repoID, ManifestVersion: m.GetSchemaVersion(), Review: m.GetReview()}
}

// reviewHashPrefix returns the prefix of the review hash of a manifest with the
// given schema version, or an error if that version can't have review state.
func reviewHashPrefix(version uint32) (string, error) {
	switch version {
	case manifest.ReviewSchemaVersion, manifest.RefPolicySchemaVersion:
		return reviewPrefix, nil
	case manifest.AutomaticSchemaVersion:
		return reviewV5Prefix, nil
	default:
		return "", fmt.Errorf("no review hash in manifest version %d", version)
	}
}

// ReviewHash returns the SHA-384 of the review state in m, the manifest of
// repoID, or ErrReviewState. The hash depends on m's schema version. See
// docs/adr/0089-review-index.md and docs/adr/0114-version-five-review-hash.md.
func ReviewHash(repoID string, m *margitv1.Manifest) ([]byte, error) {
	prefix, err := reviewHashPrefix(m.GetSchemaVersion())
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrReviewState, err)
	}
	if err := manifest.CheckReview(repoID, m); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrReviewState, err)
	}

	r := m.GetReview()
	root := r.GetRoot()
	h := sha512.New384()
	h.Write([]byte(prefix))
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
// review state in m with the hash of m's schema version, or signs none and m has
// none and a version that allows that. The error completes a sentence that starts
// with the entry.
func CheckReviewHash(repoID string, m *margitv1.Manifest, e *margitv1.Entry) error {
	signed := e.GetReviewSha384()
	if m.GetReview() == nil {
		if len(signed) > 0 {
			return errors.New("signs review state, and the manifest has none")
		}
		switch v := m.GetSchemaVersion(); v {
		case 1, manifest.SchemaVersion, manifest.RefPolicySchemaVersion:
			return nil
		default:
			return fmt.Errorf("signs no review state, which manifest version %d doesn't allow", v)
		}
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
// it uploads nothing. entryKey is as in reviewBatch.
func (w *Writer) prepareAttempt(ctx context.Context, a Actor, repoID string, cur, next *margitv1.Manifest, e *margitv1.Entry, entryKey string, review Review, reads *reviewReads) ([]reviewindex.NewNode, error) { //nolint:revive // argument-limit: the arguments of attempt, and what a push keeps for its retries.
	b, err := w.batch(ctx, repoID, cur, e, review, reads)
	if err != nil || b == nil {
		return nil, err
	}
	e.Seq, e.RepoId, e.ActorAccountId = next.GetSeq(), repoID, a.AccountID
	b.entryKey = entryKey
	return w.prepareReview(ctx, cur, next, e, b)
}

// prepareReview builds the review index of next, the manifest to commit on cur
// with e, from the index of cur, e and b. It sets next's review state, raises next
// to version 5 if e registers an automatic version, and returns the nodes to upload
// before the entry. It uploads nothing, and changes next only if it succeeds. The
// caller got cur from the guard, which authenticates the root, and has set e's seq
// and repository.
//
// It refuses an index with a gap, a marker other than the one in cur, and a next
// that doesn't follow cur. A commit that must leave the index as it is, such as
// one under a restored marker, doesn't call it. See
// docs/adr/0087-review-storage.md.
func (w *Writer) prepareReview(ctx context.Context, cur, next *margitv1.Manifest, e *margitv1.Entry, b *reviewBatch) ([]reviewindex.NewNode, error) {
	reads := b.reads
	if reads == nil {
		reads = &reviewReads{g: w.guard.g}
	}
	defer reads.release()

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
	records, err := reviewRecords(e, b)
	if err != nil {
		return nil, err
	}

	tree := reviewTree(e.GetRepoId(), cur)
	if b.tree != nil {
		tree = *b.tree
	}

	// The lookup and the update share most of their nodes.
	reads.setLookingUp(true)
	unknown, err := unknownIntroducers(ctx, reads, tree, e, b.introduced)
	reads.setLookingUp(false)
	if err != nil {
		reads.drop()
		return nil, err
	}

	var root *margitv1.ObjectRef
	var nodes []reviewindex.NewNode
	version := next.GetSchemaVersion()
	if r := e.GetRegisterAutomaticVersion(); r != nil {
		// Only a version 5 manifest can name the new nodes, and it never goes back.
		version = manifest.AutomaticSchemaVersion
		root, nodes, err = reviewindex.AddAutomaticVersion(ctx, reads, tree, r.GetPullRequestId(), r.GetVersionId(), r.GetVersion())
	} else {
		// Without records, Update returns the same root and sends no request.
		root, nodes, err = reviewindex.Update(ctx, reads, tree, append(records, unknown...))
	}
	if err != nil {
		reads.drop()
		return nil, err
	}
	next.SchemaVersion = version
	next.Review = &margitv1.ReviewState{Marker: r.GetMarker(), ThroughSeq: next.GetSeq(), Root: root}
	return nodes, nil
}

// reviewRecords returns the review records that need no look at the index, with e's
// seq. A push has one for each ref it updates or deletes, and one for each
// introduced commit, under the account in e or Unattributed if e has none. A
// registration has those of its pull request and version, an approval or a
// withdrawal its own and its receipt, a merge that of its target branch and its
// receipt, a merge cancellation only its receipt, a check report its result, and a
// settings change none. An automatic version has none here, because only
// reviewindex.AddAutomaticVersion adds its records. Any other body is refused, because
// its records would be lost, and so are more than MaxIntroduced commits.
func reviewRecords(e *margitv1.Entry, b *reviewBatch) ([]reviewindex.Record, error) {
	introduced := b.introduced
	switch e.GetBody().(type) {
	case *margitv1.Entry_Push:
		if e.GetPush().GetMerge() != nil {
			if len(introduced) > 0 {
				return nil, fmt.Errorf("%w: introduced commits in a merge", errReviewBatch)
			}
			return decisionRecords(e, b.entryKey)
		}
	case *margitv1.Entry_SetDefaultBranch, *margitv1.Entry_SetVisibility, *margitv1.Entry_SetRefPolicy,
		*margitv1.Entry_RegisterAutomaticVersion:
		if len(introduced) > 0 {
			return nil, fmt.Errorf("%w: introduced commits without a push", errReviewBatch)
		}
		return nil, nil
	case *margitv1.Entry_RegisterPullRequest, *margitv1.Entry_RegisterVersion:
		if len(introduced) > 0 {
			return nil, fmt.Errorf("%w: introduced commits without a push", errReviewBatch)
		}
		return registrationRecords(e)
	case *margitv1.Entry_Approve, *margitv1.Entry_Withdraw, *margitv1.Entry_CancelMerge:
		if len(introduced) > 0 {
			return nil, fmt.Errorf("%w: introduced commits without a push", errReviewBatch)
		}
		return decisionRecords(e, b.entryKey)
	case *margitv1.Entry_ReportCheck:
		if len(introduced) > 0 {
			return nil, fmt.Errorf("%w: introduced commits without a push", errReviewBatch)
		}
		r, err := reviewindex.CheckResultRecord(e.GetReportCheck().GetCommit(), e.GetSeq(), e.GetReportCheck().GetResult())
		if err != nil {
			return nil, err
		}
		return []reviewindex.Record{r}, nil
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

// registrationRecords returns the records of the registration in e.
func registrationRecords(e *margitv1.Entry) ([]reviewindex.Record, error) {
	if r := e.GetRegisterVersion(); r != nil {
		v, err := reviewindex.VersionRecord(r.GetPullRequestId(), r.GetVersionId(), e.GetSeq(), r.GetVersion())
		if err != nil {
			return nil, err
		}
		return []reviewindex.Record{v}, nil
	}
	r := e.GetRegisterPullRequest()
	p, err := reviewindex.PullRequestRecord(r.GetPullRequestId(), r.GetPullRequest())
	if err != nil {
		return nil, err
	}
	v, err := reviewindex.VersionRecord(r.GetPullRequestId(), r.GetPullRequest().GetFirstVersionId(), e.GetSeq(), r.GetFirstVersion())
	if err != nil {
		return nil, err
	}
	return []reviewindex.Record{p, v}, nil
}

// unknownIntroducers returns an Unattributed record, with e's seq, for each
// introduced commit that the repository held without an introducer in the index
// t. The account in e alone would hide that someone else can have introduced
// it before. Without an account in e, reviewRecords already returns these
// records.
func unknownIntroducers(ctx context.Context, g objectstore.Getter, t reviewindex.Tree, e *margitv1.Entry, introduced []IntroducedCommit) ([]reviewindex.Record, error) {
	if e.GetActorAccountId() == "" {
		return nil, nil
	}
	var held []string
	for _, c := range introduced {
		if c.Held {
			held = append(held, c.OID)
		}
	}
	recorded, err := reviewindex.RecordedCommits(ctx, g, t, held)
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
// for MaxCommitDelay must be from before this call. If ctx is already done, nothing is
// sent and pub records no upload.
func (w *Writer) uploadReviewNodes(ctx context.Context, nodes []reviewindex.NewNode, pub *publication) error {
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

		// Only this goroutine touches pub, so it needs no lock.
		pub.uploading(ctx)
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
