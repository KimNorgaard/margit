package collabdb

import (
	"database/sql"
	"testing"
)

// Compare a key across upgrades without the four columns added in version 16.
const keyBeforeApproval = `(to_jsonb(k) - '{approval_operation_id,approval_subject,approval_marker,approval_withdrawal_seq}'::text[])`

func TestUpgradeKeepsPositions(t *testing.T) {
	db := newDatabase(t)
	ctx := t.Context()
	old := schema[:15]
	wantErr(t, "create version 15", old.create(ctx, db), nil)
	p, v := newPull(testPull, testVersion)
	wantErr(t, "open", old.run(ctx, db, false, func(tx *sql.Tx) error { return insertPull(t, tx, p, v) }), nil)
	exec(t, db, `
INSERT INTO margit_collaboration.pull_request_comments
	(repository_id, pull_request_id, version_id, id, author_account_id, author_subject, body,
	 position_path, position_side, position_line)
SELECT repository_id, pull_request_id, id, '01JC0000000000000000000000', author_account_id, author_subject, 'Why?',
	decode('ff', 'hex'), 'old', 1
FROM margit_collaboration.pull_request_versions;
INSERT INTO margit_collaboration.idempotency_keys
	(repository_id, account_id, idempotency_key, request_digest, pull_request_id, version_id, comment_id)
SELECT repository_id, author_account_id, id, decode(repeat('0a', 48), 'hex'), pull_request_id, version_id, id
FROM margit_collaboration.pull_request_comments`)
	const rows = `
SELECT concat(c::text, ` + keyBeforeApproval + `::text,
	(SELECT string_agg(m::text, ' ' ORDER BY version) FROM margit_collaboration.schema_migrations m WHERE version <= 15))
FROM margit_collaboration.pull_request_comments c CROSS JOIN margit_collaboration.idempotency_keys k`
	before := query[string](t, db, rows)
	wantErr(t, "read before", Read(ctx, db, noQuery), ErrOutdated)
	wantErr(t, "write before", Write(ctx, db, noQuery), ErrOutdated)
	wantErr(t, "migrate", Migrate(ctx, db), nil)
	wantErr(t, "check", Check(ctx, db), nil)
	wantErr(t, "version 15 read after", old.run(ctx, db, true, noQuery), ErrIncompatible)
	wantErr(t, "version 15 write after", old.run(ctx, db, false, noQuery), ErrIncompatible)
	if after := query[string](t, db, rows); after != before {
		t.Errorf("rows changed from %s to %s", before, after)
	}
	if n := query[int](t, db, `
SELECT num_nonnulls(approval_operation_id, approval_subject, approval_marker, approval_withdrawal_seq)
FROM margit_collaboration.idempotency_keys`); n != 0 {
		t.Errorf("got %d approval values on a comment key", n)
	}
}

func TestApprovalKeyConstraints(t *testing.T) {
	db := bootstrapped(t)
	p, v := newPull(testPull, testVersion)
	wantErr(t, "open", openPull(t, db, p, v), nil)
	const comment = "01JC0000000000000000000000"
	wantErr(t, "comment", addReply(t, db, replyRow{testRepo, testPull, testVersion, comment, nil}), nil)
	add := func(key, account string) error {
		_, err := db.ExecContext(t.Context(), `
INSERT INTO margit_collaboration.idempotency_keys
	(repository_id, account_id, idempotency_key, request_digest, pull_request_id, version_id,
	 approval_operation_id, approval_subject, approval_marker, approval_withdrawal_seq)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 0)`,
			testRepo, account, key, make([]byte, 48), testPull, testVersion, testOperation, []byte(testIssuer+"bob\x00"), testMarker)
		return err
	}
	wantErr(t, "approval", add("approve", testReviewer), nil)
	const keys = "idempotency_keys_"
	wantViolation(t, "another key for the operation", add("again", testReviewer), keys+"approval_operation_key")

	for assignment, constraint := range map[string]string{
		"approval_operation_id = NULL":                       "approval_check",
		"approval_subject = NULL":                            "approval_check",
		"approval_marker = NULL":                             "approval_check",
		"approval_withdrawal_seq = NULL":                     "approval_check",
		"pull_request_id = NULL":                             "approval_check",
		"version_id = NULL":                                  "approval_check",
		"comment_id = '" + comment + "'":                     "approval_check",
		"version_id = '" + testOperation + "'":               "version_fkey",
		"merge_operation_id = '" + testOperation + "'":       "result_check",
		"approval_operation_id = 'bad'":                      "approval_operation_id_check",
		"approval_subject = 'bob'":                           "approval_subject_check",
		"approval_marker = 'restored-" + testOperation + "'": "approval_marker_check",
		"approval_withdrawal_seq = -1":                       "approval_withdrawal_seq_check",
		"approval_withdrawal_seq = 1":                        "approval_withdrawal_seq_check",
		"approval_withdrawal_seq = 2.5":                      "approval_withdrawal_seq_check",
		"approval_withdrawal_seq = 18446744073709551616":     "approval_withdrawal_seq_check",
	} {
		_, err := db.ExecContext(t.Context(), `UPDATE margit_collaboration.idempotency_keys SET `+assignment)
		wantViolation(t, assignment, err, keys+constraint)
	}
	wantErr(t, "same operation ID for another account", add("approve", testAccount), nil)
	exec(t, db, `UPDATE margit_collaboration.idempotency_keys SET approval_withdrawal_seq = 2;
UPDATE margit_collaboration.idempotency_keys SET approval_withdrawal_seq = 18446744073709551615`)
}
