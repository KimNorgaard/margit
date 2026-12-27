package pulls_test

import (
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const receiptCanceled = storageapiv1.Cancelled //nolint:misspell // The receipt's spelling.

// fastForward returns an open whose version storage can merge.
func fastForward() pulls.OpenRequest {
	r := request()
	r.MergeBaseOID = r.TargetOID
	return r
}

func mustOpenFastForward(t *testing.T, db *sql.DB) pulls.PullRequest {
	t.Helper()
	a := opens(t, db, fastForward())
	return mustPublish(t, a, answer(a.mustStart(t)))
}

// receipt returns what storage answers for op.
func receipt(op pulls.MergeOperation, outcome storageapiv1.MergeReceiptOutcome) storageapiv1.MergeReceipt {
	return storageapiv1.MergeReceipt{
		Binding: op.Binding, Outcome: outcome, Seq: 7,
		EntryKey: "repos/" + op.Binding.RepositoryId + "/wal/00000000000000000007-01JW0000000000000000000001",
	}
}

func mustSettle(t *testing.T, db *sql.DB, got storageapiv1.MergeReceipt) {
	t.Helper()
	if err := pulls.SettleMerge(t.Context(), db, got); err != nil {
		t.Fatalf("SettleMerge: %v", err)
	}
}

// mergeRows returns every row that a reservation or a settlement could change.
func mergeRows(t *testing.T, db *sql.DB) string {
	t.Helper()
	var rows string
	if err := db.QueryRowContext(t.Context(), `
SELECT concat_ws(' / ',
	(SELECT string_agg(p::text, ', ' ORDER BY p.id) FROM margit_collaboration.pull_requests p),
	(SELECT string_agg(m::text, ', ' ORDER BY m.operation_id) FROM margit_collaboration.merge_operations m),
	(SELECT string_agg(k::text, ', ' ORDER BY k.idempotency_key) FROM margit_collaboration.idempotency_keys k))`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

// Each outcome changes both rows, and only those of its own operation.
func TestSettleMerge(t *testing.T) {
	for outcome, state := range map[storageapiv1.MergeReceiptOutcome]string{
		storageapiv1.Committed: "merged",
		receiptCanceled:        "open",
	} {
		t.Run(string(outcome), func(t *testing.T) {
			db, _ := newDatabase(t)
			pr := mustOpenFastForward(t, db)
			second := fastForward()
			second.IdempotencyKey = "key-2"
			a := opens(t, db, second)
			other := mustPublish(t, a, answer(a.mustStart(t)))
			op := mustReserveMerge(t, db, merging(pr))
			r := merging(other)
			r.IdempotencyKey = "merge-2"
			otherOp := mustReserveMerge(t, db, r)

			// The deadline releases nothing, and a receipt also counts after it.
			exec(t, db, `UPDATE margit_collaboration.merge_operations SET deadline = now() - interval '1 hour'`)

			mustSettle(t, db, receipt(op, outcome))
			pr.State, other.State = state, "merging"
			for _, want := range []pulls.PullRequest{pr, other} {
				if got := mustGet(t, db, want.ID); got != want {
					t.Errorf("got %+v, want %+v", got, want)
				}
			}
			got := mustReserveMerge(t, db, merging(pr))
			if got.State != string(outcome) || !reflect.DeepEqual(got.Binding, op.Binding) {
				t.Errorf("got %+v, want %s with the binding %+v", got, outcome, op.Binding)
			}
			if got := mustReserveMerge(t, db, r); got.State != "pending" || !reflect.DeepEqual(got.Binding, otherOp.Binding) {
				t.Errorf("other operation: got %+v, want it pending", got)
			}
		})
	}
}

// A receipt can arrive again on any pod, also once the pull request has moved on.
func TestSettleMergeReplay(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenFastForward(t, db)
	first := mustReserveMerge(t, db, merging(pr))
	again := func(name string, got storageapiv1.MergeReceipt, want error) {
		t.Helper()
		before := mergeRows(t, db)
		if err := pulls.SettleMerge(t.Context(), db, got); !errors.Is(err, want) {
			t.Errorf("%s: got %v, want %v", name, err, want)
		}
		if after := mergeRows(t, db); after != before {
			t.Errorf("%s: the rows changed from %s to %s", name, before, after)
		}
	}

	canceled := receipt(first, receiptCanceled)
	mustSettle(t, db, canceled)
	again("canceled", canceled, nil)
	again("other outcome", receipt(first, storageapiv1.Committed), pulls.ErrReceiptMismatch)

	r := merging(pr)
	r.IdempotencyKey = "merge-2"
	second := mustReserveMerge(t, db, r)
	again("canceled, during the second merge", canceled, nil)
	again("other outcome, during the second merge", receipt(first, storageapiv1.Committed), pulls.ErrReceiptMismatch)

	committed := receipt(second, storageapiv1.Committed)
	mustSettle(t, db, committed)
	again("committed", committed, nil)
	again("canceled, after the second merge", canceled, nil)
	again("canceled after the commit", receipt(second, receiptCanceled), pulls.ErrReceiptMismatch)
	changed := committed
	changed.Binding.Marker = "initial-01JM0000000000000000000009"
	again("committed with another marker", changed, pulls.ErrReceiptMismatch)
}

// Every value of the binding counts. The loop over the fields also covers one that
// a later API adds.
func TestSettleMergeMismatch(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenFastForward(t, db)
	op := mustReserveMerge(t, db, merging(pr))
	before := mergeRows(t, db)
	refused := func(name string, got storageapiv1.MergeReceipt, want error) {
		t.Helper()
		if err := pulls.SettleMerge(t.Context(), db, got); !errors.Is(err, want) {
			t.Errorf("%s: got %v, want %v", name, err, want)
		}
		if after := mergeRows(t, db); after != before {
			t.Fatalf("%s: the rows changed from %s to %s", name, before, after)
		}
	}

	// These three find the rows, so another value finds none.
	lookups := map[string]bool{"RepositoryId": true, "PullRequestId": true, "OperationId": true}
	for _, outcome := range []storageapiv1.MergeReceiptOutcome{storageapiv1.Committed, receiptCanceled} {
		for i := range reflect.TypeFor[storageapiv1.MergeBinding]().NumField() {
			got := receipt(op, outcome)
			name := reflect.TypeFor[storageapiv1.MergeBinding]().Field(i).Name
			switch f := reflect.ValueOf(&got.Binding).Elem().Field(i).Addr().Interface().(type) {
			case *string:
				*f += "0"
			case *[]byte:
				*f = append([]byte("0"), *f...)
			default:
				t.Fatalf("no other value for %s", name)
			}
			want := pulls.ErrReceiptMismatch
			if lookups[name] {
				want = pulls.ErrNotFound
			}
			refused(name+", "+string(outcome), got, want)
		}
	}
	for _, outcome := range []storageapiv1.MergeReceiptOutcome{"", "pending", "merged"} {
		refused("outcome "+string(outcome), receipt(op, outcome), pulls.ErrReceiptMismatch)
	}

	// The operation of one pull request can't settle another one.
	second := fastForward()
	second.IdempotencyKey = "key-2"
	a := opens(t, db, second)
	other := mustPublish(t, a, answer(a.mustStart(t)))
	before = mergeRows(t, db)
	got := receipt(op, storageapiv1.Committed)
	got.Binding.PullRequestId = other.ID
	refused("other pull request", got, pulls.ErrReceiptMismatch)
	mustSettle(t, db, receipt(op, storageapiv1.Committed))
}

// No constraint ties the two rows together, so a pull request that isn't merging
// at the version leaves the operation pending.
func TestSettleMergeInconsistent(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenFastForward(t, db)
	op := mustReserveMerge(t, db, merging(pr))
	refused := func(name string) {
		t.Helper()
		for _, outcome := range []storageapiv1.MergeReceiptOutcome{storageapiv1.Committed, receiptCanceled} {
			before := mergeRows(t, db)
			if err := pulls.SettleMerge(t.Context(), db, receipt(op, outcome)); err == nil {
				t.Errorf("%s, %s: got no error", name, outcome)
			}
			if after := mergeRows(t, db); after != before {
				t.Errorf("%s, %s: the rows changed from %s to %s", name, outcome, before, after)
			}
		}
	}
	for _, state := range []string{"open", "closed", "merged"} {
		exec(t, db, `UPDATE margit_collaboration.pull_requests SET state = $1`, state)
		refused(state)
	}

	exec(t, db, `UPDATE margit_collaboration.pull_requests SET state = 'merging'`)
	addVersion(t, db, pr.ID)
	refused("other version")

	// Only the version was in the way.
	exec(t, db, `UPDATE margit_collaboration.pull_requests SET current_version_id = $1`, pr.Version.ID)
	mustSettle(t, db, receipt(op, storageapiv1.Committed))
}

// Two settlements, and a settlement and a retry of the reservation, wait for the
// same row. The second one sees what the first one committed.
func TestSettleMergeRaces(t *testing.T) {
	const lock = `SELECT FROM margit_collaboration.pull_requests WHERE id = $1 FOR UPDATE`
	t.Run("same receipt", func(t *testing.T) {
		db, _ := newDatabase(t)
		pr := mustOpenFastForward(t, db)
		got := receipt(mustReserveMerge(t, db, merging(pr)), storageapiv1.Committed)
		run := func() error { return pulls.SettleMerge(t.Context(), db, got) }
		if first, second := inOrderAfter(t, db, holding(t, db, lock, pr.ID), run, run); first != nil || second != nil {
			t.Errorf("got %v and %v, want no error", first, second)
		}
		if got := mustGet(t, db, pr.ID); got.State != "merged" {
			t.Errorf("state %s, want merged", got.State)
		}
		wantOperations(t, db, "committed")
	})
	for name, settleFirst := range map[string]bool{"settlement, then retry": true, "retry, then settlement": false} {
		t.Run(name, func(t *testing.T) {
			db, _ := newDatabase(t)
			pr := mustOpenFastForward(t, db)
			got := receipt(mustReserveMerge(t, db, merging(pr)), receiptCanceled)
			first := func() error { return pulls.SettleMerge(t.Context(), db, got) }
			second := func() error { return reserve(t.Context(), db, pr) }
			if !settleFirst {
				first, second = second, first
			}
			if a, b := inOrderAfter(t, db, holding(t, db, lock, pr.ID), first, second); a != nil || b != nil {
				t.Errorf("got %v and %v, want no error", a, b)
			}
			if got := mustGet(t, db, pr.ID); got != pr {
				t.Errorf("got %+v, want %+v", got, pr)
			}
			wantOperations(t, db, "cancelled") //nolint:misspell // The receipt's spelling.
		})
	}
}

// A change that a pending merge refused succeeds with the same key once storage
// has canceled the merge, and never once it has committed.
func TestSettleMergeThenChange(t *testing.T) {
	for name, prepare := range changes {
		for _, outcome := range []storageapiv1.MergeReceiptOutcome{storageapiv1.Committed, receiptCanceled} {
			t.Run(name+", "+string(outcome), func(t *testing.T) {
				db, _ := newDatabase(t)
				pr := mustOpenFastForward(t, db)
				change := prepare(t, db, pr)
				op := mustReserveMerge(t, db, merging(pr))
				if err := change(db); !errors.Is(err, pulls.ErrMerging) {
					t.Fatalf("while pending: got %v, want ErrMerging", err)
				}
				mustSettle(t, db, receipt(op, outcome))
				err := change(db)
				if outcome == receiptCanceled {
					if err != nil {
						t.Errorf("after the cancellation: %v", err)
					}
					return
				}
				want := pulls.ErrMerged
				if name == "publication" {
					want = pulls.ErrSuperseded
				}
				if !errors.Is(err, want) {
					t.Errorf("after the merge: got %v, want %v", err, want)
				}
				if got := mustGet(t, db, pr.ID); got.State != "merged" || got.Version != pr.Version {
					t.Errorf("got %+v, want it merged at %+v", got, pr.Version)
				}
			})
		}
	}
}

func TestSettleMergeLostReply(t *testing.T) {
	db, cfg := newDatabase(t)
	pr := mustOpenFastForward(t, db)
	got := receipt(mustReserveMerge(t, db, merging(pr)), storageapiv1.Committed)
	faulty, lost := losingCommits(t, cfg)
	if err := pulls.SettleMerge(t.Context(), faulty, got); err == nil || !lost.Load() {
		t.Fatalf("got %v, reply lost %v, want an error", err, lost.Load())
	}
	mustSettle(t, db, got)
	if got := mustGet(t, db, pr.ID); got.State != "merged" {
		t.Errorf("state %s, want merged", got.State)
	}
	wantOperations(t, db, "committed")
}

// The connection ends before the commit, and neither row changes.
func TestSettleMergeStopped(t *testing.T) {
	db, cfg := newDatabase(t)
	pr := mustOpenFastForward(t, db)
	got := receipt(mustReserveMerge(t, db, merging(pr)), storageapiv1.Committed)
	before := mergeRows(t, db)
	stopped := false
	traced := cfg.Copy()
	traced.Tracer = afterQuery(func(sql string) {
		if !stopped && strings.HasPrefix(sql, "\nWITH settled AS") {
			stopped = true
			exec(t, db, `
SELECT pg_terminate_backend(pid, 10000) FROM pg_stat_activity
WHERE datname = current_database() AND state = 'idle in transaction'`)
		}
	})
	if err := pulls.SettleMerge(t.Context(), connect(t, traced), got); err == nil || !stopped {
		t.Errorf("got %v, stopped %v, want an error", err, stopped)
	}
	if after := mergeRows(t, db); after != before {
		t.Errorf("the rows changed from %s to %s", before, after)
	}
	mustSettle(t, db, got)
}

// The grants to merge in docs/deployment.md, on top of those to register, are
// enough to reserve, retry, read and settle a merge, and the role still registers.
func TestMergeWithDocumentedGrants(t *testing.T) {
	db, cfg := newDatabase(t)
	serve := registeringRole(t, db, cfg)
	pr := mustOpenFastForward(t, serve)
	denied := func(name string, err error) {
		t.Helper()
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != "42501" {
			t.Errorf("%s: got %v, want insufficient_privilege", name, err)
		}
	}
	before := mergeRows(t, db)
	denied("reserve with only the grants to register", reserve(t.Context(), serve, pr))
	if after := mergeRows(t, db); after != before {
		t.Errorf("the rows changed from %s to %s", before, after)
	}
	grantDocumented(t, db, serve, "GRANT\n  SELECT (repository_id, operation_id, ")

	// Recovery reads the pending merges in the order of their index.
	wantPending := func(name, want string) {
		t.Helper()
		var got string
		if err := serve.QueryRowContext(t.Context(), `
SELECT coalesce(string_agg(operation_id, ' ' ORDER BY repository_id DESC, pull_request_id DESC), '')
FROM margit_collaboration.merge_operations
WHERE state = 'pending' AND (repository_id, pull_request_id) < ('~', '')`).Scan(&got); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got != want {
			t.Errorf("%s: pending merges are %q, want %q", name, got, want)
		}
	}
	op := mustReserveMerge(t, serve, merging(pr))
	if got := mustReserveMerge(t, serve, merging(pr)); !reflect.DeepEqual(got, op) {
		t.Errorf("retry: got %+v, want %+v", got, op)
	}
	wantPending("reserved", op.Binding.OperationId)
	exec(t, db, `UPDATE margit_collaboration.idempotency_keys SET request_digest = $1 WHERE merge_operation_id = $2`,
		keyDigest("browser-merge", pr.ID, pr.Version.ID), op.Binding.OperationId)
	if got, err := pulls.PendingBrowserMerge(t.Context(), serve, repo, pr.ID, merging(pr).Actor); err != nil || !reflect.DeepEqual(got, op) {
		t.Errorf("PendingBrowserMerge: got %+v, %v, want %+v", got, err, op)
	}
	exec(t, db, `UPDATE margit_collaboration.idempotency_keys SET request_digest = $1 WHERE merge_operation_id = $2`,
		keyDigest("merge", pr.ID, pr.Version.ID), op.Binding.OperationId)
	mustSettle(t, serve, receipt(op, receiptCanceled))
	op.State = string(receiptCanceled)
	if got := mustReserveMerge(t, serve, merging(pr)); !reflect.DeepEqual(got, op) {
		t.Errorf("retry after the cancellation: got %+v, want %+v", got, op)
	}
	wantPending("canceled", "")

	a := refreshes(t, serve, refreshing(pr))
	current := mustPublish(t, a, answer(a.mustStart(t)))
	r := merging(current)
	r.IdempotencyKey = "merge-2"
	second := mustReserveMerge(t, serve, r)
	wantPending("second merge", second.Binding.OperationId)

	const operations = "margit_collaboration.merge_operations"
	queries := map[string]string{
		"insert a state":       `INSERT INTO ` + operations + ` (state) VALUES ('committed')`,
		"insert a time":        `INSERT INTO ` + operations + ` (created_at) VALUES (now())`,
		"read a time":          `SELECT created_at FROM ` + operations,
		"delete a merge":       `DELETE FROM ` + operations,
		"truncate the merges":  `TRUNCATE ` + operations,
		"change a key's merge": `UPDATE margit_collaboration.idempotency_keys SET merge_operation_id = NULL`,
		"delete a key":         `DELETE FROM margit_collaboration.idempotency_keys`,
	}
	for _, column := range []string{
		"repository_id", "operation_id", "org", "repo", "request_digest", "marker", "forge_client_id", "pull_request_id",
		"version_id", "source_ref", "target_ref", "source_oid", "target_oid", "merge_base_oid", "actor_account_id",
		"actor_subject", "deadline", "created_at",
	} {
		queries["change "+column] = `UPDATE ` + operations + ` SET ` + column + ` = DEFAULT`
	}
	for name, query := range queries {
		_, err := serve.ExecContext(t.Context(), query)
		denied(name, err)
	}

	mustSettle(t, serve, receipt(second, storageapiv1.Committed))
	wantPending("committed", "")
	if got := mustGet(t, serve, pr.ID); got.State != "merged" || got.Version != current.Version {
		t.Errorf("got %+v, want it merged at %+v", got, current.Version)
	}
}

// Taking the grants to merge back in the documented order stops new merges first,
// and leaves the rest until no merge is pending.
func TestTakeBackMergeGrants(t *testing.T) {
	db, cfg := newDatabase(t)
	serve := registeringRole(t, db, cfg)
	pr := mustOpenFastForward(t, serve)
	grantDocumented(t, db, serve, "GRANT\n  SELECT (repository_id, operation_id, ")
	op := mustReserveMerge(t, serve, merging(pr))
	r := fastForward()
	r.IdempotencyKey = "key-2"
	a := opens(t, serve, r)
	other := mustPublish(t, a, answer(a.mustStart(t)))
	next := merging(other)
	next.IdempotencyKey = "merge-2"
	denied := func(name string, err error) {
		t.Helper()
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != "42501" {
			t.Errorf("%s: got %v, want insufficient_privilege", name, err)
		}
	}

	exec(t, db, documentedFor(t, serve, "REVOKE INSERT ON margit_collaboration.merge_operations "))
	before := mergeRows(t, db)
	_, err := pulls.ReserveMerge(t.Context(), serve, next)
	denied("reserve after new merges were stopped", err)
	if after := mergeRows(t, db); after != before {
		t.Errorf("the rows changed from %s to %s", before, after)
	}
	if got := mustReserveMerge(t, serve, merging(pr)); !reflect.DeepEqual(got, op) {
		t.Errorf("retry: got %+v, want %+v", got, op)
	}

	// The block fails while the merge is pending. It leaves its connection in a failed
	// transaction, which the rollback ends.
	revoke := documentedFor(t, serve, "BEGIN;\nLOCK TABLE margit_collaboration.merge_operations ")
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, err = conn.ExecContext(t.Context(), revoke)
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Message != "a merge is pending" {
		t.Fatalf("take back with a pending merge: got %v, want a refusal", err)
	}
	if _, err := conn.ExecContext(t.Context(), "ROLLBACK"); err != nil {
		t.Fatal(err)
	}

	mustSettle(t, serve, receipt(op, storageapiv1.Committed))

	// A promoted standby can still have every grant. Setting its grants for a forge that
	// registers but no longer merges takes back only those to merge.
	grantDocumented(t, db, serve, "GRANT\n  SELECT (repository_id, operation_id, ")
	grantDocumented(t, db, serve, "REVOKE SELECT, INSERT ON margit_collaboration.pull_requests ")
	grantDocumented(t, db, serve, "GRANT INSERT (created_at) ON ")
	exec(t, db, revoke)
	r.IdempotencyKey = "key-4"
	a = opens(t, serve, r)
	mustPublish(t, a, answer(a.mustStart(t)))

	grantDocumented(t, db, serve, "REVOKE INSERT (created_at) ON ")
	denied("settle without the grants", pulls.SettleMerge(t.Context(), serve, receipt(op, storageapiv1.Committed)))
	if got := mustGet(t, serve, pr.ID); got.State != "merged" {
		t.Errorf("the state is %q, want merged", got.State)
	}
	if got := mustGet(t, serve, other.ID); got.State != "open" {
		t.Errorf("the state of the other pull request is %q, want open", got.State)
	}
	open := request()
	open.IdempotencyKey = "key-3"
	mustOpen(t, serve, open)
}
