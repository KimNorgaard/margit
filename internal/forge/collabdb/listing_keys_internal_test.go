package collabdb

import (
	"database/sql"
	"testing"
)

const insertKey = `
INSERT INTO margit_collaboration.idempotency_keys
	(repository_id, account_id, idempotency_key, request_digest, pull_request_id, version_id, comment_id,
	 listing_operation, listing_expires_at, listing_subject)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::text::timestamptz, $10)`

// A retry of a request from before the upgrade needs its key, digest and result.
func TestUpgradeKeepsIdempotencyKeys(t *testing.T) {
	db := newDatabase(t)
	ctx := t.Context()
	old := schema[:7]
	wantErr(t, "create version 7", old.create(ctx, db), nil)
	exec(t, db, addReviewer)
	p, v := newPull(testPull, testVersion)
	wantErr(t, "populate", old.run(ctx, db, false, func(tx *sql.Tx) error {
		return insertPull(t, tx, p, v)
	}), nil)
	exec(t, db, `
INSERT INTO margit_collaboration.pull_request_comments
	(repository_id, pull_request_id, version_id, id, author_account_id, author_subject, body)
SELECT repository_id, pull_request_id, id, '01JC0000000000000000000000', author_account_id, author_subject, 'Why?'
FROM margit_collaboration.pull_request_versions;
INSERT INTO margit_collaboration.idempotency_keys
	(repository_id, account_id, idempotency_key, request_digest, pull_request_id, version_id, comment_id)
SELECT repository_id, pull_request_id, 'key-1', decode(repeat('0a', 48), 'hex'), pull_request_id, id, NULL
FROM margit_collaboration.pull_request_versions
UNION ALL
SELECT repository_id, pull_request_id, 'key-2', decode(repeat('0b', 48), 'hex'), pull_request_id, version_id, id
FROM margit_collaboration.pull_request_comments`)
	wantErr(t, "list", addListing(t, db, listingRow{testRepo, testReviewer, []byte(testIssuer + "bob"), testExpiry}), nil)

	const rows = `
SELECT concat(
	(SELECT string_agg(concat_ws(' ', repository_id, account_id, idempotency_key, encode(request_digest, 'hex'),
		pull_request_id, version_id, coalesce(comment_id, 'none')), ', ' ORDER BY idempotency_key)
	 FROM margit_collaboration.idempotency_keys),
	(SELECT l::text FROM margit_collaboration.reviewer_listings l))`
	before := query[string](t, db, rows)
	wantErr(t, "Migrate", Migrate(ctx, db), nil)
	wantErr(t, "Check", Check(ctx, db), nil)
	wantErr(t, "version 7 write after", old.run(ctx, db, false, noQuery), ErrIncompatible)
	if after := query[string](t, db, rows); after != before {
		t.Errorf("rows changed from %s to %s", before, after)
	}
	if n := query[int](t, db, `
SELECT count(*) FROM margit_collaboration.idempotency_keys
WHERE num_nonnulls(listing_operation, listing_expires_at, listing_subject) > 0`); n != 0 {
		t.Errorf("the upgrade marked %d keys as listings", n)
	}
}

func TestListingKeyConstraints(t *testing.T) {
	db := bootstrapped(t)
	const (
		keys        = "idempotency_keys_"
		testComment = "01JC0000000000000000000000"
	)
	p, v := newPull(testPull, testVersion)
	wantErr(t, "open", openPull(t, db, p, v), nil)

	type row struct{ repo, key, pull, version, comment, operation, expires, subject any }
	add := func(r row) error {
		_, err := db.ExecContext(t.Context(), insertKey,
			r.repo, testAccount, r.key, make([]byte, 48), r.pull, r.version, r.comment, r.operation, r.expires, r.subject)
		return err
	}
	subject := []byte(testIssuer + "bob\x00")
	list := row{repo: testRepo, key: "list", operation: "list", expires: testExpiry, subject: subject}
	withdraw := row{repo: testRepo, key: "withdraw", operation: "withdraw", subject: subject}
	pull := row{repo: testRepo, key: "pull", pull: testPull, version: testVersion}
	for name, tc := range map[string]struct {
		row    row
		change func(*row)
		want   string
	}{
		"list without an expiry":       {list, func(r *row) { r.expires = nil }, keys + "result_check"},
		"list without an end":          {list, func(r *row) { r.expires = "infinity" }, keys + "listing_expires_at_check"},
		"list without a start":         {list, func(r *row) { r.expires = "-infinity" }, keys + "listing_expires_at_check"},
		"list without a subject":       {list, func(r *row) { r.subject = nil }, keys + "result_check"},
		"list with a pull request":     {list, func(r *row) { r.pull, r.version = testPull, testVersion }, keys + "result_check"},
		"list with a comment":          {list, func(r *row) { r.comment = testComment }, keys + "result_check"},
		"withdraw with an expiry":      {withdraw, func(r *row) { r.expires = testExpiry }, keys + "result_check"},
		"withdraw without a subject":   {withdraw, func(r *row) { r.subject = nil }, keys + "result_check"},
		"unknown operation":            {withdraw, func(r *row) { r.operation = "remove" }, keys + "listing_operation_check"},
		"malformed repository":         {withdraw, func(r *row) { r.repo = "acme/app" }, keys + "repository_id_check"},
		"pull request with an expiry":  {pull, func(r *row) { r.expires = testExpiry }, keys + "result_check"},
		"pull request with a subject":  {pull, func(r *row) { r.subject = subject }, keys + "result_check"},
		"pull request without version": {pull, func(r *row) { r.version = nil }, keys + "result_check"},
	} {
		r := tc.row
		tc.change(&r)
		wantViolation(t, name, add(r), tc.want)
	}
	for name, bad := range badSubjects {
		r := withdraw
		r.subject = bad
		wantViolation(t, "subject: "+name, add(r), keys+"listing_subject_check")
	}
	for _, r := range []row{list, withdraw, pull} {
		wantErr(t, "valid key", add(r), nil)
		r.key = "list"
		wantViolation(t, "key of the listing", add(r), keys+"pkey")
	}
}
