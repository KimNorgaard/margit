package collabdb

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

type txFunc func(context.Context, *sql.DB, func(*sql.Tx) error) error

var txFuncs = map[string]txFunc{"Read": Read, "Write": Write}

func noQuery(*sql.Tx) error { return nil }

func bootstrapped(t *testing.T) *sql.DB {
	t.Helper()
	db := newDatabase(t)
	if err := Bootstrap(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestReadAndWrite(t *testing.T) {
	db := bootstrapped(t)
	ctx := t.Context()
	exec(t, db, `CREATE TABLE public.probe (n integer)`)
	insert := func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO public.probe VALUES (1)`)
		return err
	}
	wantRows := func(want int) {
		t.Helper()
		if got := query[int](t, db, `SELECT count(*) FROM public.probe`); got != want {
			t.Errorf("%d rows, want %d", got, want)
		}
	}

	if err := Read(ctx, db, insert); err == nil {
		t.Error("Read allowed an insert")
	}
	wantRows(0)

	wantErr(t, "Write", Write(ctx, db, insert), nil)
	wantRows(1)

	errStop := errors.New("stop")
	wantErr(t, "failing Write", Write(ctx, db, func(tx *sql.Tx) error {
		return errors.Join(insert(tx), errStop)
	}), errStop)
	wantRows(1)
}

func TestTxRefusesSchema(t *testing.T) {
	for name, tc := range map[string]struct {
		create migrations
		damage string
		want   error
	}{
		"missing":  {nil, `SELECT 1`, ErrMissing},
		"newer":    {with(createNotes), `SELECT 1`, ErrIncompatible},
		"edited":   {schema, `UPDATE margit_collaboration.schema_migrations SET checksum = 'x'`, ErrIncompatible},
		"unledged": {schema, `DROP TABLE margit_collaboration.schema_migrations`, ErrIncompatible},
	} {
		t.Run(name, func(t *testing.T) {
			db := newDatabase(t)
			if err := tc.create.create(t.Context(), db); err != nil {
				t.Fatal(err)
			}
			exec(t, db, tc.damage)
			for name, run := range txFuncs {
				wantErr(t, name, run(t.Context(), db, func(*sql.Tx) error {
					t.Errorf("%s ran its function", name)
					return nil
				}), tc.want)
			}
		})
	}

	t.Run("outdated", func(t *testing.T) {
		db := bootstrapped(t)
		wantErr(t, "run", with(createNotes).run(t.Context(), db, false, func(*sql.Tx) error {
			t.Error("run called its function")
			return nil
		}), ErrOutdated)
	})
}

func TestWriteSetsSynchronousCommit(t *testing.T) {
	db := bootstrapped(t)

	// A role default applies only to new connections.
	db.SetMaxIdleConns(0)
	name := query[string](t, db, `SELECT current_database()`)
	exec(t, db, `ALTER ROLE CURRENT_USER IN DATABASE `+name+` SET synchronous_commit = off`)

	const setting = `SELECT current_setting('synchronous_commit')`
	if got := query[string](t, db, setting); got != "off" {
		t.Fatalf("role default is %q, want off", got)
	}
	var got string
	wantErr(t, "Write", Write(t.Context(), db, func(tx *sql.Tx) error {
		return tx.QueryRowContext(t.Context(), setting).Scan(&got)
	}), nil)
	if got != "on" {
		t.Errorf("synchronous_commit is %q in Write, want on", got)
	}
}

// The ledger read must see what the migrator committed during the wait for the
// lock.
func TestTxWaitsForMigrator(t *testing.T) {
	for name, run := range txFuncs {
		for end, want := range map[string]error{"commit": ErrIncompatible, "rollback": nil} {
			t.Run(name+" "+end, func(t *testing.T) {
				db := bootstrapped(t)
				ctx := t.Context()
				migrator, err := db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = migrator.Rollback() }()
				if err := lock(ctx, migrator); err != nil {
					t.Fatal(err)
				}
				if err := with(createNotes).apply(ctx, migrator, len(schema)); err != nil {
					t.Fatal(err)
				}

				done := make(chan error, 1)
				go func() { done <- run(ctx, db, noQuery) }()
				waitForAdvisoryLock(t, db)

				finish := migrator.Rollback
				if end == "commit" {
					finish = migrator.Commit
				}
				if err := finish(); err != nil {
					t.Fatal(err)
				}
				wantErr(t, name, <-done, want)
			})
		}
	}
}

// waitForAdvisoryLock returns once a session of the test's database waits for
// an advisory lock.
func waitForAdvisoryLock(t *testing.T, db *sql.DB) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if query[bool](t, db, `
SELECT EXISTS (
	SELECT FROM pg_stat_activity
	WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event = 'advisory'
)`) {
			return
		}
	}
	t.Fatal("no session waited for the migrator lock")
}

func TestMigratorWaitsForTx(t *testing.T) {
	for name, run := range txFuncs {
		t.Run(name, func(t *testing.T) {
			db := bootstrapped(t)
			newer := with(createNotes)
			wantErr(t, name, run(t.Context(), db, func(*sql.Tx) error {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				for other, runOther := range txFuncs {
					wantErr(t, "concurrent "+other, runOther(ctx, db, noQuery), nil)
				}

				ctx, cancel = context.WithTimeout(t.Context(), 500*time.Millisecond)
				defer cancel()
				wantErr(t, "upgrade during "+name, newer.upgrade(ctx, db), context.DeadlineExceeded)
				return nil
			}), nil)
			wantErr(t, "upgrade after "+name, newer.upgrade(t.Context(), db), nil)
		})
	}
}
