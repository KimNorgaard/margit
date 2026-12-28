package collabdb

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
)

type listingRow struct{ repo, account, subject, expires any }

func addListing(t *testing.T, db *sql.DB, r listingRow) error {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `
INSERT INTO margit_collaboration.reviewer_listings (repository_id, account_id, acting_subject, expires_at)
VALUES ($1, $2, $3, $4::text::timestamptz)`, r.repo, r.account, r.subject, r.expires)
	return err
}

type assignmentRow struct{ repo, pull, account, assigner, subject any }

func addAssignment(t *testing.T, db *sql.DB, r assignmentRow) error {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `
INSERT INTO margit_collaboration.reviewer_assignments
	(repository_id, pull_request_id, account_id, assigner_account_id, assigner_subject)
VALUES ($1, $2, $3, $4, $5)`, r.repo, r.pull, r.account, r.assigner, r.subject)
	return err
}

const (
	testReviewer = "01JF0000000000000000000001"
	testExpiry   = "2027-01-24 12:00:00+00"
	addReviewer  = `INSERT INTO margit_collaboration.profiles (account_id, handle) VALUES ('` + testReviewer + `', 'bob')`
)

func TestUpgradeAddsReviewers(t *testing.T) {
	db := newDatabase(t)
	ctx := t.Context()
	old := schema[:6]
	wantErr(t, "create version 6", old.create(ctx, db), nil)
	exec(t, db, addReviewer)
	p, v := newPull(testPull, testVersion)
	wantErr(t, "populate", old.run(ctx, db, false, func(tx *sql.Tx) error {
		return insertPull(t, tx, p, v)
	}), nil)

	const rows = `
SELECT concat((SELECT p::text FROM margit_collaboration.profiles p),
	(SELECT (to_jsonb(p) - '{description,description_revision,description_edited_at,org,repo}'::text[])::text FROM margit_collaboration.pull_requests p),
	(SELECT (to_jsonb(v) - 'automatic_source_seq')::text FROM margit_collaboration.pull_request_versions v))`
	before := query[string](t, db, rows)
	wantErr(t, "Read before", Read(ctx, db, noQuery), ErrOutdated)
	wantErr(t, "Write before", Write(ctx, db, noQuery), ErrOutdated)
	wantErr(t, "Migrate", Migrate(ctx, db), nil)
	wantErr(t, "Check after", Check(ctx, db), nil)
	wantErr(t, "version 6 read after", old.run(ctx, db, true, noQuery), ErrIncompatible)
	wantErr(t, "version 6 write after", old.run(ctx, db, false, noQuery), ErrIncompatible)
	if after := query[string](t, db, rows); after != before {
		t.Errorf("rows changed from %s to %s", before, after)
	}
	if n := query[int](t, db, `
SELECT (SELECT count(*) FROM margit_collaboration.reviewer_listings)
	+ (SELECT count(*) FROM margit_collaboration.reviewer_assignments)`); n != 0 {
		t.Errorf("the upgrade made %d listings and assignments", n)
	}

	subject := []byte(testIssuer + "bob")
	wantErr(t, "list an old profile", addListing(t, db, listingRow{testRepo, testReviewer, subject, testExpiry}), nil)
	wantErr(t, "assign on an old pull request",
		addAssignment(t, db, assignmentRow{testRepo, testPull, testReviewer, testAccount, subject}), nil)
}

// badSubjects are values that no human's subject has.
var badSubjects = map[string]any{
	"service":    []byte("serviceaccount:" + strings.Repeat("a", 40)),
	"empty sub":  []byte(testIssuer),
	"long sub":   []byte(testIssuer + strings.Repeat("a", 256)),
	"key case":   []byte(strings.Replace(testIssuer, "abcdef", "ABCDEF", 1) + "bob"),
	"NUL in key": []byte(strings.Replace(testIssuer, "0", "\x00", 1) + "bob"),
}

func TestListingConstraints(t *testing.T) {
	db := bootstrapped(t)
	exec(t, db, addReviewer)
	const table = "reviewer_listings_"
	valid := listingRow{testRepo, testReviewer, []byte(testIssuer + "bob\x00"), testExpiry}
	for name, tc := range map[string]struct {
		change func(*listingRow)
		want   string // the constraint, or the column for NOT NULL
	}{
		"bad repository":  {func(r *listingRow) { r.repo = "acme/app" }, table + "repository_id_check"},
		"null repository": {func(r *listingRow) { r.repo = nil }, "repository_id"},
		"no profile":      {func(r *listingRow) { r.account = testAccount }, table + "profile_fkey"},
		"null account":    {func(r *listingRow) { r.account = nil }, "account_id"},
		"null subject":    {func(r *listingRow) { r.subject = nil }, "acting_subject"},
		"null expiry":     {func(r *listingRow) { r.expires = nil }, "expires_at"},
		"no end":          {func(r *listingRow) { r.expires = "infinity" }, table + "expires_at_check"},
	} {
		r := valid
		tc.change(&r)
		wantViolation(t, name, addListing(t, db, r), tc.want)
	}
	for name, subject := range badSubjects {
		r := valid
		r.subject = subject
		wantViolation(t, "subject: "+name, addListing(t, db, r), table+"acting_subject_check")
	}

	wantErr(t, "list", addListing(t, db, valid), nil)
	wantViolation(t, "list twice", addListing(t, db, valid), table+"pkey")
	valid.repo = "01JR0000000000000000000001"
	wantErr(t, "list in another repository", addListing(t, db, valid), nil)
}

func TestAssignmentConstraints(t *testing.T) {
	db := bootstrapped(t)
	exec(t, db, addReviewer)
	const (
		table     = "reviewer_assignments_"
		otherRepo = "01JR0000000000000000000001"
		otherPull = "01JP0000000000000000000001"
	)
	p, v := newPull(testPull, testVersion)
	foreign, foreignV := newPull(otherPull, testVersion)
	foreign.repo, foreignV.repo = otherRepo, otherRepo
	wantErr(t, "open", Write(t.Context(), db, func(tx *sql.Tx) error {
		return errors.Join(insertPull(t, tx, p, v), insertPull(t, tx, foreign, foreignV))
	}), nil)

	// The assigner has no profile.
	valid := assignmentRow{testRepo, testPull, testReviewer, testAccount, []byte(testIssuer + "alice\x00")}
	for name, tc := range map[string]struct {
		change func(*assignmentRow)
		want   string
	}{
		"other repository":            {func(r *assignmentRow) { r.repo = otherRepo }, table + "pull_request_fkey"},
		"pull request of another one": {func(r *assignmentRow) { r.pull = otherPull }, table + "pull_request_fkey"},
		"null repository":             {func(r *assignmentRow) { r.repo = nil }, "repository_id"},
		"null pull request":           {func(r *assignmentRow) { r.pull = nil }, "pull_request_id"},
		"reviewer without a profile":  {func(r *assignmentRow) { r.account = testAccount }, table + "profile_fkey"},
		"null reviewer":               {func(r *assignmentRow) { r.account = nil }, "account_id"},
		"bad assigner":                {func(r *assignmentRow) { r.assigner = "alice" }, table + "assigner_account_id_check"},
		"null assigner":               {func(r *assignmentRow) { r.assigner = nil }, "assigner_account_id"},
		"null subject":                {func(r *assignmentRow) { r.subject = nil }, "assigner_subject"},
	} {
		r := valid
		tc.change(&r)
		wantViolation(t, name, addAssignment(t, db, r), tc.want)
	}
	for name, subject := range badSubjects {
		r := valid
		r.subject = subject
		wantViolation(t, "subject: "+name, addAssignment(t, db, r), table+"assigner_subject_check")
	}
	wantErr(t, "assign", addAssignment(t, db, valid), nil)
	wantViolation(t, "assign twice", addAssignment(t, db, valid), table+"pkey")
}

// Withdrawal, a refresh and a changed handle must not remove an assignment.
func TestAssignmentStays(t *testing.T) {
	db := bootstrapped(t)
	ctx := t.Context()
	exec(t, db, addReviewer)
	p, v := newPull(testPull, testVersion)
	wantErr(t, "open", openPull(t, db, p, v), nil)
	subject := []byte(testIssuer + "bob")
	wantErr(t, "list", addListing(t, db, listingRow{testRepo, testReviewer, subject, testExpiry}), nil)
	wantErr(t, "assign", addAssignment(t, db, assignmentRow{testRepo, testPull, testReviewer, testAccount, subject}), nil)

	const nextVersion = "01JV0000000000000000000001"
	_, next := newPull(testPull, nextVersion)
	wantErr(t, "refresh", Write(ctx, db, func(tx *sql.Tx) error {
		if err := insertVersion(t, tx, next); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE margit_collaboration.pull_requests SET current_version_id = $1`, nextVersion)
		return err
	}), nil)
	exec(t, db, `DELETE FROM margit_collaboration.reviewer_listings`)
	exec(t, db, `UPDATE margit_collaboration.profiles SET handle = 'robert'`)

	if got := query[string](t, db, `
SELECT handle FROM margit_collaboration.reviewer_assignments JOIN margit_collaboration.profiles USING (account_id)`); got != "robert" {
		t.Errorf("assigned %q, want robert", got)
	}
}
