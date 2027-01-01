package collabdb

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestProjectionBootstrap(t *testing.T) {
	db := newDatabase(t)
	ctx := t.Context()
	wantErr(t, "without collaboration", BootstrapProjection(ctx, db), ErrMissing)
	wantErr(t, "bootstrap", Bootstrap(ctx, db), nil)
	exec(t, db, `INSERT INTO margit_collaboration.profiles (account_id,handle) VALUES ('01JF0000000000000000000001','alice')`)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, projectionV1); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if query[bool](t, db, "SELECT to_regnamespace('margit_projection') IS NOT NULL") {
		t.Fatal("interrupted bootstrap left a schema")
	}

	results := make(chan error, 2)
	for range 2 {
		go func() { results <- BootstrapProjection(ctx, db) }()
	}
	first, second := <-results, <-results
	if first == nil {
		first, second = second, first
	}
	if pg, ok := errors.AsType[*pgconn.PgError](first); !ok || pg.Code != "42P06" || second != nil {
		t.Fatalf("concurrent bootstrap: %v, %v", first, second)
	}
	if query[int](t, db, "SELECT version FROM margit_projection.schema_version") != 1 {
		t.Fatal("missing projection version")
	}
	wantErr(t, "collaboration ledger", Check(ctx, db), nil)
	if query[string](t, db, "SELECT handle FROM margit_collaboration.profiles") != "alice" {
		t.Fatal("changed profile")
	}
}

func TestProjectionConstraints(t *testing.T) {
	db := bootstrapped(t)
	ctx := t.Context()
	wantErr(t, "bootstrap projection", BootstrapProjection(ctx, db), nil)
	exec(t, db, `INSERT INTO margit_projection.generations VALUES ('01JF0000000000000000000002');
 INSERT INTO margit_projection.control(repository_id,generation,state)
 VALUES ('01JF0000000000000000000001','01JF0000000000000000000002','rebuilding')`)
	for _, set := range []string{
		"state='open'", "state='unknown'", "target_seq=1", "cursor_id='v1:'||repeat('a',96)",
		"cursor_seq=1,cursor_id='v1:'||repeat('a',96)",
		"target_seq=0,target_id='v1:'||repeat('a',96)",
		"target_seq=1.1,target_id='v1:'||repeat('a',96)",
		"target_seq=18446744073709551616,target_id='v1:'||repeat('a',96)",
		"target_seq=1,target_id='v2:'||repeat('a',96)",
		"target_seq=1,target_id='v1:'||repeat('a',96),cursor_seq=2,cursor_id='v1:'||repeat('b',96)",
		"target_seq=1,target_id='v1:'||repeat('a',96),cursor_seq=1,cursor_id='v1:'||repeat('b',96)",
	} {
		_, err := db.ExecContext(ctx, "UPDATE margit_projection.control SET "+set)
		if pg, ok := errors.AsType[*pgconn.PgError](err); !ok || pg.Code != "23514" {
			t.Errorf("%s: %v", set, err)
		}
	}
	exec(t, db, `UPDATE margit_projection.control SET state='open',target_seq=18446744073709551615,
 target_id='v1:'||repeat('a',96),cursor_seq=18446744073709551615,cursor_id='v1:'||repeat('a',96)`)
	const insert = `INSERT INTO margit_projection.ref_updates VALUES
 ('01JF0000000000000000000001',18446744073709551615,0,'v1:'||repeat('a',96),decode('726566732fff','hex'),'',repeat('b',40))`
	exec(t, db, insert)
	_, err := db.ExecContext(ctx, insert)
	wantViolation(t, "duplicate update", err, "ref_updates_pkey")
	for set, constraint := range map[string]string{
		"ref_raw='heads/a'":                          "ref_updates_ref_raw_check",
		"ref_raw='refs/'":                            "ref_updates_ref_raw_check",
		"ref_raw=decode('726566732f00','hex')":       "ref_updates_ref_raw_check",
		"old_oid='abc'":                              "oid_or_empty_check",
		"new_oid=repeat('0',40)":                     "oid_or_empty_check",
		"new_oid=''":                                 "ref_updates_check",
		"position=-1":                                "ref_updates_position_check",
		"repository_id='01JF0000000000000000000003'": "ref_updates_repository_id_fkey",
	} {
		_, err := db.ExecContext(ctx, "UPDATE margit_projection.ref_updates SET "+set)
		wantViolation(t, set, err, constraint)
	}
	for generation, constraint := range map[string]string{
		"01JF0000000000000000000002": "control_generation_key",
		"01JF0000000000000000000003": "control_generation_fkey",
	} {
		_, err := db.ExecContext(ctx, `INSERT INTO margit_projection.control(repository_id,generation,state)
 VALUES ('01JF0000000000000000000004',$1,'rebuilding')`, generation)
		wantViolation(t, generation, err, constraint)
	}
	if err := BootstrapProjection(ctx, db); err == nil {
		t.Fatal("replaced existing schema")
	}
	if got := query[string](t, db, "SELECT ref_raw FROM margit_projection.ref_updates"); got != "refs/\xff" {
		t.Fatalf("ref: %q", got)
	}
}
