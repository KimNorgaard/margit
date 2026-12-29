package collabdb

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// Observer gets each transaction of Read and Write after it ended. operation is
// "read" or "write", and result is one of those in docs/spec/12-operations.md. took
// includes the wait for a connection.
type Observer func(operation, result string, took time.Duration)

type observerKey struct{}

// WithObserver returns a copy of ctx whose transactions o gets.
func WithObserver(ctx context.Context, o Observer) context.Context {
	return context.WithValue(ctx, observerKey{}, o)
}

func observe(ctx context.Context, readOnly bool, took time.Duration, err error, rolledBack bool) {
	o, ok := ctx.Value(observerKey{}).(Observer)
	if !ok {
		return
	}
	operation := "write"
	if readOnly {
		operation = "read"
	}
	o(operation, resultOf(ctx, err, rolledBack), took)
}

// resultOf returns the result for err. rolledBack reports whether the caller's function
// returned err and the database then rolled back.
func resultOf(ctx context.Context, err error, rolledBack bool) string {
	_, failed := errors.AsType[*pgconn.PgError](err)
	switch {
	case err == nil:
		return "ok"

	// database/sql can return ErrTxDone in place of the context's error.
	case errors.Is(err, context.DeadlineExceeded), errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled), ctx.Err() != nil:
		return "canceled"
	case rolledBack && !failed && !errors.Is(err, ErrInconsistent):
		return "rolled_back"
	}
	return "error"
}
