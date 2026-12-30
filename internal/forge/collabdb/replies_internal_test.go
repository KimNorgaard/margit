package collabdb

import (
	"database/sql"
	"errors"
	"testing"
)

// replyRow is a comment. A nil parent means that it isn't a reply.
type replyRow struct{ repo, pull, version, id, parent any }

func addReply(t *testing.T, db *sql.DB, r replyRow) error {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `
INSERT INTO margit_collaboration.pull_request_comments
	(repository_id, pull_request_id, version_id, id, author_account_id, author_subject, body, parent_id)
VALUES ($1, $2, $3, $4, $5, $6, 'Why?', $7)`, r.repo, r.pull, r.version, r.id, testAccount, []byte(testIssuer+"bob"), r.parent)
	return err
}

// Comments and keys from version 5 stay as they were, and the build that wrote
// them refuses the new schema, so it can't show a reply as a comment of its own.
func TestUpgradeKeepsComments(t *testing.T) {
	db := newDatabase(t)
	ctx := t.Context()
	old := schema[:5]
	wantErr(t, "create version 5", old.create(ctx, db), nil)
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
SELECT repository_id, author_account_id, 'key-1', decode(repeat('0a', 48), 'hex'), pull_request_id, version_id, id
FROM margit_collaboration.pull_request_comments`)

	const rows = `
SELECT concat((SELECT (to_jsonb(c) - '{parent_id,position_path,position_side,position_line}'::text[])::text FROM margit_collaboration.pull_request_comments c),
	(SELECT (` + keyBeforeApproval + ` - '{listing_operation,listing_expires_at,listing_subject,assignment_operation,assignment_account_id,assignment_subject,registration_pull_request_id,registration_version_id,merge_operation_id}'::text[])::text FROM margit_collaboration.idempotency_keys k))`
	before := query[string](t, db, rows)
	wantErr(t, "Read before", Read(ctx, db, noQuery), ErrOutdated)
	wantErr(t, "Write before", Write(ctx, db, noQuery), ErrOutdated)
	wantErr(t, "Migrate", Migrate(ctx, db), nil)
	wantErr(t, "Check after", Check(ctx, db), nil)
	wantErr(t, "version 5 read after", old.run(ctx, db, true, noQuery), ErrIncompatible)
	wantErr(t, "version 5 write after", old.run(ctx, db, false, noQuery), ErrIncompatible)
	if after := query[string](t, db, rows); after != before {
		t.Errorf("comment and key changed from %s to %s", before, after)
	}
	if !query[bool](t, db, `SELECT parent_id IS NULL FROM margit_collaboration.pull_request_comments`) {
		t.Error("the old comment has a parent")
	}
	wantErr(t, "reply to the old comment",
		addReply(t, db, replyRow{testRepo, testPull, testVersion, "01JC0000000000000000000001", "01JC0000000000000000000000"}), nil)
}

func TestReplyConstraints(t *testing.T) {
	db := bootstrapped(t)
	const (
		otherRepo    = "01JR0000000000000000000001"
		otherPull    = "01JP0000000000000000000001"
		nextVersion  = "01JV0000000000000000000001"
		otherVersion = "01JV0000000000000000000002"
		parent       = "01JC0000000000000000000000"
		reply        = "01JC0000000000000000000001"
		foreignKey   = "pull_request_comments_parent_fkey"
	)

	// The other repository has the same pull request and version IDs, so only the
	// repository ID tells the two comments apart.
	first, firstV := newPull(testPull, testVersion)
	_, nextV := newPull(testPull, nextVersion)
	other, otherV := newPull(otherPull, otherVersion)
	foreign, foreignV := newPull(testPull, testVersion)
	foreign.repo, foreignV.repo = otherRepo, otherRepo
	wantErr(t, "open", Write(t.Context(), db, func(tx *sql.Tx) error {
		return errors.Join(insertPull(t, tx, first, firstV), insertVersion(t, tx, nextV),
			insertPull(t, tx, other, otherV), insertPull(t, tx, foreign, foreignV))
	}), nil)
	wantErr(t, "comment", addReply(t, db, replyRow{testRepo, testPull, testVersion, parent, nil}), nil)

	for name, tc := range map[string]struct {
		repo, pull, version, parent, want string
	}{
		"other repository":              {otherRepo, testPull, testVersion, parent, foreignKey},
		"other pull request":            {testRepo, otherPull, otherVersion, parent, foreignKey},
		"other version of the same one": {testRepo, testPull, nextVersion, parent, foreignKey},
		"unknown parent":                {testRepo, testPull, testVersion, "01JC0000000000000000000009", foreignKey},
		"empty parent":                  {testRepo, testPull, testVersion, "", foreignKey},
		"itself":                        {testRepo, testPull, testVersion, reply, "pull_request_comments_parent_check"},
	} {
		wantViolation(t, name, addReply(t, db, replyRow{tc.repo, tc.pull, tc.version, reply, tc.parent}), tc.want)
	}
	wantErr(t, "reply", addReply(t, db, replyRow{testRepo, testPull, testVersion, reply, parent}), nil)
}
