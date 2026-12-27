package pulls_test

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"github.com/KimNorgaard/margit/pkg/api/reviewdigest"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

func mustReserveMerge(t *testing.T, db *sql.DB, r pulls.MergeRequest) pulls.MergeOperation {
	t.Helper()
	op, err := pulls.ReserveMerge(t.Context(), db, r)
	if err != nil {
		t.Fatalf("ReserveMerge: %v", err)
	}
	return op
}

// wantNotReserved checks that r gets want and leaves no operation, no key and the
// state of the pull request as it is.
func wantNotReserved(t *testing.T, db *sql.DB, name string, r pulls.MergeRequest, want error) {
	t.Helper()
	before := mergeRows(t, db)
	if got, err := pulls.ReserveMerge(t.Context(), db, r); !errors.Is(err, want) || !reflect.ValueOf(got).IsZero() {
		t.Errorf("%s: got %+v, %v, want %v", name, got, err, want)
	}
	if after := mergeRows(t, db); after != before {
		t.Errorf("%s: the rows changed from %s to %s", name, before, after)
	}
}

// wantOperations checks the states of all merge operations, oldest first.
func wantOperations(t *testing.T, db *sql.DB, want string) {
	t.Helper()
	var got string
	if err := db.QueryRowContext(t.Context(), `
SELECT coalesce(string_agg(state, ' ' ORDER BY created_at), '') FROM margit_collaboration.merge_operations`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("merge operations are %q, want %q", got, want)
	}
}

func TestReserveMerge(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	r := merging(pr)
	op := mustReserveMerge(t, db, r)

	v := pr.Version
	want := storageapiv1.MergeBinding{
		OperationId: op.Binding.OperationId, Marker: marker, ForgeClientId: r.ForgeClientID,
		RepositoryId: repo, PullRequestId: pr.ID, VersionId: v.ID,
		SourceRefRaw: []byte(v.SourceRef), TargetRefRaw: []byte(v.TargetRef),
		SourceOid: v.SourceOID, TargetOid: v.TargetOID, MergeBase: v.MergeBaseOID,
		ActorAccountId: r.Actor.AccountID, ActorSubject: r.Actor.Subject,
	}
	want.RequestDigest = hex.EncodeToString(reviewdigest.Merge(&margitv1.MergeBinding{
		OperationId: want.OperationId, Marker: want.Marker, ForgeClientId: want.ForgeClientId,
		RepoId: want.RepositoryId, PullRequestId: want.PullRequestId, VersionId: want.VersionId,
		SourceRef: want.SourceRefRaw, TargetRef: want.TargetRefRaw,
		SourceOid: want.SourceOid, TargetOid: want.TargetOid, MergeBase: want.MergeBase,
		ActorAccountId: want.ActorAccountId, ActorSubject: want.ActorSubject,
	}))
	if op.Org != r.Org || op.Repo != r.Repo || op.State != "pending" || !reflect.DeepEqual(op.Binding, want) {
		t.Errorf("got %+v, want the binding %+v", op, want)
	}

	// created_at is the start of the transaction, which waited for nothing here.
	var ahead float64
	if err := db.QueryRowContext(t.Context(), `
SELECT extract(epoch FROM deadline - created_at)::float8 FROM margit_collaboration.merge_operations`).Scan(&ahead); err != nil {
		t.Fatal(err)
	}
	if d := time.Duration(ahead * float64(time.Second)); d < 15*time.Minute || d > 16*time.Minute {
		t.Errorf("the deadline is %v ahead, want 15 minutes", d)
	}
	pr.State = "merging"
	if got := mustGet(t, db, pr.ID); got != pr {
		t.Errorf("got %+v, want %+v", got, pr)
	}
	wantKeys(t, db, 2)
	wantVersions(t, db, 1)
}

// The binding holds the values of the current version and of its own registration,
// whatever other registrations the pull request has. A later version without one
// can't be merged.
func TestReserveMergeLaterVersion(t *testing.T) {
	const (
		secondMarker = "initial-01JM0000000000000000000001"
		thirdMarker  = "initial-01JM0000000000000000000002"
	)
	db, _ := newDatabase(t)
	refresh := refreshing(mustOpenRegistered(t, db))
	reg, err := pulls.StartRefreshRegistration(t.Context(), db, refresh, secondMarker)
	if err != nil {
		t.Fatal(err)
	}
	pr := mustPublish(t, refreshes(t, db, refresh), answer(reg))

	next := refreshing(pr)
	next.IdempotencyKey = "refresh-2"
	next.SourceOID, next.TargetOID, next.MergeBaseOID = strings.Repeat("7", 40), strings.Repeat("8", 40), strings.Repeat("9", 40)
	if _, err := pulls.StartRefreshRegistration(t.Context(), db, next, thirdMarker); err != nil {
		t.Fatal(err)
	}

	got := mustReserveMerge(t, db, merging(pr)).Binding
	want := got
	want.VersionId, want.Marker = reg.Version.ID, secondMarker
	want.SourceOid, want.TargetOid, want.MergeBase = refresh.SourceOID, refresh.TargetOID, refresh.MergeBaseOID
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}

	settle(t, db, pr.ID, "open")
	next.IdempotencyKey = "refresh-3"
	r := merging(mustRefresh(t, db, next))
	r.IdempotencyKey = "merge-2"
	wantNotReserved(t, db, "later version without registration", r, pulls.ErrUnregistered)
}

// The 15 minutes start after the wait for the pull request. Counted from the start
// of the transaction, a long wait would leave less time to confirm the merge.
func TestReserveMergeDeadlineAfterWait(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	release := holding(t, db, `SELECT FROM margit_collaboration.pull_requests WHERE id = $1 FOR UPDATE`, pr.ID)
	reserved := make(chan error, 1)
	go func() { reserved <- reserve(t.Context(), db, pr) }()
	waitForLocks(t, db, 1)

	now := func() (at time.Time) {
		t.Helper()
		if err := db.QueryRowContext(t.Context(), `SELECT clock_timestamp()`).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	before := now()
	release()
	if err := <-reserved; err != nil {
		t.Fatal(err)
	}
	after := now()
	const ahead = 15 * time.Minute
	if got := mustReserveMerge(t, db, merging(pr)).Deadline; got.Before(before.Add(ahead)) || got.After(after.Add(ahead)) {
		t.Errorf("the deadline is %v, want 15 minutes after %v to %v", got, before, after)
	}
}

// A retry returns the operation that its key names, whatever happened since. A
// canceled merge opens the pull request at the same version, and only another key
// can then reserve it again.
func TestReserveMergeReplay(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	r := merging(pr)
	op := mustReserveMerge(t, db, r)

	again := r
	again.Actor.Subject = issuer + "bob-2"
	again.Org, again.Repo, again.ForgeClientID = "acme-2", "app-2", "forge-2"
	other := r
	other.IdempotencyKey = "merge-2"
	for name, retry := range map[string]pulls.MergeRequest{"same": r, "other login and names": again} {
		if got := mustReserveMerge(t, db, retry); !reflect.DeepEqual(got, op) {
			t.Errorf("%s, pending: got %+v, want %+v", name, got, op)
		}
	}
	wantNotReserved(t, db, "another key while pending", other, pulls.ErrMerging)

	settle(t, db, pr.ID, "open")
	op.State = "cancelled" //nolint:misspell // The receipt's spelling.
	if got := mustReserveMerge(t, db, r); !reflect.DeepEqual(got, op) {
		t.Errorf("canceled: got %+v, want %+v", got, op)
	}
	if got := mustGet(t, db, pr.ID); got != pr {
		t.Errorf("after the retry: got %+v, want %+v", got, pr)
	}

	second := mustReserveMerge(t, db, other)
	if second.Binding.OperationId == op.Binding.OperationId || second.State != "pending" {
		t.Errorf("another key: got %+v, want a new operation", second)
	}
	if got := mustReserveMerge(t, db, r); !reflect.DeepEqual(got, op) {
		t.Errorf("first key during the second merge: got %+v, want %+v", got, op)
	}
	settle(t, db, pr.ID, "merged")
	second.State = "committed"
	if got := mustReserveMerge(t, db, other); !reflect.DeepEqual(got, second) {
		t.Errorf("merged: got %+v, want %+v", got, second)
	}
	other.IdempotencyKey = "merge-3"
	wantNotReserved(t, db, "after the merge", other, pulls.ErrMerged)
	wantOperations(t, db, "cancelled committed") //nolint:misspell // The receipt's spelling.
	wantKeys(t, db, 3)
}

func TestReserveMergeRefused(t *testing.T) {
	db, _ := newDatabase(t)
	unregistered := request()
	unregistered.IdempotencyKey = "unregistered"
	wantNotReserved(t, db, "not registered", merging(mustOpen(t, db, unregistered)), pulls.ErrUnregistered)

	first := mustOpenRegistered(t, db)
	for name, change := range map[string]func(*pulls.MergeRequest){
		"other repository":     func(r *pulls.MergeRequest) { r.Version.RepositoryID = otherRepo },
		"unknown pull request": func(r *pulls.MergeRequest) { r.Version.PullRequestID = "01JP0000000000000000000009" },
		"unknown version":      func(r *pulls.MergeRequest) { r.Version.VersionID = "01JV0000000000000000000009" },
	} {
		r := merging(first)
		change(&r)
		wantNotReserved(t, db, name, r, pulls.ErrNotFound)
	}
	unknown := merging(first)
	unknown.Version.PullRequestID = "01JP0000000000000000000009"
	unknown.Actor, unknown.IdempotencyKey = request().Opener, request().IdempotencyKey
	wantNotReserved(t, db, "used key, unknown pull request", unknown, pulls.ErrConflict)

	a := refreshes(t, db, refreshing(first))
	reg := a.mustStart(t)
	pending := merging(first)
	pending.Version.VersionID = reg.Version.ID
	wantNotReserved(t, db, "version before its publication", pending, pulls.ErrNotFound)
	current := mustPublish(t, a, answer(reg))
	wantNotReserved(t, db, "old version", merging(first), pulls.ErrStale)

	// The key counts more than the state, and one merge can't use that of another.
	r := merging(current)
	r.IdempotencyKey = refreshing(first).IdempotencyKey
	wantNotReserved(t, db, "key of a refresh", r, pulls.ErrConflict)
	r = merging(first)
	r.IdempotencyKey = refreshing(first).IdempotencyKey
	wantNotReserved(t, db, "key of a refresh, old version", r, pulls.ErrConflict)

	mustReserve(t, db, current)
	wantNotReserved(t, db, "key of another merge", merging(first), pulls.ErrConflict)
	end := closing(current)
	end.IdempotencyKey = merging(current).IdempotencyKey
	if got, err := pulls.Close(t.Context(), db, end); !errors.Is(err, pulls.ErrConflict) {
		t.Errorf("Close with the key of a merge: got %+v, %v, want ErrConflict", got, err)
	}

	settle(t, db, current.ID, "open")
	mustClose(t, db, closing(current))
	r = merging(current)
	r.IdempotencyKey = "merge-2"
	wantNotReserved(t, db, "closed", r, pulls.ErrClosed)
}

// The key belongs to an account, so another person can use the same one.
func TestReserveMergeKeyScope(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	mustReserve(t, db, pr)
	r := merging(pr)
	r.Actor = request().Opener
	wantNotReserved(t, db, "another account", r, pulls.ErrMerging)
	settle(t, db, pr.ID, "open")
	if op := mustReserveMerge(t, db, r); op.Binding.ActorAccountId != alice {
		t.Errorf("got %+v, want a merge by the other account", op)
	}
}

// These come from storage and the configuration. The table refuses them, and the
// pull request stays open.
func TestReserveMergeInvalid(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	for name, change := range map[string]func(*pulls.MergeRequest){
		"organization": func(r *pulls.MergeRequest) { r.Org = "" },
		"name":         func(r *pulls.MergeRequest) { r.Repo = "app.git" },
		"client":       func(r *pulls.MergeRequest) { r.ForgeClientID = "" },
		"subject":      func(r *pulls.MergeRequest) { r.Actor.Subject = "bob" },
	} {
		r := merging(pr)
		change(&r)
		if got, err := pulls.ReserveMerge(t.Context(), db, r); err == nil {
			t.Errorf("%s: got %+v, want an error", name, got)
		}
	}
	for _, key := range []string{"", "a b", strings.Repeat("k", 256)} {
		r := merging(pr)
		r.IdempotencyKey = key
		wantNotReserved(t, db, "key "+key, r, pulls.ErrInvalid)
	}
	if got := mustGet(t, db, pr.ID); got != pr {
		t.Errorf("got %+v, want %+v", got, pr)
	}
	wantOperations(t, db, "")
	wantKeys(t, db, 1)
}

// Two merges with four attempts each make one reservation.
func TestConcurrentReserveMerge(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	type result struct {
		key string
		op  pulls.MergeOperation
		err error
	}
	const n = 8
	start, results := make(chan struct{}), make(chan result, n)
	for i := range n {
		r := merging(pr)
		r.IdempotencyKey = fmt.Sprintf("merge-%d", i%2)
		go func() {
			<-start
			op, err := pulls.ReserveMerge(t.Context(), db, r)
			results <- result{r.IdempotencyKey, op, err}
		}()
	}
	close(start)

	var won []result
	for range n {
		res := <-results
		switch {
		case res.err == nil:
			won = append(won, res)
		case !errors.Is(res.err, pulls.ErrMerging):
			t.Errorf("%s: got %v, want success or ErrMerging", res.key, res.err)
		}
	}
	if len(won) != n/2 {
		t.Errorf("%d successes, want %d", len(won), n/2)
	}
	for _, res := range won {
		if res.key != won[0].key || !reflect.DeepEqual(res.op, won[0].op) {
			t.Errorf("got %+v and %+v, want one operation", res, won[0])
		}
	}
	wantOperations(t, db, "pending")
	wantKeys(t, db, 2)
}

// A retry waits for the pull request while the merge is canceled. It must see the
// key after the wait and not reserve the open pull request again.
func TestReserveMergeRetryDuringCancel(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	op := mustReserveMerge(t, db, merging(pr))

	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	for _, query := range []string{
		`UPDATE margit_collaboration.pull_requests SET state = 'open'`,
		`UPDATE margit_collaboration.merge_operations SET state = 'cancelled'`,
	} {
		if _, err := tx.ExecContext(t.Context(), query); err != nil {
			t.Fatal(err)
		}
	}
	type result struct {
		op  pulls.MergeOperation
		err error
	}
	retry := make(chan result, 1)
	go func() {
		got, err := pulls.ReserveMerge(t.Context(), db, merging(pr))
		retry <- result{got, err}
	}()
	waitForLocks(t, db, 1)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	op.State = "cancelled" //nolint:misspell // The receipt's spelling.
	if res := <-retry; res.err != nil || !reflect.DeepEqual(res.op, op) {
		t.Errorf("got %+v, %v, want %+v", res.op, res.err, op)
	}
	if got := mustGet(t, db, pr.ID); got != pr {
		t.Errorf("got %+v, want %+v", got, pr)
	}
	wantKeys(t, db, 2)
}

// Another request takes the key after the reservation read it. The reservation
// rolls back.
func TestReserveMergeRacesKey(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	remark := comment(pr)
	r := merging(pr)
	r.Actor, r.IdempotencyKey = remark.Author, remark.IdempotencyKey

	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	if _, err := tx.ExecContext(t.Context(), `
INSERT INTO margit_collaboration.idempotency_keys
	(repository_id, pull_request_id, version_id, account_id, idempotency_key, request_digest)
VALUES ($1, $2, $3, $4, $5, $6)`, repo, pr.ID, pr.Version.ID, r.Actor.AccountID, r.IdempotencyKey, make([]byte, 48)); err != nil {
		t.Fatal(err)
	}
	reserved := make(chan error, 1)
	go func() {
		_, err := pulls.ReserveMerge(t.Context(), db, r)
		reserved <- err
	}()
	waitForLocks(t, db, 1)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-reserved; !errors.Is(err, pulls.ErrConflict) {
		t.Errorf("got %v, want ErrConflict", err)
	}
	if got := mustGet(t, db, pr.ID); got != pr {
		t.Errorf("got %+v, want %+v", got, pr)
	}
	wantOperations(t, db, "")
}

// afterQuery runs at the end of each query, before the client sends the next one.
type afterQuery func(sql string)

type tracedSQL struct{}

func (afterQuery) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, tracedSQL{}, data.SQL)
}

func (f afterQuery) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if sql, ok := ctx.Value(tracedSQL{}).(string); ok {
		f(sql)
	}
}

// The first publication commits after a reservation found no row to lock, and
// another request with the same key reserves and cancels a merge. The first
// reservation returns that merge if it can still see the key, and must not reserve
// a second one, which no key would name.
func TestReserveMergeRacesFirstPublication(t *testing.T) {
	for name, tt := range map[string]struct {
		after string // the end of the query that the publication follows
		want  error
	}{
		"before the key is read": {"FOR NO KEY UPDATE", nil},
		"after the key is read":  {"AND account_id = $2 AND idempotency_key = $3", pulls.ErrNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			db, cfg := newDatabase(t)
			a := opens(t, db, request())
			reg := a.mustStart(t)
			r := merging(pulls.PullRequest{RepositoryID: reg.RepositoryID, ID: reg.PullRequestID, Version: reg.Version})

			var (
				pr        pulls.PullRequest
				other     pulls.MergeOperation
				published bool
			)
			traced := cfg.Copy()
			traced.Tracer = afterQuery(func(sql string) {
				if published || !strings.HasSuffix(sql, tt.after) {
					return
				}
				published = true
				pr = mustPublish(t, a, answer(reg))
				other = mustReserveMerge(t, db, r)
				settle(t, db, pr.ID, "open")
				other.State = "cancelled" //nolint:misspell // The receipt's spelling.
			})
			got, err := pulls.ReserveMerge(t.Context(), connect(t, traced), r)
			if !published {
				t.Fatal("the pull request wasn't published during the reservation")
			}
			var want pulls.MergeOperation
			if tt.want == nil {
				want = other
			}
			if !errors.Is(err, tt.want) || !reflect.DeepEqual(got, want) {
				t.Errorf("got %+v, %v, want %+v, %v", got, err, want, tt.want)
			}
			if got := mustGet(t, db, pr.ID); got != pr {
				t.Errorf("got %+v, want %+v", got, pr)
			}
			wantOperations(t, db, "cancelled") //nolint:misspell // The receipt's spelling.
			wantKeys(t, db, 2)

			if got := mustReserveMerge(t, db, r); !reflect.DeepEqual(got, other) {
				t.Errorf("retry: got %+v, want %+v", got, other)
			}
		})
	}
}

// The key names another merge of the same version by the time of the insert. The
// lock keeps ReserveMerge from causing this, so the test changes the key itself.
func TestReserveMergeWithoutKey(t *testing.T) {
	db, cfg := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	mustReserve(t, db, pr)
	settle(t, db, pr.ID, "open")
	r := merging(pr)
	r.IdempotencyKey = "merge-2"

	taken := false
	traced := cfg.Copy()
	traced.Tracer = queryHook(func(sql string) {
		if !taken && strings.HasPrefix(sql, "\nWITH reserved AS") {
			taken = true
			exec(t, db, `
UPDATE margit_collaboration.idempotency_keys SET idempotency_key = $1
WHERE idempotency_key = $2`, r.IdempotencyKey, merging(pr).IdempotencyKey)
		}
	})
	got, err := pulls.ReserveMerge(t.Context(), connect(t, traced), r)
	if err == nil || !taken || !reflect.ValueOf(got).IsZero() {
		t.Errorf("got %+v, %v, key taken %v, want an error", got, err, taken)
	}
	if got := mustGet(t, db, pr.ID); got != pr {
		t.Errorf("got %+v, want %+v", got, pr)
	}
	wantOperations(t, db, "cancelled") //nolint:misspell // The receipt's spelling.
	wantKeys(t, db, 2)
}

func TestReserveMergeLostReply(t *testing.T) {
	db, cfg := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	faulty, lost := losingCommits(t, cfg)
	if got, err := pulls.ReserveMerge(t.Context(), faulty, merging(pr)); err == nil {
		t.Errorf("got %+v without a reply to the commit", got)
	}
	if !lost.Load() {
		t.Fatal("no reply to a commit was dropped")
	}
	if op := mustReserveMerge(t, db, merging(pr)); op.State != "pending" {
		t.Errorf("retry: got %+v, want the pending operation", op)
	}
	wantOperations(t, db, "pending")
	wantKeys(t, db, 2)
}
