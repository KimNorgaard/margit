package collabdb

import (
	"database/sql"
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	replayRepo = "01JF0000000000000000000001"
	capture    = `SELECT margit_projection.advance(c,3,'v1:'||repeat('b',96),NULL) FROM margit_projection.control c`
	snapshot   = `SELECT to_jsonb(c)::text FROM margit_projection.control c`
	advance    = `SELECT margit_projection.advance(jsonb_populate_record(NULL::margit_projection.control,$1),NULL,NULL,$2)`
)

func enrolled(t *testing.T) *sql.DB {
	t.Helper()
	db := bootstrapped(t)
	wantErr(t, "projection", BootstrapProjection(t.Context(), db), nil)
	exec(t, db, `SELECT margit_projection.operate('enroll','01JF0000000000000000000001',NULL,NULL,'01JF0000000000000000000002',false)`)
	return db
}

func replayBatch(t *testing.T) string {
	t.Helper()
	id := "v1:" + strings.Repeat("a", 96)
	b, err := json.Marshal([]client.WALChange{
		{WALPosition: client.WALPosition{RepositoryID: replayRepo, Seq: 1, EntryID: id}},
		{WALPosition: client.WALPosition{RepositoryID: replayRepo, Seq: 2, EntryID: id}, Updates: []client.WALUpdate{
			{RefRaw: []byte("refs/heads/\xff"), NewOID: strings.Repeat("b", 40)},
			{RefRaw: []byte("refs/tags/x"), OldOID: strings.Repeat("a", 40)},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestProjectionAdvance(t *testing.T) {
	db := enrolled(t)
	ctx := t.Context()
	if !query[bool](t, db, capture) {
		t.Fatal("no target")
	}
	before := query[string](t, db, snapshot)
	batch := replayBatch(t)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var ok bool
	if _, err := tx.ExecContext(ctx, "SET LOCAL synchronous_commit=off"); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRowContext(ctx, advance, before, batch).Scan(&ok); err != nil || !ok {
		t.Fatalf("advance: %v, %v", ok, err)
	}
	var synchronous string
	if err := tx.QueryRowContext(ctx, "SHOW synchronous_commit").Scan(&synchronous); err != nil || synchronous != "on" {
		t.Fatalf("synchronous_commit: %s, %v", synchronous, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if query[string](t, db, snapshot) != before || query[int](t, db, "SELECT count(*) FROM margit_projection.ref_updates") != 0 {
		t.Fatal("rollback left partial progress")
	}

	for _, bad := range []string{
		"[]", strings.Replace(batch, `"seq":2`, `"seq":3`, 1),
		strings.Replace(batch, replayRepo, "01JF0000000000000000000009", 1),
		strings.Replace(batch, `"Updates"`, `"missing"`, 1),
		strings.Replace(batch, `"OldOID":"aaa`, `"OldOID":"xyz`, 1),
	} {
		if _, err := db.ExecContext(ctx, advance, before, bad); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	if query[string](t, db, snapshot) != before || query[int](t, db, "SELECT count(*) FROM margit_projection.ref_updates") != 0 {
		t.Fatal("failed batch left partial progress")
	}
	if _, err := db.ExecContext(ctx, capture); err == nil {
		t.Fatal("replaced unfinished target")
	}
	// Ignore the first result as after a lost reply. Reusing the snapshot cannot apply twice.
	if _, err := db.ExecContext(ctx, advance, before, batch); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, advance, before, batch).Scan(&ok); err != nil || ok {
		t.Fatalf("stale retry: %v, %v", ok, err)
	}
	if !query[bool](t, db, `SELECT cursor_seq=2 AND (SELECT count(*) FROM margit_projection.ref_updates)=2
 AND EXISTS (SELECT FROM margit_projection.ref_updates WHERE position=0 AND seq=2 AND entry_id=cursor_id
 AND ref_raw=decode('726566732f68656164732fff','hex') AND old_oid='' AND new_oid=repeat('b',40))
 FROM margit_projection.control`) {
		t.Fatal("wrong cursor or ref updates")
	}
	finish := `SELECT margit_projection.advance(c,NULL,NULL,jsonb_build_array(jsonb_build_object(
 'repository_id',repository_id,'entry_id',target_id,'seq',3,'Updates','[]'::jsonb))) FROM margit_projection.control c`
	if _, err := db.ExecContext(ctx, strings.Replace(finish, "target_id", "cursor_id", 1)); err == nil {
		t.Fatal("accepted wrong target ID")
	}
	if !query[bool](t, db, finish) || !query[bool](t, db, `SELECT cursor_seq=3 AND cursor_id=target_id FROM margit_projection.control`) {
		t.Fatal("did not advance past non-push entry")
	}
	if _, err := db.ExecContext(ctx, strings.Replace(capture, "c,3", "c,2", 1)); err == nil {
		t.Fatal("regressed target")
	}
	if !query[bool](t, db, strings.Replace(capture, "c,3", "c,4", 1)) {
		t.Fatal("could not extend target")
	}
}

func TestProjectionConcurrentAdvance(t *testing.T) {
	db := enrolled(t)
	ctx := t.Context()
	exec(t, db, capture)
	before, batch := query[string](t, db, snapshot), replayBatch(t)
	results := make(chan bool, 2)
	for range 2 {
		go func() {
			var applied bool
			if err := db.QueryRowContext(ctx, advance, before, batch).Scan(&applied); err != nil {
				t.Error(err)
			}
			results <- applied
		}()
	}
	first, second := <-results, <-results
	if first == second {
		t.Fatal("want one winner")
	}
	const block = `SELECT margit_projection.block_if_current('01JF0000000000000000000001',
 '01JF0000000000000000000002','01JF0000000000000000000003')`
	if !query[bool](t, db, block) || query[bool](t, db, block) {
		t.Fatal("block must match only the observed generation")
	}
	if query[bool](t, db, capture) || !query[bool](t, db, "SELECT state='blocked' AND cursor_seq=2 FROM margit_projection.control") {
		t.Fatal("changed blocked projection")
	}
}

func TestProjectionWindowBounds(t *testing.T) {
	db := enrolled(t)
	if query[bool](t, db, `SELECT EXISTS (SELECT FROM pg_proc p, aclexplode(coalesce(p.proacl,acldefault('f',p.proowner))) a
 WHERE p.pronamespace='margit_projection'::regnamespace AND a.grantee=0 AND a.privilege_type='EXECUTE')`) {
		t.Fatal("public execution grant")
	}
	const entries = `SELECT margit_projection.advance(c,NULL,NULL,
 (SELECT jsonb_agg(jsonb_build_object('repository_id',repository_id,'entry_id',target_id,'seq',n,'Updates','[]'::jsonb) ORDER BY n)
 FROM generate_series(1,$1::integer) n)) FROM margit_projection.control c`
	exec(t, db, strings.Replace(capture, "c,3", "c,101", 1))
	if _, err := db.ExecContext(t.Context(), entries, 101); err == nil {
		t.Fatal("oversized batch")
	}
	var applied bool
	if err := db.QueryRowContext(t.Context(), entries, 100).Scan(&applied); err != nil || !applied {
		t.Fatalf("full batch: %v, %v", applied, err)
	}
	if _, err := db.ExecContext(t.Context(), strings.Replace(entries, "series(1,", "series(101,", 1), 102); err == nil {
		t.Fatal("advanced past target")
	}
	if query[int](t, db, "SELECT cursor_seq FROM margit_projection.control") != 100 {
		t.Fatal("changed cursor")
	}
}
