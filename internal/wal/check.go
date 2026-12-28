package wal

import (
	"context"
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Field numbers on the way from Entry to the result in its ReportCheck.
const (
	reportCheckField = 27
	checkResultField = 2
)

// checkReportCheck returns an error unless r makes a valid check result record
// and its reporter is the actor of e. It doesn't check that the repository has
// the commit or that the actor may report.
func checkReportCheck(e *margitv1.Entry, r *margitv1.ReportCheck) error {
	c := r.GetResult()
	if _, err := reviewindex.CheckResultRecord(r.GetCommit(), e.GetSeq(), c); err != nil {
		return err
	}
	switch {
	case c.GetReporterSubject() != e.GetActor():
		return errors.New("the reporter isn't the entry's actor")
	case c.GetTokenId() != e.GetActorTokenId():
		return errors.New("the token isn't the one of the entry's actor")
	case e.GetActorAccountId() != "":
		return errors.New("the reporter has a human account")
	}
	return nil
}

// checkStoredReport returns an error if a check result in the encoded entry b
// has a state that decoding would cut to 32 bits, or if the report or its result
// has another wire type. Decoding would hide each of these.
func checkStoredReport(b []byte) error {
	return eachValue(b, reviewindex.CheckStoredState, reportCheckField, checkResultField)
}

// MaxOptionalChecks is how many results of checks that no rule requires a commit can
// have before a report may add no more of them. See
// docs/adr/0098-required-status-checks.md.
const MaxOptionalChecks = 100

var (
	// ErrReportConflict means that the current result of the check isn't the one that
	// the report replaces, or has the ID of the report and other values. It doesn't wrap
	// ErrConflict, because no retry of the report can commit.
	ErrReportConflict = errors.New("wal: check report conflicts with the current result")

	// ErrTooManyChecks means that the commit has MaxOptionalChecks results or more of
	// checks that no rule requires, and the report would add another one.
	ErrTooManyChecks = errors.New("wal: too many optional check results for the commit")
)

// CheckReport is what a service account reports about one commit. The account and its
// token aren't in it, because they come from authentication.
type CheckReport struct {
	Commit, Context string
	State           margitv1.CheckState

	// ID is the ULID that the client chose for the report.
	ID string

	// After is the Seq of the result that the report replaces, or 0 for none.
	After uint64

	Description, TargetURL string
}

// Validate returns an error unless every value of r and the reporter a have the right
// form. It leaves out After, because one that no result can have is a conflict.
func (r CheckReport) Validate(a Actor) error {
	r.After = 0
	_, err := reviewindex.CheckResultRecord(r.Commit, 2, r.result(a))
	return err
}

func (r CheckReport) result(a Actor) *margitv1.ReviewCheckResult {
	return &margitv1.ReviewCheckResult{
		Context: r.Context, State: r.State, Id: r.ID, After: r.After, Description: r.Description, TargetUrl: r.TargetURL,
		ReporterSubject: a.Subject, TokenId: a.TokenID,
	}
}

// CheckResult is a result in the review index, with the sequence of the commit that
// recorded it.
type CheckResult struct {
	Seq    uint64
	Result *margitv1.ReviewCheckResult
}

// ReportCheck commits the report r by a on top of snap. One CAS writes the entry and
// makes r the current result of a for the check and the commit. marker is the one that
// the request names.
//
// If the current result has the ID of r, ReportCheck writes nothing. It returns that
// result if the report has the same values, and ErrReportConflict otherwise. The token
// isn't one of the values, so a client can repeat a report with a renewed token, and
// the result keeps the first one. A report whose After isn't the Seq of the current
// result gives ErrReportConflict too.
//
// The caller has checked that a is a service account that may report, that the request
// names repoID and that the repository has the commit. It looks for a repeated report
// with RecordedCheck before it refuses one for a missing commit.
//
// A report that adds a result past MaxOptionalChecks gives ErrTooManyChecks, unless a
// rule in snap requires the check from a. One that would grow the manifest past
// MaxManifestSize gives ErrManifestTooLarge and uploads nothing. That says nothing
// about another call for the same report.
//
// It never retries. ErrConflict means that this call committed nothing and never will,
// so the caller checks everything again and calls it on a newer snapshot. After
// ErrUnknownOutcome the report can be recorded or still appear. The same report can be
// sent again, and is a new one if the first never landed. reads are those of all lookups and calls for this report.
func (w *Writer) ReportCheck(ctx context.Context, a Actor, repoID string, snap manifest.Snapshot, marker string, r CheckReport, reads *ReviewReads) (CheckResult, error) { //nolint:revive // argument-limit: as ApproveWithReads.
	if err := checkVersion(repoID, snap); err != nil {
		return CheckResult{}, err
	}
	pctx, cancel := context.WithTimeout(ctx, CommitTimeout)
	defer cancel()
	current, recorded, err := w.RecordedCheck(pctx, a, repoID, snap.Manifest, marker, r, reads)
	if err != nil || recorded {
		return current, err
	}

	// Without a current result, After is 0, and the report adds one.
	if r.After == 0 {
		if err := checkRoom(pctx, reads, repoID, snap.Manifest, a, r); err != nil {
			return CheckResult{}, err
		}
	}
	next, err := nextManifest(snap.Manifest)
	if err != nil {
		return CheckResult{}, err
	}
	result := r.result(a)
	e := &margitv1.Entry{Body: &margitv1.Entry_ReportCheck{ReportCheck: &margitv1.ReportCheck{Commit: r.Commit, Result: result}}}
	if _, err := w.commitEntry(ctx, a, repoID, snap, next, w.now(), e, &reads.reviewReads); err != nil {
		return CheckResult{}, err
	}
	return CheckResult{Seq: e.GetSeq(), Result: result}, nil
}

// RecordedCheck compares the report r by a with the current result in the index of m,
// the manifest of repoID from the guard. It returns that result and true if it is r
// itself, and false if r may replace it. Otherwise it returns ErrReportConflict. It
// first checks the markers and that the index is complete, and writes nothing.
func (w *Writer) RecordedCheck(ctx context.Context, a Actor, repoID string, m *margitv1.Manifest, marker string, r CheckReport, reads *ReviewReads) (CheckResult, bool, error) { //nolint:revive // argument-limit: as ReportCheck.
	// As in decide, the entry could otherwise commit without its record.
	if err := w.CheckReview(repoID, m, marker); err != nil {
		return CheckResult{}, false, fmt.Errorf("wal: report a check in %s: %w", repoID, err)
	}
	key, err := reviewindex.CheckResultKey(r.Commit, r.Context, a.Subject)
	if err != nil {
		return CheckResult{}, false, err
	}
	rec, found, err := reads.Lookup(ctx, repoID, m, key)
	if err != nil {
		return CheckResult{}, false, fmt.Errorf("wal: look up the check result: %w", err)
	}
	if !found {
		if r.After != 0 {
			return CheckResult{}, false, fmt.Errorf("%w: it replaces seq %d, and there is no result", ErrReportConflict, r.After)
		}
		return CheckResult{}, false, nil
	}

	// An invalid result isn't an absent one.
	current, err := reviewindex.DecodeCheckResult(rec)
	if err != nil {
		return CheckResult{}, false, fmt.Errorf("wal: look up the check result: %w", err)
	}
	if current.GetId() == r.ID {
		want := r.result(a)
		want.TokenId = current.GetTokenId()
		if !proto.Equal(current, want) {
			return CheckResult{}, false, fmt.Errorf("%w: its ID was used with other values", ErrReportConflict)
		}
		return CheckResult{Seq: rec.Seq, Result: current}, true, nil
	}
	if rec.Seq != r.After {
		return CheckResult{}, false, fmt.Errorf("%w: it replaces seq %d, and the current result is at %d", ErrReportConflict, r.After, rec.Seq)
	}
	return CheckResult{}, false, nil
}

// checkRoom returns ErrTooManyChecks if r would add an optional result to a commit that
// has no room for one. The index of m has no result yet for the check and a.
//
// It stops at the optional result that leaves no room. A policy requires a bounded number
// of checks, so the results that it reads are bounded too, however many the commit has.
func checkRoom(ctx context.Context, reads *ReviewReads, repoID string, m *margitv1.Manifest, a Actor, r CheckReport) error { //nolint:revive // argument-limit: the arguments of Lookup with the report.
	type pair struct{ context, reporter string }
	required := map[pair]bool{}
	for _, rule := range m.GetRefPolicy().GetRules() {
		for _, c := range rule.GetRequiredChecks() {
			required[pair{c.GetContext(), c.GetReporter()}] = true
		}
	}
	if required[pair{r.Context, a.Subject}] {
		return nil
	}
	optional := 0
	page := CheckPages{tree: reviewTree(repoID, m), commit: r.Commit, limit: checkPageSize}
	for more := true; more; {
		var results []CheckResult
		var err error
		if results, more, err = page.read(ctx, reads); err != nil {
			return err
		}
		for _, c := range results {
			if required[pair{c.Result.GetContext(), c.Result.GetReporterSubject()}] {
				continue
			}
			if optional++; optional == MaxOptionalChecks {
				return ErrTooManyChecks
			}
		}
	}
	return nil
}

// checkPageSize is how many results one call of CheckPages.Next returns at most, unless
// Resume sets a lower limit.
const checkPageSize = 100

// CheckPages reads the current check results of one commit in parts, because their number
// has no fixed limit. All parts come from the manifest that CheckResults got, also if a
// newer one commits meanwhile. It isn't safe for concurrent use.
type CheckPages struct {
	w      *Writer
	tree   reviewindex.Tree
	commit string
	limit  int
	after  []byte // The key that Next goes on behind.
	last   []byte // The key of the last result returned.
	done   bool
}

// CheckResults returns the pages of the current check results of a commit in the index of
// m, the manifest of repoID from the guard. The caller doesn't change m while it reads
// them. A commit without results has one empty page, also if the repository lacks the
// commit.
//
// The pod's marker and the one in m must be the same and the index complete, or it
// gives ErrReviewUnavailable. No request has to name the marker, because a reporter
// reads it with the results. An invalid commit gives reviewindex.ErrKey. It sends no
// request.
func (w *Writer) CheckResults(repoID string, m *margitv1.Manifest, commit string) (*CheckPages, error) {
	if err := w.CheckReview(repoID, m, m.GetReview().GetMarker()); err != nil {
		return nil, fmt.Errorf("wal: read the checks of %s: %w", repoID, err)
	}
	if !reviewindex.ValidCommit(commit) {
		return nil, fmt.Errorf("%w: commit", reviewindex.ErrKey)
	}
	return &CheckPages{w: w, tree: reviewTree(repoID, m), commit: commit, limit: checkPageSize}, nil
}

// Resume makes Next go on behind the result with the key after, with up to limit results,
// from 1 to 100, in each call. A nil after starts at the first result. A key that no result
// of the commit can have gives reviewindex.ErrKey.
//
// The pages are parts of one list only if after came from Last on a manifest with the
// same seq, which the caller checks.
func (p *CheckPages) Resume(after []byte, limit int) error {
	if limit < 1 || limit > checkPageSize {
		return fmt.Errorf("wal: page of %d check results", limit)
	}
	if after != nil && !reviewindex.IsCheckResultKey(p.commit, after) {
		return fmt.Errorf("%w: not a check result of the commit", reviewindex.ErrKey)
	}
	p.after, p.last, p.limit, p.done = after, nil, limit, false
	return nil
}

// Last returns the key of the last result that Next returned, or nil if it has returned
// none since Resume.
func (p *CheckPages) Last() []byte { return p.last }

// Next returns up to 100 more results, or the limit of Resume, in the order of the index, and whether others
// follow. The caller has all results only once none follow. The memory and the requests of
// one call don't depend on how many results the commit has. ctx bounds the requests.
//
// One result that can't be read refuses its whole page. The error says nothing about the
// results, and the next call reads the same page again.
func (p *CheckPages) Next(ctx context.Context) (results []CheckResult, more bool, err error) {
	// New reads for each page, because they keep the nodes they read.
	return p.read(ctx, p.w.ReviewReads())
}

func (p *CheckPages) read(ctx context.Context, reads *ReviewReads) (results []CheckResult, more bool, err error) {
	if p.done {
		return nil, false, nil
	}
	records, more, err := reviewindex.CheckResults(ctx, reads, p.tree, p.commit, p.after, p.limit)
	if err != nil {
		return nil, false, fmt.Errorf("wal: list the check results: %w", err)
	}
	results = make([]CheckResult, len(records))
	for i, rec := range records {
		c, err := reviewindex.DecodeCheckResult(rec)
		if err != nil {
			return nil, false, fmt.Errorf("wal: list the check results: %w", err)
		}
		results[i] = CheckResult{Seq: rec.Seq, Result: c}
	}
	if len(records) > 0 {
		p.last = records[len(records)-1].Key
		p.after = p.last
	}
	p.done = !more
	return results, more, nil
}
