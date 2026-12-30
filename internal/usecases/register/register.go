// Package register registers pull requests and their versions in the review index
// of a repository, and reads them back. See docs/adr/0087-review-storage.md.
package register

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/gitexec"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/usecases/push"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var (
	// ErrNoAccount means that authentication found no human account for the
	// caller.
	ErrNoAccount = errors.New("register: the caller has no human account")

	// ErrOtherCaller means that Caller.Authorize returned someone else, or another
	// token, than the request started with.
	ErrOtherCaller = errors.New("register: authorization returned another caller")

	// ErrRefused means that the request doesn't fit the repository, or that the
	// version is over a limit. The message is safe to show the client.
	ErrRefused = errors.New("registration refused")

	// ErrInvalid means that a value of the request is malformed. Only the request
	// gives it, never a record that the index holds.
	ErrInvalid = errors.New("register: invalid request")

	// ErrMismatch means that the pull request or version ID is registered with
	// other values. An automatic version always has other values than a person's.
	ErrMismatch = errors.New("register: registered with other values")

	// ErrNotRegistered means that the index holds no such pull request or
	// version.
	ErrNotRegistered = errors.New("register: not registered")

	// errNoFirstVersion means that the index is damaged, because one commit writes both
	// records.
	errNoFirstVersion = errors.New("register: the index holds a pull request without its first version")
)

const (
	// maxIntroducers is how many introducer records the proposed commits of a
	// version may have together. See docs/adr/0087-review-storage.md.
	maxIntroducers = 2000

	// maxRetries and retryWindow bound the retries after a lost CAS, as for a
	// push.
	maxRetries  = 5
	retryWindow = 10 * time.Second
)

// prepareTimeout bounds everything that an attempt does before its commit, as for
// a push. Git can walk the whole history of the target branch, and it holds the
// repository's cache lock meanwhile. A variable, so tests can lower it.
var prepareTimeout = wal.CommitTimeout

// Caller is who sends a registration.
type Caller struct {
	// Actor comes from authentication, and becomes the author, and the opener of a
	// new pull request.
	Actor wal.Actor

	// Authorize checks the caller's credential, account and Write on the repository
	// again, and returns who the credential belongs to now, which must equal Actor.
	// Every attempt calls it, because the caller can lose access between two of
	// them. An error ends the request, and is returned wrapped.
	Authorize func(ctx context.Context) (wal.Actor, error)
}

func (c Caller) authorize(ctx context.Context) error {
	a, err := c.Authorize(ctx)
	if err != nil {
		return fmt.Errorf("register: authorize: %w", err)
	}
	if a != c.Actor {
		return ErrOtherCaller
	}
	return nil
}

// ID names a registration, as the request gives it.
type ID struct {
	RepositoryID, Marker, PullRequestID, VersionID string
}

// Comparison holds the commits of a version.
type Comparison struct {
	SourceOID, TargetOID, MergeBase string
}

// Registration is a registered version and its pull request. Exactly one of Version
// and Automatic is set.
type Registration struct {
	PullRequest *margitv1.ReviewPullRequest

	// Version is a version that a person registered.
	Version *margitv1.ReviewVersion

	// Automatic is a version that a forge client registered by itself. Only Get and
	// GetWithReads return one. It names the client, which no answer may show. See
	// docs/adr/0112-automatic-pull-request-versions.md.
	Automatic *margitv1.ReviewAutomaticVersion

	// seq is the commit that registered the version. Only lookUp sets it.
	seq uint64
}

// Comparison returns the commits of the version, whoever registered it.
func (g Registration) Comparison() Comparison {
	if a := g.Automatic; a != nil {
		return Comparison{SourceOID: a.GetSourceOid(), TargetOID: a.GetTargetOid(), MergeBase: a.GetMergeBase()}
	}
	return Comparison{SourceOID: g.Version.GetSourceOid(), TargetOID: g.Version.GetTargetOid(), MergeBase: g.Version.GetMergeBase()}
}

// Registrar registers and reads registrations. Its caller checks the forge
// credential and the access of whoever sends the request first, and Get checks
// neither again.
type Registrar struct {
	// Guard is the pod's one Guard, which WAL and Cache use too.
	Guard *wal.Guard
	WAL   *wal.Writer
	Cache *cache.Cache
	Git   *gitexec.Runner

	// Slot runs fn, which runs git, once fewer than the pod's limit of git commands
	// run, or returns an error without running it. The repository's cache lock is
	// held meanwhile. Nil means no limit.
	Slot func(ctx context.Context, fn func() error) error
}

// PullRequest registers a pull request with its first version. by becomes the
// opener and the author. repoID is the ID of the repository in the request's path.
//
// The same request by the same login returns the registration that exists, even if
// a branch has moved since. A malformed value gives ErrInvalid. After
// wal.ErrConflict or wal.ErrManifestTooLarge this call registered nothing, but
// another call for the same registration still can, see
// docs/adr/0102-registration-manifest-cap.md. After wal.ErrUnknownOutcome the
// registration can exist or still appear, so it stays pending until Get finds it or
// the same request succeeds.
func (r Registrar) PullRequest(ctx context.Context, by Caller, repoID string, id ID, sourceRef, targetRef []byte, c Comparison) (Registration, error) { //nolint:revive // argument-limit: the caller, the repository and the values of the request.
	return r.register(ctx, by, repoID, id, &margitv1.ReviewPullRequest{
		OpenerAccountId: by.Actor.AccountID, OpenerSubject: by.Actor.Subject,
		SourceRef: sourceRef, TargetRef: targetRef, FirstVersionId: id.VersionID,
	}, c)
}

// Version registers a later version of a registered pull request, whose opener and
// refs stay as they are. by becomes the author. An unknown pull request gives
// ErrNotRegistered. The rest is as for PullRequest.
func (r Registrar) Version(ctx context.Context, by Caller, repoID string, id ID, c Comparison) (Registration, error) {
	return r.register(ctx, by, repoID, id, nil, c)
}

// Get returns the registration with exactly the IDs in id, or ErrNotRegistered if
// m has none. m is the manifest from Guard that the caller's access was checked
// against, because a newer one can be private. After wal.ErrUnknownOutcome,
// ErrNotRegistered doesn't show that the request failed, because its CAS can still
// land.
func (r Registrar) Get(ctx context.Context, repoID string, m *margitv1.Manifest, id ID) (Registration, error) {
	return r.GetWithReads(ctx, r.WAL.ReviewReads(), repoID, m, id)
}

// GetWithReads is Get for a caller that looks up more in m, or commits a review operation
// on it. reads are those of all its lookups for the request, so that a kept node is not
// read again.
func (r Registrar) GetWithReads(ctx context.Context, reads *wal.ReviewReads, repoID string, m *margitv1.Manifest, id ID) (Registration, error) {
	if err := checkRepository(repoID, id); err != nil {
		return Registration{}, err
	}
	got, err := r.lookUp(ctx, reads, repoID, m, id)
	if err != nil {
		return Registration{}, err
	}
	if got.PullRequest == nil || got.Version == nil && got.Automatic == nil {
		return Registration{}, ErrNotRegistered
	}
	return got, nil
}

func refused(format string, a ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrRefused}, a...)...)
}

func checkRepository(repoID string, id ID) error {
	if id.RepositoryID != repoID {
		return refused("the repository has another ID")
	}
	return nil
}

// register registers a version, and p with it unless p is nil. It replaces the refs
// in p with copies.
func (r Registrar) register(ctx context.Context, by Caller, repoID string, id ID, p *margitv1.ReviewPullRequest, c Comparison) (Registration, error) { //nolint:revive // argument-limit: as PullRequest.
	if by.Actor.AccountID == "" {
		return Registration{}, ErrNoAccount
	}
	if by.Authorize == nil {
		return Registration{}, errors.New("register: nothing authorizes the caller")
	}
	want := Registration{PullRequest: p, Version: &margitv1.ReviewVersion{
		AuthorAccountId: by.Actor.AccountID, AuthorSubject: by.Actor.Subject,
		SourceOid: c.SourceOID, TargetOid: c.TargetOID, MergeBase: c.MergeBase,
	}}

	// Building the records checks the form of every value before any request. The
	// sequence is a placeholder.
	if p != nil {
		if _, err := reviewindex.PullRequestRecord(id.PullRequestID, p); err != nil {
			return Registration{}, fmt.Errorf("%w: %w", ErrInvalid, err)
		}

		// Authorize can change the caller's slices after a check. The record bounds
		// their size, so the copies come after it.
		p.SourceRef, p.TargetRef = bytes.Clone(p.GetSourceRef()), bytes.Clone(p.GetTargetRef())
	}
	if _, err := reviewindex.VersionRecord(id.PullRequestID, id.VersionID, 1, want.Version); err != nil {
		return Registration{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err := checkRepository(repoID, id); err != nil {
		return Registration{}, err
	}

	// The attempts share the nodes they read. Each lookup checks them again.
	reads := r.WAL.ReviewReads()
	start := time.Now()
	for retries := 0; ; retries++ {
		got, lost, err := r.attempt(ctx, by, repoID, id, want, reads)
		if !lost || retries == maxRetries || time.Since(start) >= retryWindow {
			return got, err
		}
	}
}

// attempt checks want against the current manifest and commits it there. It
// commits nothing if the index already holds want. lost says that its commit lost
// the CAS. The error alone doesn't, because Authorize can return any error.
func (r Registrar) attempt(ctx context.Context, by Caller, repoID string, id ID, want Registration, reads *wal.ReviewReads) (_ Registration, lost bool, err error) { //nolint:revive // argument-limit: the request and the reads its attempts share.
	first := want.PullRequest != nil
	pctx, cancel := context.WithTimeout(ctx, prepareTimeout)
	defer cancel()
	snap, want, registered, err := r.prepare(pctx, by, repoID, id, want, reads)
	if err != nil || registered {
		return want, false, err
	}

	// The commit has a deadline of its own.
	if first {
		_, err = r.WAL.RegisterPullRequest(ctx, by.Actor, repoID, snap, &margitv1.RegisterPullRequest{
			PullRequestId: id.PullRequestID, PullRequest: want.PullRequest, FirstVersion: want.Version,
		}, reads)
	} else {
		_, err = r.WAL.RegisterVersion(ctx, by.Actor, repoID, snap, &margitv1.RegisterVersion{
			PullRequestId: id.PullRequestID, VersionId: id.VersionID, Version: want.Version,
		}, reads)
	}
	if err != nil {
		return Registration{}, errors.Is(err, wal.ErrConflict), err
	}
	return want, false, nil
}

// prepare checks want against the current manifest, and authorizes the caller
// before and after that. It returns that manifest and want with its pull request,
// and whether the index already holds them.
func (r Registrar) prepare(ctx context.Context, by Caller, repoID string, id ID, want Registration, reads *wal.ReviewReads) (snap manifest.Snapshot, _ Registration, registered bool, err error) { //nolint:revive // argument-limit: as attempt.
	fail := func(err error) (manifest.Snapshot, Registration, bool, error) {
		return manifest.Snapshot{}, Registration{}, false, err
	}
	if err := by.authorize(ctx); err != nil {
		return fail(err)
	}
	if snap, err = r.Guard.Read(ctx, repoID); err != nil {
		return fail(err)
	}
	got, err := r.lookUp(ctx, reads, repoID, snap.Manifest, id)
	if err != nil {
		return fail(err)
	}
	if want, registered, err = match(id, want, got); err != nil {
		return fail(err)
	}
	if !registered {
		if err := r.check(ctx, reads, repoID, snap, want); err != nil {
			return fail(err)
		}
	}

	// The reads and git can have taken most of prepareTimeout, so the first answer
	// is old.
	if err := by.authorize(ctx); err != nil {
		return fail(err)
	}
	if err := checkPrepared(ctx); err != nil {
		return fail(err)
	}
	return snap, want, registered, nil
}

// checkPrepared returns an error if ctx, the context of the preparation, has ended. A timer
// ends it, and that can run late, so the deadline counts too.
func checkPrepared(ctx context.Context) error {
	err := ctx.Err()
	if deadline, _ := ctx.Deadline(); err == nil && !time.Now().Before(deadline) {
		err = context.DeadlineExceeded
	}
	if err != nil {
		return fmt.Errorf("register: prepare the commit: %w", err)
	}
	return nil
}

// match compares want, which a person asks for, with got, what lookUp found under
// the IDs in id. It returns want with its pull request, and whether got holds it
// already.
func match(id ID, want, got Registration) (_ Registration, registered bool, err error) {
	if want.PullRequest == nil {
		if got.PullRequest == nil {
			return Registration{}, false, ErrNotRegistered
		}
		want.PullRequest = got.PullRequest
	}
	switch {
	// Nobody can take over an automatic version, even with the same commits.
	case got.Automatic != nil,
		got.PullRequest != nil && !proto.Equal(got.PullRequest, want.PullRequest),
		got.Version != nil && !proto.Equal(got.Version, want.Version):
		return Registration{}, false, ErrMismatch
	case got.PullRequest != nil && got.Version != nil:
		return got, true, nil
	case got.PullRequest.GetFirstVersionId() == id.VersionID:
		return Registration{}, false, errNoFirstVersion
	}
	return want, false, nil
}

// lookUp returns what the index of m holds under the IDs in id, with nil for a
// missing record. It first checks that the index can answer.
func (r Registrar) lookUp(ctx context.Context, reads *wal.ReviewReads, repoID string, m *margitv1.Manifest, id ID) (Registration, error) {
	if err := r.WAL.CheckReview(repoID, m, id.Marker); err != nil {
		return Registration{}, err
	}
	pullRequestKey, err := reviewindex.PullRequestKey(id.PullRequestID)
	if err != nil {
		return Registration{}, err
	}
	versionKey, err := reviewindex.VersionKey(id.PullRequestID, id.VersionID)
	if err != nil {
		return Registration{}, err
	}

	var got Registration
	rec, found, err := reads.Lookup(ctx, repoID, m, pullRequestKey)
	if err == nil && found {
		got.PullRequest, err = reviewindex.DecodePullRequest(rec)
	}
	if err != nil {
		return Registration{}, fmt.Errorf("register: look up the pull request: %w", err)
	}
	rec, found, err = reads.LookupVersion(ctx, repoID, m, id.PullRequestID, id.VersionID)
	switch {
	case err != nil || !found:
	case bytes.Equal(rec.Key, versionKey):
		got.Version, err = reviewindex.DecodeVersion(rec)
	default:
		got.Automatic, err = reviewindex.DecodeAutomaticVersion(rec)
	}
	if err != nil {
		return Registration{}, fmt.Errorf("register: look up the version: %w", err)
	}
	got.seq = rec.Seq

	// No commit writes a version without its pull request, so this index is damaged and
	// can't show that the version isn't registered.
	if got.PullRequest == nil && (got.Version != nil || got.Automatic != nil) {
		return Registration{}, errors.New("register: the index holds a version without its pull request")
	}

	// A person registers the first version, in one commit with the pull request.
	if got.Automatic != nil && got.PullRequest.GetFirstVersionId() == id.VersionID {
		return Registration{}, errors.New("register: the index holds the first version as an automatic one")
	}
	return got, nil
}

// check refuses want unless both branches are at its commits in snap, git finds its
// merge base, and it is within the limits.
func (r Registrar) check(ctx context.Context, reads *wal.ReviewReads, repoID string, snap manifest.Snapshot, want Registration) error {
	p, v := want.PullRequest, want.Version
	if tip(snap.Manifest, p.GetSourceRef()) != v.GetSourceOid() {
		return refused("the source branch isn't at the source commit")
	}
	if tip(snap.Manifest, p.GetTargetRef()) != v.GetTargetOid() {
		return refused("the target branch isn't at the target commit")
	}

	mergeBase, commits, err := r.compare(ctx, repoID, snap, v.GetSourceOid(), v.GetTargetOid())
	if err != nil {
		return err
	}
	if mergeBase != v.GetMergeBase() {
		return refused("the branches have another merge base, or none")
	}
	return checkIntroducers(ctx, reads, repoID, snap.Manifest, commits)
}

// compare returns the merge base of two tips in snap, empty if they have none, and the
// proposed commits. It refuses more of them than a version may have.
func (r Registrar) compare(ctx context.Context, repoID string, snap manifest.Snapshot, source, target string) (mergeBase string, commits []string, err error) {
	// The cache can hold a newer manifest than snap. It still has both commits,
	// and what git says about them never changes. The CAS on snap then fails.
	err = r.Cache.Read(ctx, repoID, snap, func(ctx context.Context, gitDir string, cached manifest.Snapshot) error {
		compare := func() error {
			var err error
			mergeBase, commits, err = push.Proposed(ctx, r.Git, gitDir, cached.Manifest, source, target)
			return err
		}
		if r.Slot == nil {
			return compare()
		}
		return r.Slot(ctx, compare)
	})
	if errors.Is(err, push.ErrRefused) {
		return "", nil, refused("the version has more than %d proposed commits", wal.MaxIntroduced)
	}
	if err != nil {
		// If the deadline kills git, err holds only the signal.
		return "", nil, fmt.Errorf("register: compare the branches: %w", errors.Join(ctx.Err(), err))
	}
	return mergeBase, commits, nil
}

// checkIntroducers refuses commits that have more introducer records in the index of m
// than a version may have.
func checkIntroducers(ctx context.Context, reads *wal.ReviewReads, repoID string, m *margitv1.Manifest, commits []string) error {
	tree := reviewindex.Tree{RepoID: repoID, ManifestVersion: m.GetSchemaVersion(), Review: m.GetReview()}
	n, err := reviewindex.CountIntroducers(ctx, reads, tree, commits, maxIntroducers)
	if err != nil {
		return fmt.Errorf("register: count introducers: %w", err)
	}
	if n > maxIntroducers {
		return refused("the proposed commits have more than %d introducer records", maxIntroducers)
	}
	return nil
}

// tip returns the OID of ref in m, or an empty string.
func tip(m *margitv1.Manifest, ref []byte) string {
	for _, r := range m.GetRefs() {
		if bytes.Equal(r.GetName(), ref) {
			return r.GetOid()
		}
	}
	return ""
}
