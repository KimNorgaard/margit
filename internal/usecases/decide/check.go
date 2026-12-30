package decide

import (
	"context"
	"errors"
	"fmt"

	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/usecases/push"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var (
	// ErrNotServiceAccount means that the caller isn't a service account, and only one
	// can report a check.
	ErrNotServiceAccount = errors.New("decide: the caller isn't a service account")

	// ErrNoCommit means that the repository has no commit with the reported ID.
	ErrNoCommit = errors.New("decide: the repository has no such commit")
)

// ReportCheck makes r the current result of a check for a commit, reported by a service
// account with authz.Check. repoID is the ID of the repository in the request's path.
//
// The same report by the same account returns the recorded result, also with another
// token, for as long as that result is the current one. A malformed value gives
// ErrInvalid. The other outcomes are those of wal.Writer.ReportCheck, but
// wal.ErrConflict comes only after the last retry.
//
// After wal.ErrManifestTooLarge or wal.ErrUnknownOutcome, the client can send the same
// report again. If the first one never landed, that is a new report with any of the
// outcomes above. After wal.ErrReportConflict it has to stop, because a newer run may have
// reported. See docs/adr/0119-check-and-policy-manifest-cap.md.
func (d Decider) ReportCheck(ctx context.Context, by Caller, repoID string, on Target, r wal.CheckReport) (wal.CheckResult, error) {
	switch {
	case !reviewindex.ValidReporter(by.Actor.Subject) || by.Actor.AccountID != "":
		return wal.CheckResult{}, ErrNotServiceAccount
	case !ulid.Valid(by.Actor.TokenID):
		return wal.CheckResult{}, ErrNoIssueTime
	case by.Authorize == nil:
		return wal.CheckResult{}, errors.New("decide: nothing authorizes the caller")
	}
	if err := r.Validate(by.Actor); err != nil {
		return wal.CheckResult{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err := checkTarget(repoID, on); err != nil {
		return wal.CheckResult{}, err
	}

	var got wal.CheckResult
	reads := d.WAL.ReviewReads()
	_, err := d.decide(ctx, by.can(authz.Check), repoID, func(ctx context.Context, snap manifest.Snapshot) ([]string, error) {
		// The writer answers a repeated report from the index, so it needs no git.
		_, recorded, err := d.WAL.RecordedCheck(ctx, by.Actor, repoID, snap.Manifest, on.Marker, r, reads)
		if err != nil || recorded {
			return nil, err
		}
		return nil, d.CheckCommit(ctx, repoID, snap, r.Commit)
	}, func(snap manifest.Snapshot, _ []string) (wal.ReviewReceipt, error) {
		var err error
		got, err = d.WAL.ReportCheck(ctx, by.Actor, repoID, snap, on.Marker, r, reads)
		return wal.ReviewReceipt{}, err
	})
	return got, err
}

// CheckCommit returns ErrNoCommit for an absent object or a non-commit.
// The caller has validated the full ID and bounds the lookup with ctx.
func (d Decider) CheckCommit(ctx context.Context, repoID string, snap manifest.Snapshot, oid string) error {
	var has bool
	err := d.withGit(ctx, repoID, snap, func(ctx context.Context, gitDir string, cached *margitv1.Manifest) error {
		var err error
		has, err = push.HasCommit(ctx, d.Git, gitDir, cached, oid)
		return err
	})
	if err != nil {
		return fmt.Errorf("decide: look up the commit: %w", err)
	}
	if !has {
		return ErrNoCommit
	}
	return nil
}

// Checks are the current check results of a commit. Marker is the one that a report on
// the same manifest has to name, also if there are no results.
type Checks struct {
	Marker string

	// Results are all from the manifest that Checks got. They have no fixed number, so
	// the caller reads them page by page, and has them all only once no more follow.
	Results *wal.CheckPages
}

// Checks returns the current results of commit in m. m is the manifest from Guard that
// the caller's Read was checked against, because a newer one can be private. The caller
// has also refused anyone who isn't signed in. repoID is the ID of the repository in
// the request's path, and requested the one that the request names.
//
// A commit that the repository lacks has no results. The errors are ErrInvalid,
// ErrOtherRepository and those of wal.Writer.CheckResults. A result that can't be read
// gives an error only when its page is read.
func (d Decider) Checks(repoID, requested string, m *margitv1.Manifest, commit string) (Checks, error) {
	if err := checkTarget(repoID, Target{RepositoryID: requested}); err != nil {
		return Checks{}, err
	}
	results, err := d.WAL.CheckResults(repoID, m, commit)
	if errors.Is(err, reviewindex.ErrKey) {
		return Checks{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err != nil {
		return Checks{}, err
	}
	return Checks{Marker: m.GetReview().GetMarker(), Results: results}, nil
}
