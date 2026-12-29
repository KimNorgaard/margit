package collabdb

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

// observed returns a context that records each transaction as "operation result".
func observed(ctx context.Context) (context.Context, *[]string) {
	var got []string
	return WithObserver(ctx, func(operation, result string, took time.Duration) {
		if took <= 0 {
			result += " without a duration"
		}
		got = append(got, operation+" "+result)
	}), &got
}

func wantObserved(t *testing.T, name string, got *[]string, want ...string) {
	t.Helper()
	if !reflect.DeepEqual(*got, want) {
		t.Errorf("%s: observed %q, want %q", name, *got, want)
	}
	*got = nil
}

func TestResultOf(t *testing.T) {
	expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	stopped, stop := context.WithCancel(t.Context())
	stop()
	other := errors.New("other")
	for name, tt := range map[string]struct {
		ctx        context.Context
		err        error
		rolledBack bool
		want       string
	}{
		"success":              {t.Context(), nil, false, "ok"},
		"refusal":              {t.Context(), other, true, "rolled_back"},
		"lost connection":      {t.Context(), other, false, "error"},
		"failed statement":     {t.Context(), errors.Join(other, &pgconn.PgError{Code: "42501"}), true, "error"},
		"inconsistent records": {t.Context(), errors.Join(other, ErrInconsistent), true, "error"},
		"expired":              {expired, sql.ErrTxDone, false, "timeout"},
		"expired connecting":   {t.Context(), errors.Join(other, context.DeadlineExceeded), false, "timeout"},
		"canceled":             {stopped, sql.ErrTxDone, false, "canceled"},
		"canceled by f":        {t.Context(), context.Canceled, true, "canceled"},
		"committed at the end": {stopped, nil, false, "ok"},
	} {
		if got := resultOf(tt.ctx, tt.err, tt.rolledBack); got != tt.want {
			t.Errorf("%s: got %s, want %s", name, got, tt.want)
		}
	}
}

func TestObserveLostDatabase(t *testing.T) {
	cfg, err := pgx.ParseConfig("host=127.0.0.1 user=margit dbname=margit sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	cfg.DialFunc = func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("refused") }
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = db.Close() })
	ctx, got := observed(t.Context())
	for name, run := range txFuncs {
		if err := run(ctx, db, noQuery); err == nil {
			t.Errorf("%s succeeded without a database", name)
		}
	}
	if len(*got) != 2 || (*got)[0] == (*got)[1] {
		t.Errorf("observed %q, want one read and one write", *got)
	}
	for _, o := range *got {
		if o != "read error" && o != "write error" {
			t.Errorf("observed %q, want an error", o)
		}
	}
}

func TestObserveTransactions(t *testing.T) {
	db := bootstrapped(t)
	ctx, got := observed(t.Context())
	errStop := errors.New("stop")

	wantErr(t, "Read", Read(ctx, db, noQuery), nil)
	wantErr(t, "Write", Write(ctx, db, noQuery), nil)
	wantErr(t, "refusal", Write(ctx, db, func(*sql.Tx) error { return errStop }), errStop)
	wantObserved(t, "answers", got, "read ok", "write ok", "write rolled_back")

	bad := func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `SELECT 1/0`)
		return err
	}
	if err := Read(ctx, db, bad); err == nil {
		t.Error("a failed statement gave no error")
	}
	kill := func(tx *sql.Tx) error {
		_, _ = tx.ExecContext(ctx, `SELECT pg_catalog.pg_terminate_backend(pg_catalog.pg_backend_pid())`)
		return errStop
	}
	wantErr(t, "lost connection", Write(ctx, db, kill), errStop)
	wantObserved(t, "database errors", got, "read error", "write error")

	// A slow statement, and a pool whose only connection is taken.
	slow, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if err := Read(slow, db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(slow, `SELECT pg_catalog.pg_sleep(30)`)
		return err
	}); err == nil {
		t.Error("a slow statement gave no error")
	}
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	full, cancelFull := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancelFull()
	wantErr(t, "exhausted pool", Read(full, db, noQuery), context.DeadlineExceeded)
	_ = conn.Close()
	wantObserved(t, "timeouts", got, "read timeout", "read timeout")

	exec(t, db, `UPDATE margit_collaboration.schema_migrations SET name = 'other'`)
	wantErr(t, "another schema", Read(ctx, db, noQuery), ErrIncompatible)
	wantObserved(t, "another schema", got, "read error")
}
