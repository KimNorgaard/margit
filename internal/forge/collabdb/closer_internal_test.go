package collabdb

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
)

// closePull sets the state and the closer of testPull.
func closePull(t *testing.T, db *sql.DB, state string, account, subject any) error {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `
UPDATE margit_collaboration.pull_requests SET state = $1, closer_account_id = $2, closer_subject = $3
WHERE repository_id = $4 AND id = $5`, state, account, subject, testRepo, testPull)
	return err
}

// Version 4 doesn't record who closed a pull request, so the upgrade must leave
// the closer unknown.
func TestUpgradeKeepsClosedPullRequests(t *testing.T) {
	db := newDatabase(t)
	ctx := t.Context()
	const closedPull = "01JP0000000000000000000001"
	old := schema[:4]
	wantErr(t, "create version 4", old.create(ctx, db), nil)
	open, openV := newPull(testPull, testVersion)
	closed, closedV := newPull(closedPull, "01JV0000000000000000000001")
	closed.state = "closed"
	wantErr(t, "populate", old.run(ctx, db, false, func(tx *sql.Tx) error {
		return errors.Join(insertPull(t, tx, open, openV), insertPull(t, tx, closed, closedV))
	}), nil)

	const pulls = `
SELECT string_agg((to_jsonb(p) - '{closer_account_id,closer_subject,description,description_revision,description_edited_at,org,repo}'::text[])::text, ', ' ORDER BY id)
FROM margit_collaboration.pull_requests p`
	before := query[string](t, db, pulls)
	wantErr(t, "Check before", Check(ctx, db), ErrOutdated)
	wantErr(t, "Migrate", Migrate(ctx, db), nil)
	wantErr(t, "Check after", Check(ctx, db), nil)
	wantErr(t, "version 4 build after", old.verify(ctx, db), ErrIncompatible)
	if after := query[string](t, db, pulls); after != before {
		t.Errorf("pull requests changed from %s to %s", before, after)
	}
	if n := query[int](t, db, `
SELECT count(*) FROM margit_collaboration.pull_requests
WHERE closer_account_id IS NULL AND closer_subject IS NULL`); n != 2 {
		t.Errorf("%d pull requests without a closer, want 2", n)
	}

	exec(t, db, `UPDATE margit_collaboration.pull_requests SET title = 'Renamed' WHERE id = '`+closedPull+`'`)
	wantErr(t, "close after the upgrade", closePull(t, db, "closed", testAccount, []byte(testIssuer+"bob")), nil)
}

func TestCloserConstraints(t *testing.T) {
	db := bootstrapped(t)
	p, v := newPull(testPull, testVersion)
	wantErr(t, "open", openPull(t, db, p, v), nil)

	const pulls = "pull_requests_"
	subject := []byte(testIssuer + "bob\x00")
	for name, tc := range map[string]struct {
		state            string
		account, subject any
		want             string
	}{
		"account only":      {"closed", testAccount, nil, pulls + "closer_check"},
		"subject only":      {"closed", nil, subject, pulls + "closer_check"},
		"closer while open": {"open", testAccount, subject, pulls + "closer_check"},
		"bad account":       {"closed", "bob", subject, pulls + "closer_account_id_check"},
		"service subject":   {"closed", testAccount, []byte("serviceaccount:" + strings.Repeat("a", 40)), pulls + "closer_subject_check"},
		"empty sub":         {"closed", testAccount, []byte(testIssuer), pulls + "closer_subject_check"},
		"long sub":          {"closed", testAccount, []byte(testIssuer + strings.Repeat("a", 256)), pulls + "closer_subject_check"},
		"key case":          {"closed", testAccount, []byte(strings.Replace(testIssuer, "abcdef", "ABCDEF", 1) + "bob"), pulls + "closer_subject_check"},
		"NUL in key":        {"closed", testAccount, []byte(strings.Replace(testIssuer, "0", "\x00", 1) + "bob"), pulls + "closer_subject_check"},
	} {
		wantViolation(t, name, closePull(t, db, tc.state, tc.account, tc.subject), tc.want)
	}

	wantErr(t, "close", closePull(t, db, "closed", testAccount, subject), nil)
	if got := query[string](t, db, `SELECT closer_account_id FROM margit_collaboration.pull_requests`); got != testAccount {
		t.Errorf("closer account %q, want %q", got, testAccount)
	}
	if got := query[[]byte](t, db, `SELECT closer_subject FROM margit_collaboration.pull_requests`); string(got) != string(subject) {
		t.Errorf("closer subject %q, want %q", got, subject)
	}
}
