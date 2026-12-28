package pulls_test

import (
	"database/sql"
	"regexp"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
)

// pendingIndexCond matches a scan of the partial index that is limited to the client and
// starts at the cursor. EXPLAIN can print the columns with or without the table alias.
var pendingIndexCond = regexp.MustCompile(`automatic_version_requests_pending_idx.*\n(?:.*\n)?\s*Index Cond: ` +
	`.*\((?:r\.)?forge_client_id = .*\(ROW\((?:r\.)?repository_id, (?:r\.)?pull_request_id, (?:r\.)?version_id\) < ROW\(`)

// insertAutomaticHistory gives each of 1,000 pull requests in two repositories 20 finished
// requests of forge-1, and every hundredth also a pending one of forge-2.
func insertAutomaticHistory(t *testing.T, db *sql.DB) {
	t.Helper()
	exec(t, db, `
BEGIN;
INSERT INTO margit_collaboration.pull_requests
	(repository_id, id, opener_account_id, opener_subject, title, current_version_id)
SELECT CASE WHEN p <= 500 THEN '`+repo+`' ELSE '`+otherRepo+`' END, '01JP' || lpad(p::text, 22, '0'), '`+alice+`',
	'oidc-0123456789abcdef0123456789abcdef:alice', 'History', '01JV' || lpad((p * 100)::text, 22, '0')
FROM generate_series(1, 1000) AS p;
INSERT INTO margit_collaboration.pull_request_versions
	(repository_id, pull_request_id, id, author_account_id, author_subject,
	 source_ref, target_ref, source_oid, target_oid, merge_base_oid)
SELECT repository_id, id, current_version_id, opener_account_id, opener_subject,
	'refs/heads/topic', 'refs/heads/main', repeat('1', 40), repeat('2', 40), repeat('2', 40)
FROM margit_collaboration.pull_requests;
INSERT INTO margit_collaboration.automatic_version_requests
	(repository_id, pull_request_id, version_id, previous_version_id, source_seq, org, repo, marker, forge_client_id, state)
SELECT CASE WHEN p <= 500 THEN '`+repo+`' ELSE '`+otherRepo+`' END, '01JP' || lpad(p::text, 22, '0'), '01JV' || lpad((p * 100 + s)::text, 22, '0'),
	'01JV' || lpad((p * 100)::text, 22, '0'), s + 1, 'acme', 'app', 'initial-01JM0000000000000000000000',
	CASE WHEN s = 21 THEN 'forge-2' ELSE 'forge-1' END,
	CASE WHEN s = 21 THEN 'pending' WHEN s % 2 = 0 THEN 'published' ELSE 'ended' END
FROM generate_series(1, 1000) AS p, generate_series(1, 21) AS s
WHERE s <= 20 OR p % 100 = 0;
COMMIT;`)
}

// explainPendingAutomatic runs the query of a poll for forge-1 with the EXPLAIN options and
// returns the plan.
func explainPendingAutomatic(t *testing.T, db *sql.DB, options string, cursor [3]string, limit int) string {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), "EXPLAIN ("+options+") "+pulls.SelectPendingAutomatic,
		"forge-1", cursor[0], cursor[1], cursor[2], limit)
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
	return plan.String()
}

// With a long history of requests that left no entries in the partial index, the planner
// chooses that index by itself, and a poll reads no published or ended request and none of
// another client. That also holds for a poll that finds nothing.
func TestPendingAutomaticRequestsHistory(t *testing.T) {
	db, _ := newDatabase(t)
	insertAutomaticHistory(t, db)

	check := func(name string, want int) {
		t.Helper()
		exec(t, db, `ANALYZE margit_collaboration.pull_requests, margit_collaboration.automatic_version_requests`)
		if reqs, _ := mustPendingAutomatic(t, db, pulls.AutomaticCursor{}, 100); len(reqs) != want {
			t.Errorf("%s: got %d requests, want %d", name, len(reqs), want)
		}
		for page, cursor := range map[string][3]string{
			"first page":           {"~", "", ""},
			"page in both":         {otherRepo, "01JP0000000000000000000700", "01JV0000000000000000070001"},
			"page in the last one": {repo, "01JP0000000000000000000500", "01JV0000000000000000050001"},
		} {
			got := explainPendingAutomatic(t, db, "ANALYZE, COSTS OFF, TIMING OFF, SUMMARY OFF", cursor, 3)
			if !pendingIndexCond.MatchString(got) || strings.Contains(got, "Rows Removed by Filter") {
				t.Errorf("%s, %s: got plan\n%s", name, page, got)
			}
		}
	}
	check("nothing pending", 0)

	exec(t, db, `
UPDATE margit_collaboration.automatic_version_requests SET state = 'pending'
WHERE source_seq = 2 AND pull_request_id LIKE '%00'`)
	check("some pending", 10)
}

// After 20,000 pending requests end, a poll finds none of them, before a vacuum and after
// it. Their entries can remain in the partial index, and the planner can prefer another plan,
// so the test only logs the plans.
func TestPendingAutomaticRequestsAllEnd(t *testing.T) {
	db, _ := newDatabase(t)

	// Autovacuum could otherwise run before the first poll.
	exec(t, db, `ALTER TABLE margit_collaboration.automatic_version_requests SET (autovacuum_enabled = false)`)
	insertAutomaticHistory(t, db)
	setAll := func(state string) {
		t.Helper()
		res, err := db.ExecContext(t.Context(), `
UPDATE margit_collaboration.automatic_version_requests SET state = $1 WHERE forge_client_id = 'forge-1'`, state)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := res.RowsAffected(); err != nil || n != 20000 {
			t.Fatalf("set %s: got %d rows, %v, want 20000", state, n, err)
		}
	}
	poll := func(name string, want int) {
		t.Helper()
		reqs, next := mustPendingAutomatic(t, db, pulls.AutomaticCursor{}, 100)
		if len(reqs) != want || (next == pulls.AutomaticCursor{}) != (want == 0) {
			t.Errorf("%s: got %d requests, cursor %+v, want %d requests", name, len(reqs), next, want)
		}
	}
	logPlan := func(name string) {
		t.Helper()
		t.Logf("%s:\n%s", name, explainPendingAutomatic(t, db, "ANALYZE, BUFFERS", [3]string{"~", "", ""}, 100))
	}

	// checkPending counts the pending rows of both clients without the query of a poll.
	checkPending := func(name string, want1, want2 int) {
		t.Helper()
		var got1, got2 int
		if err := db.QueryRowContext(t.Context(), `
SELECT count(*) FILTER (WHERE forge_client_id = 'forge-1'), count(*) FILTER (WHERE forge_client_id = 'forge-2')
FROM margit_collaboration.automatic_version_requests WHERE state = 'pending'`).Scan(&got1, &got2); err != nil {
			t.Fatal(err)
		}
		if got1 != want1 || got2 != want2 {
			t.Errorf("%s: got %d pending rows of forge-1 and %d of forge-2, want %d and %d", name, got1, got2, want1, want2)
		}
	}

	setAll("pending")
	checkPending("all pending", 20000, 10)
	exec(t, db, `ANALYZE margit_collaboration.pull_requests, margit_collaboration.automatic_version_requests`)
	poll("all pending", 100)

	// The poll comes before the logged plan, because a scan can mark dead entries for later
	// ones to skip.
	setAll("ended")
	poll("before the vacuum", 0)
	logPlan("before the vacuum")

	exec(t, db, `VACUUM (ANALYZE) margit_collaboration.automatic_version_requests`)
	poll("after the vacuum", 0)
	logPlan("after the vacuum")

	// The count comes last, because its scan can mark dead entries too.
	checkPending("after the vacuum", 0, 10)
}
