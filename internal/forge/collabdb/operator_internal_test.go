package collabdb

import (
	"crypto/rand"
	"strings"
	"testing"
	"time"
)

func TestProjectionOperator(t *testing.T) {
	db := bootstrapped(t)
	ctx := t.Context()
	wantErr(t, "projection", BootstrapProjection(ctx, db), nil)
	const (
		repo = "01JF0000000000000000000001"
		g1   = "01JF0000000000000000000002"
		g2   = "01JF0000000000000000000003"
		g3   = "01JF0000000000000000000004"
	)
	run := func(action string, state, old, fresh, confirmed any, ok bool) {
		t.Helper()
		_, err := db.ExecContext(ctx, "SELECT margit_projection.operate($1,$2,$3,$4,$5,$6)", action, repo, state, old, fresh, confirmed)
		if (err == nil) != ok {
			t.Fatalf("%s (%v, %v, %v, %v): %v", action, state, old, fresh, confirmed, err)
		}
	}
	run("enroll", nil, nil, g1, false, true)
	run("enroll", nil, nil, g2, false, false)
	run("open", "rebuilding", g1, nil, true, false)
	exec(t, db, `SELECT margit_projection.operate('enroll','01JF0000000000000000000005',NULL,NULL,'01JF0000000000000000000006',false);
 UPDATE margit_projection.control SET target_seq=2,target_id='v1:'||repeat('a',96),cursor_seq=2,cursor_id='v1:'||repeat('a',96)
 WHERE repository_id='01JF0000000000000000000005';
 INSERT INTO margit_projection.ref_updates VALUES
 ('01JF0000000000000000000005',2,0,'v1:'||repeat('a',96),'refs/heads/main','',repeat('a',40))`)
	checkOther := func() {
		t.Helper()
		if !query[bool](t, db, `SELECT EXISTS (SELECT FROM margit_projection.control JOIN margit_projection.ref_updates USING (repository_id)
 WHERE repository_id='01JF0000000000000000000005' AND generation='01JF0000000000000000000006'
 AND state='rebuilding' AND cursor_seq=2 AND target_seq=2)`) {
			t.Fatal("changed another repository")
		}
	}
	const seed = `UPDATE margit_projection.control SET target_seq=3,target_id='v1:'||repeat('b',96),
 cursor_seq=2,cursor_id='v1:'||repeat('a',96) WHERE repository_id='01JF0000000000000000000001';
 INSERT INTO margit_projection.ref_updates VALUES
 ('01JF0000000000000000000001',2,0,'v1:'||repeat('a',96),'refs/heads/main','',repeat('a',40))`
	exec(t, db, seed)
	run("open", "rebuilding", g1, nil, true, false)
	exec(t, db, "UPDATE margit_projection.control SET cursor_seq=target_seq,cursor_id=target_id WHERE repository_id='01JF0000000000000000000001'")
	run("open", "rebuilding", g1, nil, false, false)
	run("open", "rebuilding", g1, nil, true, true)
	checkOther()
	run("rebuild", "open", g1, g2, true, false)
	run("block", "rebuilding", g1, g2, false, false)
	run("block", "open", nil, g2, false, false)
	run("block", "open", g1, g2, false, true)
	run("open", "blocked", g2, nil, true, false)
	run("rebuild", "blocked", g1, g3, true, false)
	run("rebuild", "blocked", g2, g1, true, false)
	run("rebuild", "blocked", g2, g3, nil, false)
	if query[int](t, db, "SELECT count(*) FROM margit_projection.ref_updates") != 2 {
		t.Fatal("lost activity before confirmed rebuild")
	}
	run("rebuild", "blocked", g2, g3, true, true)
	checkOther()
	if !query[bool](t, db, `SELECT state='rebuilding' AND cursor_seq IS NULL AND target_seq IS NULL
 AND NOT EXISTS (SELECT FROM margit_projection.ref_updates WHERE repository_id='01JF0000000000000000000001') FROM margit_projection.control WHERE repository_id='01JF0000000000000000000001'`) {
		t.Fatal("rebuild did not clear the index")
	}
	exec(t, db, seed)
	run("remove", "rebuilding", g3, nil, false, false)
	run("remove", "rebuilding", g3, nil, true, true)
	checkOther()
	if !query[bool](t, db, `SELECT (SELECT count(*) FROM margit_projection.control)=1
 AND (SELECT count(*) FROM margit_projection.ref_updates)=1`) {
		t.Fatal("incomplete removal")
	}
	run("enroll", nil, nil, g1, false, false)
	run("enroll", nil, nil, g3, false, false)
}

func TestProjectionOperatorRole(t *testing.T) {
	db := bootstrapped(t)
	ctx := t.Context()
	if !query[bool](t, db, "SELECT rolsuper FROM pg_roles WHERE rolname=current_user") {
		t.Skip("creating and switching roles requires a superuser")
	}
	wantErr(t, "projection", BootstrapProjection(ctx, db), nil)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	role := "margit_test_" + strings.ToLower(rand.Text())
	apply := func(q string) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	apply("CREATE ROLE " + role)
	apply("GRANT USAGE ON SCHEMA margit_projection TO " + role)
	var allowed bool
	if err := tx.QueryRowContext(ctx, `SELECT has_function_privilege($1::name,'margit_projection.operate(text,text,text,text,text,boolean)','EXECUTE')`, role).Scan(&allowed); err != nil || allowed {
		t.Fatalf("ungranted operator: %v, %v", allowed, err)
	}
	apply("GRANT EXECUTE ON FUNCTION margit_projection.operate TO " + role)
	apply("SET LOCAL ROLE " + role)
	apply("SET LOCAL synchronous_commit = off")
	apply(`SELECT margit_projection.operate('enroll','01JF0000000000000000000001',NULL,NULL,'01JF0000000000000000000002',false)`)
	var synchronous string
	if err := tx.QueryRowContext(ctx, "SHOW synchronous_commit").Scan(&synchronous); err != nil || synchronous != "on" {
		t.Fatalf("synchronous_commit after enrollment: %s, %v", synchronous, err)
	}
	if err := tx.QueryRowContext(ctx, `SELECT has_table_privilege('margit_projection.control','INSERT,UPDATE,DELETE')
 OR has_table_privilege('margit_projection.ref_updates','INSERT,UPDATE,DELETE')`).Scan(&allowed); err != nil || allowed {
		t.Fatalf("direct writes: %v, %v", allowed, err)
	}
}

func TestProjectionBlockWinsOverStaleOpen(t *testing.T) {
	db := bootstrapped(t)
	ctx := t.Context()
	wantErr(t, "projection", BootstrapProjection(ctx, db), nil)
	exec(t, db, `SELECT margit_projection.operate('enroll','01JF0000000000000000000001',NULL,NULL,'01JF0000000000000000000002',false);
 UPDATE margit_projection.control SET target_seq=1,target_id='v1:'||repeat('a',96),cursor_seq=1,cursor_id='v1:'||repeat('a',96)`)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT margit_projection.operate('block','01JF0000000000000000000001',
 'rebuilding','01JF0000000000000000000002','01JF0000000000000000000003',false)`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := db.ExecContext(ctx, `SELECT margit_projection.operate('open','01JF0000000000000000000001',
 'rebuilding','01JF0000000000000000000002',NULL,true)`)
		done <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	for !query[bool](t, db, `SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock')`) {
		if time.Now().After(deadline) {
			t.Fatal("open did not wait for block")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil || !strings.Contains(err.Error(), "projection state changed") {
		t.Fatalf("stale open: %v", err)
	}
	if !query[bool](t, db, `SELECT state='blocked' AND generation='01JF0000000000000000000003' FROM margit_projection.control`) {
		t.Fatal("lost block")
	}
}
