package pulls_test

import (
	"database/sql"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
)

func ends(t *testing.T, db *sql.DB, req pulls.AutomaticRequest, e pulls.AutomaticEvidence) func() error {
	t.Helper()
	return func() error { return pulls.EndAutomaticRequest(t.Context(), db, req, e) }
}

func superseded() pulls.AutomaticEvidence { return pulls.AutomaticEvidence{Refusal: "superseded"} }

// unmoved is a report that the source of version last moved at seq, before storage
// registered the version.
func unmoved(pull, version string, seq uint64) pulls.AutomaticEvidence {
	return pulls.AutomaticEvidence{Current: pulls.SourceReport{
		Version: pulls.VersionRef{RepositoryID: repo, PullRequestID: pull, VersionID: version},
		Marker:  marker, ForgeClientID: "forge-1", Unmoved: true, SourceSeq: seq,
	}}
}

// wantEnded checks that end succeeds and changes only the state of the pending request
// with the lowest sequence.
func wantEnded(t *testing.T, db *sql.DB, name string, end func() error) {
	t.Helper()
	before := publicationRows(t, db)
	if err := end(); err != nil {
		t.Errorf("%s: %v", name, err)
	}
	if got, want := publicationRows(t, db), strings.Replace(before, ",pending,", ",ended,", 1); got != want || got == before {
		t.Errorf("%s: the rows changed from %s to %s", name, before, got)
	}
}

// A closed or merged pull request ends its request without evidence, and an open one
// keeps it.
func TestEndAutomaticRequestFinalState(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	req := mustReserveAutomatic(t, db, sourceMove(pr.ID, pr.Version.ID, 7))
	mustReserveAutomatic(t, db, sourceMove(pr.ID, pr.Version.ID, 8))
	end := ends(t, db, req, pulls.AutomaticEvidence{})
	wantUnpublished(t, db, "open", end, pulls.ErrStillPending)
	for _, state := range []string{"closed", "merged"} {
		setState(t, db, state)
		wantEnded(t, db, state, end)
		wantRepeated(t, db, state+", again", end)
		setRequestState(t, db, req, "pending")
	}
}

// Only the code superseded is final. After every other answer the same request can still
// be claimed.
func TestEndAutomaticRequestRefusal(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	m := sourceMove(pr.ID, pr.Version.ID, 7)
	req := mustReserveAutomatic(t, db, m)
	for _, code := range []string{
		"", "manifest_too_large", "source_seq_ahead", "registration_conflict", "registration_refused", "not_registered",
		"outcome_unknown", "invalid_forge_client", "Superseded", "superseded ",
	} {
		wantUnpublished(t, db, "refusal "+code, ends(t, db, req, pulls.AutomaticEvidence{Refusal: code}), pulls.ErrStillPending)
	}
	wantClaim(t, db, "after the refusals", m, req)

	end := ends(t, db, req, superseded())
	wantEnded(t, db, "superseded", end)
	wantRepeated(t, db, "again", end)
	wantRepeated(t, db, "again without evidence", ends(t, db, req, pulls.AutomaticEvidence{}))
	makeDue(t, db)
	wantUnpublished(t, db, "claim", claims(t, db, m), pulls.ErrNotPending)
	wantUnpublished(t, db, "publication", publishesAutomatic(t, db, m, req), pulls.ErrNotPending)
	wantNoRequest(t, db, "reservation", m, pulls.ErrNotPending)

	next := sourceMove(pr.ID, pr.Version.ID, 8)
	wantClaim(t, db, "next move", next, mustReserveAutomatic(t, db, next))
}

// A person's version ends the request only if storage reports that it was registered
// after the move.
func TestEndAutomaticRequestCovered(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*pulls.SourceReport)
		want   error
	}{
		"same move":  {func(*pulls.SourceReport) {}, nil},
		"later move": {func(r *pulls.SourceReport) { r.SourceSeq = math.MaxUint64 }, nil},

		// Storage made the report before the move.
		"earlier move": {func(r *pulls.SourceReport) { r.SourceSeq-- }, pulls.ErrStillPending},
		"no move":      {func(r *pulls.SourceReport) { r.SourceSeq = 0 }, pulls.ErrStillPending},

		"moved since":       {func(r *pulls.SourceReport) { r.Unmoved = false }, pulls.ErrStillPending},
		"moved since again": {func(r *pulls.SourceReport) { r.Unmoved, r.SourceSeq = false, 9 }, pulls.ErrStillPending},

		"other repository":   {func(r *pulls.SourceReport) { r.Version.RepositoryID = otherRepo }, pulls.ErrMismatch},
		"other pull request": {func(r *pulls.SourceReport) { r.Version.PullRequestID = alice }, pulls.ErrMismatch},
		"unknown version":    {func(r *pulls.SourceReport) { r.Version.VersionID = alice }, pulls.ErrNotFound},
		"no version":         {func(r *pulls.SourceReport) { r.Version.VersionID = "" }, pulls.ErrNotFound},
		"other marker":       {func(r *pulls.SourceReport) { r.Marker = "initial-01JM0000000000000000000001" }, pulls.ErrOtherMarker},
		"other client":       {func(r *pulls.SourceReport) { r.ForgeClientID = "forge-2" }, pulls.ErrOtherClient},
	} {
		t.Run(name, func(t *testing.T) {
			db, _ := newDatabase(t)
			pr := mustOpenRegistered(t, db)
			req := mustReserveAutomatic(t, db, sourceMove(pr.ID, pr.Version.ID, 7))
			a := refreshes(t, db, refreshing(pr))
			current := mustPublish(t, a, answer(a.mustStart(t)))
			e := unmoved(pr.ID, current.Version.ID, 7)
			tt.change(&e.Current)
			end := ends(t, db, req, e)
			if tt.want != nil {
				wantUnpublished(t, db, name, end, tt.want)
				return
			}
			wantEnded(t, db, name, end)
			wantRepeated(t, db, "again", end)
		})
	}
}

// Two requests are pending for one pull request, and the version for the later move is
// published. It ends the earlier request and stays as it is.
func TestEndAutomaticRequestCoveredByAutomatic(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	req := mustReserveAutomatic(t, db, sourceMove(pr.ID, pr.Version.ID, 7))
	later := sourceMove(pr.ID, pr.Version.ID, 9)
	laterReq := mustReserveAutomatic(t, db, later)
	if err := publishesAutomatic(t, db, later, laterReq)(); err != nil {
		t.Fatal(err)
	}
	e := unmoved(pr.ID, laterReq.VersionID, 9)
	wantEnded(t, db, "earlier request", ends(t, db, req, e))
	wantUnpublished(t, db, "published request", ends(t, db, laterReq, e), pulls.ErrNotPending)
	wantAutomaticCurrent(t, db, pr, laterReq)
}

// Storage registers the version for move 7, but its reply is lost. The version for move 9
// is published, and the source branch is deleted before the next report. The published
// version alone ends the first request then, unless it has another marker or the pull
// request has two openings.
func TestEndAutomaticRequestBranchDeleted(t *testing.T) {
	const otherMarker = "initial-01JM0000000000000000000001"
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	m := sourceMove(pr.ID, pr.Version.ID, 7)
	req := mustReserveAutomatic(t, db, m)
	wantClaim(t, db, "send without a reply", m, req)

	published := sourceMove(pr.ID, pr.Version.ID, 9)
	publishedReq := mustReserveAutomatic(t, db, published)
	if err := publishesAutomatic(t, db, published, publishedReq)(); err != nil {
		t.Fatal(err)
	}
	deletion := mustReserveAutomatic(t, db, sourceMove(pr.ID, publishedReq.VersionID, 10))

	moved := unmoved(pr.ID, publishedReq.VersionID, 10)
	moved.Current.Unmoved = false
	end := ends(t, db, req, moved)

	const setRequestMarker = `UPDATE margit_collaboration.automatic_version_requests SET marker = $1 WHERE version_id = $2`
	exec(t, db, setRequestMarker, otherMarker, publishedReq.VersionID)
	wantUnpublished(t, db, "version requested with another marker", end, pulls.ErrStillPending)
	exec(t, db, setRequestMarker, marker, publishedReq.VersionID)

	const setOpeningMarker = `UPDATE margit_collaboration.pull_request_registrations SET marker = $1`
	exec(t, db, setOpeningMarker, otherMarker)
	wantUnpublished(t, db, "opening with another marker", end, pulls.ErrStillPending)
	exec(t, db, setOpeningMarker, marker)

	addOpening(t, db, pr.Version.ID)
	wantUnpublished(t, db, "two openings", end, pulls.ErrStillPending)
	exec(t, db, setOpeningMarker, marker)
	wantUnpublished(t, db, "two openings with one marker", end, pulls.ErrStillPending)
	exec(t, db, `DELETE FROM margit_collaboration.pull_request_registrations WHERE version_id <> $1`, pr.Version.ID)

	exec(t, db, setRequestMarker, otherMarker, req.VersionID)
	stale := req
	stale.Marker = otherMarker
	wantUnpublished(t, db, "request with another marker", ends(t, db, stale, moved), pulls.ErrStillPending)
	exec(t, db, setRequestMarker, marker, req.VersionID)

	wantUnpublished(t, db, "move after the version", ends(t, db, deletion, moved), pulls.ErrStillPending)
	setState(t, db, "merging")
	wantUnpublished(t, db, "merging", end, pulls.ErrMerging)
	setState(t, db, "open")

	wantEnded(t, db, "branch deleted", end)
	wantRepeated(t, db, "again", end)
	setRequestState(t, db, req, "pending")
	wantEnded(t, db, "no report", ends(t, db, req, pulls.AutomaticEvidence{}))
	wantAutomaticCurrent(t, db, pr, publishedReq)
}

// The version for move 9 is published, a person refreshes before the request for move 7
// ends, and the source moves again. The replaced automatic version still ends that
// request. The person's version alone never does.
func TestEndAutomaticRequestReplacedAutomatic(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	req := mustReserveAutomatic(t, db, sourceMove(pr.ID, pr.Version.ID, 7))
	published := sourceMove(pr.ID, pr.Version.ID, 9)
	publishedReq := mustReserveAutomatic(t, db, published)
	if err := publishesAutomatic(t, db, published, publishedReq)(); err != nil {
		t.Fatal(err)
	}
	a := refreshes(t, db, refreshing(mustGet(t, db, pr.ID)))
	got := answer(a.mustStart(t))
	got.FirstVersionId = pr.Version.ID
	current := mustPublish(t, a, got)
	later := mustReserveAutomatic(t, db, sourceMove(pr.ID, current.Version.ID, 10))

	moved := unmoved(pr.ID, current.Version.ID, 10)
	moved.Current.Unmoved = false
	end := ends(t, db, req, moved)

	for _, state := range []string{"pending", "ended"} {
		setRequestState(t, db, publishedReq, state)
		wantUnpublished(t, db, "later request "+state, end, pulls.ErrStillPending)
	}
	setRequestState(t, db, publishedReq, "published")

	// A person's version in place of the automatic one contradicts the request.
	exec(t, db, `
UPDATE margit_collaboration.pull_request_versions v
SET automatic_source_seq = NULL, author_account_id = f.author_account_id, author_subject = f.author_subject
FROM margit_collaboration.pull_request_versions f
WHERE v.id = $1 AND f.id = $2`, publishedReq.VersionID, pr.Version.ID)
	wantUnpublished(t, db, "version without the move", end, pulls.ErrStillPending)
	exec(t, db, `
UPDATE margit_collaboration.pull_request_versions
SET automatic_source_seq = 9, author_account_id = NULL, author_subject = NULL
WHERE id = $1`, publishedReq.VersionID)

	// So does a person's registration under the same ID, whatever its state.
	exec(t, db, `
INSERT INTO margit_collaboration.pull_request_registrations
	(repository_id, pull_request_id, version_id, author_account_id, author_subject,
	 source_ref, target_ref, source_oid, target_oid, merge_base_oid, expected_version_id, marker)
SELECT repository_id, pull_request_id, $1, author_account_id, author_subject,
	source_ref, target_ref, source_oid, target_oid, merge_base_oid, version_id, marker
FROM margit_collaboration.pull_request_registrations WHERE version_id = $2`, publishedReq.VersionID, pr.Version.ID)
	for _, state := range []string{"pending", "published", "superseded", "refused"} {
		exec(t, db, `UPDATE margit_collaboration.pull_request_registrations SET state = $1 WHERE version_id = $2`, state, publishedReq.VersionID)
		wantUnpublished(t, db, "version of both kinds, "+state, end, pulls.ErrStillPending)
	}
	exec(t, db, `DELETE FROM margit_collaboration.pull_request_registrations WHERE version_id = $1`, publishedReq.VersionID)

	wantUnpublished(t, db, "move after the automatic version", ends(t, db, later, moved), pulls.ErrStillPending)

	r := request()
	r.IdempotencyKey = "key-2"
	b := opens(t, db, r)
	other := mustPublish(t, b, answer(b.mustStart(t)))
	otherReq := mustReserveAutomatic(t, db, sourceMove(other.ID, other.Version.ID, 8))
	wantUnpublished(t, db, "other pull request", ends(t, db, otherReq, pulls.AutomaticEvidence{}), pulls.ErrStillPending)

	wantEnded(t, db, "refreshed since", end)
	wantRepeated(t, db, "again", end)
	setRequestState(t, db, req, "pending")
	wantEnded(t, db, "no report", ends(t, db, req, pulls.AutomaticEvidence{}))
	if after := mustGet(t, db, pr.ID); after != current {
		t.Errorf("the pull request changed from %+v to %+v", current, after)
	}
}

// The search for a later version starts at the move of the request and needs no sort, so
// it stops at the first match.
func TestEndAutomaticRequestIndex(t *testing.T) {
	db, _ := newDatabase(t)
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()

	// The tables are empty, so the planner would prefer a scan and a sort. It still has
	// to sort if the index doesn't give the order.
	if _, err := tx.ExecContext(t.Context(), `
SET LOCAL enable_seqscan = off; SET LOCAL enable_bitmapscan = off; SET LOCAL enable_sort = off`); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.QueryContext(t.Context(), "EXPLAIN (COSTS OFF) "+pulls.SelectCoveringAutomatic, repo, alice, marker, "7")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line + "\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	_, scan, found := strings.Cut(plan.String(), "Index Scan using automatic_version_requests_move_key")
	_, cond, _ := strings.Cut(scan, "Index Cond: ")
	cond, _, _ = strings.Cut(cond, "\n")
	if !found || !strings.Contains(cond, "source_seq > ") || strings.Contains(plan.String(), "Sort") {
		t.Errorf("got plan\n%s", plan.String())
	}
}

// Evidence that was right when storage gave it says nothing about a version that is no
// longer current, or contradicts what the request was made from.
func TestEndAutomaticRequestStaleEvidence(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	req := mustReserveAutomatic(t, db, sourceMove(pr.ID, pr.Version.ID, 7))
	wantUnpublished(t, db, "version from before the move", ends(t, db, req, unmoved(pr.ID, pr.Version.ID, 7)), nil)

	a := refreshes(t, db, refreshing(pr))
	second := mustPublish(t, a, answer(a.mustStart(t)))
	r := refreshing(second)
	r.IdempotencyKey = "refresh-again"
	b := refreshes(t, db, r)
	got := answer(b.mustStart(t))
	got.FirstVersionId = pr.Version.ID
	third := mustPublish(t, b, got)
	wantUnpublished(t, db, "replaced version", ends(t, db, req, unmoved(pr.ID, second.Version.ID, 7)), pulls.ErrStale)

	exec(t, db, `UPDATE margit_collaboration.pull_request_registrations SET state = 'pending' WHERE version_id = $1`, third.Version.ID)
	end := ends(t, db, req, unmoved(pr.ID, third.Version.ID, 7))
	wantUnpublished(t, db, "unregistered version", end, pulls.ErrUnregistered)
	exec(t, db, `UPDATE margit_collaboration.pull_request_registrations SET state = 'published'`)
	wantEnded(t, db, "current version", end)
}

// The evidence has to be about exactly the recorded request, also if the pull request is
// closed.
func TestEndAutomaticRequestOtherRequest(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	req := mustReserveAutomatic(t, db, sourceMove(pr.ID, pr.Version.ID, 7))
	other := mustReserveAutomatic(t, db, sourceMove(pr.ID, pr.Version.ID, 8))
	for _, state := range []string{"open", "closed"} {
		setState(t, db, state)
		for name, tt := range map[string]struct {
			change func(*pulls.AutomaticRequest)
			want   error
		}{
			"repository":       {func(r *pulls.AutomaticRequest) { r.RepositoryID = otherRepo }, pulls.ErrNotFound},
			"pull request":     {func(r *pulls.AutomaticRequest) { r.PullRequestID = alice }, pulls.ErrNotFound},
			"unknown move":     {func(r *pulls.AutomaticRequest) { r.SourceSeq = 6 }, pulls.ErrNotFound},
			"other move":       {func(r *pulls.AutomaticRequest) { r.SourceSeq = 8 }, pulls.ErrMismatch},
			"version":          {func(r *pulls.AutomaticRequest) { r.VersionID = other.VersionID }, pulls.ErrMismatch},
			"previous version": {func(r *pulls.AutomaticRequest) { r.PreviousVersionID = alice }, pulls.ErrMismatch},
			"org":              {func(r *pulls.AutomaticRequest) { r.Org = "other" }, pulls.ErrMismatch},
			"repo":             {func(r *pulls.AutomaticRequest) { r.Repo = "other" }, pulls.ErrMismatch},
			"marker":           {func(r *pulls.AutomaticRequest) { r.Marker = "initial-01JM0000000000000000000001" }, pulls.ErrMismatch},
			"client":           {func(r *pulls.AutomaticRequest) { r.ForgeClientID = "forge-2" }, pulls.ErrMismatch},
		} {
			changed := req
			tt.change(&changed)
			wantUnpublished(t, db, state+", "+name, ends(t, db, changed, superseded()), tt.want)
		}
	}
}

func TestEndAutomaticRequestPublished(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	m := sourceMove(pr.ID, pr.Version.ID, 7)
	req := mustReserveAutomatic(t, db, m)
	if err := publishesAutomatic(t, db, m, req)(); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"open", "closed", "merged"} {
		setState(t, db, state)
		wantUnpublished(t, db, state, ends(t, db, req, superseded()), pulls.ErrNotPending)
	}
}

// No evidence ends a request during a merge. A canceled merge resumes the request with
// the same wait, and a committed one ends it.
func TestEndAutomaticRequestMerge(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	m := sourceMove(pr.ID, pr.Version.ID, 7)
	req := mustReserveAutomatic(t, db, m)
	a := refreshes(t, db, refreshing(pr))
	current := mustPublish(t, a, answer(a.mustStart(t)))
	m.Version.VersionID = current.Version.ID
	covered := ends(t, db, req, unmoved(pr.ID, current.Version.ID, 7))

	setState(t, db, "merging")
	for name, end := range map[string]func() error{
		"no evidence": ends(t, db, req, pulls.AutomaticEvidence{}), "superseded": ends(t, db, req, superseded()), "covered": covered,
	} {
		wantUnpublished(t, db, "merging, "+name, end, pulls.ErrMerging)
	}
	setState(t, db, "open")
	wantUnpublished(t, db, "canceled", ends(t, db, req, pulls.AutomaticEvidence{}), pulls.ErrStillPending)
	wantClaim(t, db, "canceled", m, req)
	wantEnded(t, db, "canceled, covered", covered)

	setRequestState(t, db, req, "pending")
	setState(t, db, "merged")
	wantEnded(t, db, "merged", ends(t, db, req, pulls.AutomaticEvidence{}))
}

// Ending a request and each other change wait for the same row, once in each order. No
// change by a person fails because of it.
func TestEndAutomaticRequestRacesChange(t *testing.T) {
	type race struct {
		change   func() error
		evidence pulls.AutomaticEvidence

		// late is what the second of the two gets, by which one it is.
		lateEnd, lateChange error

		// firstEnd is what ending gets if it comes first.
		firstEnd error
	}
	for name, prepare := range map[string]func(*testing.T, *sql.DB, pulls.PullRequest, pulls.SourceMove, pulls.AutomaticRequest) race{
		"close": func(t *testing.T, db *sql.DB, pr pulls.PullRequest, _ pulls.SourceMove, _ pulls.AutomaticRequest) race {
			t.Helper()
			closes := changes["close"](t, db, pr)
			return race{change: func() error { return closes(db) }, firstEnd: pulls.ErrStillPending}
		},
		"merge": func(t *testing.T, db *sql.DB, pr pulls.PullRequest, _ pulls.SourceMove, _ pulls.AutomaticRequest) race {
			t.Helper()
			return race{change: func() error { return reserve(t.Context(), db, pr) }, evidence: superseded(), lateEnd: pulls.ErrMerging}
		},
		"publication by a person": func(t *testing.T, db *sql.DB, pr pulls.PullRequest, _ pulls.SourceMove, _ pulls.AutomaticRequest) race {
			t.Helper()
			a := refreshes(t, db, refreshing(pr))
			reg := a.mustStart(t)
			return race{change: func() error {
				_, err := a.publish(answer(reg))
				return err
			}, evidence: unmoved(pr.ID, reg.Version.ID, 7), firstEnd: pulls.ErrNotFound}
		},
		"refresh after the report": func(t *testing.T, db *sql.DB, pr pulls.PullRequest, _ pulls.SourceMove, _ pulls.AutomaticRequest) race {
			t.Helper()
			a := refreshes(t, db, refreshing(pr))
			current := mustPublish(t, a, answer(a.mustStart(t)))
			next := refreshing(current)
			next.IdempotencyKey = "refresh-again"
			return race{change: func() error {
				_, err := pulls.Refresh(t.Context(), db, next)
				return err
			}, evidence: unmoved(pr.ID, current.Version.ID, 7), lateEnd: pulls.ErrStale}
		},
		"claim": func(t *testing.T, db *sql.DB, _ pulls.PullRequest, m pulls.SourceMove, _ pulls.AutomaticRequest) race {
			t.Helper()
			return race{change: claims(t, db, m), evidence: superseded(), lateChange: pulls.ErrNotPending}
		},
		"publication": func(t *testing.T, db *sql.DB, _ pulls.PullRequest, m pulls.SourceMove, req pulls.AutomaticRequest) race {
			t.Helper()
			return race{
				change: publishesAutomatic(t, db, m, req), evidence: superseded(),
				lateEnd: pulls.ErrNotPending, lateChange: pulls.ErrNotPending,
			}
		},
		"another pod": func(t *testing.T, db *sql.DB, _ pulls.PullRequest, _ pulls.SourceMove, req pulls.AutomaticRequest) race {
			t.Helper()
			return race{change: ends(t, db, req, superseded()), evidence: superseded()}
		},
	} {
		for order, changeFirst := range map[string]bool{"change first": true, "end first": false} {
			t.Run(name+", "+order, func(t *testing.T) {
				db, _ := newDatabase(t)
				pr := mustOpenRegistered(t, db)
				m := sourceMove(pr.ID, pr.Version.ID, 7)
				req := mustReserveAutomatic(t, db, m)
				r := prepare(t, db, pr, m, req)
				end := ends(t, db, req, r.evidence)
				lock := holding(t, db, `SELECT FROM margit_collaboration.pull_requests WHERE id = $1 FOR UPDATE`, pr.ID)

				var changeErr, endErr, wantChange, wantEnd error
				if changeFirst {
					wantEnd = r.lateEnd
					changeErr, endErr = inOrderAfter(t, db, lock, r.change, end)
				} else {
					wantChange, wantEnd = r.lateChange, r.firstEnd
					endErr, changeErr = inOrderAfter(t, db, lock, end, r.change)
				}
				if !errors.Is(changeErr, wantChange) || !errors.Is(endErr, wantEnd) {
					t.Errorf("the change got %v and the end %v, want %v and %v", changeErr, endErr, wantChange, wantEnd)
				}
				if ended := strings.Contains(automaticRows(t, db), ",ended,"); ended != (wantEnd == nil) {
					t.Errorf("the request ended: %t, want %t", ended, wantEnd == nil)
				}
			})
		}
	}
}

func TestEndAutomaticRequestLostReply(t *testing.T) {
	db, cfg := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	req := mustReserveAutomatic(t, db, sourceMove(pr.ID, pr.Version.ID, 7))
	faulty, lost := losingCommits(t, cfg)
	if err := ends(t, faulty, req, superseded())(); err == nil {
		t.Error("got no error without a reply to the commit")
	}
	if !lost.Load() {
		t.Fatal("no reply to a commit was dropped")
	}
	if rows := automaticRows(t, db); !strings.Contains(rows, ",ended,") {
		t.Errorf("the request hasn't ended: %s", rows)
	}
	wantRepeated(t, db, "retry", ends(t, db, req, superseded()))
}

// Besides the grants to register, ending a request needs only the two that
// docs/architecture.md names.
func TestEndAutomaticRequestRole(t *testing.T) {
	db, cfg := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	req := mustReserveAutomatic(t, db, sourceMove(pr.ID, pr.Version.ID, 7))
	a := refreshes(t, db, refreshing(pr))
	current := mustPublish(t, a, answer(a.mustStart(t)))
	serve := registeringRole(t, db, cfg)
	var role string
	if err := serve.QueryRowContext(t.Context(), `SELECT current_user`).Scan(&role); err != nil {
		t.Fatal(err)
	}
	end := ends(t, serve, req, unmoved(pr.ID, current.Version.ID, 7))
	for _, grant := range []string{"SELECT", "UPDATE (state)"} {
		wantUnpublished(t, db, "without "+grant, end, nil)
		exec(t, db, "GRANT "+grant+" ON margit_collaboration.automatic_version_requests TO "+role)
	}
	wantEnded(t, db, "granted", end)
}
