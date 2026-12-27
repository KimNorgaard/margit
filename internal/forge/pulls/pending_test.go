package pulls_test

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// reserveNew opens a pull request and reserves its merge. The number n makes its
// idempotency keys unique.
func reserveNew(t *testing.T, db *sql.DB, n int) pulls.MergeOperation {
	t.Helper()
	open := fastForward()
	open.IdempotencyKey = fmt.Sprintf("open-%d", n)
	a := opens(t, db, open)
	r := merging(mustPublish(t, a, answer(a.mustStart(t))))
	r.IdempotencyKey = fmt.Sprintf("merge-%d", n)
	return mustReserveMerge(t, db, r)
}

// reserveMerges reserves a merge of n new pull requests, and returns the operations
// in the order of PendingMerges.
func reserveMerges(t *testing.T, db *sql.DB, n int) []pulls.MergeOperation {
	t.Helper()
	ops := make([]pulls.MergeOperation, 0, n)
	for i := range n {
		ops = append(ops, reserveNew(t, db, i))
	}
	slices.SortFunc(ops, func(a, b pulls.MergeOperation) int {
		return cmp.Compare(b.Binding.PullRequestId, a.Binding.PullRequestId)
	})
	return ops
}

func mustPending(t *testing.T, db *sql.DB, after pulls.MergeCursor, limit int) ([]pulls.MergeOperation, pulls.MergeCursor) {
	t.Helper()
	ops, next, err := pulls.PendingMerges(t.Context(), db, after, limit)
	if err != nil {
		t.Fatalf("PendingMerges: %v", err)
	}
	return ops, next
}

// Every page size gives each pending merge once, in one order, and then starts
// again.
func TestPendingMerges(t *testing.T) {
	db, _ := newDatabase(t)
	if ops, next := mustPending(t, db, pulls.MergeCursor{}, 1); len(ops) != 0 || next != (pulls.MergeCursor{}) {
		t.Errorf("no merges: got %+v, %+v", ops, next)
	}

	want := reserveMerges(t, db, 5)
	mustSettle(t, db, receipt(want[1], storageapiv1.Committed))
	mustSettle(t, db, receipt(want[3], receiptCanceled))
	want = []pulls.MergeOperation{want[0], want[2], want[4]}

	// Another repository can have the same operation ID. Its ID is higher, so its
	// merge comes first.
	open := fastForward()
	open.RepositoryID = otherRepo
	elsewhere := mustOpen(t, db, open)
	exec(t, db, `
INSERT INTO margit_collaboration.merge_operations
	(repository_id, pull_request_id, version_id, operation_id, org, repo, request_digest, marker, forge_client_id,
	 source_ref, target_ref, source_oid, target_oid, merge_base_oid, actor_account_id, actor_subject, deadline)
SELECT $1::text, $2::text, $3::text, operation_id, org, repo, request_digest, marker, forge_client_id,
	source_ref, target_ref, source_oid, target_oid, merge_base_oid, actor_account_id, actor_subject, deadline
FROM margit_collaboration.merge_operations WHERE operation_id = $4`,
		otherRepo, elsewhere.ID, elsewhere.Version.ID, want[0].Binding.OperationId)
	twin := want[0]
	twin.Binding.RepositoryId, twin.Binding.PullRequestId, twin.Binding.VersionId = otherRepo, elsewhere.ID, elsewhere.Version.ID
	want = slices.Insert(want, 0, twin)

	before := mergeRows(t, db)
	for limit := 1; limit <= len(want)+1; limit++ {
		for range 2 {
			var got []pulls.MergeOperation
			var cursor pulls.MergeCursor
			for range len(want) + 1 {
				ops, next := mustPending(t, db, cursor, limit)
				if len(ops) > limit {
					t.Fatalf("limit %d: got %d merges", limit, len(ops))
				}
				got = append(got, ops...)
				if cursor = next; cursor == (pulls.MergeCursor{}) {
					break
				}
			}
			if cursor != (pulls.MergeCursor{}) || !reflect.DeepEqual(got, want) {
				t.Errorf("limit %d: got %+v, cursor %+v, want %+v", limit, got, cursor, want)
			}
		}
	}
	if after := mergeRows(t, db); after != before {
		t.Errorf("the rows changed from %s to %s", before, after)
	}

	// The deadline neither hides a merge nor moves it.
	exec(t, db, `UPDATE margit_collaboration.merge_operations SET deadline = now() - interval '1 hour'`)
	got, _ := mustPending(t, db, pulls.MergeCursor{}, len(want)+1)
	for i := range got {
		got[i].Deadline = want[min(i, len(want)-1)].Deadline
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("after the deadline: got %+v, want %+v", got, want)
	}
}

// The first merge can't be settled. The ones after it still get their turn, and the
// first one comes again in the next round. Settled merges between two pages don't
// make the second page skip any.
func TestPendingMergesProgress(t *testing.T) {
	db, _ := newDatabase(t)
	want := reserveMerges(t, db, 3)
	var cursor pulls.MergeCursor
	for i, op := range want {
		ops, next := mustPending(t, db, cursor, 1)
		if len(ops) != 1 || !reflect.DeepEqual(ops[0], op) {
			t.Fatalf("page %d: got %+v, want %+v", i, ops, op)
		}
		got := receipt(ops[0], storageapiv1.Committed)
		if i == 0 {
			got.Binding.Marker = "initial-01JM0000000000000000000009"
			if err := pulls.SettleMerge(t.Context(), db, got); !errors.Is(err, pulls.ErrReceiptMismatch) {
				t.Fatalf("got %v, want ErrReceiptMismatch", err)
			}
		} else {
			mustSettle(t, db, got)
		}
		cursor = next
	}
	if ops, next := mustPending(t, db, cursor, 1); len(ops) != 0 || next != (pulls.MergeCursor{}) {
		t.Errorf("after the last: got %+v, %+v", ops, next)
	}
	if ops, _ := mustPending(t, db, pulls.MergeCursor{}, 3); !reflect.DeepEqual(ops, want[:1]) {
		t.Errorf("next round: got %+v, want %+v", ops, want[:1])
	}
}

// A new pull request gets a merge before every read, and one merge can't be settled.
// The cursor strictly decreases in every round, and every round reaches that merge.
func TestPendingMergesArrivals(t *testing.T) {
	db, _ := newDatabase(t)
	stuck := reserveNew(t, db, 0)
	n := 0
	for round := range 3 {
		var cursor pulls.MergeCursor
		last, seen := "~", false
		for {
			n++
			reserveNew(t, db, n)
			ops, next := mustPending(t, db, cursor, 1)
			for _, op := range ops {
				id := op.Binding.PullRequestId
				if id >= last {
					t.Fatalf("round %d: got %s after %s", round, id, last)
				}
				last = id
				seen = seen || reflect.DeepEqual(op, stuck)
			}
			if cursor = next; cursor == (pulls.MergeCursor{}) {
				break
			}
		}
		if !seen {
			t.Errorf("round %d: the unsettled merge is missing", round)
		}
	}
}

// Both the first page and a later one read only their own rows from the index.
func TestPendingMergesIndex(t *testing.T) {
	db, _ := newDatabase(t)
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()

	// The tables are empty, so the planner would prefer a scan and a sort. Without
	// them, it still has to sort if the index doesn't give the order.
	if _, err := tx.ExecContext(t.Context(), `SET LOCAL enable_seqscan = off; SET LOCAL enable_bitmapscan = off`); err != nil {
		t.Fatal(err)
	}
	for name, cursor := range map[string][2]string{"first page": {"~", ""}, "later page": {repo, alice}} {
		rows, err := tx.QueryContext(t.Context(), "EXPLAIN (COSTS OFF) "+pulls.SelectPending, cursor[0], cursor[1], 10)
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
		got := plan.String()
		if !strings.Contains(got, "Index Scan Backward using merge_operations_pending_key") ||
			!strings.Contains(got, "Index Cond: (ROW(repository_id, pull_request_id) < ROW(") ||
			strings.Contains(got, "Sort") || strings.Contains(got, "Filter") {
			t.Errorf("%s: got plan\n%s", name, got)
		}
	}
}

// An error returns the cursor of the call, so the retry reads the same page.
func TestPendingMergesError(t *testing.T) {
	db, _ := newDatabase(t)
	want := reserveMerges(t, db, 2)
	_, cursor := mustPending(t, db, pulls.MergeCursor{}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if ops, next, err := pulls.PendingMerges(ctx, db, cursor, 1); !errors.Is(err, context.Canceled) || ops != nil || next != cursor {
		t.Errorf("canceled: got %+v, %+v, %v", ops, next, err)
	}
	for _, limit := range []int{0, -1} {
		if ops, next, err := pulls.PendingMerges(t.Context(), db, cursor, limit); err == nil || ops != nil || next != cursor {
			t.Errorf("limit %d: got %+v, %+v, %v, want an error", limit, ops, next, err)
		}
	}
	if ops, _ := mustPending(t, db, cursor, 1); !reflect.DeepEqual(ops, want[1:]) {
		t.Errorf("retry: got %+v, want %+v", ops, want[1:])
	}
}

func TestReplayMerge(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenFastForward(t, db)
	r := merging(pr)
	replay := func(name string, r pulls.MergeRequest, want pulls.MergeOperation, wantErr error) {
		t.Helper()
		before := mergeRows(t, db)
		got, err := pulls.ReplayMerge(t.Context(), db, r)
		if !errors.Is(err, wantErr) || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v, %v, want %+v, %v", name, got, err, want, wantErr)
		}
		if after := mergeRows(t, db); after != before {
			t.Errorf("%s: the rows changed from %s to %s", name, before, after)
		}
	}
	var none pulls.MergeOperation
	replay("before the reservation", r, none, pulls.ErrNotFound)

	op := mustReserveMerge(t, db, r)
	replay("pending", r, op, nil)
	again := r
	again.Actor.Subject = issuer + "bob-2"
	again.Org, again.Repo, again.ForgeClientID = "acme-2", "app-2", "forge-2"
	replay("other login and names", again, op, nil)

	for name, c := range map[string]struct {
		change func(*pulls.MergeRequest)
		want   error
	}{
		"other key":        {func(r *pulls.MergeRequest) { r.IdempotencyKey = "merge-2" }, pulls.ErrNotFound},
		"other account":    {func(r *pulls.MergeRequest) { r.Actor.AccountID = alice }, pulls.ErrNotFound},
		"other repository": {func(r *pulls.MergeRequest) { r.Version.RepositoryID = otherRepo }, pulls.ErrNotFound},
		"other version":    {func(r *pulls.MergeRequest) { r.Version.VersionID = "01JV0000000000000000000009" }, pulls.ErrConflict},
		"key of the open": {func(r *pulls.MergeRequest) {
			r.Actor, r.IdempotencyKey = request().Opener, request().IdempotencyKey
		}, pulls.ErrConflict},
		"malformed key": {func(r *pulls.MergeRequest) { r.IdempotencyKey = "a b" }, pulls.ErrInvalid},
	} {
		changed := r
		c.change(&changed)
		replay(name, changed, none, c.want)
	}

	mustSettle(t, db, receipt(op, receiptCanceled))
	op.State = "cancelled" //nolint:misspell // The receipt's spelling.
	replay("canceled", r, op, nil)
}
