package storageapi_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/internal/forge/projector"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

func projectorRole(t *testing.T, owner *sql.DB) *sql.DB {
	t.Helper()
	ctx := t.Context()
	var super bool
	var name string
	if err := owner.QueryRowContext(ctx, "SELECT rolsuper,current_database() FROM pg_roles WHERE rolname=current_user").Scan(&super, &name); err != nil {
		t.Fatal(err)
	}
	if !super {
		t.Skip("creating and switching roles requires a superuser")
	}
	role := "margit_test_" + strings.ToLower(rand.Text())
	if _, err := owner.ExecContext(ctx, "CREATE ROLE "+role); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, q := range []string{"DROP OWNED BY " + role, "DROP ROLE " + role} {
			if _, err := owner.ExecContext(context.WithoutCancel(ctx), q); err != nil {
				t.Error(err)
			}
		}
	})
	for _, grant := range []string{
		"GRANT USAGE ON SCHEMA margit_projection TO ",
		"GRANT SELECT ON margit_projection.schema_version, margit_projection.control TO ",
		"GRANT EXECUTE ON FUNCTION margit_projection.advance, margit_projection.block_if_current TO ",
	} {
		if _, err := owner.ExecContext(ctx, grant+role); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := pgx.ParseConfig(os.Getenv("MARGIT_TEST_POSTGRES_DSN"))
	if err != nil {
		t.Fatal("invalid PostgreSQL test DSN")
	}
	cfg.Database = name
	cfg.RuntimeParams["role"] = role
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = db.Close() })
	var restricted bool
	if err := db.QueryRowContext(ctx, `SELECT current_user=$1 AND NOT EXISTS (
 SELECT FROM pg_class WHERE relnamespace IN ('margit_collaboration'::regnamespace,'margit_projection'::regnamespace)
 AND relkind='r' AND (has_table_privilege(oid,'INSERT,UPDATE,DELETE,TRUNCATE') OR has_any_column_privilege(oid,'INSERT,UPDATE')))
 AND NOT has_function_privilege('margit_projection.operate(text,text,text,text,text,boolean)','EXECUTE')`, role).Scan(&restricted); err != nil || !restricted {
		t.Fatalf("projector permissions: %v, %v", restricted, err)
	}
	return db
}

// Exercise the derived index only. Operator reconciliation remains a separate restore step.
func TestProjectorRebuild(t *testing.T) {
	db := newForgeDatabase(t)
	ctx := t.Context()
	if err := collabdb.BootstrapProjection(ctx, db); err != nil {
		t.Fatal(err)
	}
	worker := projector.Projector{DB: projectorRole(t, db), Log: slog.New(slog.DiscardHandler)}
	e := newWALEnv(t)
	saved, err := manifest.Encode(e.id, read(t, e.env, e.id).Manifest)
	if err != nil {
		t.Fatal(err)
	}
	e.setVisibility(t, margitv1.Visibility_VISIBILITY_PRIVATE)
	if _, err := db.ExecContext(ctx, `INSERT INTO margit_collaboration.profiles(account_id,handle) VALUES ($1,'alice')`, ulid.New(time.Now())); err != nil {
		t.Fatal(err)
	}
	// Also reject writes through a definer function, including to empty tables.
	if _, err := db.ExecContext(ctx, `CREATE FUNCTION public.refuse_change() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION 'unexpected collaboration write'; END $$;
 DO $$
 DECLARE tab text;
 BEGIN
 FOR tab IN SELECT tablename FROM pg_tables WHERE schemaname='margit_collaboration' LOOP
 EXECUTE format('CREATE TRIGGER no_change BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE
 ON margit_collaboration.%I FOR EACH STATEMENT EXECUTE FUNCTION public.refuse_change()',tab);
 END LOOP;
 END $$`); err != nil {
		t.Fatal(err)
	}
	readText := func(q string) string {
		t.Helper()
		var s string
		if err := db.QueryRowContext(ctx, q).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	const profile = `SELECT to_jsonb(p)::text FROM margit_collaboration.profiles p`
	before := readText(profile)
	run := func(want error) {
		t.Helper()
		worker.Storage = client.New(e.srv.URL, func(context.Context) (string, error) { return "appreader", nil }, e.srv.Client())
		if err := worker.Run(ctx, "acme", "app", e.id); !errors.Is(err, want) {
			t.Fatalf("run: %v, want %v", err, want)
		}
	}
	if _, err := db.ExecContext(ctx, `SELECT margit_projection.operate('enroll',$1,NULL,NULL,$2,false)`, e.id, ulid.New(time.Now())); err != nil {
		t.Fatal(err)
	}
	run(nil)
	const index = `SELECT jsonb_agg(to_jsonb(u) ORDER BY seq,position)::text FROM margit_projection.ref_updates u HAVING count(*)=2`
	first := readText(index)
	const cursor = `SELECT cursor_id FROM margit_projection.control WHERE cursor_seq=7 AND target_id=cursor_id`
	old := readText(cursor)
	for range 2 {
		if _, err := db.ExecContext(ctx, `SELECT margit_projection.operate('open',repository_id,'rebuilding',generation,NULL,true) FROM margit_projection.control`); err != nil {
			t.Fatal(err)
		}
		(&verifyEnv{walEnv: e}).overwrite(t, manifest.Key(e.id), saved)
		e = restart(t, e, signingtest.Verifier(t, fake.New(nil)), signingtest.Signer())
		e.setVisibility(t, margitv1.Visibility_VISIBILITY_PRIVATE)
		run(projector.ErrBlocked)
		if readText(cursor) != old || readText(index) != first {
			t.Fatal("changed the index on mismatch")
		}
		if _, err := db.ExecContext(ctx, `SELECT margit_projection.operate('rebuild',repository_id,'blocked',generation,$1,true) FROM margit_projection.control`, ulid.New(time.Now())); err != nil {
			t.Fatal(err)
		}
		if readText("SELECT count(*)::text FROM margit_projection.ref_updates") != "0" {
			t.Fatal("rebuild retained derived rows")
		}
		run(nil)
		current := readText(cursor)
		if current == old || readText(index) != first || readText(profile) != before {
			t.Fatal("unexpected state after replay")
		}
		old = current
	}
}
