package pulls_test

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
)

func mustOpenVersions(t *testing.T, db *sql.DB, after pulls.OpenVersionCursor, limit int) ([]pulls.OpenVersion, pulls.OpenVersionCursor) {
	t.Helper()
	versions, next, err := pulls.OpenVersions(t.Context(), db, after, limit)
	if err != nil {
		t.Fatalf("OpenVersions: %v", err)
	}
	return versions, next
}

// openVersionOf is what the list returns for pr with the current version version.
func openVersionOf(pr pulls.PullRequest, version string) pulls.OpenVersion {
	return pulls.OpenVersion{
		Version: pulls.VersionRef{RepositoryID: pr.RepositoryID, PullRequestID: pr.ID, VersionID: version},
		Org:     "acme", Repo: "app", Marker: marker,
	}
}

// byNewest sorts versions in the order of the list.
func byNewest(versions []pulls.OpenVersion) {
	slices.SortFunc(versions, func(a, b pulls.OpenVersion) int {
		return cmp.Or(cmp.Compare(b.Version.RepositoryID, a.Version.RepositoryID),
			cmp.Compare(b.Version.PullRequestID, a.Version.PullRequestID))
	})
}

// refreshRegistered publishes a later version of pr with its registration. The version
// first opened the pull request.
func refreshRegistered(t *testing.T, db *sql.DB, pr pulls.PullRequest, first string) pulls.PullRequest {
	t.Helper()
	r := refreshing(pr)
	r.IdempotencyKey = "refresh-" + pr.ID
	a := refreshes(t, db, r)
	got := answer(a.mustStart(t))
	got.FirstVersionId = first
	return mustPublish(t, a, got)
}

// Every page size gives once, in one order, exactly the versions for which a move of the
// source can be recorded, with the marker that this needs.
func TestOpenVersions(t *testing.T) {
	db, _ := newDatabase(t)
	if versions, next := mustOpenVersions(t, db, pulls.OpenVersionCursor{}, 1); len(versions) != 0 || next != (pulls.OpenVersionCursor{}) {
		t.Errorf("no pull requests: got %+v, %+v", versions, next)
	}

	const otherMarker = "initial-01JM0000000000000000000001"
	setMarker := func(version string) {
		t.Helper()
		exec(t, db, `UPDATE margit_collaboration.pull_request_registrations SET marker = $1 WHERE version_id = $2`, otherMarker, version)
	}
	setPull := func(pr pulls.PullRequest, column string, value any) {
		t.Helper()
		exec(t, db, "UPDATE margit_collaboration.pull_requests SET "+column+" = $1 WHERE id = $2", value, pr.ID)
	}

	want := make([]pulls.OpenVersion, 0, 9)
	unlisted := map[string]pulls.OpenVersion{}

	// Versions of a person.
	first := openNumbered(t, db, 1)
	want = append(want, openVersionOf(first, first.Version.ID))

	refreshed := openNumbered(t, db, 2)
	refreshed = refreshRegistered(t, db, refreshed, refreshed.Version.ID)
	setMarker(refreshed.Version.ID)
	own := openVersionOf(refreshed, refreshed.Version.ID)
	own.Marker = otherMarker
	want = append(want, own)

	started := openNumbered(t, db, 3)
	r := refreshing(started)
	r.IdempotencyKey = "started"
	refreshes(t, db, r).mustStart(t)
	want = append(want, openVersionOf(started, started.Version.ID))

	// Automatic versions. The marker is that of the opening, not of a later version.
	after := openNumbered(t, db, 4)
	publishAutomatic(t, db, after)
	want = append(want, openVersionOf(after, automaticVersion))

	later := openNumbered(t, db, 5)
	later = refreshRegistered(t, db, later, later.Version.ID)
	setMarker(later.Version.ID)
	publishAutomatic(t, db, later)
	want = append(want, openVersionOf(later, automaticVersion))

	replaced := openNumbered(t, db, 6)
	publishAutomatic(t, db, replaced)
	replaced = refreshRegistered(t, db, mustGet(t, db, replaced.ID), replaced.Version.ID)
	want = append(want, openVersionOf(replaced, replaced.Version.ID))

	// The same name in another repository, as after a rename, and another name.
	open := request()
	open.RepositoryID = otherRepo
	a := opens(t, db, open)
	elsewhere := mustPublish(t, a, answer(a.mustStart(t)))
	want = append(want, openVersionOf(elsewhere, elsewhere.Version.ID))

	renamed := openNumbered(t, db, 7)
	setPull(renamed, "repo", "app-2")
	named := openVersionOf(renamed, renamed.Version.ID)
	named.Repo = "app-2"
	want = append(want, named)

	// A canceled merge.
	canceled := reserveNew(t, db, 8)
	mustSettle(t, db, receipt(canceled, receiptCanceled))
	merged := canceled.Binding
	want = append(want, openVersionOf(pulls.PullRequest{RepositoryID: repo, ID: merged.PullRequestId}, merged.VersionId))

	for i, state := range []string{"closed", "merged"} {
		pr := openNumbered(t, db, 10+i)
		setPull(pr, "state", state)
		unlisted[state] = openVersionOf(pr, pr.Version.ID)
	}
	pending := reserveNew(t, db, 12).Binding
	unlisted["pending merge"] = openVersionOf(pulls.PullRequest{RepositoryID: repo, ID: pending.PullRequestId}, pending.VersionId)

	open = request()
	open.IdempotencyKey = "unregistered"
	unregistered := mustOpen(t, db, open)
	unlisted["unregistered"] = openVersionOf(unregistered, unregistered.Version.ID)

	// It has the name from its first version, which was registered.
	r = refreshing(openNumbered(t, db, 13))
	r.IdempotencyKey = "unregistered"
	later = mustRefresh(t, db, r)
	unlisted["unregistered later version"] = openVersionOf(later, later.Version.ID)

	nameless := openNumbered(t, db, 14)
	exec(t, db, `UPDATE margit_collaboration.pull_requests SET org = NULL, repo = NULL WHERE id = $1`, nameless.ID)
	unlisted["no name"] = openVersionOf(nameless, nameless.Version.ID)

	opening := openNumbered(t, db, 15)
	publishAutomatic(t, db, opening)
	exec(t, db, `UPDATE margit_collaboration.pull_request_registrations SET state = 'pending' WHERE version_id = $1`, opening.Version.ID)
	unlisted["unpublished opening"] = openVersionOf(opening, automaticVersion)

	both := openNumbered(t, db, 16)
	publishAutomatic(t, db, both)
	exec(t, db, `
INSERT INTO margit_collaboration.pull_request_registrations
	(repository_id, pull_request_id, version_id, author_account_id, author_subject,
	 source_ref, target_ref, source_oid, target_oid, merge_base_oid, expected_version_id, marker)
SELECT repository_id, pull_request_id, $1, author_account_id, author_subject,
	source_ref, target_ref, source_oid, target_oid, merge_base_oid, version_id, marker
FROM margit_collaboration.pull_request_registrations WHERE version_id = $2`, automaticVersion, both.Version.ID)
	unlisted["both kinds"] = openVersionOf(both, automaticVersion)

	opened := openNumbered(t, db, 17)
	publishAutomatic(t, db, opened)
	addOpening(t, db, opened.Version.ID)
	unlisted["two openings"] = openVersionOf(opened, automaticVersion)

	byNewest(want)
	before := publicationRows(t, db)
	for limit := 1; limit <= len(want)+1; limit++ {
		for range 2 {
			var got []pulls.OpenVersion
			var cursor pulls.OpenVersionCursor
			for range len(want) + 1 {
				versions, next := mustOpenVersions(t, db, cursor, limit)
				if len(versions) > limit {
					t.Fatalf("limit %d: got %d versions", limit, len(versions))
				}
				got = append(got, versions...)
				if cursor = next; cursor == (pulls.OpenVersionCursor{}) {
					break
				}
			}
			if cursor != (pulls.OpenVersionCursor{}) || !slices.Equal(got, want) {
				t.Errorf("limit %d: got %+v, cursor %+v, want %+v", limit, got, cursor, want)
			}
		}
	}
	if after := publicationRows(t, db); after != before {
		t.Errorf("the rows changed from %s to %s", before, after)
	}

	move := func(v pulls.OpenVersion) pulls.SourceMove {
		return pulls.SourceMove{Version: v.Version, Marker: v.Marker, ForgeClientID: "forge-1", SourceSeq: 9}
	}
	for _, v := range want {
		if req := mustReserveAutomatic(t, db, move(v)); req.Org != v.Org || req.Repo != v.Repo {
			t.Errorf("recorded %+v for %+v", req, v)
		}
	}
	for name, v := range unlisted {
		if req, err := pulls.ReserveAutomaticVersion(t.Context(), db, move(v)); err == nil {
			t.Errorf("%s: recorded %+v, want an error", name, req)
		}
	}
}

// New pull requests, new versions, closes and merges between two pages make no page skip
// or repeat a pull request that stays open.
func TestOpenVersionsProgress(t *testing.T) {
	db, _ := newDatabase(t)
	prs := make([]pulls.PullRequest, 0, 5)
	for i := range 5 {
		prs = append(prs, openNumbered(t, db, i))
	}
	slices.SortFunc(prs, func(a, b pulls.PullRequest) int { return cmp.Compare(b.ID, a.ID) })

	versions, cursor := mustOpenVersions(t, db, pulls.OpenVersionCursor{}, 2)
	if want := []pulls.OpenVersion{openVersionOf(prs[0], prs[0].Version.ID), openVersionOf(prs[1], prs[1].Version.ID)}; !slices.Equal(versions, want) {
		t.Fatalf("first page: got %+v, want %+v", versions, want)
	}

	// The cursor is at the second one, which closes. The third gets another version, and
	// the fourth a merge.
	arrived := openNumbered(t, db, 5)
	publishAutomatic(t, db, prs[0])
	exec(t, db, `UPDATE margit_collaboration.pull_requests SET state = 'closed' WHERE id = $1`, prs[1].ID)
	publishAutomatic(t, db, prs[2])
	exec(t, db, `UPDATE margit_collaboration.pull_requests SET state = 'merging' WHERE id = $1`, prs[3].ID)

	versions, cursor = mustOpenVersions(t, db, cursor, 2)
	if want := []pulls.OpenVersion{openVersionOf(prs[2], automaticVersion), openVersionOf(prs[4], prs[4].Version.ID)}; !slices.Equal(versions, want) {
		t.Errorf("second page: got %+v, want %+v", versions, want)
	}
	if versions, cursor = mustOpenVersions(t, db, cursor, 2); len(versions) != 0 || cursor != (pulls.OpenVersionCursor{}) {
		t.Errorf("after the last: got %+v, %+v", versions, cursor)
	}

	want := []pulls.OpenVersion{
		openVersionOf(arrived, arrived.Version.ID), openVersionOf(prs[0], automaticVersion),
		openVersionOf(prs[2], automaticVersion), openVersionOf(prs[4], prs[4].Version.ID),
	}
	byNewest(want)
	if versions, _ = mustOpenVersions(t, db, cursor, 10); !slices.Equal(versions, want) {
		t.Errorf("next round: got %+v, want %+v", versions, want)
	}
}

// An error returns the cursor of the call, so the retry reads the same page.
func TestOpenVersionsError(t *testing.T) {
	db, _ := newDatabase(t)
	want := make([]pulls.OpenVersion, 0, 2)
	for i := range 2 {
		pr := openNumbered(t, db, i)
		want = append(want, openVersionOf(pr, pr.Version.ID))
	}
	byNewest(want)
	_, cursor := mustOpenVersions(t, db, pulls.OpenVersionCursor{}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if versions, next, err := pulls.OpenVersions(ctx, db, cursor, 1); !errors.Is(err, context.Canceled) || versions != nil || next != cursor {
		t.Errorf("canceled: got %+v, %+v, %v", versions, next, err)
	}
	if versions, _ := mustOpenVersions(t, db, cursor, 1); !slices.Equal(versions, want[1:]) {
		t.Errorf("retry: got %+v, want %+v", versions, want[1:])
	}
}

// The limit is checked before the database is used.
func TestOpenVersionsLimit(t *testing.T) {
	for _, limit := range []int{0, -1} {
		if versions, _, err := pulls.OpenVersions(t.Context(), nil, pulls.OpenVersionCursor{}, limit); err == nil || versions != nil {
			t.Errorf("limit %d: got %+v, %v, want an error", limit, versions, err)
		}
	}
}

// Besides the grants to read pull requests, the list needs only the two that
// docs/architecture.md names, for a version of either kind.
func TestOpenVersionsRole(t *testing.T) {
	db, cfg := newDatabase(t)
	person, forge := openNumbered(t, db, 0), openNumbered(t, db, 1)
	publishAutomatic(t, db, forge)
	want := []pulls.OpenVersion{openVersionOf(person, person.Version.ID), openVersionOf(forge, automaticVersion)}
	byNewest(want)

	serve := documentedRole(t, db, cfg)
	var role string
	if err := serve.QueryRowContext(t.Context(), `SELECT current_user`).Scan(&role); err != nil {
		t.Fatal(err)
	}
	grants := []string{
		"SELECT (org, repo) ON margit_collaboration.pull_requests",
		"SELECT (marker) ON margit_collaboration.pull_request_registrations",
	}
	for i, grant := range grants {
		exec(t, db, "GRANT "+grants[1-i]+" TO "+role)
		if versions, _, err := pulls.OpenVersions(t.Context(), serve, pulls.OpenVersionCursor{}, 10); err == nil {
			t.Errorf("without %s: got %+v, want an error", grant, versions)
		}
		exec(t, db, "REVOKE "+grants[1-i]+" FROM "+role)
	}
	for _, grant := range grants {
		exec(t, db, "GRANT "+grant+" TO "+role)
	}
	if versions, _ := mustOpenVersions(t, serve, pulls.OpenVersionCursor{}, 10); !slices.Equal(versions, want) {
		t.Errorf("granted: got %+v, want %+v", versions, want)
	}
}

// With many closed pull requests, and open ones that each have a long history of refreshes
// by people and of automatic versions, a page reads a few rows for each version in it.
// The test counts the rows that the plan reads, so any plan that reads as few passes.
func TestOpenVersionsHistory(t *testing.T) {
	db, _ := newDatabase(t)

	// Every hundredth of 3,000 pull requests is open. Each of those has a registered first
	// version, 400 registered refreshes and 20 automatic versions. The current version is
	// the last automatic one in every second open pull request, and the last refresh in
	// the others.
	exec(t, db, `
BEGIN;
INSERT INTO margit_collaboration.pull_requests
	(repository_id, id, opener_account_id, opener_subject, title, org, repo, state, current_version_id)
SELECT '`+repo+`', '01JP' || lpad(p::text, 22, '0'), '`+alice+`',
	'oidc-0123456789abcdef0123456789abcdef:alice', 'History', 'acme', 'app',
	CASE WHEN p % 100 = 0 THEN 'open' ELSE 'closed' END,
	'01JV' || lpad((p * 1000 + CASE WHEN p % 200 = 0 THEN 420 WHEN p % 100 = 0 THEN 400 ELSE 0 END)::text, 22, '0')
FROM generate_series(1, 3000) AS p;
INSERT INTO margit_collaboration.pull_request_versions
	(repository_id, pull_request_id, id, author_account_id, author_subject,
	 source_ref, target_ref, source_oid, target_oid, merge_base_oid)
SELECT '`+repo+`', '01JP' || lpad(p::text, 22, '0'), '01JV' || lpad((p * 1000 + s)::text, 22, '0'), '`+alice+`',
	'oidc-0123456789abcdef0123456789abcdef:alice',
	'refs/heads/topic', 'refs/heads/main', repeat('1', 40), repeat('2', 40), repeat('2', 40)
FROM generate_series(1, 3000) AS p, generate_series(0, 400) AS s
WHERE s = 0 OR p % 100 = 0;
INSERT INTO margit_collaboration.pull_request_registrations
	(repository_id, pull_request_id, version_id, expected_version_id, marker, author_account_id, author_subject,
	 source_ref, target_ref, source_oid, target_oid, merge_base_oid, state)
SELECT repository_id, pull_request_id, id, lag(id) OVER (PARTITION BY pull_request_id ORDER BY id), '`+marker+`',
	author_account_id, author_subject, source_ref, target_ref, source_oid, target_oid, merge_base_oid, 'published'
FROM margit_collaboration.pull_request_versions;
INSERT INTO margit_collaboration.automatic_version_requests
	(repository_id, pull_request_id, version_id, previous_version_id, source_seq, org, repo, marker, forge_client_id, state)
SELECT '`+repo+`', '01JP' || lpad(p::text, 22, '0'), '01JV' || lpad((p * 1000 + s)::text, 22, '0'),
	'01JV' || lpad((p * 1000 + 400)::text, 22, '0'), s, 'acme', 'app', '`+marker+`', 'forge-1', 'published'
FROM generate_series(100, 3000, 100) AS p, generate_series(401, 420) AS s;
INSERT INTO margit_collaboration.pull_request_versions
	(repository_id, pull_request_id, id, source_ref, target_ref, source_oid, target_oid, merge_base_oid, automatic_source_seq)
SELECT repository_id, pull_request_id, version_id, 'refs/heads/topic', 'refs/heads/main',
	repeat('4', 40), repeat('2', 40), repeat('2', 40), source_seq
FROM margit_collaboration.automatic_version_requests;
COMMIT;`)
	exec(t, db, `ANALYZE margit_collaboration.pull_requests, margit_collaboration.pull_request_versions,
	margit_collaboration.pull_request_registrations`)

	const limit = 3
	for page, tt := range map[string]struct {
		after  int // the number of the pull request at the cursor, or 0 for the first page
		newest int
	}{
		"first page": {0, 3000},
		"later page": {1500, 1400},
	} {
		repositoryID, pullRequestID := "~", ""
		if tt.after != 0 {
			repositoryID, pullRequestID = repo, fmt.Sprintf("01JP%022d", tt.after)
		}
		want := make([]pulls.OpenVersion, 0, limit)
		for i := range limit {
			p := tt.newest - i*100
			version := p*1000 + 400
			if p%200 == 0 {
				version += 20
			}
			want = append(want, openVersionOf(pulls.PullRequest{RepositoryID: repo, ID: fmt.Sprintf("01JP%022d", p)}, fmt.Sprintf("01JV%022d", version)))
		}
		rows, err := db.QueryContext(t.Context(), pulls.SelectOpenVersions, repositoryID, pullRequestID, limit)
		if err != nil {
			t.Fatal(err)
		}
		var got []pulls.OpenVersion
		for rows.Next() {
			var v pulls.OpenVersion
			if err := rows.Scan(&v.Version.RepositoryID, &v.Version.PullRequestID, &v.Version.VersionID, &v.Org, &v.Repo, &v.Marker); err != nil {
				t.Fatal(err)
			}
			got = append(got, v)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: got %+v, want %+v", page, got, want)
		}

		read, plan := rowsRead(t, db, pulls.SelectOpenVersions, repositoryID, pullRequestID, limit)
		for _, table := range []string{"pull_requests", "pull_request_versions", "pull_request_registrations"} {
			if n := read[table]; n == 0 || n > 4*limit {
				t.Errorf("%s: read %v rows of %s, want 1 to %d, with plan\n%s", page, n, table, 4*limit, plan)
			}
		}
	}
}

// planNode is the part of a node in EXPLAIN's JSON that counts the rows it read. The
// counts are averages per loop.
type planNode struct {
	Relation  string     `json:"Relation Name"`
	Rows      float64    `json:"Actual Rows"`
	Filtered  float64    `json:"Rows Removed by Filter"`
	Rechecked float64    `json:"Rows Removed by Index Recheck"`
	Loops     float64    `json:"Actual Loops"`
	Plans     []planNode `json:"Plans"`
}

func (n planNode) count(read map[string]float64) {
	if n.Relation != "" {
		read[n.Relation] += (n.Rows + n.Filtered + n.Rechecked) * n.Loops
	}
	for _, p := range n.Plans {
		p.count(read)
	}
}

// rowsRead runs query and returns how many rows it read of each table, with those that a
// filter dropped, and the plan.
func rowsRead(t *testing.T, db *sql.DB, query string, args ...any) (read map[string]float64, plan string) {
	t.Helper()
	if err := db.QueryRowContext(t.Context(), "EXPLAIN (ANALYZE, TIMING OFF, FORMAT JSON) "+query, args...).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	var explained []struct{ Plan planNode }
	if err := json.Unmarshal([]byte(plan), &explained); err != nil || len(explained) != 1 {
		t.Fatalf("read the plan: %v\n%s", err, plan)
	}
	read = map[string]float64{}
	explained[0].Plan.count(read)
	return read, plan
}
