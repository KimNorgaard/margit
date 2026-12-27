// Package decide approves registered pull request versions and withdraws approvals.
// See docs/adr/0086-approval-attestations.md.
package decide

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/gitexec"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/usecases/push"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var (
	// ErrNoAccount means that authentication found no human account for the
	// caller.
	ErrNoAccount = errors.New("decide: the caller has no human account")

	// ErrNoIssueTime means that the ID of the caller's token isn't a ULID, so an
	// approval can't record when the credential was issued.
	ErrNoIssueTime = errors.New("decide: the caller's token has no issue time")

	// ErrOtherCaller means that Caller.Authorize returned someone else, or another
	// token, than the request started with.
	ErrOtherCaller = errors.New("decide: authorization returned another caller")

	// ErrInvalid means that a value of the request is missing or malformed. Only the
	// request gives it, never a record that the index holds.
	ErrInvalid = errors.New("decide: invalid request")

	// ErrOtherRepository means that the request names another repository ID than the
	// one its path leads to.
	ErrOtherRepository = errors.New("decide: the repository has another ID")
)

const (
	// maxRetries and retryWindow bound the retries after a lost CAS, as for a
	// push.
	maxRetries  = 5
	retryWindow = 10 * time.Second

	// prepareTimeout bounds everything that an attempt does before it calls the
	// writer, as for a registration.
	prepareTimeout = wal.CommitTimeout
)

// Caller is who sends a decision.
type Caller struct {
	// Actor comes from authentication, and becomes the reviewer or the withdrawer.
	Actor wal.Actor

	// Authorize checks the caller's credential and account again, and that they may
	// do act on the repository. It returns who the credential belongs to now, which
	// must equal Actor. Every attempt calls it, because the caller can lose access
	// between two of them. An error ends the request, and is returned wrapped.
	Authorize func(ctx context.Context, act authz.Action) (wal.Actor, error)
}

func (c Caller) authorize(ctx context.Context, act authz.Action) error {
	a, err := c.Authorize(ctx, act)
	if err != nil {
		return fmt.Errorf("decide: authorize: %w", err)
	}
	if a != c.Actor {
		return ErrOtherCaller
	}
	return nil
}

// Target is the repository of a decision, as the request names it.
type Target struct {
	RepositoryID, Marker string
}

// Decider commits approvals and withdrawals.
type Decider struct {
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

// Approve commits r, the approval of a registered version by a caller with Write.
// repoID is the ID of the repository in the request's path. r holds the values that
// the reviewer saw, and its digest and approval don't matter. A LatestWithdrawalSeq
// of 0 states that there is no withdrawal, so a request that leaves the value out
// must not get here.
//
// The same request by the same login returns its receipt, even if a branch has
// moved or the approval is withdrawn since. An approval that a rule doesn't allow
// gives reviewindex.ErrApprovalRefused. The other outcomes are those of
// wal.Writer.Approve, but wal.ErrConflict comes only after the last retry.
func (d Decider) Approve(ctx context.Context, by Caller, repoID string, on Target, r *margitv1.Approve) (wal.ReviewReceipt, error) {
	if err := by.check(); err != nil {
		return wal.ReviewReceipt{}, err
	}
	if !ulid.Valid(by.Actor.TokenID) {
		return wal.ReviewReceipt{}, ErrNoIssueTime
	}
	if err := reviewindex.CheckComparison(r.GetSourceRef(), r.GetTargetRef(), r.GetSourceOid(), r.GetTargetOid(), r.GetMergeBase()); err != nil {
		return wal.ReviewReceipt{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err := checkTarget(repoID, on, r.GetPullRequestId(), r.GetVersionId(), r.GetOperationId()); err != nil {
		return wal.ReviewReceipt{}, err
	}

	// Authorize can change the caller's message after a check.
	r = proto.CloneOf(r)

	// The attempts share the nodes they read. Each lookup checks them again.
	reads := d.WAL.ReviewReads()
	return d.decide(ctx, by, repoID, authz.Write, func(ctx context.Context, snap manifest.Snapshot) ([]string, error) {
		return d.proposed(ctx, by.Actor.AccountID, repoID, on.Marker, snap, r, reads)
	}, func(snap manifest.Snapshot, commits []string) (wal.ReviewReceipt, error) {
		return d.WAL.ApproveWithReads(ctx, by.Actor, repoID, snap, on.Marker, r, commits, reads)
	})
}

// Withdraw commits r, the withdrawal of a reviewer's approval. The reviewer needs
// Write, and anyone else needs Admin.
//
// It is accepted for a stale version and without an approval. A version that isn't
// registered gives wal.ErrNotRegistered. The rest is as for Approve.
func (d Decider) Withdraw(ctx context.Context, by Caller, repoID string, on Target, r *margitv1.Withdraw) (wal.ReviewReceipt, error) {
	if err := by.check(); err != nil {
		return wal.ReviewReceipt{}, err
	}
	if err := checkTarget(repoID, on, r.GetPullRequestId(), r.GetVersionId(), r.GetOperationId(), r.GetReviewerAccountId()); err != nil {
		return wal.ReviewReceipt{}, err
	}
	r = proto.CloneOf(r)
	act := authz.Admin
	if r.GetReviewerAccountId() == by.Actor.AccountID {
		act = authz.Write
	}
	reads := d.WAL.ReviewReads()
	return d.decide(ctx, by, repoID, act, func(context.Context, manifest.Snapshot) ([]string, error) {
		return nil, nil
	}, func(snap manifest.Snapshot, _ []string) (wal.ReviewReceipt, error) {
		return d.WAL.WithdrawWithReads(ctx, by.Actor, repoID, snap, on.Marker, r, reads)
	})
}

func (c Caller) check() error {
	if !ulid.Valid(c.Actor.AccountID) || !authn.IsHuman(c.Actor.Subject) {
		return ErrNoAccount
	}
	if c.Authorize == nil {
		return errors.New("decide: nothing authorizes the caller")
	}
	return nil
}

func checkTarget(repoID string, on Target, ids ...string) error {
	for _, id := range ids {
		if !ulid.Valid(id) {
			return fmt.Errorf("%w: an ID isn't a ULID", ErrInvalid)
		}
	}
	if on.RepositoryID != repoID {
		return ErrOtherRepository
	}
	return nil
}

// decide runs attempts until one doesn't lose its CAS. prepare returns the commits
// that commit needs on the same snapshot.
func (d Decider) decide(ctx context.Context, by Caller, repoID string, act authz.Action, prepare func(context.Context, manifest.Snapshot) ([]string, error), commit func(manifest.Snapshot, []string) (wal.ReviewReceipt, error)) (wal.ReviewReceipt, error) { //nolint:revive // argument-limit: the caller, the repository and the two steps of a decision.
	start := time.Now()
	for retries := 0; ; retries++ {
		snap, commits, err := d.prepare(ctx, by, repoID, act, prepare)
		if err != nil {
			// Not retried, because Authorize can return any error, also ErrConflict.
			return wal.ReviewReceipt{}, err
		}

		// The writer has deadlines of its own.
		got, err := commit(snap, commits)
		if !errors.Is(err, wal.ErrConflict) || retries == maxRetries || time.Since(start) >= retryWindow {
			return got, err
		}
	}
}

// prepare reads the current manifest and runs fn on it, and authorizes the caller
// before and after that.
func (d Decider) prepare(ctx context.Context, by Caller, repoID string, act authz.Action, fn func(context.Context, manifest.Snapshot) ([]string, error)) (manifest.Snapshot, []string, error) {
	ctx, cancel := context.WithTimeout(ctx, prepareTimeout)
	defer cancel()
	if err := by.authorize(ctx, act); err != nil {
		return manifest.Snapshot{}, nil, err
	}
	snap, err := d.Guard.Read(ctx, repoID)
	if err != nil {
		return manifest.Snapshot{}, nil, err
	}
	commits, err := fn(ctx, snap)
	if err != nil {
		return manifest.Snapshot{}, nil, err
	}

	// Git can have taken most of prepareTimeout, so the first answer is old.
	if err := by.authorize(ctx, act); err != nil {
		return manifest.Snapshot{}, nil, err
	}
	err = ctx.Err()

	// A timer ends the context, and it can run late.
	if deadline, _ := ctx.Deadline(); err == nil && !time.Now().Before(deadline) {
		err = context.DeadlineExceeded
	}
	if err != nil {
		return manifest.Snapshot{}, nil, fmt.Errorf("decide: prepare the commit: %w", err)
	}
	return snap, commits, nil
}

// proposed returns the proposed commits of the version that r names. It returns none
// if the index of snap has a receipt under r's operation ID, because the writer then
// answers from it, and the branches can have moved or be gone.
func (d Decider) proposed(ctx context.Context, accountID, repoID, marker string, snap manifest.Snapshot, r *margitv1.Approve, reads *wal.ReviewReads) ([]string, error) { //nolint:revive // argument-limit: the request, the snapshot and the reads its attempts share.
	if err := d.WAL.CheckReview(repoID, snap.Manifest, marker); err != nil {
		return nil, err
	}
	key, err := reviewindex.AccountOperationKey(accountID, r.GetOperationId())
	if err != nil {
		return nil, err
	}
	_, found, err := reads.Lookup(ctx, repoID, snap.Manifest, key)
	if err != nil {
		return nil, fmt.Errorf("decide: look up the receipt: %w", err)
	}
	if found {
		return nil, nil
	}

	// The writer compares r with the registration and refuses a stale version, also
	// one whose branches moved back. This check keeps git from running on commits that
	// the repository may lack.
	if tip(snap.Manifest, r.GetSourceRef()) != r.GetSourceOid() {
		return nil, refused("the source branch isn't at the source commit")
	}
	if tip(snap.Manifest, r.GetTargetRef()) != r.GetTargetOid() {
		return nil, refused("the target branch isn't at the target commit")
	}

	// As for a registration, the cache can hold a newer manifest than snap. It still
	// has both commits, and the CAS on snap then fails.
	var commits []string
	err = d.Cache.Read(ctx, repoID, snap, func(ctx context.Context, gitDir string, cached manifest.Snapshot) error {
		list := func() error {
			// The registration holds the merge base that counts.
			var err error
			_, commits, err = push.Proposed(ctx, d.Git, gitDir, cached.Manifest, r.GetSourceOid(), r.GetTargetOid())
			return err
		}
		if d.Slot == nil {
			return list()
		}
		return d.Slot(ctx, list)
	})
	if errors.Is(err, push.ErrRefused) {
		return nil, refused(fmt.Sprintf("the version has more than %d proposed commits", wal.MaxIntroduced))
	}
	if err != nil {
		// If the deadline kills git, err holds only the signal.
		return nil, fmt.Errorf("decide: list the proposed commits: %w", errors.Join(ctx.Err(), err))
	}
	return commits, nil
}

func refused(reason string) error {
	return fmt.Errorf("%w: %s", reviewindex.ErrApprovalRefused, reason)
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
