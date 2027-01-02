package wal

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"maps"
	mrand "math/rand/v2"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/refname"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/tracing"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// CommitTimeout bounds the uploads of review nodes and the entry, the manifest
// CAS and the read-back.
// Compaction keeps entries younger than twice this, so the read-back finds
// them.
const CommitTimeout = time.Minute

// MaxCommitDelay bounds the time from a writer's first upload to its commit
// point. A writer that stalled longer sends no CAS, so it can't make an
// object live after GC judged it an old orphan. See
// docs/adr/0029-compaction-and-gc.md.
const MaxCommitDelay = 24 * time.Hour

// Elapsed returns the time from start to now that a writer measures against
// MaxCommitDelay, the larger of the monotonic and the wall-clock difference.
// The monotonic clock stops while a VM is suspended, and the wall clock can
// step back.
func Elapsed(start, now time.Time) time.Duration {
	return max(now.Sub(start), now.Round(0).Sub(start.Round(0)))
}

const (
	// requestTimeout bounds each entry upload, manifest request and review node
	// request, so a hung request leaves time for the read-back.
	requestTimeout = 10 * time.Second

	// casResends is how often Push sends the same CAS again while the manifest
	// still has the snapshot's version.
	casResends = 3

	maxBackoff = 2 * time.Second

	// resendBackoff is the longest wait before the first resend.
	resendBackoff = 500 * time.Millisecond

	// conflictRetries and retryWindow bound Push's retries on a newer
	// manifest. The window keeps a push's pod turn well inside the 30 second
	// wait of docs/adr/0030-push-concurrency-limit.md.
	conflictRetries = 5
	retryWindow     = 10 * time.Second
)

// MaxManifestSize is the largest encoded manifest that a push, a registration, an
// approval, a merge, a merge cancellation, a ref policy change or a check report may
// write if it makes the manifest larger, because every pod reads the whole manifest on
// each request. See
// docs/adr/0050-read-and-request-limits.md, docs/adr/0102-registration-manifest-cap.md,
// docs/adr/0106-approval-manifest-cap.md, docs/adr/0107-merge-manifest-cap.md,
// docs/adr/0112-automatic-pull-request-versions.md and
// docs/adr/0119-check-and-policy-manifest-cap.md.
const MaxManifestSize = 2 << 20

var (
	// ErrStale means an update's old OID doesn't match the snapshot, or a ref
	// is updated twice. Push returns it before any write.
	ErrStale = errors.New("wal: ref updates don't match the manifest")

	// ErrConflict means another write changed the manifest first. This push
	// didn't commit and never will.
	ErrConflict = errors.New("wal: manifest changed by another write")

	// ErrUnknownOutcome means Push sent a manifest CAS and couldn't find out
	// whether it landed. Push returns no other error after a CAS was sent.
	ErrUnknownOutcome = errors.New("wal: commit outcome unknown")

	// ErrCommitDelay means MaxCommitDelay passed before the commit point.
	// Alone, it means no CAS was sent.
	ErrCommitDelay = errors.New("wal: commit point later than MaxCommitDelay")

	// ErrManifestTooLarge means the push, registration, approval, merge, merge
	// cancellation, ref policy change or check report would grow the manifest past
	// MaxManifestSize. It is returned unwrapped and before the attempt's first CAS, so
	// this call didn't commit, and fetching won't help. It says nothing about another
	// call for the same registration, approval, merge, ref policy or report.
	ErrManifestTooLarge = errors.New("wal: manifest would grow past MaxManifestSize")
)

// Recheck checks a push again on a newer manifest before Push retries it.
// The context bounds the check to the remaining retry window.
// An error refuses the retry, and Push returns ErrConflict with the error's text.
type Recheck func(ctx context.Context, older, newer *margitv1.Manifest) error

// Actor is who caused an entry. Every field may be empty, such as for a
// command, which has no request or token.
type Actor struct {
	// Subject is the principal's subject.
	Subject string
	// TokenID is the ID of the token the principal authenticated with.
	TokenID string
	// RequestID is the ID of the HTTP request.
	RequestID string
	// AccountID is the account ID that authentication returned with the
	// principal. Never look one up to fill an empty one. Only WAL entries
	// record it.
	AccountID string
	// PushCertificate is the verified verdict for a signed Git push only.
	// Other operations, including merges, ignore it.
	PushCertificate *margitv1.PushCertificate
}

// Writer commits WAL entries. See docs/adr/0010-wal-write-path.md.
type Writer struct {
	s      objectstore.Putter
	guard  *Guard
	signer Signer
	now    func() time.Time

	// reviewMarkers maps repository IDs to the pod's markers.
	reviewMarkers map[string]string

	// Set by WithMetrics.
	publishSeconds *metrics.Histogram
	cas            *metrics.Counter
}

// NewWriter returns a Writer that writes to s, reads manifests back through
// guard and signs entries with signer. now sets entry times and ULIDs. guard
// must be the pod's one Guard, so readers see the seqs the Writer commits.
func NewWriter(s objectstore.Putter, guard *Guard, signer Signer, now func() time.Time) *Writer {
	return &Writer{s: s, guard: guard, signer: signer, now: now}
}

// WithReviewMarkers returns a copy of w that holds a copy of markers, which maps
// repository IDs to the operator's review markers. Both writers share the Guard.
// Never take a marker from a manifest, because a restore rewinds that one. A
// commit that has to advance a review index is refused unless the marker here
// equals the one in the manifest, so a writer without markers refuses it. See
// docs/adr/0087-review-storage.md.
func (w *Writer) WithReviewMarkers(markers map[string]string) *Writer {
	c := *w
	c.reviewMarkers = maps.Clone(markers)
	return &c
}

// Now returns the time on the writer's clock, for a caller that times its own
// commit point against MaxCommitDelay.
func (w *Writer) Now() time.Time {
	return w.now()
}

// Push commits ref updates, and pack when it isn't nil, on top of snap. It
// returns the snapshot that holds the push: the manifest it wrote, or the one
// it read back, whose seq may be past snap's.
//
// When another write wins the CAS, Push calls recheck with the newer manifest
// and commits again on it, unless recheck is nil. See
// docs/adr/0043-disjoint-cas-retry.md.
//
// It is PushReview without a way to find the introduced commits, so it can't
// advance a review index.
func (w *Writer) Push(ctx context.Context, a Actor, repoID string, snap manifest.Snapshot, updates []*margitv1.RefUpdate, pack *Pack, recheck Recheck) (manifest.Snapshot, error) { //nolint:revive // argument-limit: ADR 0026 adds the actor, ADR 0043 the recheck.
	return w.PushReview(ctx, a, repoID, snap, updates, pack, recheck, Review{})
}

// PushReview is Push for a caller that can say which commits the push
// introduces. Each attempt asks review again for the manifest it replaces. If
// that fails, the first attempt has uploaded nothing, not even the pack, and a
// retry returns ErrConflict. See docs/adr/0086-approval-attestations.md.
func (w *Writer) PushReview(ctx context.Context, a Actor, repoID string, snap manifest.Snapshot, updates []*margitv1.RefUpdate, pack *Pack, recheck Recheck, review Review) (_ manifest.Snapshot, err error) { //nolint:revive // argument-limit: as Push, ADR 0086 adds the review.
	if err := checkVersion(repoID, snap); err != nil {
		return manifest.Snapshot{}, err
	}
	next, err := apply(snap.Manifest, updates)
	if err != nil {
		return manifest.Snapshot{}, err
	}
	if err := manifest.Validate(repoID, next); err != nil {
		return manifest.Snapshot{}, fmt.Errorf("wal: push %s: %w", repoID, err)
	}
	body := &margitv1.Push{Updates: updates, Certificate: a.PushCertificate}
	e := &margitv1.Entry{Body: &margitv1.Entry_Push{Push: body}}
	reads := &reviewReads{g: w.guard.g}

	// The review nodes come before the pack upload, so a push that can't
	// advance the index uploads nothing. The attempts' CommitTimeout starts
	// after the pack, so this step has its own.
	var nodes []reviewindex.NewNode
	if snap.Manifest.GetReview() != nil {
		pctx, pcancel := context.WithTimeout(ctx, CommitTimeout)
		nodes, err = w.prepareAttempt(pctx, a, repoID, snap.Manifest, next, e, "", review, reads)
		if err == nil {
			// Nothing checks pctx while the last nodes are built.
			err = pctx.Err()
		}
		pcancel()
		if err != nil {
			return manifest.Snapshot{}, fmt.Errorf("wal: push %s: %w", repoID, err)
		}
	}
	now := w.now()
	pub := &publication{retries: true}
	defer func() { w.published(pub, err) }()

	// Pack uploads use the caller's context, because large packs take longer
	// than CommitTimeout.
	if pack != nil {
		id := ulid.New(now)
		if body.Pack, err = pack.Upload(ctx, timedPut{w.s, pub.uploading}, "repos/"+repoID+"/packs/"+id); err != nil {
			return manifest.Snapshot{}, err
		}
		next.Packs = append(next.Packs, body.GetPack())
	}

	// Every attempt shares one CommitTimeout, so a retried push holds its
	// turn no longer than one that isn't, and each entry stays inside
	// compaction's margin.
	ctx, cancel := context.WithTimeout(ctx, CommitTimeout)
	defer cancel()
	left := func() time.Duration {
		if ctx.Err() != nil {
			return 0
		}
		return retryWindow - Elapsed(pub.entry, w.now())
	}
	for retries := 0; ; retries++ {
		if review.Authorize != nil {
			pub.authorize = func(ctx context.Context, m *margitv1.Manifest) error {
				remaining := left
				if retries == 0 {
					remaining = w.countdown(requestTimeout)
				}
				return authorizeWithin(ctx, remaining, repoID, m, review.Authorize)
			}
		}
		got, back, err := w.attempt(ctx, a, repoID, snap, next, now, e, newEntryKey(repoID, next.GetSeq(), now), nodes, pub, true)

		// Only a snapshot read back after the CAS proves a conflict. An error from
		// Authorize can wrap ErrConflict too.
		if recheck == nil || back.Manifest == nil || retries == conflictRetries {
			return got, err
		}
		window := left()
		if window <= 0 {
			return got, err
		}
		conflict := err

		// The rebase can download packs, run Git and read review nodes. Past the
		// window its result is of no use.
		rctx, rcancel := context.WithTimeout(ctx, window)
		next, nodes, err = w.rebase(rctx, a, repoID, snap.Manifest, back.Manifest, e, recheck, review, reads)
		rcancel()
		if err != nil {
			return manifest.Snapshot{}, fmt.Errorf("%w: %s: %v", ErrConflict, repoID, err) //nolint:errorlint // ErrStale means no write happened, and this push wrote.
		}
		if left() <= 0 {
			return manifest.Snapshot{}, conflict
		}
		snap = back
	}
}

// countdown returns a func that reports how much of limit is left from now, measured
// with Elapsed.
func (w *Writer) countdown(limit time.Duration) func() time.Duration {
	start := w.now()
	return func() time.Duration { return limit - Elapsed(start, w.now()) }
}

// authorizeWithin runs authorize on m with at most the time remaining reports. It
// returns an error of authorize unchanged, and refuses an answer past the deadline or
// with no time remaining even if it allows the push.
func authorizeWithin(ctx context.Context, remaining func() time.Duration, repoID string, m *margitv1.Manifest, authorize func(context.Context, *margitv1.Manifest) error) error {
	ctx, cancel := context.WithTimeout(ctx, remaining())
	defer cancel()
	if err := authorize(ctx, m); err != nil {
		return err
	}

	// The timer behind ctx can fire late, so Err can still be nil past the deadline.
	err := ctx.Err()
	if d, ok := ctx.Deadline(); err == nil && ok && !time.Now().Before(d) {
		err = context.DeadlineExceeded
	}

	// ctx runs on the monotonic clock, which stops during a VM suspend.
	if err == nil && remaining() <= 0 {
		err = context.DeadlineExceeded
	}
	if err != nil {
		return fmt.Errorf("wal: authorize push %s: %w", repoID, err)
	}
	return nil
}

// checkSize refuses next when it is above MaxManifestSize and larger than
// cur. A push that shrinks a manifest above the cap, such as one that deletes
// refs, still commits. next must hold its entry, or a push that moves a ref
// would grow the manifest by an entry each time.
func checkSize(cur, next *margitv1.Manifest) error {
	had := manifest.Size(cur)
	if !manifest.Checked(cur) {
		had = proto.Size(cur)
	}
	if n := manifest.Size(next); n > MaxManifestSize && n > had {
		return ErrManifestTooLarge
	}
	return nil
}

// checkEntrySize is checkSize for a next that doesn't name its entry yet, which will
// be eb at key. It leaves next as it was.
func checkEntrySize(cur, next *margitv1.Manifest, key string, eb []byte) error {
	sum := sha512.Sum384(eb)
	n := len(next.GetEntries())
	next.Entries = append(next.Entries, &margitv1.ObjectRef{Key: key, Size: uint64(len(eb)), Sha384: sum[:]})
	defer func() { next.Entries = next.GetEntries()[:n] }()
	return checkSize(cur, next)
}

// rebase checks the push in e again on newer. It returns the manifest to commit
// on newer, with the pack that was already uploaded, and its new review nodes.
func (w *Writer) rebase(ctx context.Context, a Actor, repoID string, older, newer *margitv1.Manifest, e *margitv1.Entry, recheck Recheck, review Review, reads *reviewReads) (*margitv1.Manifest, []reviewindex.NewNode, error) { //nolint:revive // argument-limit: as prepareAttempt, with the recheck.
	if err := recheck(ctx, older, newer); err != nil {
		return nil, nil, err
	}
	next, err := apply(newer, e.GetPush().GetUpdates())
	if err != nil {
		return nil, nil, err
	}
	if p := e.GetPush().GetPack(); p != nil {
		next.Packs = append(next.Packs, p)
	}
	nodes, err := w.prepareAttempt(ctx, a, repoID, newer, next, e, "", review, reads)
	if err != nil {
		return nil, nil, err
	}

	// Last, so that it covers the new review state too.
	if err := manifest.Validate(repoID, next); err != nil {
		return nil, nil, err
	}
	return next, nodes, nil
}

// Create writes a new repository's first manifest at seq 1, with a
// CreateRepository entry. The manifest is written create-only, and repoID must
// be new, so no other writer contends for it.
func (w *Writer) Create(ctx context.Context, a Actor, repoID, org, name string, branch []byte) (manifest.Snapshot, error) { //nolint:revive // argument-limit: ADR 0026 adds the actor.
	if err := refname.CheckBranch(branch); err != nil {
		return manifest.Snapshot{}, fmt.Errorf("wal: create %s: %w", repoID, err)
	}
	next := &margitv1.Manifest{
		SchemaVersion: manifest.SchemaVersion,
		WriterToken:   writerToken(),
		Seq:           1,
		DefaultBranch: branch,
	}
	return w.commitEntry(ctx, a, repoID, manifest.Snapshot{}, next, w.now(), &margitv1.Entry{
		Body: &margitv1.Entry_CreateRepository{CreateRepository: &margitv1.CreateRepository{Org: org, Name: name, DefaultBranch: branch}},
	}, nil)
}

// SetDefaultBranch commits a new default branch on top of snap. branch must be
// a ref in snap, or it returns ErrStale before any write. Setting the current
// default branch writes nothing and returns snap.
func (w *Writer) SetDefaultBranch(ctx context.Context, a Actor, repoID string, snap manifest.Snapshot, branch []byte) (manifest.Snapshot, error) {
	if err := refname.CheckBranch(branch); err != nil {
		return manifest.Snapshot{}, fmt.Errorf("wal: set default branch of %s: %w", repoID, err)
	}
	if err := checkVersion(repoID, snap); err != nil {
		return manifest.Snapshot{}, err
	}
	old := snap.Manifest.GetDefaultBranch()
	if bytes.Equal(old, branch) {
		return snap, nil
	}
	if !slices.ContainsFunc(snap.Manifest.GetRefs(), func(r *margitv1.Ref) bool { return bytes.Equal(r.GetName(), branch) }) {
		return manifest.Snapshot{}, fmt.Errorf("%w: %q doesn't exist", ErrStale, branch)
	}
	next, err := nextManifest(snap.Manifest)
	if err != nil {
		return manifest.Snapshot{}, err
	}
	next.DefaultBranch = branch
	return w.commitEntry(ctx, a, repoID, snap, next, w.now(), &margitv1.Entry{
		Body: &margitv1.Entry_SetDefaultBranch{SetDefaultBranch: &margitv1.SetDefaultBranch{Old: old, New: branch}},
	}, nil)
}

// SetVisibility commits a new visibility on top of snap. v must be private or
// public. An unset visibility counts as private, so setting private on it
// writes nothing and returns snap. An unknown value differs from both.
func (w *Writer) SetVisibility(ctx context.Context, a Actor, repoID string, snap manifest.Snapshot, v margitv1.Visibility) (manifest.Snapshot, error) {
	if err := manifest.CheckVisibility(v); err != nil {
		return manifest.Snapshot{}, fmt.Errorf("wal: set visibility of %s: %w", repoID, err)
	}
	if err := checkVersion(repoID, snap); err != nil {
		return manifest.Snapshot{}, err
	}
	old := snap.Manifest.GetVisibility()
	if old == margitv1.Visibility_VISIBILITY_UNSPECIFIED {
		old = margitv1.Visibility_VISIBILITY_PRIVATE
	}
	if old == v {
		return snap, nil
	}
	next, err := nextManifest(snap.Manifest)
	if err != nil {
		return manifest.Snapshot{}, err
	}
	next.Visibility = v
	return w.commitEntry(ctx, a, repoID, snap, next, w.now(), &margitv1.Entry{
		Body: &margitv1.Entry_SetVisibility{SetVisibility: &margitv1.SetVisibility{Old: old, New: v}},
	}, nil)
}

// SetRefPolicy commits rules as the ref policy on top of snap, under a fresh
// revision, also if they equal the stored ones. rules are sorted as
// manifest.CheckRefPolicy requires, or it returns manifest.ErrRefPolicy before any
// write. expected is the revision that the caller has seen, or "" if it saw no
// policy. If snap has another one, SetRefPolicy writes nothing, and returns snap if
// its rules equal rules and ErrConflict if they don't. At the current revision,
// adding a signer to any branch gives manifest.ErrRefPolicy (ADR 0134).
// A change that would grow the
// manifest past MaxManifestSize gives ErrManifestTooLarge and uploads nothing. See
// docs/adr/0093-ref-policy.md and docs/adr/0119-check-and-policy-manifest-cap.md.
func (w *Writer) SetRefPolicy(ctx context.Context, a Actor, repoID string, snap manifest.Snapshot, expected string, rules []*margitv1.RefPolicyRule) (manifest.Snapshot, error) { //nolint:revive // argument-limit: as SetVisibility, ADR 0093 adds the expected revision.
	now := w.now()
	policy := &margitv1.RefPolicy{Revision: ulid.New(now), Rules: rules}
	if err := manifest.CheckRefPolicy(policy); err != nil {
		return manifest.Snapshot{}, fmt.Errorf("wal: set ref policy of %s: %w", repoID, err)
	}
	if err := checkVersion(repoID, snap); err != nil {
		return manifest.Snapshot{}, err
	}
	old := snap.Manifest.GetRefPolicy()
	if old.GetRevision() != expected {
		if slices.EqualFunc(old.GetRules(), rules, func(a, b *margitv1.RefPolicyRule) bool { return proto.Equal(a, b) }) {
			return snap, nil
		}
		return manifest.Snapshot{}, fmt.Errorf("%w: %s has another ref policy revision", ErrConflict, repoID)
	}
	next, err := nextManifest(snap.Manifest)
	if err != nil {
		return manifest.Snapshot{}, err
	}

	// Older pods refuse this version, so none can skip a rule. Version 5 stays.
	next.SchemaVersion, next.RefPolicy = max(next.GetSchemaVersion(), manifest.RefPolicySchemaVersion), policy
	return w.commitEntry(ctx, a, repoID, snap, next, now, &margitv1.Entry{
		Body: &margitv1.Entry_SetRefPolicy{SetRefPolicy: &margitv1.SetRefPolicy{Old: old, New: policy}},
	}, nil)
}

// checkVersion refuses a snapshot without a store version, because commit
// writes the manifest create-only for one.
func checkVersion(repoID string, snap manifest.Snapshot) error {
	if snap.Version == "" {
		return fmt.Errorf("wal: snapshot of %s has no version: %w", repoID, objectstore.ErrInvalidCondition)
	}
	return nil
}

// commitEntry validates next, fills in e's seq, repository, actor and time,
// signs e, uploads it, names it in next and commits next on top of snap. start is the time of
// the writer's first upload. It sets e's time and its key's ULID. e is no push except a
// merge. Only a registration, an approval, a withdrawal, a merge, a merge cancellation and
// a check report have review records and pass reads. Any other entry advances a complete review index without a request.
func (w *Writer) commitEntry(ctx context.Context, a Actor, repoID string, snap manifest.Snapshot, next *margitv1.Manifest, start time.Time, e *margitv1.Entry, reads *reviewReads) (manifest.Snapshot, error) { //nolint:revive // argument-limit: ADR 0026 adds the actor, ADR 0029 the start, ADR 0089 the reads.
	return w.commitEntryAt(ctx, a, repoID, snap, next, start, e, newEntryKey(repoID, next.GetSeq(), start), reads)
}

// commitEntryAt is commitEntry for a caller that needs the entry's key, which is
// from newEntryKey. Only a registration, an approval, a merge, a merge cancellation, a
// ref policy change and a check report are held to MaxManifestSize.
func (w *Writer) commitEntryAt(ctx context.Context, a Actor, repoID string, snap manifest.Snapshot, next *margitv1.Manifest, start time.Time, e *margitv1.Entry, key string, reads *reviewReads) (manifest.Snapshot, error) { //nolint:revive // argument-limit: as commitEntry, with the key.
	if err := manifest.Validate(repoID, next); err != nil {
		return manifest.Snapshot{}, fmt.Errorf("wal: commit %s: %w", repoID, err)
	}
	ctx, cancel := context.WithTimeout(ctx, CommitTimeout)
	defer cancel()
	nodes, err := w.prepareAttempt(ctx, a, repoID, snap.Manifest, next, e, key, Review{}, reads)
	if err != nil {
		return manifest.Snapshot{}, fmt.Errorf("wal: commit %s: %w", repoID, err)
	}
	capped := e.GetRegisterPullRequest() != nil || e.GetRegisterVersion() != nil || e.GetApprove() != nil
	got, _, err := w.attempt(ctx, a, repoID, snap, next, start, e, key, nodes, nil, capped)
	return got, err
}

// attempt is commitEntry under the caller's deadline. On ErrConflict it also
// returns the newer snapshot it read back. pub is the publication of a caller that
// makes several attempts, or nil.
// capped applies MaxManifestSize after the uploads, for pushes, a person's registrations
// and approvals. A merge, a merge cancellation, a ref policy change, a check report and
// an automatic version are always measured, before them.
//
// nodes are the nodes that next's review state needs and that prepareAttempt
// built. key is the entry's, from newEntryKey, and no other attempt may use it.
func (w *Writer) attempt(ctx context.Context, a Actor, repoID string, snap manifest.Snapshot, next *margitv1.Manifest, start time.Time, e *margitv1.Entry, key string, nodes []reviewindex.NewNode, pub *publication, capped bool) (got, back manifest.Snapshot, err error) { //nolint:revive // argument-limit: as commitEntry, ADR 0050 adds capped, ADR 0089 the nodes.
	if pub == nil {
		pub = &publication{}
		defer func() { w.published(pub, err) }()
	}
	pub.operation = casOperation(e)
	seq := next.GetSeq()
	e.Seq, e.RepoId, e.Time = seq, repoID, timestamppb.New(start)
	e.Actor, e.ActorTokenId, e.RequestId, e.ActorAccountId = a.Subject, a.TokenID, a.RequestID, a.AccountID
	if e.StateSha384, err = StateHash(next); err != nil {
		return manifest.Snapshot{}, manifest.Snapshot{}, fmt.Errorf("wal: commit %s: %w", repoID, err)
	}

	// A retry reuses e, so the hashes of an earlier attempt must not stay.
	e.ReviewSha384, e.RefPolicySha384 = nil, nil
	if next.GetReview() != nil {
		if e.ReviewSha384, err = ReviewHash(repoID, next); err != nil {
			return manifest.Snapshot{}, manifest.Snapshot{}, fmt.Errorf("wal: commit %s: %w", repoID, err)
		}
	}
	if next.GetRefPolicy() != nil {
		if e.RefPolicySha384, err = RefPolicyHash(next.GetRefPolicy()); err != nil {
			return manifest.Snapshot{}, manifest.Snapshot{}, fmt.Errorf("wal: commit %s: %w", repoID, err)
		}
		if addsSSHSigner(snap.Manifest.GetRefPolicy(), next.GetRefPolicy()) {
			return manifest.Snapshot{}, manifest.Snapshot{}, fmt.Errorf("%w: this release cannot add required SSH signers to a branch", manifest.ErrRefPolicy)
		}
	}
	eb, err := Encode(e, w.signer)
	if err != nil {
		return manifest.Snapshot{}, manifest.Snapshot{}, err
	}

	// Recovery repeats a refused cancellation without a limit, so a refusal must leave
	// no objects behind. A merge, a ref policy change, a check report and an automatic
	// version have the same order. See docs/adr/0107-merge-manifest-cap.md,
	// docs/adr/0112-automatic-pull-request-versions.md and
	// docs/adr/0119-check-and-policy-manifest-cap.md.
	if mergeBinding(e) != nil || e.GetSetRefPolicy() != nil || e.GetReportCheck() != nil || e.GetRegisterAutomaticVersion() != nil {
		if err := checkEntrySize(snap.Manifest, next, key, eb); err != nil {
			return manifest.Snapshot{}, manifest.Snapshot{}, err
		}
	}

	got, err = w.publish(ctx, repoID, snap, next, key, eb, nodes, start, pub, capped)
	if errors.Is(err, ErrConflict) {
		return manifest.Snapshot{}, got, err
	}
	return got, manifest.Snapshot{}, err
}

// publish uploads nodes, then the encoded entry eb at key, names the entry in
// next and commits next on top of snap. A failed upload stops it before the
// next step. The caller picks key, because a review record in nodes can name
// it. It records the first uploads in pub. It returns what commit returns.
func (w *Writer) publish(ctx context.Context, repoID string, snap manifest.Snapshot, next *margitv1.Manifest, key string, eb []byte, nodes []reviewindex.NewNode, start time.Time, pub *publication, capped bool) (manifest.Snapshot, error) { //nolint:revive // argument-limit: as attempt, ADR 0089 adds the key and nodes.
	if len(nodes) > 0 {
		if err := w.uploadReviewNodes(ctx, nodes, pub); err != nil {
			return manifest.Snapshot{}, err
		}
	}

	// A retry keeps the first one.
	if pub.retries && pub.entry.IsZero() {
		pub.entry = w.now()
	}
	pub.uploading(ctx)
	ctx = tracing.WithCommitRequests(ctx)
	rctx, cancel := context.WithTimeout(ctx, requestTimeout)
	entry, err := w.upload(rctx, key, bytes.NewReader(eb))
	cancel()
	if err != nil {
		return manifest.Snapshot{}, err
	}
	next.Entries = append(next.Entries, entry)
	if capped {
		if err := checkSize(snap.Manifest, next); err != nil {
			return manifest.Snapshot{}, err
		}
	}

	// commit resends an identical CAS itself, so the check stays outside it.
	if pub.authorize != nil {
		if err := pub.authorize(ctx, snap.Manifest); err != nil {
			return manifest.Snapshot{}, err
		}
	}
	return w.commit(ctx, repoID, snap, next, key, start, pub.operation)
}

// apply checks updates against m and returns the next manifest, without its
// pack and entry. The clone keeps m's unknown fields.
func apply(m *margitv1.Manifest, updates []*margitv1.RefUpdate) (*margitv1.Manifest, error) {
	if len(updates) == 0 {
		return nil, fmt.Errorf("%w: no ref updates", ErrStale)
	}
	next, err := nextManifest(m)
	if err != nil {
		return nil, err
	}

	// The clone's refs keep unknown fields, so a push moves them in place.
	refs := make(map[string]*margitv1.Ref, len(next.GetRefs()))
	for _, r := range next.GetRefs() {
		refs[string(r.GetName())] = r
	}
	seen := make(map[string]bool, len(updates))
	for _, u := range updates {
		name := string(u.GetRef())
		if seen[name] {
			return nil, fmt.Errorf("%w: %q updated twice", ErrStale, name)
		}
		seen[name] = true
		r := refs[name]
		if r.GetOid() != u.GetOldOid() {
			return nil, fmt.Errorf("%w: %q is at %q, not %q", ErrStale, name, r.GetOid(), u.GetOldOid())
		}
		switch {
		case u.GetNewOid() == "":
			delete(refs, name)
		case r == nil:
			refs[name] = &margitv1.Ref{Name: []byte(name), Oid: u.GetNewOid()}
		default:
			r.Oid = u.GetNewOid()
		}
	}
	next.Refs = slices.SortedFunc(maps.Values(refs), func(a, b *margitv1.Ref) int { return bytes.Compare(a.GetName(), b.GetName()) })
	return next, nil
}

// nextManifest returns a clone of m at the next seq with a new writer token.
// The clone keeps m's unknown fields.
func nextManifest(m *margitv1.Manifest) (*margitv1.Manifest, error) {
	next, ok := proto.Clone(m).(*margitv1.Manifest)
	if !ok {
		return nil, errors.New("wal: clone manifest")
	}
	next.Seq = m.GetSeq() + 1
	next.WriterToken = writerToken()
	return next, nil
}

func writerToken() []byte {
	token := make([]byte, 16)
	// crypto/rand.Read never returns an error.
	_, _ = rand.Read(token)
	return token
}

// entryPrefix is the key of every WAL entry at seq, up to its ULID. Padding
// makes the lexical order of keys the numeric order.
func entryPrefix(repoID string, seq uint64) string {
	return fmt.Sprintf("repos/%s/wal/%020d-", repoID, seq)
}

// newEntryKey returns a fresh key for an entry at seq that is written at now.
func newEntryKey(repoID string, seq uint64, now time.Time) string {
	return entryPrefix(repoID, seq) + ulid.New(now)
}

// upload writes body create-only and returns its descriptor.
func (w *Writer) upload(ctx context.Context, key string, body io.ReadSeeker) (*margitv1.ObjectRef, error) {
	h := sha512.New384()
	n, err := io.Copy(h, body)
	if err != nil {
		return nil, fmt.Errorf("wal: hash %s: %w", key, err)
	}
	if _, err := body.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("wal: rewind %s: %w", key, err)
	}
	if _, err := w.s.Put(ctx, key, body, n, objectstore.CreateOnly()); err != nil {
		return nil, fmt.Errorf("wal: upload %s: %w", key, err)
	}
	return &margitv1.ObjectRef{Key: key, Size: uint64(n), Sha384: h.Sum(nil)}, nil // #nosec G115 -- n is a byte count from io.Copy and never negative.
}

// commit sends the manifest CAS and resolves a 412 or a lost reply by reading
// the manifest back. With ErrConflict it returns the snapshot it read back.
func (w *Writer) commit(ctx context.Context, repoID string, snap manifest.Snapshot, next *margitv1.Manifest, entryKey string, start time.Time, operation string) (manifest.Snapshot, error) { //nolint:revive // argument-limit: ADR 0029 adds the start, and operation is a label value.
	mb, err := manifest.Encode(repoID, next)
	if err != nil {
		return manifest.Snapshot{}, err
	}
	key := manifest.Key(repoID)

	// Only Create passes a snapshot without a version, for a repository that
	// doesn't exist yet.
	create := snap.Version == ""
	cond := objectstore.IfMatch(snap.Version)
	if create {
		cond = objectstore.CreateOnly()
	}

	// A context that is already done sends no CAS, so the push definitely
	// didn't commit.
	if err := ctx.Err(); err != nil {
		return manifest.Snapshot{}, fmt.Errorf("wal: commit %s: %w", repoID, err)
	}
	// Resends and read-backs resolve the same CAS. Start its span only
	// when the first write passes the delay check.
	var cas tracing.Span
	defer func() { cas.End() }()
	for resends := 0; ; resends++ {
		now := w.now()
		if Elapsed(start, now) >= MaxCommitDelay {
			if resends > 0 {
				return manifest.Snapshot{}, fmt.Errorf("%w: %w", ErrUnknownOutcome, ErrCommitDelay)
			}
			return manifest.Snapshot{}, fmt.Errorf("wal: commit %s: %w", repoID, ErrCommitDelay)
		}
		if resends == 0 {
			cas = tracing.FromContext(ctx).Step("manifest.cas")
		}
		rctx, cancel := context.WithTimeout(ctx, requestTimeout)
		v, err := w.s.Put(rctx, key, bytes.NewReader(mb), int64(len(mb)), cond)
		cancel()
		CountCAS(w.cas, operation, err)
		if err == nil {
			w.guard.Committed(repoID, next.GetSeq())
			return manifest.Snapshot{Manifest: next, Version: v}, nil
		}
		if !errors.Is(err, objectstore.ErrPreconditionFailed) && !errors.Is(err, objectstore.ErrUnknownOutcome) {
			// The store sent no request, such as for an invalid key. An earlier
			// CAS may still land, though.
			if resends > 0 {
				return manifest.Snapshot{}, fmt.Errorf("%w: %w", ErrUnknownOutcome, err)
			}
			return manifest.Snapshot{}, fmt.Errorf("wal: commit %s: %w", repoID, err)
		}

		back, err := w.readBack(ctx, repoID, create)
		if err != nil {
			return manifest.Snapshot{}, err
		}
		switch {
		case slices.ContainsFunc(back.Manifest.GetEntries(), func(e *margitv1.ObjectRef) bool { return e.GetKey() == entryKey }):
			return back, nil
		case back.Version == snap.Version:
			if resends == casResends {
				return manifest.Snapshot{}, fmt.Errorf("%w: manifest unchanged after %d resends", ErrUnknownOutcome, casResends)
			}
			if err := WaitResend(ctx, resends); err != nil {
				return manifest.Snapshot{}, fmt.Errorf("%w: %w", ErrUnknownOutcome, err)
			}
		case back.Manifest.GetSeq() == snap.Manifest.GetSeq(),
			holdsOther(back.Manifest, entryPrefix(repoID, next.GetSeq()), entryKey):
			// A changed version means IfMatch(snap.Version) can never succeed,
			// because writer tokens make versions unique.
			return back, fmt.Errorf("%w: %s", ErrConflict, repoID)
		default:
			// The entry at this seq may have been folded into a checkpoint.
			return manifest.Snapshot{}, fmt.Errorf("%w: no entry at seq %d in the manifest", ErrUnknownOutcome, next.GetSeq())
		}
	}
}

// WaitResend waits before a manifest CAS is sent again on an unchanged
// manifest, where resends counts the resends already made. GCS throttles writes
// to one object above about one per second, so resends without a wait can all
// be throttled. Half of the wait is random, so throttled writers spread out. It
// returns ctx's error if ctx ends first.
func WaitResend(ctx context.Context, resends int) error {
	half := resendBackoff << resends / 2
	t := time.NewTimer(half + mrand.N(half)) // #nosec G404 -- Jitter needs no secure randomness.
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// holdsOther reports whether m names an entry with prefix other than own.
func holdsOther(m *margitv1.Manifest, prefix, own string) bool {
	return slices.ContainsFunc(m.GetEntries(), func(e *margitv1.ObjectRef) bool {
		return strings.HasPrefix(e.GetKey(), prefix) && e.GetKey() != own
	})
}

// readBack reads the manifest after a CAS through the guard, retrying failed
// reads with backoff until ctx ends. A refused manifest ends it, so a retry
// never rebases onto a forged state. Every error it returns wraps
// ErrUnknownOutcome.
func (w *Writer) readBack(ctx context.Context, repoID string, create bool) (manifest.Snapshot, error) {
	backoff := 50 * time.Millisecond
	for {
		rctx, cancel := context.WithTimeout(ctx, requestTimeout)
		snap, err := w.guard.Read(rctx, repoID)
		cancel()
		if err == nil {
			return snap, nil
		}
		// A create whose write didn't land finds no manifest. The empty
		// version then matches its snapshot's, so the write is sent again.
		if create && errors.Is(err, objectstore.ErrNotFound) {
			return manifest.Snapshot{}, nil
		}
		if errors.Is(err, manifest.ErrSchemaVersion) || errors.Is(err, ErrStateRefused) {
			return manifest.Snapshot{}, fmt.Errorf("%w: %w", ErrUnknownOutcome, err)
		}
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return manifest.Snapshot{}, fmt.Errorf("%w: %w", ErrUnknownOutcome, err)
		case <-t.C:
		}
		backoff = min(2*backoff, maxBackoff)
	}
}
