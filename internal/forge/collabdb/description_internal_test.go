package collabdb

import (
	"database/sql"
	"testing"
)

// An existing pull request gets an empty description, and nothing else changes.
func TestUpgradeAddsDescription(t *testing.T) {
	db := newDatabase(t)
	ctx := t.Context()
	old := schema[:9]
	wantErr(t, "create version 9", old.create(ctx, db), nil)
	p, v := newPull(testPull, testVersion)
	wantErr(t, "populate", old.run(ctx, db, false, func(tx *sql.Tx) error { return insertPull(t, tx, p, v) }), nil)

	const pulls = `
SELECT (to_jsonb(p) - '{description,description_revision,description_edited_at,org,repo}'::text[])::text
FROM margit_collaboration.pull_requests p`
	before := query[string](t, db, pulls)
	wantErr(t, "Migrate", Migrate(ctx, db), nil)
	wantErr(t, "Check", Check(ctx, db), nil)
	wantErr(t, "version 9 build after", old.verify(ctx, db), ErrIncompatible)
	if after := query[string](t, db, pulls); after != before {
		t.Errorf("pull request changed from %s to %s", before, after)
	}
	if !query[bool](t, db, `
SELECT description = '' AND description_revision = 1 AND description_edited_at IS NULL FROM margit_collaboration.pull_requests`) {
		t.Error("the description isn't empty at revision 1")
	}

	const update = `UPDATE margit_collaboration.pull_requests SET `
	for _, set := range []string{
		`description_revision = 0`, `description_revision = 2`, `description_edited_at = now()`, `description = NULL`,
	} {
		if _, err := db.ExecContext(ctx, update+set); err == nil {
			t.Errorf("%s: no error", set)
		}
	}
	exec(t, db, update+`description_revision = 2, description_edited_at = now()`)
}
