package collabdb

import (
	"database/sql"
	"testing"
)

const insertAssignmentKey = `
INSERT INTO margit_collaboration.idempotency_keys
	(repository_id, account_id, idempotency_key, request_digest, pull_request_id, version_id, comment_id,
	 listing_operation, listing_expires_at, listing_subject,
	 assignment_operation, assignment_account_id, assignment_subject)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::text::timestamptz, $10, $11, $12, $13)`

// A retry of any request from before the upgrade needs its key, digest and
// result.
func TestUpgradeKeepsListingKeys(t *testing.T) {
	db := newDatabase(t)
	ctx := t.Context()
	old := schema[:8]
	wantErr(t, "create version 8", old.create(ctx, db), nil)
	exec(t, db, addReviewer)
	p, v := newPull(testPull, testVersion)
	wantErr(t, "populate", old.run(ctx, db, false, func(tx *sql.Tx) error {
		return insertPull(t, tx, p, v)
	}), nil)
	exec(t, db, `
INSERT INTO margit_collaboration.pull_request_comments
	(repository_id, pull_request_id, version_id, id, author_account_id, author_subject, body)
SELECT repository_id, pull_request_id, id, '01JC0000000000000000000000', author_account_id, author_subject, 'Why?'
FROM margit_collaboration.pull_request_versions`)
	subject := []byte(testIssuer + "bob\x00")
	for _, args := range [][]any{
		{"open", testPull, testVersion, nil, nil, nil, nil},
		{"comment", testPull, testVersion, "01JC0000000000000000000000", nil, nil, nil},
		{"list", nil, nil, nil, "list", testExpiry, subject},
		{"withdraw", nil, nil, nil, "withdraw", nil, subject},
	} {
		_, err := db.ExecContext(ctx, insertKey, append([]any{testRepo, testAccount, args[0], make([]byte, 48)}, args[1:]...)...)
		wantErr(t, "insert key", err, nil)
	}
	wantErr(t, "assign", addAssignment(t, db, assignmentRow{testRepo, testPull, testReviewer, testAccount, subject}), nil)

	const rows = `
SELECT concat(
	(SELECT string_agg((` + keyBeforeApproval + ` - '{assignment_operation,assignment_account_id,assignment_subject,registration_pull_request_id,registration_version_id,merge_operation_id}'::text[])::text,
		', ' ORDER BY idempotency_key)
	 FROM margit_collaboration.idempotency_keys k),
	(SELECT a::text FROM margit_collaboration.reviewer_assignments a))`
	before := query[string](t, db, rows)
	wantErr(t, "Check before", Check(ctx, db), ErrOutdated)
	wantErr(t, "Migrate", Migrate(ctx, db), nil)
	wantErr(t, "Check", Check(ctx, db), nil)
	wantErr(t, "version 8 write after", old.run(ctx, db, false, noQuery), ErrIncompatible)
	if after := query[string](t, db, rows); after != before {
		t.Errorf("rows changed from %s to %s", before, after)
	}
	if n := query[int](t, db, `
SELECT count(*) FROM margit_collaboration.idempotency_keys
WHERE num_nonnulls(assignment_operation, assignment_account_id, assignment_subject) = 0`); n != 4 {
		t.Errorf("%d keys without an assignment, want 4", n)
	}
}

func TestAssignmentKeyConstraints(t *testing.T) {
	db := bootstrapped(t)
	const (
		keys        = "idempotency_keys_"
		otherRepo   = "01JR0000000000000000000001"
		testComment = "01JC0000000000000000000000"
	)
	exec(t, db, addReviewer)
	p, v := newPull(testPull, testVersion)
	wantErr(t, "open", openPull(t, db, p, v), nil)

	type row struct {
		repo, key, pull, version, comment any
		listing, expires, listingSubject  any
		assignment, reviewer, subject     any
	}
	add := func(r row) error {
		_, err := db.ExecContext(t.Context(), insertAssignmentKey,
			r.repo, testAccount, r.key, make([]byte, 48), r.pull, r.version, r.comment,
			r.listing, r.expires, r.listingSubject, r.assignment, r.reviewer, r.subject)
		return err
	}
	subject := []byte(testIssuer + "alice\x00")
	assign := row{repo: testRepo, key: "assign", pull: testPull, assignment: "assign", reviewer: testReviewer, subject: subject}
	list := row{repo: testRepo, key: "list", listing: "list", expires: testExpiry, listingSubject: subject}
	withdraw := row{repo: testRepo, key: "withdraw", listing: "withdraw", listingSubject: subject}
	pull := row{repo: testRepo, key: "pull", pull: testPull, version: testVersion}
	for name, tc := range map[string]struct {
		row    row
		change func(*row)
		want   string
	}{
		"no pull request":            {assign, func(r *row) { r.pull = nil }, keys + "result_check"},
		"no reviewer":                {assign, func(r *row) { r.reviewer = nil }, keys + "result_check"},
		"no subject":                 {assign, func(r *row) { r.subject = nil }, keys + "result_check"},
		"with a version":             {assign, func(r *row) { r.version = testVersion }, keys + "result_check"},
		"with a comment":             {assign, func(r *row) { r.comment = testComment }, keys + "result_check"},
		"with a listing":             {assign, func(r *row) { r.listing, r.listingSubject = "withdraw", subject }, keys + "result_check"},
		"with a listing's expiry":    {assign, func(r *row) { r.expires = testExpiry }, keys + "result_check"},
		"with a listing's subject":   {assign, func(r *row) { r.listingSubject = subject }, keys + "result_check"},
		"unknown operation":          {assign, func(r *row) { r.assignment = "list" }, keys + "assignment_operation_check"},
		"reviewer without a profile": {assign, func(r *row) { r.reviewer = testAccount }, keys + "assignment_profile_fkey"},
		"unknown pull request":       {assign, func(r *row) { r.pull = "01JP0000000000000000000001" }, keys + "pull_request_fkey"},
		"other repository":           {assign, func(r *row) { r.repo = otherRepo }, keys + "pull_request_fkey"},
		"listing with a reviewer":    {list, func(r *row) { r.reviewer = testReviewer }, keys + "result_check"},
		"listing with a subject":     {withdraw, func(r *row) { r.subject = subject }, keys + "result_check"},
		"pull with a reviewer":       {pull, func(r *row) { r.reviewer = testReviewer }, keys + "result_check"},
		"pull with a subject":        {pull, func(r *row) { r.subject = subject }, keys + "result_check"},
		"no operation":               {assign, func(r *row) { r.assignment = nil }, keys + "result_check"},
	} {
		r := tc.row
		tc.change(&r)
		wantViolation(t, name, add(r), tc.want)
	}
	for name, bad := range badSubjects {
		r := assign
		r.subject = bad
		wantViolation(t, "subject: "+name, add(r), keys+"assignment_subject_check")
	}

	// Nothing here is assigned, because a key outlives the assignment it records.
	keep, remove := assign, assign
	keep.key, keep.assignment = "keep", "keep"
	remove.key, remove.assignment = "remove", "remove"
	for _, r := range []row{assign, keep, remove, list, withdraw, pull} {
		wantErr(t, "valid key", add(r), nil)
		r.key = "assign"
		wantViolation(t, "key of the assignment", add(r), keys+"pkey")
	}
}
