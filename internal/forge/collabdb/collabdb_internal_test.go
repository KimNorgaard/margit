package collabdb

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

var (
	createNotes = migration{name: "create notes", sql: `
CREATE TABLE margit_collaboration.notes (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, body text NOT NULL);
`}
	addLength = migration{name: "add length", sql: `
ALTER TABLE margit_collaboration.notes ADD COLUMN length integer;
UPDATE margit_collaboration.notes SET length = length(body);
ALTER TABLE margit_collaboration.notes ALTER COLUMN length SET NOT NULL;
`}
)

// with returns the released migrations followed by more.
func with(more ...migration) migrations {
	return slices.Concat(schema, migrations(more))
}

// newDatabase creates an empty database on the server that
// MARGIT_TEST_POSTGRES_DSN names and drops it after the test. The database in
// the DSN is only connected to, never changed.
func newDatabase(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("MARGIT_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("MARGIT_TEST_POSTGRES_DSN names no PostgreSQL server")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid MARGIT_TEST_POSTGRES_DSN")
	}
	admin := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = admin.Close() })

	name := "margit_test_" + strings.ToLower(rand.Text())
	exec(t, admin, "CREATE DATABASE "+name)
	t.Cleanup(func() {
		if _, err := admin.ExecContext(context.WithoutCancel(t.Context()), "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
			t.Errorf("drop %s: %v", name, err)
		}
	})

	own := cfg.Copy()
	own.Database = name
	db := stdlib.OpenDB(*own)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func exec(t *testing.T, db *sql.DB, query string) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func query[T any](t *testing.T, db *sql.DB, q string) T {
	t.Helper()
	var v T
	if err := db.QueryRowContext(t.Context(), q).Scan(&v); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return v
}

func version(t *testing.T, db *sql.DB) int {
	t.Helper()
	return query[int](t, db, `SELECT max(version) FROM margit_collaboration.schema_migrations`)
}

func wantErr(t *testing.T, what string, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Errorf("%s: got %v, want %v", what, got, want)
	}
}

func TestMatch(t *testing.T) {
	m := with(createNotes)
	first, second := m.record(0), m.record(1)
	edited := first
	edited.checksum = second.checksum
	renamed := first
	renamed.name = "other"
	third := record{version: 3, name: "later", checksum: "00"}

	for name, tc := range map[string]struct {
		applied []record
		want    error
	}{
		"current":      {[]record{first, second}, nil},
		"older":        {[]record{first}, nil},
		"empty":        {nil, ErrIncompatible},
		"newer":        {[]record{first, second, third}, ErrIncompatible},
		"gap":          {[]record{first, third}, ErrIncompatible},
		"missing base": {[]record{second}, ErrIncompatible},
		"edited":       {[]record{edited, second}, ErrIncompatible},
		"renamed":      {[]record{renamed}, ErrIncompatible},
	} {
		t.Run(name, func(t *testing.T) {
			wantErr(t, "match", m.match(tc.applied), tc.want)
		})
	}
}

// A database that can't answer must not look like one that needs Bootstrap.
func TestUnavailableIsNotMissing(t *testing.T) {
	cfg, err := pgx.ParseConfig("host=127.0.0.1 user=margit dbname=margit sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	db := stdlib.OpenDB(*cfg)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for name, f := range map[string]func(context.Context, *sql.DB) error{
		"Bootstrap": Bootstrap, "Migrate": Migrate, "Check": Check,
	} {
		err := f(t.Context(), db)
		if err == nil {
			t.Errorf("%s: no error", name)
		}
		for _, state := range []error{ErrMissing, ErrExists, ErrOutdated, ErrIncompatible} {
			if errors.Is(err, state) {
				t.Errorf("%s: %v claims to know the schema state", name, err)
			}
		}
	}
}

func TestBootstrap(t *testing.T) {
	db := newDatabase(t)
	ctx := t.Context()

	wantErr(t, "Check before", Check(ctx, db), ErrMissing)
	wantErr(t, "Migrate before", Migrate(ctx, db), ErrMissing)
	if query[bool](t, db, `SELECT EXISTS (SELECT FROM pg_namespace WHERE nspname = 'margit_collaboration')`) {
		t.Fatal("Check or Migrate created the schema")
	}

	wantErr(t, "Bootstrap", Bootstrap(ctx, db), nil)
	wantErr(t, "Check", Check(ctx, db), nil)
	wantErr(t, "Migrate", Migrate(ctx, db), nil)
	if got := version(t, db); got != len(schema) {
		t.Errorf("version %d, want %d", got, len(schema))
	}

	const applied = `SELECT max(applied_at) FROM margit_collaboration.schema_migrations`
	before := query[time.Time](t, db, applied)
	wantErr(t, "second Bootstrap", Bootstrap(ctx, db), ErrExists)
	if after := query[time.Time](t, db, applied); !after.Equal(before) {
		t.Error("second Bootstrap changed the ledger")
	}
}

func TestBootstrapIsAtomic(t *testing.T) {
	db := newDatabase(t)
	bad := with(createNotes, migration{name: "fail", sql: `SELECT 1/0`})
	if err := bad.create(t.Context(), db); err == nil {
		t.Fatal("no error from a failing migration")
	}
	wantErr(t, "Check", Check(t.Context(), db), ErrMissing)
	wantErr(t, "Bootstrap", Bootstrap(t.Context(), db), nil)
}

func TestDamagedLedger(t *testing.T) {
	for name, damage := range map[string]string{
		"no ledger":    `DROP TABLE margit_collaboration.schema_migrations`,
		"empty ledger": `DELETE FROM margit_collaboration.schema_migrations`,
		"edited":       `UPDATE margit_collaboration.schema_migrations SET checksum = 'x'`,
		"newer":        `INSERT INTO margit_collaboration.schema_migrations SELECT max(version) + 1, 'later', 'x' FROM margit_collaboration.schema_migrations`,
	} {
		t.Run(name, func(t *testing.T) {
			db := newDatabase(t)
			wantErr(t, "Bootstrap", Bootstrap(t.Context(), db), nil)
			exec(t, db, damage)
			wantErr(t, "Check", Check(t.Context(), db), ErrIncompatible)
			wantErr(t, "Migrate", Migrate(t.Context(), db), ErrIncompatible)

			// Bootstrap sees a ledger, whatever it says, as an existing schema.
			want := ErrExists
			if name == "no ledger" {
				want = ErrIncompatible
			}
			wantErr(t, "second Bootstrap", Bootstrap(t.Context(), db), want)
		})
	}
}

// populated returns a database at version len(schema)+1 with one note.
func populated(t *testing.T) *sql.DB {
	t.Helper()
	db := newDatabase(t)
	wantErr(t, "create", with(createNotes).create(t.Context(), db), nil)
	exec(t, db, `INSERT INTO margit_collaboration.notes (body) VALUES ('hello')`)
	return db
}

func TestUpgradePopulated(t *testing.T) {
	db := populated(t)
	ctx := t.Context()
	older, newer := with(createNotes), with(createNotes, addLength)

	wantErr(t, "newer build before", newer.verify(ctx, db), ErrOutdated)
	wantErr(t, "upgrade", newer.upgrade(ctx, db), nil)
	wantErr(t, "newer build after", newer.verify(ctx, db), nil)
	wantErr(t, "older build after", older.verify(ctx, db), ErrIncompatible)
	wantErr(t, "older build upgrade", older.upgrade(ctx, db), ErrIncompatible)
	if got := query[int](t, db, `SELECT length FROM margit_collaboration.notes WHERE body = 'hello'`); got != 5 {
		t.Errorf("length %d, want 5", got)
	}
}

// A step that fails, or loses its connection halfway, leaves the completed
// steps and nothing of its own.
func TestInterruptedStep(t *testing.T) {
	for name, stop := range map[string]string{
		"error":           `SELECT 1/0;`,
		"lost connection": `SELECT pg_terminate_backend(pg_backend_pid());`,
	} {
		t.Run(name, func(t *testing.T) {
			db := populated(t)
			ctx := t.Context()
			tags := migration{name: "create tags", sql: `CREATE TABLE margit_collaboration.tags (name text PRIMARY KEY);`}
			broken := migration{name: tags.name, sql: tags.sql + stop}

			if err := with(createNotes, addLength, broken).upgrade(ctx, db); err == nil {
				t.Fatal("no error from an interrupted step")
			}
			wantErr(t, "completed steps", with(createNotes, addLength).verify(ctx, db), nil)
			if query[bool](t, db, `SELECT to_regclass('margit_collaboration.tags') IS NOT NULL`) {
				t.Error("the interrupted step left its table")
			}

			fixed := with(createNotes, addLength, tags)
			wantErr(t, "retry", fixed.upgrade(ctx, db), nil)
			wantErr(t, "verify", fixed.verify(ctx, db), nil)
			if got := query[string](t, db, `SELECT body FROM margit_collaboration.notes`); got != "hello" {
				t.Errorf("note %q, want hello", got)
			}
		})
	}
}

// race runs f in 8 goroutines at once and returns their errors.
func race(f func() error) []error {
	const n = 8
	start, results := make(chan struct{}), make(chan error, n)
	for range n {
		go func() {
			<-start
			results <- f()
		}()
	}
	close(start)
	errs := make([]error, n)
	for i := range errs {
		errs[i] = <-results
	}
	return errs
}

func TestConcurrentMigrators(t *testing.T) {
	db := newDatabase(t)
	ctx := t.Context()

	created := 0
	for _, err := range race(func() error { return Bootstrap(ctx, db) }) {
		if err == nil {
			created++
			continue
		}
		wantErr(t, "losing Bootstrap", err, ErrExists)
	}
	if created != 1 {
		t.Errorf("%d Bootstrap calls succeeded, want 1", created)
	}

	// Race the backfill on data from the preceding version.
	wantErr(t, "prepare old schema", with(createNotes).upgrade(ctx, db), nil)
	exec(t, db, `INSERT INTO margit_collaboration.notes (body) VALUES ('hello')`)
	newer := with(createNotes, addLength)
	for _, err := range race(func() error { return newer.upgrade(ctx, db) }) {
		wantErr(t, "upgrade", err, nil)
	}
	wantErr(t, "verify", newer.verify(ctx, db), nil)
	if got := query[int](t, db, `SELECT length FROM margit_collaboration.notes WHERE body = 'hello'`); got != 5 {
		t.Errorf("length %d, want 5", got)
	}
}

func TestMigratorWaitsForLock(t *testing.T) {
	db := populated(t)
	newer := with(createNotes, addLength)

	holder, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if err := lock(t.Context(), holder); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	wantErr(t, "upgrade under a held lock", newer.upgrade(ctx, db), context.DeadlineExceeded)
	wantErr(t, "Check takes no lock", newer.verify(t.Context(), db), ErrOutdated)

	if err := holder.Rollback(); err != nil {
		t.Fatal(err)
	}
	wantErr(t, "upgrade after release", newer.upgrade(t.Context(), db), nil)
}
