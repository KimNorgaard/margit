package pulls_test

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
)

func mustPendingAutomatic(t *testing.T, db *sql.DB, after pulls.AutomaticCursor, limit int) ([]pulls.PendingAutomaticRequest, pulls.AutomaticCursor) {
	t.Helper()
	reqs, next, err := pulls.PendingAutomaticRequests(t.Context(), db, "forge-1", after, limit)
	if err != nil {
		t.Fatalf("PendingAutomaticRequests: %v", err)
	}
	return reqs, next
}

// pendingOf is what the list returns for a new request of an open pull request.
func pendingOf(req pulls.AutomaticRequest, current string) pulls.PendingAutomaticRequest {
	return pulls.PendingAutomaticRequest{
		AutomaticRequest: req,
		Current:          pulls.VersionRef{RepositoryID: req.RepositoryID, PullRequestID: req.PullRequestID, VersionID: current},
		State:            "open", Due: true,
	}
}

// openNumbered opens a registered pull request. The number n makes its idempotency key
// unique.
func openNumbered(t *testing.T, db *sql.DB, n int) pulls.PullRequest {
	t.Helper()
	r := request()
	r.IdempotencyKey = fmt.Sprintf("open-%d", n)
	a := opens(t, db, r)
	return mustPublish(t, a, answer(a.mustStart(t)))
}

// reserveAutomatics reserves two requests for each of n new pull requests, and returns
// them in the order of the list.
func reserveAutomatics(t *testing.T, db *sql.DB, n int) []pulls.PendingAutomaticRequest {
	t.Helper()
	want := make([]pulls.PendingAutomaticRequest, 0, 2*n)
	for i := range n {
		pr := openNumbered(t, db, i)
		for _, seq := range []uint64{7, math.MaxUint64} {
			want = append(want, pendingOf(mustReserveAutomatic(t, db, sourceMove(pr.ID, pr.Version.ID, seq)), pr.Version.ID))
		}
	}
	slices.SortFunc(want, func(a, b pulls.PendingAutomaticRequest) int {
		return cmp.Or(cmp.Compare(b.PullRequestID, a.PullRequestID), cmp.Compare(b.VersionID, a.VersionID))
	})
	return want
}

// copyToOtherRepo copies every pull request, version and request to otherRepo with the
// same IDs and names, and closes the copied pull requests.
func copyToOtherRepo(t *testing.T, db *sql.DB) {
	t.Helper()
	exec(t, db, `
WITH p AS (
	INSERT INTO margit_collaboration.pull_requests
		(repository_id, id, opener_account_id, opener_subject, title, state, current_version_id)
	SELECT $1::text, id, opener_account_id, opener_subject, title, 'closed', current_version_id
	FROM margit_collaboration.pull_requests
), v AS (
	INSERT INTO margit_collaboration.pull_request_versions
		(repository_id, pull_request_id, id, author_account_id, author_subject,
		 source_ref, target_ref, source_oid, target_oid, merge_base_oid)
	SELECT $1::text, pull_request_id, id, author_account_id, author_subject,
		source_ref, target_ref, source_oid, target_oid, merge_base_oid
	FROM margit_collaboration.pull_request_versions
)
INSERT INTO margit_collaboration.automatic_version_requests
	(repository_id, pull_request_id, version_id, previous_version_id, source_seq, org, repo, marker, forge_client_id, state)
SELECT $1::text, pull_request_id, version_id, previous_version_id, source_seq, org, repo, marker, forge_client_id, state
FROM margit_collaboration.automatic_version_requests`, otherRepo)
}

// inOtherRepo is what the list returns for the copy of req.
func inOtherRepo(req pulls.PendingAutomaticRequest) pulls.PendingAutomaticRequest {
	req.RepositoryID, req.Current.RepositoryID, req.State = otherRepo, otherRepo, "closed"
	return req
}

// Every page size gives each pending request of the client once, in one order, and then
// starts again. The two repositories have the same names and the same pull request and
// version IDs, so only the repository ID tells their requests apart. One of them has no
// open pull request.
func TestPendingAutomaticRequests(t *testing.T) {
	db, _ := newDatabase(t)
	if reqs, next := mustPendingAutomatic(t, db, pulls.AutomaticCursor{}, 1); len(reqs) != 0 || next != (pulls.AutomaticCursor{}) {
		t.Errorf("no requests: got %+v, %+v", reqs, next)
	}

	all := reserveAutomatics(t, db, 4)
	setRequestState(t, db, all[1].AutomaticRequest, "published")
	setRequestState(t, db, all[4].AutomaticRequest, "ended")
	exec(t, db, `UPDATE margit_collaboration.automatic_version_requests SET forge_client_id = 'forge-2' WHERE version_id = $1`, all[6].VersionID)
	all[6].ForgeClientID = "forge-2"
	copyToOtherRepo(t, db)

	// The ID of the other repository is the later one, so its requests come first.
	want := make([]pulls.PendingAutomaticRequest, 0, 10)
	for _, i := range []int{0, 2, 3, 5, 7} {
		want = append(want, inOtherRepo(all[i]))
	}
	want = append(want, all[0], all[2], all[3], all[5], all[7])

	before := publicationRows(t, db)
	for client, want := range map[string][]pulls.PendingAutomaticRequest{
		"forge-1": want,
		"forge-2": {inOtherRepo(all[6]), all[6]},
		"forge-3": nil,
		"forge":   nil,
		"":        nil,
	} {
		for limit := 1; limit <= len(want)+1; limit++ {
			for range 2 {
				var got []pulls.PendingAutomaticRequest
				var cursor pulls.AutomaticCursor
				for range len(want) + 1 {
					reqs, next, err := pulls.PendingAutomaticRequests(t.Context(), db, client, cursor, limit)
					if err != nil {
						t.Fatalf("client %q, limit %d: %v", client, limit, err)
					}
					if len(reqs) > limit {
						t.Fatalf("client %q, limit %d: got %d requests", client, limit, len(reqs))
					}
					got = append(got, reqs...)
					if cursor = next; cursor == (pulls.AutomaticCursor{}) {
						break
					}
				}
				if cursor != (pulls.AutomaticCursor{}) || !slices.Equal(got, want) {
					t.Errorf("client %q, limit %d: got %+v, cursor %+v, want %+v", client, limit, got, cursor, want)
				}
			}
		}
	}
	if after := publicationRows(t, db); after != before {
		t.Errorf("the rows changed from %s to %s", before, after)
	}
}

// The list tells what a request waits for, and what it returns is enough to continue the
// request without another read.
func TestPendingAutomaticRequestsContinue(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	req := mustReserveAutomatic(t, db, sourceMove(pr.ID, pr.Version.ID, 7))
	want := pendingOf(req, pr.Version.ID)
	check := func(name string) pulls.PendingAutomaticRequest {
		t.Helper()
		got, _ := mustPendingAutomatic(t, db, pulls.AutomaticCursor{}, 10)
		if len(got) != 1 || got[0] != want {
			t.Fatalf("%s: got %+v, want %+v", name, got, want)
		}
		return got[0]
	}
	check("new")

	a := refreshes(t, db, refreshing(pr))
	want.Current.VersionID = mustPublish(t, a, answer(a.mustStart(t))).Version.ID
	got := check("later version")
	wantClaim(t, db, "listed request", pulls.SourceMove{
		Version: got.Current, Marker: got.Marker, ForgeClientID: got.ForgeClientID, SourceSeq: got.SourceSeq,
	}, req)

	want.Due = false
	check("claimed")
	for _, state := range []string{"merging", "closed", "merged"} {
		setState(t, db, state)
		want.State = state
		check(state)
	}
	makeDue(t, db)
	want.Due = true
	got = check("due again")

	wantEnded(t, db, "listed request", ends(t, db, got.AutomaticRequest, pulls.AutomaticEvidence{}))
	if reqs, _ := mustPendingAutomatic(t, db, pulls.AutomaticCursor{}, 10); len(reqs) != 0 {
		t.Errorf("ended: got %+v", reqs)
	}
}

// After the version for a later move is published, the list still has the earlier request,
// with that version as the current one. It then ends without a report from storage.
func TestPendingAutomaticRequestsCovered(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	req := mustReserveAutomatic(t, db, sourceMove(pr.ID, pr.Version.ID, 7))
	later := sourceMove(pr.ID, pr.Version.ID, 9)
	laterReq := mustReserveAutomatic(t, db, later)
	if err := publishesAutomatic(t, db, later, laterReq)(); err != nil {
		t.Fatal(err)
	}
	reqs, _ := mustPendingAutomatic(t, db, pulls.AutomaticCursor{}, 10)
	if want := pendingOf(req, laterReq.VersionID); len(reqs) != 1 || reqs[0] != want {
		t.Fatalf("got %+v, want %+v", reqs, want)
	}
	wantEnded(t, db, "covered request", ends(t, db, reqs[0].AutomaticRequest, pulls.AutomaticEvidence{}))
	if reqs, _ := mustPendingAutomatic(t, db, pulls.AutomaticCursor{}, 10); len(reqs) != 0 {
		t.Errorf("ended: got %+v", reqs)
	}
}

// Requests that end or arrive between two pages make no page skip or repeat one, and a
// request that stays pending comes again in the next round.
func TestPendingAutomaticRequestsProgress(t *testing.T) {
	db, _ := newDatabase(t)
	want := reserveAutomatics(t, db, 2)
	var cursor pulls.AutomaticCursor
	for i, req := range want {
		reqs, next := mustPendingAutomatic(t, db, cursor, 1)
		if len(reqs) != 1 || reqs[0] != req {
			t.Fatalf("page %d: got %+v, want %+v", i, reqs, req)
		}
		if i > 0 {
			setRequestState(t, db, req.AutomaticRequest, "ended")
		}
		pr := openNumbered(t, db, 10+i)
		mustReserveAutomatic(t, db, sourceMove(pr.ID, pr.Version.ID, 7))
		cursor = next
	}
	if reqs, next := mustPendingAutomatic(t, db, cursor, 1); len(reqs) != 0 || next != (pulls.AutomaticCursor{}) {
		t.Errorf("after the last: got %+v, %+v", reqs, next)
	}
	reqs, _ := mustPendingAutomatic(t, db, pulls.AutomaticCursor{}, 10)
	if len(reqs) != len(want)+1 || reqs[len(want)] != want[0] {
		t.Errorf("next round: got %+v, want %d new requests and then %+v", reqs, len(want), want[0])
	}
}

// An error returns the cursor of the call, so the retry reads the same page.
func TestPendingAutomaticRequestsError(t *testing.T) {
	db, _ := newDatabase(t)
	want := reserveAutomatics(t, db, 1)
	_, cursor := mustPendingAutomatic(t, db, pulls.AutomaticCursor{}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if reqs, next, err := pulls.PendingAutomaticRequests(ctx, db, "forge-1", cursor, 1); !errors.Is(err, context.Canceled) || reqs != nil || next != cursor {
		t.Errorf("canceled: got %+v, %+v, %v", reqs, next, err)
	}
	if reqs, _ := mustPendingAutomatic(t, db, cursor, 1); !slices.Equal(reqs, want[1:]) {
		t.Errorf("retry: got %+v, want %+v", reqs, want[1:])
	}
}

// The limit is checked before the database is used.
func TestPendingAutomaticRequestsLimit(t *testing.T) {
	for _, limit := range []int{0, -1} {
		if reqs, _, err := pulls.PendingAutomaticRequests(t.Context(), nil, "forge-1", pulls.AutomaticCursor{}, limit); err == nil || reqs != nil {
			t.Errorf("limit %d: got %+v, %v, want an error", limit, reqs, err)
		}
	}
}

// These match the cursor as an index condition on the requests and on the pull requests.
// EXPLAIN can print the columns with or without the table alias.
var (
	pageIndexCond = regexp.MustCompile(`Index Cond: .*\(ROW\((r\.)?repository_id, (r\.)?pull_request_id, (r\.)?version_id\) < ROW\(`)
	pullIndexCond = regexp.MustCompile(`using pull_requests_pkey on pull_requests p\n\s*Index Cond: .*\(ROW\((p\.)?repository_id, (p\.)?id\) <= ROW\(`)
)

// An index gives the order of the pages, so no page has to sort the requests.
// A merge join also starts to read the pull requests at the cursor, not at the newest one.
func TestPendingAutomaticRequestsIndex(t *testing.T) {
	db, _ := newDatabase(t)
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()

	set := func(setting, value string) {
		t.Helper()
		if _, err := tx.ExecContext(t.Context(), "SET LOCAL enable_"+setting+" = "+value); err != nil {
			t.Fatal(err)
		}
	}

	// The tables are empty, so the planner would prefer other plans. With these off, it
	// still has to sort if no index gives the order.
	for _, setting := range []string{"seqscan", "bitmapscan", "sort", "incremental_sort", "hashjoin"} {
		set(setting, "off")
	}
	for _, join := range []struct{ node, on, off string }{
		{"Nested Loop", "nestloop", "mergejoin"},
		{"Merge Join", "mergejoin", "nestloop"},
	} {
		set(join.on, "on")
		set(join.off, "off")
		for name, cursor := range map[string][3]string{"first page": {"~", "", ""}, "later page": {repo, alice, alice}} {
			rows, err := tx.QueryContext(t.Context(), "EXPLAIN (COSTS OFF) "+pulls.SelectPendingAutomatic, "forge-1", cursor[0], cursor[1], cursor[2], 10)
			if err != nil {
				t.Fatal(err)
			}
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

			// The pending index, the primary key and automatic_version_requests_version_key
			// all have the order.
			got := plan.String()
			if !strings.Contains(got, join.node) ||
				!strings.Contains(got, "Index Scan Backward using automatic_version_requests_") ||
				!pageIndexCond.MatchString(got) || !pullIndexCond.MatchString(got) || strings.Contains(got, "Sort") {
				t.Errorf("%s, %s: got plan\n%s", join.node, name, got)
			}
		}
	}
}

// Besides the grants to read pull requests, the list needs only the one that
// docs/architecture.md names.
func TestPendingAutomaticRequestsRole(t *testing.T) {
	db, cfg := newDatabase(t)
	want := reserveAutomatics(t, db, 1)
	serve := documentedRole(t, db, cfg)
	var role string
	if err := serve.QueryRowContext(t.Context(), `SELECT current_user`).Scan(&role); err != nil {
		t.Fatal(err)
	}
	if reqs, _, err := pulls.PendingAutomaticRequests(t.Context(), serve, "forge-1", pulls.AutomaticCursor{}, 10); err == nil {
		t.Errorf("without SELECT: got %+v, want an error", reqs)
	}
	exec(t, db, "GRANT SELECT ON margit_collaboration.automatic_version_requests TO "+role)
	if got, _ := mustPendingAutomatic(t, serve, pulls.AutomaticCursor{}, 10); !slices.Equal(got, want) {
		t.Errorf("granted: got %+v, want %+v", got, want)
	}
}
