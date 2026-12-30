package collabdb

import (
	"bytes"
	"database/sql"
	"math"
	"testing"
)

func TestUpgradeKeepsReplies(t *testing.T) {
	db := newDatabase(t)
	ctx := t.Context()
	old := schema[:14]
	wantErr(t, "create version 14", old.create(ctx, db), nil)
	p, v := newPull(testPull, testVersion)
	wantErr(t, "open", old.run(ctx, db, false, func(tx *sql.Tx) error { return insertPull(t, tx, p, v) }), nil)
	const parent = "01JC0000000000000000000000"
	wantErr(t, "comment", addReply(t, db, replyRow{testRepo, testPull, testVersion, parent, nil}), nil)
	wantErr(t, "reply", addReply(t, db, replyRow{testRepo, testPull, testVersion, "01JC0000000000000000000001", parent}), nil)
	exec(t, db, `
INSERT INTO margit_collaboration.idempotency_keys
	(repository_id, account_id, idempotency_key, request_digest, pull_request_id, version_id, comment_id)
SELECT repository_id, author_account_id, id, decode(repeat('0a', 48), 'hex'), pull_request_id, version_id, id
FROM margit_collaboration.pull_request_comments`)

	const rows = `
SELECT concat(
	(SELECT string_agg((to_jsonb(c) - '{position_path,position_side,position_line}'::text[])::text, ' ' ORDER BY id)
	 FROM margit_collaboration.pull_request_comments c),
	(SELECT string_agg(` + keyBeforeApproval + `::text, ' ' ORDER BY comment_id) FROM margit_collaboration.idempotency_keys k),
	(SELECT string_agg(m::text, ' ' ORDER BY version) FROM margit_collaboration.schema_migrations m WHERE version <= 14))`
	before := query[string](t, db, rows)
	wantErr(t, "read before", Read(ctx, db, noQuery), ErrOutdated)
	wantErr(t, "write before", Write(ctx, db, noQuery), ErrOutdated)
	wantErr(t, "migrate", Migrate(ctx, db), nil)
	wantErr(t, "check", Check(ctx, db), nil)
	wantErr(t, "version 14 read after", old.run(ctx, db, true, noQuery), ErrIncompatible)
	wantErr(t, "version 14 write after", old.run(ctx, db, false, noQuery), ErrIncompatible)
	if after := query[string](t, db, rows); after != before {
		t.Errorf("rows changed from %s to %s", before, after)
	}
	if n := query[int](t, db, `
SELECT count(*) FROM margit_collaboration.pull_request_comments
WHERE num_nonnulls(position_path, position_side, position_line) = 0`); n != 2 {
		t.Errorf("got %d comments without positions, want 2", n)
	}
}

func TestCommentPositionConstraints(t *testing.T) {
	db := bootstrapped(t)
	p, v := newPull(testPull, testVersion)
	wantErr(t, "open", openPull(t, db, p, v), nil)
	const parent = "01JC0000000000000000000000"
	wantErr(t, "comment", addReply(t, db, replyRow{testRepo, testPull, testVersion, parent, nil}), nil)
	add := func(id string, path []byte, side, line, replyTo any) error {
		_, err := db.ExecContext(t.Context(), `
INSERT INTO margit_collaboration.pull_request_comments
	(repository_id, pull_request_id, version_id, id, author_account_id, author_subject, body,
	 position_path, position_side, position_line, parent_id)
VALUES ($1, $2, $3, $4, $5, $6, 'Why?', $7, $8, $9, $10)`,
			testRepo, testPull, testVersion, id, testAccount, []byte(testIssuer+"bob"), path, side, line, replyTo)
		return err
	}
	const id = "01JC0000000000000000000001"
	path := []byte{0xff}
	for name, tc := range map[string]struct {
		path               []byte
		side, line, parent any
	}{
		"missing path":  {nil, "old", 1, nil},
		"missing side":  {path, nil, 1, nil},
		"missing line":  {path, "new", nil, nil},
		"only path":     {path, nil, nil, nil},
		"only side":     {nil, "new", nil, nil},
		"only line":     {nil, nil, 1, nil},
		"empty path":    {[]byte{}, "old", 1, nil},
		"long path":     {bytes.Repeat(path, 4097), "old", 1, nil},
		"NUL in path":   {[]byte("a\x00b"), "old", 1, nil},
		"unknown side":  {path, "OLD", 1, nil},
		"zero line":     {path, "new", 0, nil},
		"negative line": {path, "new", -1, nil},
		"reply":         {path, "old", 1, parent},
	} {
		wantViolation(t, name, add(id, tc.path, tc.side, tc.line, tc.parent), "pull_request_comments_position_check")
	}
	wantErr(t, "old side", add(id, path, "old", 1, nil), nil)
	wantErr(t, "new side", add("01JC0000000000000000000002", bytes.Repeat(path, 4096), "new", math.MaxInt32, nil), nil)
	wantErr(t, "reply to line comment", addReply(t, db, replyRow{testRepo, testPull, testVersion, "01JC0000000000000000000003", id}), nil)
}
